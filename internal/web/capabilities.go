package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/capabilities"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/security"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	localOverlayFilename     = "config.local.yaml"
	dotEnvFilename           = ".env"
	capActionEnable          = "enable"
	capActionDisable         = "disable"
	capActionDismiss         = "dismiss"
	capActionUndismiss       = "undismiss"
	capConfirmSigDomain      = "cap-confirm-v1:"
	capConfirmTTL            = 5 * time.Minute
	capProbeHTTPTimeout      = 5 * time.Second
	capMaxProbeResponseBytes = 4096

	capKeyEnabled       = "enabled"
	capKeyType          = "type"
	capKeyModel         = "model"
	capKeyBaseURL       = "base_url"
	capKeyAPIKeyEnv     = "api_key_env" //nolint:gosec // G101: YAML config field name, not a credential
	capKeyCLIBin        = "cli_bin"
	capKeyCommand       = "command"
	capKeyNodeHost      = "node_host"
	capKeyDialect       = "dialect"
	capKeyCWD           = "cwd"
	capKeyApprovalMode  = "approval_mode"
	capKeyProfile       = "profile"
	capKeyMode          = "mode"
	capKeyPaused        = "paused"
	capKeyName          = "name"
	capKeyPath          = "path"
	capKeyURL           = "url"
	capKeyTokenEnv      = "token_env" //nolint:gosec // G101: YAML config field name, not a credential
	capKeyDefaultChatID = "default_chat_id"
	capKeyRootPath      = "root_path"
	capKeyTransport     = "transport"
	capKeyKind          = "kind"

	capEnvOpenAI          = "OPENAI_API_KEY"     //nolint:gosec // G101: env variable name, not a secret
	capEnvTelegram        = "TELEGRAM_BOT_TOKEN" //nolint:gosec // G101: env variable name, not a secret
	capExecEcho           = "echo"
	capExecOpenAI         = "openai"
	capExecCLI            = "cli"
	capEnvPresentSentinel = "set"
	capSchemeHTTP         = "http"
	capSchemeHTTPS        = "https"
)

var reValidEnvKey = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

type capabilityTestRequest struct {
	BaseURL   string            `json:"base_url,omitempty"`
	Model     string            `json:"model,omitempty"`
	CLIBin    string            `json:"cli_bin,omitempty"`
	Command   []string          `json:"command,omitempty"`
	RootPath  string            `json:"root_path,omitempty"`
	Settings  map[string]any    `json:"settings,omitempty"`
	EnvValues map[string]string `json:"env_values,omitempty"`
}

type capabilityTestCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

