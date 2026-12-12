package guard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// RouteMandate captures the structural authorization policy snapshot for a route at ingress/draft creation.
type RouteMandate struct {
	AgentName        string   `json:"agent_name"`
	Enabled          bool     `json:"enabled"`
	AdmissionMode    string   `json:"admission_mode"`
	AutoReply        *bool    `json:"auto_reply,omitempty"`
	CodeFixAllowlist []string `json:"code_fix_allowlist,omitempty"`
	AllowedOpsEnvs   []string `json:"allowed_ops_envs,omitempty"`
	GateMode         string   `json:"gate_mode,omitempty"`
	RadarMode        string   `json:"radar_mode,omitempty"`
}

// MandateVerificationResult holds the outcome of pre-send Mandate fingerprint re-verification.
type MandateVerificationResult struct {
	OK                  bool   `json:"ok"`
	AgentName           string `json:"agent_name"`
	ReasonCode          string `json:"reason_code,omitempty"`
	Reason              string `json:"reason,omitempty"`
	RecordedFingerprint string `json:"recorded_fingerprint,omitempty"`
	CurrentFingerprint  string `json:"current_fingerprint,omitempty"`
}

// BuildRouteMandate constructs a normalized RouteMandate snapshot from live Config and GateState.
func BuildRouteMandate(cfg *config.Config, agentName string, gate store.GateState) (RouteMandate, bool) {
	trimmed := strings.TrimSpace(agentName)
	if cfg == nil || trimmed == "" {
		return RouteMandate{AgentName: trimmed, Enabled: false}, false
	}
	canonicalName, agentCfg, ok := LookupAgentConfigNamedCaseInsensitive(cfg.Agents, trimmed)
	if !ok {
		return RouteMandate{AgentName: trimmed, Enabled: false}, false
	}
	admMode := strings.ToLower(strings.TrimSpace(agentCfg.AdmissionMode))
	if admMode == "" {
		admMode = config.AdmissionModeAuto
	}
	allowlist := normalizeSortedUnique(agentCfg.CodeFixAllowlist, false)
	opsEnvs := agentCfg.EffectiveAllowedOpsEnvsWithKeywords(cfg.Gate, cfg.EffectiveProdEnvKeywords())
	sort.Strings(opsEnvs)

	var arCopy *bool
	if agentCfg.AutoReply != nil {
		v := *agentCfg.AutoReply
		arCopy = &v
	}
	return RouteMandate{
		AgentName:        canonicalName,
		Enabled:          true,
		AdmissionMode:    admMode,
		AutoReply:        arCopy,
		CodeFixAllowlist: allowlist,
		AllowedOpsEnvs:   opsEnvs,
		GateMode:         strings.ToUpper(strings.TrimSpace(gate.Mode)),
		RadarMode:        strings.ToUpper(strings.TrimSpace(gate.RadarMode)),
	}, true
}

// ComputeRouteMandateFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical structural fields of RouteMandate.
func ComputeRouteMandateFingerprint(m RouteMandate) string {
	norm := m
	norm.AgentName = strings.TrimSpace(m.AgentName)
	norm.AdmissionMode = strings.ToLower(strings.TrimSpace(m.AdmissionMode))
	if norm.AdmissionMode == "" {
		norm.AdmissionMode = config.AdmissionModeAuto
	}
	norm.CodeFixAllowlist = normalizeSortedUnique(m.CodeFixAllowlist, false)
	norm.AllowedOpsEnvs = normalizeSortedUnique(m.AllowedOpsEnvs, true)
	norm.GateMode = strings.ToUpper(strings.TrimSpace(m.GateMode))
	norm.RadarMode = strings.ToUpper(strings.TrimSpace(m.RadarMode))

	raw, _ := json.Marshal(norm)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// RevalidatePreSendMandate re-verifies a route's live Mandate state and recorded fingerprint
// immediately before performing an outbound reply or external side effect.
func RevalidatePreSendMandate(
	cfg *config.Config,
	agentName string,
	gate store.GateState,
	recordedFingerprint string,
	requireAutoReply bool,
) (MandateVerificationResult, error) {
	trimmedAgent := strings.TrimSpace(agentName)
	recFP := strings.ToLower(strings.TrimSpace(recordedFingerprint))
	if trimmedAgent == "" {
		msg := "missing target route/agent name for mandate verification"
		return MandateVerificationResult{
			OK:                  false,
			ReasonCode:          ReasonMandateMissingRoute,
			Reason:              msg,
			RecordedFingerprint: recFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if gate.Paused {
		msg := fmt.Sprintf("workspace paused; mandate verification blocked outbound send for %q", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandatePaused,
			Reason:              msg,
			RecordedFingerprint: recFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	mandate, found := BuildRouteMandate(cfg, trimmedAgent, gate)
	if !found || !mandate.Enabled {
		msg := fmt.Sprintf("route %q is missing or disabled in live config", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandateRouteMissing,
			Reason:              msg,
			RecordedFingerprint: recFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	currentFP := ComputeRouteMandateFingerprint(mandate)
	if mandate.AdmissionMode != config.AdmissionModeAuto {
		msg := fmt.Sprintf("route %q switched to %s mode; automated outbound send blocked", mandate.AgentName, mandate.AdmissionMode)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateObserveOnly,
			Reason:              msg,
			RecordedFingerprint: recFP,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if requireAutoReply && mandate.AutoReply != nil && !*mandate.AutoReply {
		msg := fmt.Sprintf("route %q auto_reply is disabled", mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAutoReplyOff,
			Reason:              msg,
			RecordedFingerprint: recFP,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if recFP != "" && !ConstantTimeEqualHex(recFP, currentFP) {
		msg := fmt.Sprintf("route %q mandate fingerprint drifted (recorded=%s current=%s); manual review required", mandate.AgentName, recFP, currentFP)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateDrift,
			Reason:              msg,
			RecordedFingerprint: recFP,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrFingerprintMismatch.WithMsg(msg)
	}

	return MandateVerificationResult{
		OK:                  true,
		AgentName:           mandate.AgentName,
		RecordedFingerprint: recFP,
		CurrentFingerprint:  currentFP,
	}, nil
}

// MandateBasis captures the immutable authorization policy snapshot at task/approval acceptance time.
type MandateBasis struct {
	PolicyVersion     string   `json:"policy_version"`
	Fingerprint       string   `json:"fingerprint"`
	AgentName         string   `json:"agent_name"`
	ActorID           string   `json:"actor_id,omitempty"`
	Channel           string   `json:"channel,omitempty"`
	ThreadID          string   `json:"thread_id,omitempty"`
	AdmissionMode     string   `json:"admission_mode"`
	GateMode          string   `json:"gate_mode,omitempty"`
	RadarMode         string   `json:"radar_mode,omitempty"`
	AutoReply         *bool    `json:"auto_reply,omitempty"`
	ReadOnly          bool     `json:"read_only,omitempty"`
	StopBoundary      string   `json:"stop_boundary,omitempty"`
	CodeFixAuthorized bool     `json:"code_fix_authorized,omitempty"`
	CodeFixAllowlist  []string `json:"code_fix_allowlist,omitempty"`
	OwnerIDs          []string `json:"owner_ids,omitempty"`
	AllowedOpsEnvs    []string `json:"allowed_ops_envs,omitempty"`
	ToolsAllowlist    []string `json:"tools_allowlist,omitempty"`
	CapturedAt        string   `json:"captured_at"`
}

type policyVersionAgentSpec struct {
	Name             string   `json:"name"`
	AdmissionMode    string   `json:"admission_mode"`
	AutoReply        *bool    `json:"auto_reply,omitempty"`
	CodeFixAllowlist []string `json:"code_fix_allowlist,omitempty"`
	AllowedOpsEnvs   []string `json:"allowed_ops_envs,omitempty"`
	Tools            []string `json:"tools,omitempty"`
	Executor         string   `json:"executor,omitempty"`
	IsolateWorktree  bool     `json:"isolate_worktree,omitempty"`
	MatchChannels    []string `json:"match_channels,omitempty"`
	MatchThreads     []string `json:"match_threads,omitempty"`
}

type policyVersionPayload struct {
	GateMode             string                   `json:"gate_mode"`
	RadarMode            string                   `json:"radar_mode"`
	ExecutorType         string                   `json:"executor_type,omitempty"`
	OwnerIDs             []string                 `json:"owner_ids,omitempty"`
	GlobalAllowedOpsEnvs []string                 `json:"global_allowed_ops_envs,omitempty"`
	Agents               []policyVersionAgentSpec `json:"agents,omitempty"`
}

// ComputePolicyVersion computes a deterministic short SHA-256 policy version identifier ("pol-<16hex>")
// over the workspace's active gate, owner, allowlist, and agent authorization settings.
func ComputePolicyVersion(cfg *config.Config, gate store.GateState) string {
	payload := policyVersionPayload{
		GateMode:     strings.ToUpper(strings.TrimSpace(gate.Mode)),
		RadarMode:    strings.ToUpper(strings.TrimSpace(gate.RadarMode)),
		ExecutorType: strings.ToLower(strings.TrimSpace(gate.ExecutorType)),
	}
	if cfg != nil {
		if payload.GateMode == "" {
			payload.GateMode = strings.ToUpper(strings.TrimSpace(cfg.Gate.Mode))
		}
		if payload.ExecutorType == "" {
			payload.ExecutorType = strings.ToLower(strings.TrimSpace(cfg.Executor.Type))
		}
		payload.OwnerIDs = normalizeSortedUnique(cfg.Gate.OwnerIDs, false)
		payload.GlobalAllowedOpsEnvs = normalizeSortedUnique(cfg.Gate.EffectiveAllowedOpsEnvsWithKeywords(cfg.EffectiveProdEnvKeywords()), true)

		if len(cfg.Agents) > 0 {
			keys := make([]string, 0, len(cfg.Agents))
			for k := range cfg.Agents {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				li, lj := strings.ToLower(strings.TrimSpace(keys[i])), strings.ToLower(strings.TrimSpace(keys[j]))
				if li == lj {
					return keys[i] < keys[j]
				}
				return li < lj
			})
			for _, k := range keys {
				ag := cfg.Agents[k]
				adm := strings.ToLower(strings.TrimSpace(ag.AdmissionMode))
				if adm == "" {
					adm = config.AdmissionModeAuto
				}
				var arCopy *bool
				if ag.AutoReply != nil {
					v := *ag.AutoReply
					arCopy = &v
				}
				payload.Agents = append(payload.Agents, policyVersionAgentSpec{
					Name:             strings.ToLower(strings.TrimSpace(k)),
					AdmissionMode:    adm,
					AutoReply:        arCopy,
					CodeFixAllowlist: normalizeSortedUnique(ag.CodeFixAllowlist, false),
					AllowedOpsEnvs:   normalizeSortedUnique(ag.EffectiveAllowedOpsEnvsWithKeywords(cfg.Gate, cfg.EffectiveProdEnvKeywords()), true),
					Tools:            normalizeSortedUnique(ag.Tools, true),
					Executor:         strings.ToLower(strings.TrimSpace(ag.Executor)),
					IsolateWorktree:  ag.IsolateWorktree,
					MatchChannels:    normalizeSortedUnique(ag.MatchChannels, true),
					MatchThreads:     normalizeSortedUnique(ag.MatchThreads, false),
				})
			}
		}
	}
	if payload.GateMode == "" {
		payload.GateMode = config.GateAuto
	}
	if payload.RadarMode == "" {
		payload.RadarMode = store.RadarModeDMDraft
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return "pol-" + hex.EncodeToString(sum[:8])
}

// BuildMandateBasis captures an immutable MandateBasis authorization snapshot for a task or approval.
func BuildMandateBasis(
	cfg *config.Config,
	agentName string,
	gate store.GateState,
	actorID, channel, threadID string,
	readOnly bool,
	stopBoundary string,
	codeFixAuthorized bool,
	capturedAt time.Time,
) MandateBasis {
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	} else {
		capturedAt = capturedAt.UTC()
	}
	policyVer := ComputePolicyVersion(cfg, gate)
	mandate, found := BuildRouteMandate(cfg, agentName, gate)
	fp := ""
	if found {
		fp = ComputeRouteMandateFingerprint(mandate)
	}
	var tools []string
	var owners []string
	if cfg != nil {
		owners = normalizeSortedUnique(cfg.Gate.OwnerIDs, false)
		if _, agCfg, ok := LookupAgentConfigNamedCaseInsensitive(cfg.Agents, agentName); ok {
			tools = normalizeSortedUnique(agCfg.Tools, true)
		}
	}
	admMode := mandate.AdmissionMode
	if admMode == "" {
		admMode = config.AdmissionModeAuto
	}
	gateMode := mandate.GateMode
	if gateMode == "" {
		gateMode = strings.ToUpper(strings.TrimSpace(gate.Mode))
	}
	radarMode := mandate.RadarMode
	if radarMode == "" {
		radarMode = strings.ToUpper(strings.TrimSpace(gate.RadarMode))
	}
	return MandateBasis{
		PolicyVersion:     policyVer,
		Fingerprint:       fp,
		AgentName:         NonEmpty(mandate.AgentName, strings.TrimSpace(agentName)),
		ActorID:           strings.TrimSpace(actorID),
		Channel:           strings.TrimSpace(channel),
		ThreadID:          strings.TrimSpace(threadID),
		AdmissionMode:     admMode,
		GateMode:          gateMode,
		RadarMode:         radarMode,
		AutoReply:         mandate.AutoReply,
		ReadOnly:          readOnly,
		StopBoundary:      strings.TrimSpace(stopBoundary),
		CodeFixAuthorized: codeFixAuthorized,
		CodeFixAllowlist:  mandate.CodeFixAllowlist,
		OwnerIDs:          owners,
		AllowedOpsEnvs:    mandate.AllowedOpsEnvs,
		ToolsAllowlist:    tools,
		CapturedAt:        store.FormatTimestampFlexible(capturedAt),
	}
}

// MarshalMandateBasis serializes a MandateBasis snapshot to canonical JSON.
func MarshalMandateBasis(b MandateBasis) string {
	raw, err := json.Marshal(b)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// ParseMandateBasis parses a persisted MandateBasis JSON snapshot.
func ParseMandateBasis(raw string) (MandateBasis, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return MandateBasis{}, false
	}
	var b MandateBasis
	if err := json.Unmarshal([]byte(trimmed), &b); err != nil {
		return MandateBasis{}, false
	}
	return b, true
}

func gateModeStrictnessRank(mode string) int {
	switch strings.ToUpper(strings.TrimSpace(mode)) {
	case config.GateAuto:
		return 1
	case config.GateAutoLowRisk:
		return 2
	case config.GateAllManual:
		return 3
	default:
		return 0
	}
}

func actorInAnyExactList(actor string, lists ...[]string) bool {
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return false
	}
	for _, list := range lists {
		if matchesAnyExactID([]string{trimmed}, list) {
			return true
		}
	}
	return false
}

// RevalidateMandateBasis verifies whether an ended task's captured MandateBasis still holds
// under live config and gate policy before allowing silent subscription resume.
func RevalidateMandateBasis(
	cfg *config.Config,
	gate store.GateState,
	basis MandateBasis,
	ev sdk.Event,
) (MandateVerificationResult, error) {
	trimmedAgent := strings.TrimSpace(basis.AgentName)
	if trimmedAgent == "" {
		msg := "missing target route/agent name for mandate revalidation"
		return MandateVerificationResult{
			OK:                  false,
			ReasonCode:          ReasonMandateMissingRoute,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if gate.Paused {
		msg := fmt.Sprintf("workspace paused; mandate revalidation blocked resume for %q", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandatePaused,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	mandate, found := BuildRouteMandate(cfg, trimmedAgent, gate)
	if !found || !mandate.Enabled {
		msg := fmt.Sprintf("route %q is missing or disabled in live config", trimmedAgent)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           trimmedAgent,
			ReasonCode:          ReasonMandateRouteMissing,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	currentFP := ComputeRouteMandateFingerprint(mandate)
	basisAdm := strings.ToLower(strings.TrimSpace(basis.AdmissionMode))
	if mandate.AdmissionMode == config.AdmissionModeObserve ||
		(basisAdm == config.AdmissionModeAuto && mandate.AdmissionMode != config.AdmissionModeAuto) {
		msg := fmt.Sprintf("route %q admission mode downgraded to %s; silent resume refused", mandate.AgentName, mandate.AdmissionMode)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateModeDowngraded,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if (basis.AutoReply == nil || *basis.AutoReply) && mandate.AutoReply != nil && !*mandate.AutoReply {
		msg := fmt.Sprintf("route %q auto_reply was disabled; silent resume refused", mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAutoReplyOff,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if basisRank, liveRank := gateModeStrictnessRank(basis.GateMode), gateModeStrictnessRank(mandate.GateMode); basisRank > 0 && liveRank > basisRank {
		msg := fmt.Sprintf("workspace gate tightened from %s to %s; silent resume refused", basis.GateMode, mandate.GateMode)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateGateTightened,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	var (
		liveAgentCfg config.AgentConfig
		liveOwners   []string
	)
	if cfg != nil {
		_, liveAgentCfg, _ = LookupAgentConfigNamedCaseInsensitive(cfg.Agents, mandate.AgentName)
		liveOwners = cfg.Gate.OwnerIDs
	}

	reqActor := strings.TrimSpace(basis.ActorID)
	currActor := strings.TrimSpace(ev.ActorID)
	effChannel := NonEmpty(strings.TrimSpace(ev.Channel), strings.TrimSpace(basis.Channel))
	effThread := NonEmpty(strings.TrimSpace(ev.ThreadID), strings.TrimSpace(basis.ThreadID))

	if basis.CodeFixAuthorized || strings.EqualFold(strings.TrimSpace(basis.StopBoundary), StopBoundaryDraftMR) {
		if reqActor != "" {
			reqEv := sdk.Event{Channel: effChannel, ThreadID: effThread, ActorID: reqActor}
			if !IsActorAllowedForCodeFix(reqEv, liveAgentCfg.CodeFixAllowlist, liveOwners) {
				msg := fmt.Sprintf("requester %q is no longer in allowlist/owners for %q; silent resume refused", reqActor, mandate.AgentName)
				return MandateVerificationResult{
					OK:                  false,
					AgentName:           mandate.AgentName,
					ReasonCode:          ReasonMandateAllowlistRemoved,
					Reason:              msg,
					RecordedFingerprint: basis.Fingerprint,
					CurrentFingerprint:  currentFP,
				}, errcode.ErrGateBlocked.WithMsg(msg)
			}
		}
		if currActor != "" && !IsActorAllowedForCodeFix(ev, liveAgentCfg.CodeFixAllowlist, liveOwners) {
			msg := fmt.Sprintf("actor %q is not in allowlist/owners for %q; silent resume refused", currActor, mandate.AgentName)
			return MandateVerificationResult{
				OK:                  false,
				AgentName:           mandate.AgentName,
				ReasonCode:          ReasonMandateAllowlistRemoved,
				Reason:              msg,
				RecordedFingerprint: basis.Fingerprint,
				CurrentFingerprint:  currentFP,
			}, errcode.ErrGateBlocked.WithMsg(msg)
		}
	}

	if reqActor != "" && actorInAnyExactList(reqActor, basis.CodeFixAllowlist, basis.OwnerIDs) &&
		!actorInAnyExactList(reqActor, liveAgentCfg.CodeFixAllowlist, liveOwners) {
		msg := fmt.Sprintf("requester %q was removed from allowlist/owners for %q; silent resume refused", reqActor, mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAllowlistRemoved,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}
	if currActor != "" && actorInAnyExactList(currActor, basis.CodeFixAllowlist, basis.OwnerIDs) &&
		!actorInAnyExactList(currActor, liveAgentCfg.CodeFixAllowlist, liveOwners) {
		msg := fmt.Sprintf("actor %q was removed from allowlist/owners for %q; silent resume refused", currActor, mandate.AgentName)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateAllowlistRemoved,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrGateBlocked.WithMsg(msg)
	}

	if len(basis.ToolsAllowlist) > 0 && len(liveAgentCfg.Tools) > 0 {
		liveTools := make(map[string]struct{}, len(liveAgentCfg.Tools))
		for _, tool := range normalizeSortedUnique(liveAgentCfg.Tools, true) {
			liveTools[tool] = struct{}{}
		}
		for _, origTool := range basis.ToolsAllowlist {
			if _, ok := liveTools[strings.ToLower(strings.TrimSpace(origTool))]; !ok {
				msg := fmt.Sprintf("tool %q removed from route %q allowlist; silent resume refused", origTool, mandate.AgentName)
				return MandateVerificationResult{
					OK:                  false,
					AgentName:           mandate.AgentName,
					ReasonCode:          ReasonMandatePrivilegeDowngraded,
					Reason:              msg,
					RecordedFingerprint: basis.Fingerprint,
					CurrentFingerprint:  currentFP,
				}, errcode.ErrGateBlocked.WithMsg(msg)
			}
		}
	}

	if basis.Fingerprint != "" && !ConstantTimeEqualHex(basis.Fingerprint, currentFP) {
		msg := fmt.Sprintf("route %q mandate fingerprint drifted (recorded=%s current=%s); silent resume refused", mandate.AgentName, basis.Fingerprint, currentFP)
		return MandateVerificationResult{
			OK:                  false,
			AgentName:           mandate.AgentName,
			ReasonCode:          ReasonMandateDrift,
			Reason:              msg,
			RecordedFingerprint: basis.Fingerprint,
			CurrentFingerprint:  currentFP,
		}, errcode.ErrFingerprintMismatch.WithMsg(msg)
	}

	return MandateVerificationResult{
		OK:                  true,
		AgentName:           mandate.AgentName,
		RecordedFingerprint: basis.Fingerprint,
		CurrentFingerprint:  currentFP,
	}, nil
}