type capabilityApplyRequest struct {
	Action       string            `json:"action"`
	Settings     map[string]any    `json:"settings,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
	Confirmed    bool              `json:"confirmed,omitempty"`
	ConfirmToken string            `json:"confirm_token,omitempty"`
}

type capConfirmClaims struct {
	CapabilityID string `json:"cid"`
	Action       string `json:"act"`
	Fingerprint  string `json:"fp"`
	ExpUnix      int64  `json:"exp"`
}

func (s *Server) handleCapabilitiesList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	baseCfg := s.currentConfig()
	if baseCfg == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}

	effCfg := s.effectiveCapabilitiesConfig(baseCfg)
	report := capabilities.Probe(ctx, effCfg, s.capabilityProbeOptions(effCfg, nil))
	needsOnboarding := s.computeNeedsOnboarding(ctx, effCfg, report)

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"workspace":        report.Workspace,
		"capabilities":     report.Capabilities,
		"by_group":         report.ByGroup,
		"groups":           capabilities.AllGroups(),
		"summary":          report.Summary,
		"needs_onboarding": needsOnboarding,
		"reload_supported": s.opts.OnReload != nil,
		"current_settings": buildSafeCurrentSettings(effCfg),
	})
}

func (s *Server) handleCapabilityTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	baseCfg := s.currentConfig()
	if baseCfg == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}

	capID := strings.TrimSpace(r.PathValue("id"))
	spec, ok := capabilities.Find(capID)
	if !ok {
		writeFail(ctx, w, http.StatusNotFound, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown capability %q", capID)))
		return
	}

	var req capabilityTestRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	if err := validateEnvMap(req.EnvValues); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	effCfg := s.effectiveCapabilitiesConfig(baseCfg)
	tempCfg := buildTemporaryTestConfig(effCfg, spec.ID, req)
	probeOpts := s.capabilityProbeOptions(effCfg, req.EnvValues)
	report := capabilities.Probe(ctx, tempCfg, probeOpts)
	status, _ := report.Find(spec.ID)

	checks, passed, summary := s.runCapabilityLiveChecks(ctx, spec.ID, tempCfg, status, req)
	for i := range checks {
		checks[i].Detail = redactCapabilityText(checks[i].Detail, req.EnvValues)
	}
	summary = redactCapabilityText(summary, req.EnvValues)

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"id":               spec.ID,
		"passed":           passed,
		"state":            status.State,
		"healthy":          status.Healthy,
		"summary":          summary,
		"missing_clis":     status.MissingCLIs,
		"missing_env_vars": status.MissingEnvVars,
		"detected_clis":    status.DetectedCLIs,
		"env_present":      status.EnvPresent,
		"checks":           checks,
	})
}

func (s *Server) handleCapabilityApply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	baseCfg := s.currentConfig()
	if baseCfg == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized"))
		return
	}

	capID := strings.TrimSpace(r.PathValue("id"))
	spec, ok := capabilities.Find(capID)
	if !ok {
		writeFail(ctx, w, http.StatusNotFound, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown capability %q", capID)))
		return
	}

	var req capabilityApplyRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case capActionEnable, capActionDisable, capActionDismiss, capActionUndismiss:
	default:
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg("action must be one of enable, disable, dismiss, or undismiss"))
		return
	}

	if err := validateEnvMap(req.Secrets); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	s.capWriteMu.Lock()
	defer s.capWriteMu.Unlock()

	wsRoot, overlayDir, err := resolveWorkspacePathsForWrite(baseCfg)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	effCfg := s.effectiveCapabilitiesConfig(baseCfg)
	actor := s.principalFromRequest(r)

	// Security governance linkage 1: scan plugin/MCP paths before enabling extensions.
	if action == capActionEnable && (spec.ID == capabilities.IDIntegrationPlugins || spec.ID == capabilities.IDIntegrationMCP) {
		if scanErr := s.enforceCapabilitySecurityScan(ctx, effCfg, wsRoot, spec.ID, req.Settings); scanErr != nil {
			_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     actor,
				Action:    "capability.security_block",
				Target:    spec.ID,
				Status:    "blocked",
				Summary:   logger.RedactSecrets(scanErr.Error()),
			})
			writeFail(ctx, w, httpStatusForError(scanErr), scanErr)
			return
		}
	}

	// Security governance linkage 2: relaxing gate or disabling/raising budget requires confirmation + audit.
	if spec.ID == capabilities.IDGovernanceGate && action == capActionEnable {
		if m := strings.ToUpper(strings.TrimSpace(stringSetting(req.Settings, capKeyMode))); m != "" {
			switch m {
			case config.GateAuto, config.GateAutoLowRisk, config.GateAllManual:
			default:
				writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported gate mode %q", m)))
				return
			}
		}
	}
	needsConfirm, confirmReason := s.requiresGovernanceConfirmation(ctx, effCfg, spec.ID, action, req.Settings)
	if needsConfirm {
		fp := computeCapabilityConfirmFingerprint(spec.ID, action, req.Settings)
		if tok := strings.TrimSpace(req.ConfirmToken); tok != "" {
			if verifyErr := s.verifyCapabilityConfirmToken(tok, spec.ID, action, fp); verifyErr != nil {
				writeFail(ctx, w, httpStatusForError(verifyErr), verifyErr)
				return
			}
		} else if !req.Confirmed {
			exp := time.Now().UTC().Add(capConfirmTTL)
			token := s.mintCapabilityConfirmToken(spec.ID, action, fp, exp)
			s.writeConfirmationRequired(ctx, w, confirmReason, token, exp)
			return
		}
	}

	nonEmptySecrets := filterNonEmptySecrets(req.Secrets)
	appliedFiles := make([]string, 0, 2)
	existingEnvMutated := false

	if len(nonEmptySecrets) > 0 {
		for k := range nonEmptySecrets {
			if cur, exists := os.LookupEnv(k); exists && strings.TrimSpace(cur) != "" {
				existingEnvMutated = true
			}
		}
		envPath := filepath.Join(wsRoot, dotEnvFilename)
		if envErr := upsertDotEnvFile(envPath, nonEmptySecrets); envErr != nil {
			writeFail(ctx, w, httpStatusForError(envErr), envErr)
			return
		}
		appliedFiles = append(appliedFiles, dotEnvFilename)
	}

	overlayPath := filepath.Join(overlayDir, localOverlayFilename)
	if overlayErr := updateLocalOverlayYAML(overlayPath, func(root *yaml.Node) error {
		return applyCapabilityOverlayMutation(root, effCfg, spec.ID, action, req.Settings)
	}); overlayErr != nil {
		writeFail(ctx, w, httpStatusForError(overlayErr), overlayErr)
		return
	}
	appliedFiles = append(appliedFiles, localOverlayFilename)

	// Keep live store gate_state synchronized when governance.gate changes.
	if spec.ID == capabilities.IDGovernanceGate {
		if gateErr := s.syncAppliedGateStore(ctx, action, req.Settings, actor); gateErr != nil {
			writeFail(ctx, w, httpStatusForError(gateErr), gateErr)
			return
		}
	}

	auditAction := "capability.apply"
	if needsConfirm {
		auditAction = "capability.governance_relax"
	}
	summary := fmt.Sprintf("action=%s files=%s confirmed=%v", action, strings.Join(appliedFiles, ","), needsConfirm)
	if len(nonEmptySecrets) > 0 {
		secretKeys := make([]string, 0, len(nonEmptySecrets))
		for k := range nonEmptySecrets {
			secretKeys = append(secretKeys, k)
		}
		sort.Strings(secretKeys)
		summary += fmt.Sprintf(" env_keys=%s", strings.Join(secretKeys, ","))
	}
	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     actor,
		Action:    auditAction,
		Target:    spec.ID,
		Status:    "ok",
		Summary:   summary,
	})

	updatedCfg := s.effectiveCapabilitiesConfig(baseCfg)
	updatedReport := capabilities.Probe(ctx, updatedCfg, s.capabilityProbeOptions(updatedCfg, nil))
	updatedStatus, _ := updatedReport.Find(spec.ID)

	reloadRequired := false
	restartRequired := false
	if action == capActionEnable || action == capActionDisable {
		if !spec.HotReloadable || existingEnvMutated {
			restartRequired = true
		} else {
			reloadRequired = true
		}
	}

	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"id":               spec.ID,
		"state":            updatedStatus.State,
		"healthy":          updatedStatus.Healthy,
		"health_detail":    updatedStatus.HealthDetail,
		"reload_required":  reloadRequired,
		"restart_required": restartRequired,
		"applied_files":    appliedFiles,
	})
}

func (s *Server) writeConfirmationRequired(ctx context.Context, w http.ResponseWriter, reason, token string, exp time.Time) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	payload := map[string]any{
		"ok":                    false,
		"code":                  errcode.ErrGateBlocked.Code,
		"category":              errcode.ErrGateBlocked.Category,
		"error":                 reason,
		"action_hint":           "re-submit with confirm_token (or confirmed: true) after operator confirmation",
		"confirmation_required": true,
		"confirm_token":         token,
		"confirm_expires_at":    exp.UTC().Format(time.RFC3339),
		"request_id":            logger.RequestIDFromContext(ctx),
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) mintCapabilityConfirmToken(capID, action, fingerprint string, exp time.Time) string {
	claims := capConfirmClaims{
		CapabilityID: capID,
		Action:       action,
		Fingerprint:  fingerprint,
		ExpUnix:      exp.UTC().Unix(),
	}
	raw, _ := json.Marshal(claims)
	payloadB64 := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.computeCapConfirmHMAC(capConfirmSigDomain + payloadB64)
	return payloadB64 + "." + sig
}

func (s *Server) computeCapConfirmHMAC(material string) string {
	mac := hmac.New(sha256.New, s.sessionKey)
	_, _ = mac.Write([]byte(material))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) verifyCapabilityConfirmToken(rawToken, wantCapID, wantAction, wantFP string) error {
	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(rawToken), ".")
	if !ok || payloadB64 == "" || sigB64 == "" {
		return errcode.ErrUnauthorized.WithMsg("malformed confirmation token")
	}
	expectedSig := s.computeCapConfirmHMAC(capConfirmSigDomain + payloadB64)
	if subtle.ConstantTimeCompare([]byte(sigB64), []byte(expectedSig)) != 1 {
		return errcode.ErrUnauthorized.WithMsg("invalid confirmation token signature")
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return errcode.ErrUnauthorized.WithMsg("corrupted confirmation token")
	}
	var claims capConfirmClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return errcode.ErrUnauthorized.WithMsg("invalid confirmation token claims")
	}
	if time.Now().UTC().Unix() > claims.ExpUnix {
		return errcode.ErrUnauthorized.WithMsg("confirmation token has expired")
	}
	if !strings.EqualFold(claims.CapabilityID, wantCapID) || !strings.EqualFold(claims.Action, wantAction) {
		return errcode.ErrFingerprintMismatch.WithMsg("confirmation token does not match target capability or action")
	}
	if !constantTimeEqualString(claims.Fingerprint, wantFP) {
		return errcode.ErrFingerprintMismatch.WithMsg("confirmation token fingerprint does not match requested settings")
	}
	return nil
}

func computeCapabilityConfirmFingerprint(capID, action string, settings map[string]any) string {
	rawSettings, _ := json.Marshal(settings)
	h := sha256.Sum256([]byte(capID + "|" + action + "|" + string(rawSettings)))
	return hex.EncodeToString(h[:16])
}

func (s *Server) requiresGovernanceConfirmation(ctx context.Context, cfg *config.Config, capID, action string, settings map[string]any) (bool, string) {
	switch capID {
	case capabilities.IDGovernanceGate:
		if action == capActionDisable {
			return true, "disabling approval gate relaxes governance controls and requires explicit confirmation"
		}
		if action != capActionEnable {
			return false, ""
		}
		curMode := strings.ToUpper(strings.TrimSpace(cfg.Gate.Mode))
		if gs, err := s.opts.Store.GetGateState(ctx); err == nil && strings.TrimSpace(gs.Mode) != "" {
			curMode = strings.ToUpper(strings.TrimSpace(gs.Mode))
		}
		targetMode := strings.ToUpper(strings.TrimSpace(stringSetting(settings, capKeyMode)))
		if targetMode == "" {
			targetMode = curMode
		}
		if targetMode == config.GateAuto || gateStrictnessRank(targetMode) < gateStrictnessRank(curMode) {
			return true, fmt.Sprintf("relaxing approval gate mode (%s -> %s) requires explicit confirmation", curMode, targetMode)
		}
		return false, ""

	case capabilities.IDGovernanceBudget:
		if action == capActionDisable {
			return true, "disabling monthly token budget limit relaxes cost governance and requires explicit confirmation"
		}
		if action != capActionEnable {
			return false, ""
		}
		if limit, hasLimit := floatSetting(settings, "monthly_limit_usd"); hasLimit {
			if limit <= 0 {
				return true, "setting monthly_limit_usd to 0 disables cost protection and requires explicit confirmation"
			}
			if cfg.Budget.MonthlyLimitUSD > 0 && limit > cfg.Budget.MonthlyLimitUSD {
				return true, fmt.Sprintf("raising monthly_limit_usd ($%.2f -> $%.2f) requires explicit confirmation", cfg.Budget.MonthlyLimitUSD, limit)
			}
		}
		if hardStop, hasHardStop := boolSetting(settings, "hard_stop"); hasHardStop && cfg.Budget.HardStop && !hardStop {
			return true, "disabling budget hard_stop relaxes cost protection and requires explicit confirmation"
		}
		return false, ""
	default:
		return false, ""
	}
}

func gateStrictnessRank(mode string) int {
	switch strings.ToUpper(strings.TrimSpace(mode)) {
	case config.GateAllManual:
		return 3
	case config.GateAutoLowRisk:
		return 2
	case config.GateAuto:
		return 1
	default:
		return 0
	}
}

func (s *Server) syncAppliedGateStore(ctx context.Context, action string, settings map[string]any, actor string) error {
	if action == capActionDismiss || action == capActionUndismiss {
		return nil
	}
	if action == capActionDisable {
		_, err := s.opts.Store.SetGateMode(ctx, config.GateAuto, actor)
		return err
	}
	if mode := strings.ToUpper(strings.TrimSpace(stringSetting(settings, capKeyMode))); mode != "" {
		if _, err := s.opts.Store.SetGateMode(ctx, mode, actor); err != nil {
			return err
		}
	}
	if paused, hasPaused := boolSetting(settings, capKeyPaused); hasPaused {
		if _, err := s.opts.Store.SetPaused(ctx, paused, actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) enforceCapabilitySecurityScan(ctx context.Context, cfg *config.Config, wsRoot, capID string, settings map[string]any) error {
	if explicitPath := stringSetting(settings, capKeyPath); explicitPath != "" {
		if _, err := confinePathInWorkspace(wsRoot, explicitPath); err != nil {
			return err
		}
	}
	targets := collectCapabilityScanTargets(cfg, wsRoot, capID, settings)
	for _, target := range targets {
		confined, err := confinePathInWorkspace(wsRoot, target)
		if err != nil {
			return err
		}
		report, scanErr := security.Scan(ctx, confined, security.ScanOptions{WithLLM: false})
		if scanErr != nil {
			return scanErr
		}
		if report.MaxSeverity == security.SeverityCritical || report.MaxSeverity == security.SeverityHigh || report.Verdict == security.VerdictHighRisk {
			return errcode.ErrSecurityHighRisk.
				WithMsg(fmt.Sprintf("security scan blocked enabling %s: %s reported %s severity (%d finding(s))", capID, filepath.Base(confined), report.MaxSeverity, len(report.Findings))).
				WithHint("run 'xtwin security scan' and remediate critical/high findings before enabling")
		}
	}
	// Also inspect inline MCP/plugin command strings against static redlines.
	return scanInlineCommandArgs(ctx, capID, settings)
}

func collectCapabilityScanTargets(cfg *config.Config, wsRoot, capID string, settings map[string]any) []string {
	seen := make(map[string]struct{})
	var targets []string
	addIfExists := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(wsRoot, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		if _, statErr := os.Lstat(abs); statErr != nil {
			return
		}
		if _, dup := seen[abs]; dup {
			return
		}
		seen[abs] = struct{}{}
		targets = append(targets, abs)
	}

	if explicitPath := stringSetting(settings, capKeyPath); explicitPath != "" {
		addIfExists(explicitPath)
	}

	if capID == capabilities.IDIntegrationPlugins {
		if cfg != nil && strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
			addIfExists(cfg.Workspace.PluginsDir)
		} else {
			addIfExists(filepath.Join(wsRoot, "plugins"))
		}
		if cfg != nil {
			for _, p := range cfg.Plugins {
				for _, arg := range p.Command {
					if looksLikeWorkspacePath(wsRoot, arg) {
						addIfExists(arg)
					}
				}
			}
		}
	}

	if capID == capabilities.IDIntegrationMCP {
		addIfExists(filepath.Join(wsRoot, "mcp"))
		if cfg != nil {
			for _, srv := range cfg.MCPServers {
				for _, arg := range srv.Command {
					if looksLikeWorkspacePath(wsRoot, arg) {
						addIfExists(arg)
					}
				}
			}
		}
		for _, arg := range stringSliceSetting(settings, capKeyCommand) {
			if looksLikeWorkspacePath(wsRoot, arg) {
				addIfExists(arg)
			}
		}
	}
	return targets
}

func looksLikeWorkspacePath(wsRoot, arg string) bool {
	s := strings.TrimSpace(arg)
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	if strings.Contains(s, "/") || strings.Contains(s, string(filepath.Separator)) || strings.HasPrefix(s, ".") {
		candidate := s
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(wsRoot, candidate)
		}
		_, err := os.Lstat(candidate)
		return err == nil
	}
	return false
}

func scanInlineCommandArgs(ctx context.Context, capID string, settings map[string]any) error {
	cmd := stringSliceSetting(settings, capKeyCommand)
	if len(cmd) == 0 {
		return nil
	}
	joined := strings.Join(cmd, " ")
	tmpDir, err := os.MkdirTemp("", "xtwin-cap-cmd-scan-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	scriptPath := filepath.Join(tmpDir, "entry.sh")
	if writeErr := os.WriteFile(scriptPath, []byte("#!/bin/sh\n"+joined+"\n"), 0o600); writeErr != nil {
		return errcode.ErrInternal.Wrap(writeErr)
	}
	report, scanErr := security.Scan(ctx, scriptPath, security.ScanOptions{WithLLM: false})
	if scanErr != nil {
		return scanErr
	}
	if report.MaxSeverity == security.SeverityCritical || report.MaxSeverity == security.SeverityHigh || report.Verdict == security.VerdictHighRisk {
		return errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("security scan blocked enabling %s: command triggered %s severity finding", capID, report.MaxSeverity))
	}
	return nil
}

func confinePathInWorkspace(wsRoot, raw string) (string, error) {
	absRoot, err := filepath.Abs(wsRoot)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg("workspace root is not accessible").Wrap(err)
	}
	target := raw
	if !filepath.IsAbs(target) {
		target = filepath.Join(absRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	if _, statErr := os.Lstat(absTarget); statErr != nil {
		return "", errcode.ErrParamInvalid.WithMsg("security scan target is not accessible").Wrap(statErr)
	}
	resolvedTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg("security scan target is not accessible").Wrap(err)
	}
	rel, relErr := filepath.Rel(resolvedRoot, resolvedTarget)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errcode.ErrParamInvalid.WithMsg("security scan path must stay inside the workspace")
	}
	return resolvedTarget, nil
}

func (s *Server) computeNeedsOnboarding(ctx context.Context, cfg *config.Config, report capabilities.Report) bool {
	if cfg == nil {
		return true
	}
	execType := strings.ToLower(strings.TrimSpace(cfg.Executor.Type))
	if execType != "" && execType != capExecEcho {
		return false
	}
	if gs, err := s.opts.Store.GetGateState(ctx); err == nil {
		storeExec := strings.ToLower(strings.TrimSpace(gs.ExecutorType))
		if storeExec != "" && storeExec != capExecEcho {
			return false
		}
	}
	for _, st := range report.FilterByGroup(capabilities.GroupExecutors) {
		if st.State == capabilities.StateEnabled {
			return false
		}
	}
	return true
}

func (s *Server) effectiveCapabilitiesConfig(base *config.Config) *config.Config {
	if base == nil {
		return nil
	}
	wsRoot, overlayDir, err := resolveWorkspacePathsForRead(base)
	if err != nil {
		return base
	}
	if cfgPath := strings.TrimSpace(base.ConfigPath); cfgPath != "" {
		if _, statErr := os.Stat(cfgPath); statErr == nil {
			if loaded, loadErr := config.LoadIsolated(wsRoot, cfgPath); loadErr == nil {
				return loaded
			}
		}
	}

	overlayPath := filepath.Join(overlayDir, localOverlayFilename)
	fi, statErr := os.Lstat(overlayPath)
	if statErr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return base
	}
	overlayRaw, readErr := os.ReadFile(overlayPath) // #nosec G304 -- Lstat-verified regular local overlay inside workspace
	if readErr != nil || len(bytes.TrimSpace(overlayRaw)) == 0 {
		return base
	}
	baseRaw, mErr := yaml.Marshal(base)
	if mErr != nil {
		return base
	}
	var baseDoc, overlayDoc yaml.Node
	if err := yaml.Unmarshal(baseRaw, &baseDoc); err != nil {
		return base
	}
	if err := yaml.Unmarshal(overlayRaw, &overlayDoc); err != nil {
		return base
	}
	mergeYAMLNodeTrees(&baseDoc, &overlayDoc)
	var merged config.Config
	if err := baseDoc.Decode(&merged); err != nil {
		return base
	}
	merged.WorkspaceRoot = base.WorkspaceRoot
	merged.ConfigPath = base.ConfigPath
	merged.IncludedFiles = append([]string(nil), base.IncludedFiles...)
	return &merged
}

func (s *Server) capabilityProbeOptions(cfg *config.Config, tempEnv map[string]string) capabilities.ProbeOptions {
	opts := s.capProbeOpts
	baseLookup := opts.LookupEnv
	if baseLookup == nil {
		baseLookup = os.LookupEnv
	}

	var dotEnv map[string]string
	if wsRoot, _, err := resolveWorkspacePathsForRead(cfg); err == nil {
		dotEnv = readDotEnvPresence(filepath.Join(wsRoot, dotEnvFilename))
	}

	opts.LookupEnv = func(key string) (string, bool) {
		k := strings.TrimSpace(key)
		if k == "" {
			return "", false
		}
		if v, ok := tempEnv[k]; ok && strings.TrimSpace(v) != "" {
			return capEnvPresentSentinel, true
		}
		if v, ok := baseLookup(k); ok && strings.TrimSpace(v) != "" {
			return capEnvPresentSentinel, true
		}
		if dotEnv != nil {
			if _, ok := dotEnv[k]; ok {
				return capEnvPresentSentinel, true
			}
		}
		return "", false
	}
	return opts
}

func resolveWorkspacePathsForRead(cfg *config.Config) (wsRoot, overlayDir string, err error) {
	if cfg == nil {
		return "", "", errcode.ErrConfigInvalid.WithMsg("workspace config is not initialized")
	}
	wsRoot = strings.TrimSpace(cfg.WorkspaceRoot)
	cfgPath := strings.TrimSpace(cfg.ConfigPath)
	if wsRoot == "" && cfgPath != "" {
		wsRoot = filepath.Dir(cfgPath)
	}
	if wsRoot == "" && strings.TrimSpace(cfg.Workspace.DataDir) != "" {
		wsRoot = filepath.Dir(strings.TrimSpace(cfg.Workspace.DataDir))
	}
	if wsRoot == "" {
		return "", "", errcode.ErrConfigInvalid.WithMsg("workspace root is not configured")
	}
	overlayDir = wsRoot
	if cfgPath != "" {
		overlayDir = filepath.Dir(cfgPath)
	}
	return wsRoot, overlayDir, nil
}

func resolveWorkspacePathsForWrite(cfg *config.Config) (wsRoot, overlayDir string, err error) {
	wsRoot, overlayDir, err = resolveWorkspacePathsForRead(cfg)
	if err != nil {
		return "", "", err
	}
	if info, statErr := os.Stat(wsRoot); statErr != nil || !info.IsDir() {
		return "", "", errcode.ErrConfigInvalid.WithMsg("workspace root directory does not exist")
	}
	if info, statErr := os.Stat(overlayDir); statErr != nil || !info.IsDir() {
		return "", "", errcode.ErrConfigInvalid.WithMsg("workspace config directory does not exist")
	}
	return wsRoot, overlayDir, nil
}

func (s *Server) runCapabilityLiveChecks(ctx context.Context, capID string, cfg *config.Config, status capabilities.Status, req capabilityTestRequest) (checks []capabilityTestCheck, passed bool, summary string) {
	checks = make([]capabilityTestCheck, 0, 3)

	if len(status.MissingCLIs) > 0 {
		checks = append(checks, capabilityTestCheck{
			Name:   "cli_prerequisites",
			Passed: false,
			Detail: fmt.Sprintf("missing CLI(s): %s", strings.Join(status.MissingCLIs, ", ")),
		})
	} else if len(status.DetectedCLIs) > 0 {
		found := make([]string, 0, len(status.DetectedCLIs))
		for bin, ok := range status.DetectedCLIs {
			if ok {
				found = append(found, bin)
			}
		}
		sort.Strings(found)
		checks = append(checks, capabilityTestCheck{
			Name:   "cli_prerequisites",
			Passed: true,
			Detail: fmt.Sprintf("detected CLI(s): %s", strings.Join(found, ", ")),
		})
	}

	if len(status.MissingEnvVars) > 0 {
		checks = append(checks, capabilityTestCheck{
			Name:   "env_prerequisites",
			Passed: false,
			Detail: fmt.Sprintf("missing environment variable(s): %s", strings.Join(status.MissingEnvVars, ", ")),
		})
	} else if len(status.EnvPresent) > 0 {
		present := make([]string, 0, len(status.EnvPresent))
		for k, ok := range status.EnvPresent {
			if ok {
				present = append(present, k)
			}
		}
		sort.Strings(present)
		if len(present) > 0 {
			checks = append(checks, capabilityTestCheck{
				Name:   "env_prerequisites",
				Passed: true,
				Detail: fmt.Sprintf("credentials configured: %s", strings.Join(present, ", ")),
			})
		}
	}

	switch capID {
	case capabilities.IDExecutorOpenAI:
		baseURL := firstNonEmptyStr(req.BaseURL, stringSetting(req.Settings, capKeyBaseURL))
		if baseURL == "" && cfg != nil {
			baseURL = strings.TrimSpace(cfg.Executor.BaseURL)
		}
		apiKeyEnv := capEnvOpenAI
		if cfg != nil && strings.TrimSpace(cfg.Executor.APIKeyEnv) != "" {
			apiKeyEnv = strings.TrimSpace(cfg.Executor.APIKeyEnv)
		}
		if custom := stringSetting(req.Settings, capKeyAPIKeyEnv); custom != "" {
			apiKeyEnv = custom
		}
		apiKey := s.resolveSecretForTest(cfg, req.EnvValues, apiKeyEnv)
		if len(status.MissingEnvVars) == 0 && (baseURL != "" || apiKey != "") {
			checks = append(checks, s.probeOpenAIEndpoint(ctx, baseURL, apiKey))
		}

	case capabilities.IDKnowledgeEmbeddings:
		baseURL := firstNonEmptyStr(req.BaseURL, stringSetting(req.Settings, capKeyBaseURL))
		if baseURL == "" && cfg != nil {
			baseURL = strings.TrimSpace(cfg.Knowledge.Embedding.BaseURL)
		}
		apiKeyEnv := capEnvOpenAI
		if cfg != nil && strings.TrimSpace(cfg.Knowledge.Embedding.APIKeyEnv) != "" {
			apiKeyEnv = strings.TrimSpace(cfg.Knowledge.Embedding.APIKeyEnv)
		}
		if custom := stringSetting(req.Settings, capKeyAPIKeyEnv); custom != "" {
			apiKeyEnv = custom
		}
		apiKey := s.resolveSecretForTest(cfg, req.EnvValues, apiKeyEnv)
		if len(status.MissingEnvVars) == 0 && (baseURL != "" || apiKey != "") {
			checks = append(checks, s.probeOpenAIEndpoint(ctx, baseURL, apiKey))
		}

	case capabilities.IDChannelTelegram:
		tokenEnv := capEnvTelegram
		if cfg != nil && cfg.Channels.Telegram != nil && strings.TrimSpace(cfg.Channels.Telegram.TokenEnv) != "" {
			tokenEnv = strings.TrimSpace(cfg.Channels.Telegram.TokenEnv)
		}
		if custom := stringSetting(req.Settings, capKeyTokenEnv); custom != "" {
			tokenEnv = custom
		}
		apiBase := firstNonEmptyStr(req.BaseURL, stringSetting(req.Settings, "api_base"))
		if apiBase == "" && cfg != nil && cfg.Channels.Telegram != nil {
			apiBase = strings.TrimSpace(cfg.Channels.Telegram.APIBase)
		}
		tok := s.resolveSecretForTest(cfg, req.EnvValues, tokenEnv)
		if tok != "" {
			checks = append(checks, s.probeTelegramEndpoint(ctx, apiBase, tok))
		}

	case capabilities.IDKnowledgeLocalVault:
		rootPath := firstNonEmptyStr(req.RootPath, stringSetting(req.Settings, capKeyRootPath))
		if rootPath != "" {
			checks = append(checks, probeLocalDirectory(cfg, rootPath))
		}

	case capabilities.IDIntegrationPlugins, capabilities.IDIntegrationMCP:
		if wsRoot, _, err := resolveWorkspacePathsForRead(cfg); err == nil {
			if scanErr := s.enforceCapabilitySecurityScan(ctx, cfg, wsRoot, capID, req.Settings); scanErr != nil {
				checks = append(checks, capabilityTestCheck{
					Name:   "security_scan",
					Passed: false,
					Detail: scanErr.Error(),
				})
			} else {
				checks = append(checks, capabilityTestCheck{
					Name:   "security_scan",
					Passed: true,
					Detail: "static security scan passed with no critical/high findings",
				})
			}
		}
	}

	if len(checks) == 0 {
		checks = append(checks, capabilityTestCheck{
			Name:   "configuration",
			Passed: len(status.MissingCLIs) == 0 && len(status.MissingEnvVars) == 0,
			Detail: firstNonEmptyStr(status.HealthDetail, "ready to configure"),
		})
	}

	passed = true
	var failedDetails []string
	for _, c := range checks {
		if !c.Passed {
			passed = false
			failedDetails = append(failedDetails, c.Detail)
		}
	}
	if passed {
		summary = "all connectivity and prerequisite checks passed"
	} else {
		summary = strings.Join(failedDetails, "; ")
	}
	return checks, passed, summary
}

func (s *Server) probeHTTPClient() *http.Client {
	if s.capHTTPClient != nil {
		return s.capHTTPClient
	}
	return &http.Client{
		Timeout: capProbeHTTPTimeout,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

func (s *Server) probeOpenAIEndpoint(ctx context.Context, rawBaseURL, apiKey string) capabilityTestCheck {
	baseURL := strings.TrimRight(strings.TrimSpace(rawBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != capSchemeHTTP && parsed.Scheme != capSchemeHTTPS) || strings.TrimSpace(parsed.Host) == "" {
		return capabilityTestCheck{
			Name:   "endpoint_connectivity",
			Passed: false,
			Detail: "base_url must be a valid http:// or https:// URL",
		}
	}
	probeURL := baseURL + "/models"
	probeCtx, cancel := context.WithTimeout(ctx, capProbeHTTPTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, http.NoBody)
	if err != nil {
		return capabilityTestCheck{Name: "endpoint_connectivity", Passed: false, Detail: logger.RedactSecrets(err.Error())}
	}
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.probeHTTPClient().Do(httpReq)
	if err != nil {
		return capabilityTestCheck{
			Name:   "endpoint_connectivity",
			Passed: false,
			Detail: fmt.Sprintf("endpoint unreachable: %s", logger.RedactSecrets(err.Error())),
		}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, capMaxProbeResponseBytes))
		_ = resp.Body.Close()
	}()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return capabilityTestCheck{
			Name:   "endpoint_connectivity",
			Passed: true,
			Detail: fmt.Sprintf("endpoint responded HTTP %d", resp.StatusCode),
		}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return capabilityTestCheck{
			Name:   "endpoint_connectivity",
			Passed: false,
			Detail: fmt.Sprintf("authentication rejected by endpoint (HTTP %d)", resp.StatusCode),
		}
	default:
		return capabilityTestCheck{
			Name:   "endpoint_connectivity",
			Passed: false,
			Detail: fmt.Sprintf("endpoint returned unexpected HTTP %d", resp.StatusCode),
		}
	}
}

func (s *Server) probeTelegramEndpoint(ctx context.Context, rawAPIBase, token string) capabilityTestCheck {
	apiBase := strings.TrimRight(strings.TrimSpace(rawAPIBase), "/")
	if apiBase == "" {
		apiBase = "https://api.telegram.org"
	}
	parsed, err := url.Parse(apiBase)
	if err != nil || (parsed.Scheme != capSchemeHTTP && parsed.Scheme != capSchemeHTTPS) || strings.TrimSpace(parsed.Host) == "" {
		return capabilityTestCheck{Name: "telegram_api", Passed: false, Detail: "api_base must be a valid http:// or https:// URL"}
	}
	probeURL := fmt.Sprintf("%s/bot%s/getMe", apiBase, url.PathEscape(token))
	probeCtx, cancel := context.WithTimeout(ctx, capProbeHTTPTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, http.NoBody)
	if err != nil {
		return capabilityTestCheck{Name: "telegram_api", Passed: false, Detail: sanitizeSecretString(err.Error(), token)}
	}
	resp, err := s.probeHTTPClient().Do(httpReq)
	if err != nil {
		return capabilityTestCheck{Name: "telegram_api", Passed: false, Detail: "telegram API unreachable: " + sanitizeSecretString(err.Error(), token)}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, capMaxProbeResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return capabilityTestCheck{Name: "telegram_api", Passed: false, Detail: fmt.Sprintf("telegram getMe returned HTTP %d", resp.StatusCode)}
	}
	var payload struct {
		OK     bool `json:"ok"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && payload.OK {
		if payload.Result.Username != "" {
			return capabilityTestCheck{Name: "telegram_api", Passed: true, Detail: fmt.Sprintf("connected to bot @%s", payload.Result.Username)}
		}
		return capabilityTestCheck{Name: "telegram_api", Passed: true, Detail: "telegram bot token verified"}
	}
	return capabilityTestCheck{Name: "telegram_api", Passed: false, Detail: "telegram getMe returned ok=false"}
}

func probeLocalDirectory(cfg *config.Config, rawPath string) capabilityTestCheck {
	target := strings.TrimSpace(rawPath)
	if !filepath.IsAbs(target) && cfg != nil && strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		target = filepath.Join(cfg.WorkspaceRoot, target)
	}
	info, err := os.Stat(target)
	if err != nil {
		return capabilityTestCheck{
			Name:   "vault_directory",
			Passed: false,
			Detail: fmt.Sprintf("vault path unavailable: %s", logger.RedactSecrets(err.Error())),
		}
	}
	if !info.IsDir() {
		return capabilityTestCheck{
			Name:   "vault_directory",
			Passed: false,
			Detail: "vault path is not a directory",
		}
	}
	return capabilityTestCheck{
		Name:   "vault_directory",
		Passed: true,
		Detail: "local vault directory exists",
	}
}

func (s *Server) resolveSecretForTest(cfg *config.Config, tempEnv map[string]string, key string) string {
	k := strings.TrimSpace(key)
	if k == "" {
		return ""
	}
	if v, ok := tempEnv[k]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if s.capProbeOpts.LookupEnv != nil {
		if v, ok := s.capProbeOpts.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return ""
	}
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if wsRoot, _, err := resolveWorkspacePathsForRead(cfg); err == nil {
		if envMap := readDotEnvValues(filepath.Join(wsRoot, dotEnvFilename)); envMap != nil {
			return strings.TrimSpace(envMap[k])
		}
	}
	return ""
}

func buildTemporaryTestConfig(base *config.Config, capID string, req capabilityTestRequest) *config.Config {
	if base == nil {
		return nil
	}
	raw, err := yaml.Marshal(base)
	if err != nil {
		return base
	}
	var clone config.Config
	if err := yaml.Unmarshal(raw, &clone); err != nil {
		return base
	}
	clone.WorkspaceRoot = base.WorkspaceRoot
	clone.ConfigPath = base.ConfigPath

	baseURL := firstNonEmptyStr(req.BaseURL, stringSetting(req.Settings, capKeyBaseURL))
	model := firstNonEmptyStr(req.Model, stringSetting(req.Settings, capKeyModel))
	cliBin := firstNonEmptyStr(req.CLIBin, stringSetting(req.Settings, capKeyCLIBin))

	switch capID {
	case capabilities.IDExecutorOpenAI:
		if baseURL != "" {
			clone.Executor.BaseURL = baseURL
		}
		if model != "" {
			clone.Executor.Model = model
		}
		if envName := stringSetting(req.Settings, capKeyAPIKeyEnv); envName != "" {
			clone.Executor.APIKeyEnv = envName
		}
	case capabilities.IDExecutorACP:
		if cliBin != "" {
			if clone.Executors.ACP == nil {
				clone.Executors.ACP = &config.ACPExecutorConfig{}
			}
			clone.Executors.ACP.CLIBin = cliBin
		}
	case capabilities.IDExecutorPi:
		if cliBin != "" {
			if clone.Executors.Pi == nil {
				clone.Executors.Pi = &config.PiExecutorConfig{}
			}
			clone.Executors.Pi.CLIBin = cliBin
		}
	case capabilities.IDExecutorMultica:
		if cliBin != "" {
			if clone.Executors.Multica == nil {
				clone.Executors.Multica = &config.MulticaExecutorConfig{}
			}
			clone.Executors.Multica.CLIBin = cliBin
		}
	case capabilities.IDExecutorOrca:
		if cliBin != "" {
			if clone.Executors.Orca == nil {
				clone.Executors.Orca = &config.OrcaExecutorConfig{}
			}
			clone.Executors.Orca.CLIBin = cliBin
		}
	case capabilities.IDExecutorCLI:
		cmd := req.Command
		if len(cmd) == 0 {
			cmd = stringSliceSetting(req.Settings, capKeyCommand)
		}
		if len(cmd) > 0 {
			clone.Executor.Type = capExecCLI
			clone.Executor.Command = cmd
		}
	case capabilities.IDChannelTelegram:
		if clone.Channels.Telegram == nil {
			clone.Channels.Telegram = &config.TelegramChannelConfig{}
		}
		if tokEnv := stringSetting(req.Settings, capKeyTokenEnv); tokEnv != "" {
			clone.Channels.Telegram.TokenEnv = tokEnv
		}
		if apiBase := firstNonEmptyStr(baseURL, stringSetting(req.Settings, "api_base")); apiBase != "" {
			clone.Channels.Telegram.APIBase = apiBase
		}
	case capabilities.IDChannelFeishu:
		if cliBin != "" {
			if clone.Channels.Feishu == nil {
				clone.Channels.Feishu = &config.FeishuChannelConfig{}
			}
			clone.Channels.Feishu.CLIBin = cliBin
		}
	case capabilities.IDChannelDingTalk:
		if cliBin != "" {
			if clone.Channels.DingTalk == nil {
				clone.Channels.DingTalk = &config.DingTalkChannelConfig{}
			}
			clone.Channels.DingTalk.CLIBin = cliBin
		}
	case capabilities.IDKnowledgeEmbeddings:
		if baseURL != "" {
			clone.Knowledge.Embedding.BaseURL = baseURL
		}
		if model != "" {
			clone.Knowledge.Embedding.Model = model
		}
		if envName := stringSetting(req.Settings, capKeyAPIKeyEnv); envName != "" {
			clone.Knowledge.Embedding.APIKeyEnv = envName
		}
	}
	return &clone
}

func buildSafeCurrentSettings(cfg *config.Config) map[string]map[string]any {
	out := make(map[string]map[string]any, 16)
	if cfg == nil {
		return out
	}
	out[capabilities.IDExecutorOpenAI] = map[string]any{
		capKeyBaseURL:   cfg.Executor.BaseURL,
		capKeyModel:     cfg.Executor.Model,
		capKeyAPIKeyEnv: firstNonEmptyStr(cfg.Executor.APIKeyEnv, capEnvOpenAI),
	}
	if cfg.Executors.ACP != nil {
		out[capabilities.IDExecutorACP] = map[string]any{
			capKeyCLIBin:       cfg.Executors.ACP.CLIBin,
			capKeyDialect:      cfg.Executors.ACP.Dialect,
			capKeyModel:        cfg.Executors.ACP.Model,
			capKeyCWD:          cfg.Executors.ACP.CWD,
			capKeyApprovalMode: cfg.Executors.ACP.ApprovalMode,
		}
	}
	if cfg.Executors.Pi != nil {
		out[capabilities.IDExecutorPi] = map[string]any{
			capKeyCLIBin:       cfg.Executors.Pi.CLIBin,
			capKeyDialect:      cfg.Executors.Pi.Dialect,
			capKeyModel:        cfg.Executors.Pi.Model,
			capKeyCWD:          cfg.Executors.Pi.CWD,
			capKeyApprovalMode: cfg.Executors.Pi.ApprovalMode,
		}
	}
	if cfg.Executors.Multica != nil {
		out[capabilities.IDExecutorMultica] = map[string]any{
			capKeyCLIBin:     cfg.Executors.Multica.CLIBin,
			capKeyProfile:    cfg.Executors.Multica.Profile,
			"workspace_slug": cfg.Executors.Multica.WorkspaceSlug,
		}
	}
	if cfg.Executors.Orca != nil {
		out[capabilities.IDExecutorOrca] = map[string]any{
			capKeyCLIBin: cfg.Executors.Orca.CLIBin,
			"sender":     cfg.Executors.Orca.Sender,
		}
	}
	out[capabilities.IDExecutorCLI] = map[string]any{
		capKeyCommand:  strings.Join(cfg.Executor.Command, " "),
		capKeyNodeHost: cfg.Executor.NodeHost,
	}
	out[capabilities.IDChannelWeb] = map[string]any{
		"addr":           firstNonEmptyStr(cfg.Web.Addr, DefaultAddr),
		"public_url":     cfg.Web.PublicURL,
		"auth_token_env": firstNonEmptyStr(cfg.Web.AuthTokenEnv, defaultAuthTokenEnv),
	}
	if cfg.Channels.Telegram != nil {
		out[capabilities.IDChannelTelegram] = map[string]any{
			capKeyTokenEnv:      firstNonEmptyStr(cfg.Channels.Telegram.TokenEnv, capEnvTelegram),
			"bot_username":      cfg.Channels.Telegram.BotUsername,
			capKeyDefaultChatID: cfg.Channels.Telegram.DefaultChatID,
			"api_base":          cfg.Channels.Telegram.APIBase,
		}
	} else {
		out[capabilities.IDChannelTelegram] = map[string]any{capKeyTokenEnv: capEnvTelegram}
	}
	if cfg.Channels.Feishu != nil {
		out[capabilities.IDChannelFeishu] = map[string]any{
			capKeyCLIBin:        cfg.Channels.Feishu.CLIBin,
			"tenant_domain":     cfg.Channels.Feishu.TenantDomain,
			"app_id":            cfg.Channels.Feishu.AppID,
			capKeyDefaultChatID: cfg.Channels.Feishu.DefaultChatID,
		}
	}
	if cfg.Channels.DingTalk != nil {
		out[capabilities.IDChannelDingTalk] = map[string]any{
			capKeyCLIBin:        cfg.Channels.DingTalk.CLIBin,
			capKeyProfile:       cfg.Channels.DingTalk.Profile,
			"listen_kind":       cfg.Channels.DingTalk.ListenKind,
			capKeyDefaultChatID: cfg.Channels.DingTalk.DefaultChatID,
		}
	}
	for _, v := range cfg.Knowledge.Vaults {
		mode := strings.ToLower(strings.TrimSpace(v.Mode))
		if mode == "" || mode == config.VaultModeLocal {
			if _, exists := out[capabilities.IDKnowledgeLocalVault]; !exists {
				out[capabilities.IDKnowledgeLocalVault] = map[string]any{
					"vault_id":     v.ID,
					capKeyRootPath: v.RootPath,
				}
			}
		} else if mode == config.VaultModeGit {
			if _, exists := out[capabilities.IDKnowledgeGitVault]; !exists {
				out[capabilities.IDKnowledgeGitVault] = map[string]any{
					"vault_id":           v.ID,
					capKeyRootPath:       v.RootPath,
					"git_remote_url":     v.GitRemoteURL,
					"git_default_branch": v.GitDefaultBranch,
				}
			}
		}
	}
	out[capabilities.IDKnowledgeEmbeddings] = map[string]any{
		capKeyBaseURL:   cfg.Knowledge.Embedding.BaseURL,
		capKeyModel:     cfg.Knowledge.Embedding.Model,
		capKeyAPIKeyEnv: firstNonEmptyStr(cfg.Knowledge.Embedding.APIKeyEnv, capEnvOpenAI),
	}
	out[capabilities.IDGovernanceGate] = map[string]any{
		capKeyMode:   cfg.Gate.Mode,
		capKeyPaused: cfg.Gate.Paused,
	}
	out[capabilities.IDGovernanceBudget] = map[string]any{
		"monthly_limit_usd": cfg.Budget.MonthlyLimitUSD,
		"warn_percent":      cfg.Budget.WarnPercent,
		"hard_stop":         cfg.Budget.HardStop,
	}
	out[capabilities.IDGovernanceSecurityScan] = map[string]any{
		"enforce_on_load": cfg.Security.EnforceOnLoad,
		"lockfile_path":   cfg.Security.LockfilePath,
	}
	return out
}

func validateEnvMap(values map[string]string) error {
	for rawKey, val := range values {
		key := strings.TrimSpace(rawKey)
		if !reValidEnvKey.MatchString(key) {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid environment variable name %q", rawKey))
		}
		if strings.ContainsAny(val, "\x00\r\n") {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("environment variable %s value contains illegal control characters", key))
		}
	}
	return nil
}

func filterNonEmptySecrets(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for rawKey, val := range values {
		key := strings.TrimSpace(rawKey)
		trimmed := strings.TrimSpace(val)
		if key != "" && trimmed != "" {
			out[key] = trimmed
		}
	}
	return out
}

func redactCapabilityText(raw string, secrets map[string]string) string {
	out := logger.RedactSecrets(raw)
	for _, v := range secrets {
		out = sanitizeSecretString(out, v)
	}
	return out
}

func sanitizeSecretString(text, secret string) string {
	s := strings.TrimSpace(secret)
	if len(s) >= 4 {
		text = strings.ReplaceAll(text, s, "[REDACTED]")
		text = strings.ReplaceAll(text, url.PathEscape(s), "[REDACTED]")
	}
	return logger.RedactSecrets(text)
}

func readDotEnvPresence(path string) map[string]string {
	vals := readDotEnvValues(path)
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]string, len(vals))
	for k, v := range vals {
		if strings.TrimSpace(v) != "" {
			out[k] = capEnvPresentSentinel
		}
	}
	return out
}

func readDotEnvValues(path string) map[string]string {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- Lstat-verified regular workspace .env file
	if err != nil {
		return nil
	}
	out := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		trimmed = strings.TrimPrefix(trimmed, "export ")
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func upsertDotEnvFile(envPath string, updates map[string]string) error {
	if err := ensureRegularOrAbsent(envPath, dotEnvFilename); err != nil {
		return err
	}
	var existingLines []string
	if raw, err := os.ReadFile(envPath); err == nil { // #nosec G304 -- Lstat-verified regular workspace .env file
		content := strings.TrimRight(string(raw), "\n")
		if content != "" {
			existingLines = strings.Split(content, "\n")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errcode.ErrInternal.WithMsg("failed reading workspace .env file").Wrap(err)
	}

	handled := make(map[string]bool, len(updates))
	outLines := make([]string, 0, len(existingLines)+len(updates))
	for _, line := range existingLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			outLines = append(outLines, line)
			continue
		}
		rawKey, _, ok := strings.Cut(strings.TrimPrefix(trimmed, "export "), "=")
		key := strings.TrimSpace(rawKey)
		if ok && key != "" {
			if newVal, wantsUpdate := updates[key]; wantsUpdate {
				outLines = append(outLines, formatDotEnvLine(key, newVal))
				handled[key] = true
				continue
			}
		}
		outLines = append(outLines, line)
	}

	remainingKeys := make([]string, 0, len(updates))
	for k := range updates {
		if !handled[k] {
			remainingKeys = append(remainingKeys, k)
		}
	}
	sort.Strings(remainingKeys)
	for _, k := range remainingKeys {
		outLines = append(outLines, formatDotEnvLine(k, updates[k]))
	}

	rendered := strings.Join(outLines, "\n") + "\n"
	return writeFileAtomic0600(envPath, []byte(rendered))
}

func formatDotEnvLine(key, val string) string {
	if strings.ContainsAny(val, " \t#\"'") {
		if !strings.Contains(val, "'") {
			return fmt.Sprintf("%s='%s'", key, val)
		}
		return fmt.Sprintf("%s=%q", key, val)
	}
	return key + "=" + val
}

func updateLocalOverlayYAML(overlayPath string, mutate func(root *yaml.Node) error) error {
	if err := ensureRegularOrAbsent(overlayPath, localOverlayFilename); err != nil {
		return err
	}
	var doc yaml.Node
	if raw, err := os.ReadFile(overlayPath); err == nil { // #nosec G304 -- Lstat-verified regular config.local.yaml
		if len(bytes.TrimSpace(raw)) > 0 {
			if uErr := yaml.Unmarshal(raw, &doc); uErr != nil {
				return errcode.ErrConfigInvalid.WithMsg("existing config.local.yaml contains invalid YAML").Wrap(uErr)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errcode.ErrInternal.WithMsg("failed reading config.local.yaml").Wrap(err)
	}

	root := ensureYAMLDocumentMapping(&doc)
	if err := mutate(root); err != nil {
		return err
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return errcode.ErrInternal.WithMsg("failed encoding config.local.yaml").Wrap(err)
	}
	if err := enc.Close(); err != nil {
		return errcode.ErrInternal.WithMsg("failed finalizing config.local.yaml").Wrap(err)
	}
	return writeFileAtomic0600(overlayPath, buf.Bytes())
}

func ensureRegularOrAbsent(targetPath, label string) error {
	fi, err := os.Lstat(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed inspecting %s", label)).Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing symlink or non-regular file %s", label))
	}
	return nil
}

func writeFileAtomic0600(targetPath string, content []byte) error {
	label := filepath.Base(targetPath)
	if err := ensureRegularOrAbsent(targetPath, label); err != nil {
		return err
	}
	dir := filepath.Dir(targetPath)
	tmpFile, err := os.CreateTemp(dir, label+".tmp-*")
	if err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed creating temp file for %s", label)).Wrap(err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed setting 0600 permissions on %s", label)).Wrap(err)
	}
	if _, err := tmpFile.Write(content); err != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed writing %s", label)).Wrap(err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed syncing %s", label)).Wrap(err)
	}
	if err := tmpFile.Close(); err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed closing temp file for %s", label)).Wrap(err)
	}
	if err := ensureRegularOrAbsent(targetPath, label); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed persisting %s", label)).Wrap(err)
	}
	cleanup = false
	_ = os.Chmod(targetPath, 0o600)
	return nil
}

func applyCapabilityOverlayMutation(root *yaml.Node, effCfg *config.Config, capID, action string, settings map[string]any) error {
	switch action {
	case capActionDismiss:
		setDismissedCapability(root, effCfg, capID, true)
		return nil
	case capActionUndismiss:
		setDismissedCapability(root, effCfg, capID, false)
		return nil
	case capActionEnable:
		setDismissedCapability(root, effCfg, capID, false)
		return applyCapabilityEnable(root, effCfg, capID, settings)
	case capActionDisable:
		return applyCapabilityDisable(root, effCfg, capID)
	default:
		return errcode.ErrParamInvalid.WithMsg("unsupported capability action")
	}
}

func setDismissedCapability(root *yaml.Node, effCfg *config.Config, capID string, dismiss bool) {
	normID := strings.ToLower(strings.TrimSpace(capID))
	existing := make([]string, 0, 4)
	seen := make(map[string]struct{})
	if effCfg != nil {
		for _, item := range effCfg.Capabilities.Dismissed {
			n := strings.ToLower(strings.TrimSpace(item))
			if n != "" {
				if _, dup := seen[n]; !dup {
					seen[n] = struct{}{}
					existing = append(existing, n)
				}
			}
		}
	}
	if capNode := yamlGetMappingValue(root, "capabilities"); capNode != nil && capNode.Kind == yaml.MappingNode {
		if seq := yamlGetMappingValue(capNode, "dismissed"); seq != nil && seq.Kind == yaml.SequenceNode {
			existing = existing[:0]
			seen = make(map[string]struct{})
			for _, c := range seq.Content {
				n := strings.ToLower(strings.TrimSpace(c.Value))
				if n != "" {
					if _, dup := seen[n]; !dup {
						seen[n] = struct{}{}
						existing = append(existing, n)
					}
				}
			}
		}
	}

	next := make([]string, 0, len(existing)+1)
	for _, item := range existing {
		if item == normID {
			continue
		}
		next = append(next, item)
	}
	if dismiss {
		next = append(next, normID)
	}
	sort.Strings(next)
	capNode := yamlEnsureMapping(root, "capabilities")
	yamlSetStringSlice(capNode, "dismissed", next)
}

func applyCapabilityEnable(root *yaml.Node, effCfg *config.Config, capID string, settings map[string]any) error {
	switch capID {
	case capabilities.IDExecutorOpenAI:
		execNode := yamlEnsureMapping(root, "executor")
		yamlSetString(execNode, capKeyType, capExecOpenAI)
		setOptionalString(execNode, capKeyModel, settings, capKeyModel)
		setOptionalString(execNode, capKeyBaseURL, settings, capKeyBaseURL)
		setOptionalString(execNode, capKeyAPIKeyEnv, settings, capKeyAPIKeyEnv)
		return nil

	case capabilities.IDExecutorACP:
		acpNode := yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "acp")
		yamlSetBool(acpNode, capKeyEnabled, true)
		setOptionalString(acpNode, capKeyCLIBin, settings, capKeyCLIBin)
		setOptionalString(acpNode, capKeyDialect, settings, capKeyDialect)
		setOptionalString(acpNode, capKeyModel, settings, capKeyModel)
		setOptionalString(acpNode, capKeyCWD, settings, capKeyCWD)
		setOptionalString(acpNode, capKeyApprovalMode, settings, capKeyApprovalMode)
		if setDef, ok := boolSetting(settings, "set_default"); ok && setDef {
			yamlSetString(yamlEnsureMapping(root, "executor"), capKeyType, "acp")
		}
		return nil

	case capabilities.IDExecutorPi:
		piNode := yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "pi")
		yamlSetBool(piNode, capKeyEnabled, true)
		setOptionalString(piNode, capKeyCLIBin, settings, capKeyCLIBin)
		setOptionalString(piNode, capKeyDialect, settings, capKeyDialect)
		setOptionalString(piNode, capKeyModel, settings, capKeyModel)
		setOptionalString(piNode, capKeyCWD, settings, capKeyCWD)
		setOptionalString(piNode, capKeyApprovalMode, settings, capKeyApprovalMode)
		if setDef, ok := boolSetting(settings, "set_default"); ok && setDef {
			yamlSetString(yamlEnsureMapping(root, "executor"), capKeyType, "pi")
		}
		return nil

	case capabilities.IDExecutorMultica:
		node := yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "multica")
		yamlSetBool(node, capKeyEnabled, true)
		setOptionalString(node, capKeyCLIBin, settings, capKeyCLIBin)
		setOptionalString(node, capKeyProfile, settings, capKeyProfile)
		setOptionalString(node, "workspace_id", settings, "workspace_id")
		setOptionalString(node, "workspace_slug", settings, "workspace_slug")
		return nil

	case capabilities.IDExecutorOrca:
		node := yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "orca")
		yamlSetBool(node, capKeyEnabled, true)
		setOptionalString(node, capKeyCLIBin, settings, capKeyCLIBin)
		setOptionalString(node, "sender", settings, "sender")
		return nil

	case capabilities.IDExecutorCLI:
		execNode := yamlEnsureMapping(root, "executor")
		yamlSetString(execNode, capKeyType, capExecCLI)
		if cmd := stringSliceSetting(settings, capKeyCommand); len(cmd) > 0 {
			yamlSetStringSlice(execNode, capKeyCommand, cmd)
		}
		setOptionalString(execNode, capKeyNodeHost, settings, capKeyNodeHost)
		return nil

	case capabilities.IDChannelWeb:
		webNode := yamlEnsureMapping(root, "web")
		yamlSetBool(webNode, capKeyEnabled, true)
		setOptionalString(webNode, "addr", settings, "addr")
		setOptionalString(webNode, "public_url", settings, "public_url")
		setOptionalString(webNode, "auth_token_env", settings, "auth_token_env")
		return nil

	case capabilities.IDChannelTelegram:
		tgNode := yamlEnsureMapping(yamlEnsureMapping(root, "channels"), "telegram")
		yamlSetBool(tgNode, capKeyEnabled, true)
		setOptionalString(tgNode, capKeyTokenEnv, settings, capKeyTokenEnv)
		setOptionalString(tgNode, "bot_username", settings, "bot_username")
		setOptionalString(tgNode, capKeyDefaultChatID, settings, capKeyDefaultChatID)
		setOptionalString(tgNode, "api_base", settings, "api_base")
		return nil

	case capabilities.IDChannelFeishu:
		fsNode := yamlEnsureMapping(yamlEnsureMapping(root, "channels"), "feishu")
		yamlSetBool(fsNode, capKeyEnabled, true)
		setOptionalString(fsNode, capKeyCLIBin, settings, capKeyCLIBin)
		setOptionalString(fsNode, "tenant_domain", settings, "tenant_domain")
		setOptionalString(fsNode, "app_id", settings, "app_id")
		setOptionalString(fsNode, "bot_open_id", settings, "bot_open_id")
		setOptionalString(fsNode, capKeyDefaultChatID, settings, capKeyDefaultChatID)
		return nil

	case capabilities.IDChannelDingTalk:
		dtNode := yamlEnsureMapping(yamlEnsureMapping(root, "channels"), "dingtalk")
		yamlSetBool(dtNode, capKeyEnabled, true)
		setOptionalString(dtNode, capKeyCLIBin, settings, capKeyCLIBin)
		setOptionalString(dtNode, capKeyProfile, settings, capKeyProfile)
		setOptionalString(dtNode, "listen_kind", settings, "listen_kind")
		setOptionalString(dtNode, capKeyDefaultChatID, settings, capKeyDefaultChatID)
		setOptionalString(dtNode, "send_as", settings, "send_as")
		setOptionalString(dtNode, "robot_code", settings, "robot_code")
		return nil

	case capabilities.IDKnowledgeLocalVault:
		kbNode := yamlEnsureMapping(root, "knowledge")
		yamlSetBool(kbNode, capKeyEnabled, true)
		vaultID := firstNonEmptyStr(stringSetting(settings, "vault_id"), "local")
		rootPath := firstNonEmptyStr(stringSetting(settings, capKeyRootPath), "./vault")
		upsertVaultOverride(kbNode, effCfg, config.VaultConfig{
			ID:       vaultID,
			Mode:     config.VaultModeLocal,
			RootPath: rootPath,
		})
		return nil

	case capabilities.IDKnowledgeGitVault:
		kbNode := yamlEnsureMapping(root, "knowledge")
		yamlSetBool(kbNode, capKeyEnabled, true)
		vaultID := firstNonEmptyStr(stringSetting(settings, "vault_id"), "team")
		upsertVaultOverride(kbNode, effCfg, config.VaultConfig{
			ID:               vaultID,
			Mode:             config.VaultModeGit,
			RootPath:         firstNonEmptyStr(stringSetting(settings, capKeyRootPath), "./vault-team"),
			GitRemoteURL:     stringSetting(settings, "git_remote_url"),
			GitDefaultBranch: firstNonEmptyStr(stringSetting(settings, "git_default_branch"), "main"),
			GitWriteStrategy: firstNonEmptyStr(stringSetting(settings, "git_write_strategy"), config.GitWritePRBranch),
		})
		return nil

	case capabilities.IDKnowledgeEmbeddings:
		kbNode := yamlEnsureMapping(root, "knowledge")
		yamlSetBool(kbNode, capKeyEnabled, true)
		embNode := yamlEnsureMapping(kbNode, "embedding")
		yamlSetBool(embNode, capKeyEnabled, true)
		setOptionalString(embNode, capKeyBaseURL, settings, capKeyBaseURL)
		setOptionalString(embNode, capKeyModel, settings, capKeyModel)
		setOptionalString(embNode, capKeyAPIKeyEnv, settings, capKeyAPIKeyEnv)
		return nil

	case capabilities.IDIntegrationForge:
		reposNode := yamlEnsureMapping(root, "repos")
		repoKey := firstNonEmptyStr(stringSetting(settings, capKeyName), "primary")
		entry := yamlEnsureMapping(reposNode, repoKey)
		yamlSetString(entry, "forge", firstNonEmptyStr(stringSetting(settings, "forge"), config.ForgeGitHub))
		yamlSetString(entry, "repo", firstNonEmptyStr(stringSetting(settings, "repo"), repoKey))
		setOptionalString(entry, capKeyTokenEnv, settings, capKeyTokenEnv)
		setOptionalString(entry, "default_branch", settings, "default_branch")
		setOptionalString(entry, capKeyPath, settings, capKeyPath)
		return nil

	case capabilities.IDIntegrationMCP:
		return upsertMCPOverride(root, effCfg, settings)

	case capabilities.IDIntegrationPlugins:
		return upsertPluginOverride(root, effCfg, settings)

	case capabilities.IDGovernanceGate:
		gateNode := yamlEnsureMapping(root, "gate")
		mode := strings.ToUpper(strings.TrimSpace(stringSetting(settings, capKeyMode)))
		if mode == "" {
			mode = config.GateAutoLowRisk
		}
		switch mode {
		case config.GateAuto, config.GateAutoLowRisk, config.GateAllManual:
		default:
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported gate mode %q", mode))
		}
		yamlSetString(gateNode, capKeyMode, mode)
		if paused, ok := boolSetting(settings, capKeyPaused); ok {
			yamlSetBool(gateNode, capKeyPaused, paused)
		}
		return nil

	case capabilities.IDGovernanceBudget:
		budgetNode := yamlEnsureMapping(root, "budget")
		limit, hasLimit := floatSetting(settings, "monthly_limit_usd")
		if !hasLimit {
			limit = 20
			if effCfg != nil && effCfg.Budget.MonthlyLimitUSD > 0 {
				limit = effCfg.Budget.MonthlyLimitUSD
			}
		}
		if limit < 0 {
			return errcode.ErrParamInvalid.WithMsg("monthly_limit_usd cannot be negative")
		}
		yamlSetFloat(budgetNode, "monthly_limit_usd", limit)
		if warn, ok := floatSetting(settings, "warn_percent"); ok {
			if warn <= 0 || warn > 100 {
				return errcode.ErrParamInvalid.WithMsg("warn_percent must be between 1 and 100")
			}
			yamlSetFloat(budgetNode, "warn_percent", warn)
		}
		if hs, ok := boolSetting(settings, "hard_stop"); ok {
			yamlSetBool(budgetNode, "hard_stop", hs)
		}
		return nil

	case capabilities.IDGovernanceSecurityScan:
		secNode := yamlEnsureMapping(root, "security")
		enforce := true
		if v, ok := boolSetting(settings, "enforce_on_load"); ok {
			enforce = v
		}
		yamlSetBool(secNode, "enforce_on_load", enforce)
		setOptionalString(secNode, "lockfile_path", settings, "lockfile_path")
		return nil

	default:
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported capability %q", capID))
	}
}

func applyCapabilityDisable(root *yaml.Node, effCfg *config.Config, capID string) error {
	switch capID {
	case capabilities.IDExecutorOpenAI, capabilities.IDExecutorCLI:
		yamlSetString(yamlEnsureMapping(root, "executor"), capKeyType, capExecEcho)
	case capabilities.IDExecutorACP:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "acp"), capKeyEnabled, false)
	case capabilities.IDExecutorPi:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "pi"), capKeyEnabled, false)
	case capabilities.IDExecutorMultica:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "multica"), capKeyEnabled, false)
	case capabilities.IDExecutorOrca:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "executors"), "orca"), capKeyEnabled, false)
	case capabilities.IDChannelWeb:
		yamlSetBool(yamlEnsureMapping(root, "web"), capKeyEnabled, false)
	case capabilities.IDChannelTelegram:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "channels"), "telegram"), capKeyEnabled, false)
	case capabilities.IDChannelFeishu:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "channels"), "feishu"), capKeyEnabled, false)
	case capabilities.IDChannelDingTalk:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "channels"), "dingtalk"), capKeyEnabled, false)
	case capabilities.IDKnowledgeLocalVault:
		removeVaultModeOverride(yamlEnsureMapping(root, "knowledge"), effCfg, config.VaultModeLocal)
	case capabilities.IDKnowledgeGitVault:
		removeVaultModeOverride(yamlEnsureMapping(root, "knowledge"), effCfg, config.VaultModeGit)
	case capabilities.IDKnowledgeEmbeddings:
		yamlSetBool(yamlEnsureMapping(yamlEnsureMapping(root, "knowledge"), "embedding"), capKeyEnabled, false)
	case capabilities.IDIntegrationForge:
		yamlSetMappingValue(root, "repos", &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"})
	case capabilities.IDIntegrationMCP:
		yamlSetMappingValue(root, "mcp_servers", &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"})
	case capabilities.IDIntegrationPlugins:
		yamlSetMappingValue(root, "plugins", &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"})
	case capabilities.IDGovernanceGate:
		yamlSetString(yamlEnsureMapping(root, "gate"), capKeyMode, config.GateAuto)
	case capabilities.IDGovernanceBudget:
		budgetNode := yamlEnsureMapping(root, "budget")
		yamlSetFloat(budgetNode, "monthly_limit_usd", 0)
		yamlSetBool(budgetNode, "hard_stop", false)
	case capabilities.IDGovernanceSecurityScan:
		secNode := yamlEnsureMapping(root, "security")
		yamlSetBool(secNode, "enforce_on_load", false)
		yamlSetString(secNode, "lockfile_path", "")
	default:
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported capability %q", capID))
	}
	return nil
}

func upsertVaultOverride(kbNode *yaml.Node, effCfg *config.Config, next config.VaultConfig) {
	vaults := make([]config.VaultConfig, 0, 2)
	if effCfg != nil {
		vaults = append(vaults, effCfg.Knowledge.Vaults...)
	}
	replaced := false
	for i := range vaults {
		if strings.EqualFold(vaults[i].ID, next.ID) {
			vaults[i] = next
			replaced = true
			break
		}
	}
	if !replaced {
		vaults = append(vaults, next)
	}
	var seqNode yaml.Node
	_ = seqNode.Encode(vaults)
	yamlSetMappingValue(kbNode, "vaults", &seqNode)
}

func removeVaultModeOverride(kbNode *yaml.Node, effCfg *config.Config, dropMode string) {
	var kept []config.VaultConfig
	if effCfg != nil {
		for _, v := range effCfg.Knowledge.Vaults {
			m := strings.ToLower(strings.TrimSpace(v.Mode))
			if m == "" {
				m = config.VaultModeLocal
			}
			if m != dropMode {
				kept = append(kept, v)
			}
		}
	}
	var seqNode yaml.Node
	_ = seqNode.Encode(kept)
	if seqNode.Kind != yaml.SequenceNode {
		seqNode = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	}
	yamlSetMappingValue(kbNode, "vaults", &seqNode)
	if len(kept) == 0 {
		yamlSetBool(kbNode, capKeyEnabled, false)
	}
}

func upsertMCPOverride(root *yaml.Node, effCfg *config.Config, settings map[string]any) error {
	servers := make([]config.MCPServerConfig, 0, 2)
	if effCfg != nil {
		servers = append(servers, effCfg.MCPServers...)
	}
	name := firstNonEmptyStr(stringSetting(settings, capKeyName), "default-mcp")
	transport := firstNonEmptyStr(stringSetting(settings, capKeyTransport), "stdio")
	entry := config.MCPServerConfig{
		Name:      name,
		Transport: transport,
		Command:   stringSliceSetting(settings, capKeyCommand),
		URL:       stringSetting(settings, capKeyURL),
	}
	if len(entry.Command) == 0 && entry.URL == "" && len(servers) == 0 {
		return errcode.ErrParamMissing.WithMsg("MCP server requires command (stdio) or url (http/sse)")
	}
	if len(entry.Command) > 0 || entry.URL != "" {
		replaced := false
		for i := range servers {
			if strings.EqualFold(servers[i].Name, entry.Name) {
				servers[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			servers = append(servers, entry)
		}
	}
	var seqNode yaml.Node
	_ = seqNode.Encode(servers)
	yamlSetMappingValue(root, "mcp_servers", &seqNode)
	return nil
}

func upsertPluginOverride(root *yaml.Node, effCfg *config.Config, settings map[string]any) error {
	var existing []map[string]any
	if effCfg != nil && len(effCfg.Plugins) > 0 {
		raw, _ := yaml.Marshal(effCfg.Plugins)
		_ = yaml.Unmarshal(raw, &existing)
	}
	name := firstNonEmptyStr(stringSetting(settings, capKeyName), "custom-plugin")
	kind := firstNonEmptyStr(stringSetting(settings, capKeyKind), "hook")
	transport := firstNonEmptyStr(stringSetting(settings, capKeyTransport), "stdio")
	cmd := stringSliceSetting(settings, capKeyCommand)
	endpoint := stringSetting(settings, capKeyURL)
	if len(cmd) > 0 || endpoint != "" || len(existing) == 0 {
		entry := map[string]any{
			capKeyName:      name,
			capKeyKind:      kind,
			capKeyTransport: transport,
		}
		if len(cmd) > 0 {
			entry[capKeyCommand] = cmd
		}
		if endpoint != "" {
			entry[capKeyURL] = endpoint
		}
		replaced := false
		for i := range existing {
			if curName, _ := existing[i][capKeyName].(string); strings.EqualFold(curName, name) {
				existing[i] = entry
				replaced = true
				break
			}
		}
		if !replaced {
			existing = append(existing, entry)
		}
	}
	var seqNode yaml.Node
	_ = seqNode.Encode(existing)
	yamlSetMappingValue(root, "plugins", &seqNode)
	return nil
}

// --- YAML Node helpers ---

func ensureYAMLDocumentMapping(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		doc.Content[0] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	return doc.Content[0]
}

func yamlGetMappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func yamlSetMappingValue(mapping *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1] = val
			return
		}
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		val,
	)
}

func yamlEnsureMapping(parent *yaml.Node, key string) *yaml.Node {
	if existing := yamlGetMappingValue(parent, key); existing != nil && existing.Kind == yaml.MappingNode {
		return existing
	}
	m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	yamlSetMappingValue(parent, key, m)
	return m
}

func yamlSetString(mapping *yaml.Node, key, val string) {
	yamlSetMappingValue(mapping, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val})
}

func yamlSetBool(mapping *yaml.Node, key string, val bool) {
	yamlSetMappingValue(mapping, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(val)})
}

func yamlSetFloat(mapping *yaml.Node, key string, val float64) {
	yamlSetMappingValue(mapping, key, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(val, 'f', -1, 64)})
}

func yamlSetStringSlice(mapping *yaml.Node, key string, items []string) {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, item := range items {
		seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: item})
	}
	yamlSetMappingValue(mapping, key, seq)
}

func setOptionalString(mapping *yaml.Node, yamlKey string, settings map[string]any, settingKey string) {
	if val := stringSetting(settings, settingKey); val != "" {
		yamlSetString(mapping, yamlKey, val)
	}
}

func mergeYAMLNodeTrees(base, overlay *yaml.Node) {
	if base == nil || overlay == nil {
		return
	}
	if base.Kind == yaml.DocumentNode && overlay.Kind == yaml.DocumentNode {
		if len(base.Content) == 0 || len(overlay.Content) == 0 {
			return
		}
		if base.Content[0].Kind != yaml.MappingNode && overlay.Content[0].Kind == yaml.MappingNode {
			*base.Content[0] = *overlay.Content[0]
			return
		}
		mergeYAMLNodeTrees(base.Content[0], overlay.Content[0])
		return
	}
	if base.Kind != yaml.MappingNode || overlay.Kind != yaml.MappingNode {
		*base = *overlay
		return
	}
	idxByKey := make(map[string]int, len(base.Content)/2)
	for i := 0; i+1 < len(base.Content); i += 2 {
		idxByKey[base.Content[i].Value] = i + 1
	}
	for j := 0; j+1 < len(overlay.Content); j += 2 {
		kNode := overlay.Content[j]
		vNode := overlay.Content[j+1]
		if vIdx, exists := idxByKey[kNode.Value]; exists {
			if base.Content[vIdx].Kind == yaml.MappingNode && vNode.Kind == yaml.MappingNode {
				mergeYAMLNodeTrees(base.Content[vIdx], vNode)
			} else {
				base.Content[vIdx] = vNode
			}
			continue
		}
		idxByKey[kNode.Value] = len(base.Content) + 1
		base.Content = append(base.Content, kNode, vNode)
	}
}

// --- Settings extraction helpers ---

func stringSetting(settings map[string]any, key string) string {
	if settings == nil {
		return ""
	}
	v, ok := settings[key]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case fmt.Stringer:
		return strings.TrimSpace(s.String())
	default:
		return ""
	}
}

func boolSetting(settings map[string]any, key string) (bool, bool) {
	if settings == nil {
		return false, false
	}
	v, ok := settings[key]
	if !ok || v == nil {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(b))
		return parsed, err == nil
	default:
		return false, false
	}
}

func floatSetting(settings map[string]any, key string) (float64, bool) {
	if settings == nil {
		return 0, false
	}
	v, ok := settings[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func stringSliceSetting(settings map[string]any, key string) []string {
	if settings == nil {
		return nil
	}
	v, ok := settings[key]
	if !ok || v == nil {
		return nil
	}
	switch raw := v.(type) {
	case []string:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		return strings.Fields(strings.TrimSpace(raw))
	default:
		return nil
	}
}
