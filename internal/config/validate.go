package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

// Validate checks critical configuration invariants.
func (c *Config) Validate() error {
	switch c.Gate.Mode {
	case GateAuto, GateAutoLowRisk, GateAllManual:
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported gate.mode %q (expected AUTO, AUTO_LOW_RISK, or ALL_MANUAL)", c.Gate.Mode))
	}
	switch strings.ToLower(strings.TrimSpace(c.Executor.RenderMode)) {
	case "", "markdown", "compact":
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("executor.render_mode %q is invalid (expected markdown or compact)", c.Executor.RenderMode))
	}
	if err := c.validatePrimaryAndFallbackExecutors(); err != nil {
		return err
	}
	if len(c.Agents) == 0 {
		return errcode.ErrConfigInvalid.WithMsg("at least one agent must be configured under agents")
	}
	if _, ok := c.Agents[c.Roles.Default]; !ok {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("roles.default %q does not exist in agents", c.Roles.Default))
	}
	for name, agent := range c.Agents {
		switch strings.ToLower(strings.TrimSpace(agent.AdmissionMode)) {
		case "", AdmissionModeAuto, AdmissionModeObserve:
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("agents.%s.admission_mode %q is invalid (expected auto or observe)", name, agent.AdmissionMode))
		}
		for i, kw := range agent.MatchKeywords {
			if _, err := regexp.Compile(kw); err != nil {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("agents.%s.match_keywords[%d] invalid RE2 regex %q: %v", name, i, kw, err)).Wrap(err)
			}
		}
	}
	for pIdx, pm := range c.Plugins {
		for i, kw := range pm.MatchKeywords {
			if _, err := regexp.Compile(kw); err != nil {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("plugins[%d].match_keywords[%d] invalid RE2 regex %q: %v", pIdx, i, kw, err)).Wrap(err)
			}
		}
	}
	if err := c.validateAdmission(); err != nil {
		return err
	}
	if err := c.validateOutbox(); err != nil {
		return err
	}
	if err := c.validateRepos(); err != nil {
		return err
	}
	if c.Channels.Feishu != nil && c.Channels.Feishu.ContextWindowMessages < 0 {
		return errcode.ErrConfigInvalid.WithMsg("channels.feishu.context_window_messages must be >= 0")
	}
	if c.Channels.DingTalk != nil {
		if c.Channels.DingTalk.ContextWindowMessages < 0 {
			return errcode.ErrConfigInvalid.WithMsg("channels.dingtalk.context_window_messages must be >= 0")
		}
		if err := validatePositiveDuration("channels.dingtalk.max_command_age", c.Channels.DingTalk.MaxCommandAge); err != nil {
			return err
		}
		if err := validateOptionalStreamDuration("channels.dingtalk.stream_idle_timeout", c.Channels.DingTalk.StreamIdleTimeout); err != nil {
			return err
		}
		if err := validateOptionalStreamDuration("channels.dingtalk.stream_max_age", c.Channels.DingTalk.StreamMaxAge); err != nil {
			return err
		}
	}
	if c.Channels.DingTalkBroadcast != nil {
		if err := validatePositiveDuration("channels.dingtalk_broadcast.timeout", c.Channels.DingTalkBroadcast.Timeout); err != nil {
			return err
		}
	}
	if err := validatePositiveDuration("scheduler.radar_auto_resolve_interval", c.Scheduler.RadarAutoResolveInterval); err != nil {
		return err
	}
	if err := validatePositiveDuration("serve.drain_timeout", c.Serve.DrainTimeout); err != nil {
		return err
	}
	for i, raw := range c.Scheduler.SLAReminderIntervals {
		field := fmt.Sprintf("scheduler.sla_reminder_intervals[%d]", i)
		if strings.TrimSpace(raw) == "" {
			return errcode.ErrConfigInvalid.WithMsg(field + " must not be empty")
		}
		if err := validatePositiveDuration(field, raw); err != nil {
			return err
		}
	}
	if pubURL := strings.TrimSpace(c.Web.PublicURL); pubURL != "" {
		if err := validateHTTPBaseURL("web.public_url", c.Web.PublicURL); err != nil {
			return err
		}
	}
	for i, h := range c.Web.ExpectedHosts {
		if strings.Contains(h, "://") || strings.ContainsAny(h, "/?#@ \t\r\n") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("web.expected_hosts[%d] %q must be a host or host:port without URL scheme or path", i, h))
		}
	}
	for srcName, wh := range c.Web.Webhooks {
		switch strings.ToLower(strings.TrimSpace(wh.AdmissionMode)) {
		case "", AdmissionModeAuto, AdmissionModeObserve:
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("web.webhooks.%s.admission_mode %q is invalid (expected auto or observe)", srcName, wh.AdmissionMode))
		}
	}
	for nodeName, rn := range c.RemoteNodes {
		transport := rn.EffectiveTransport()
		if transport != RemoteNodeTransportNodeRPC && transport != RemoteNodeTransportSSHExec {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s.transport %q is invalid (expected %s or %s)", nodeName, rn.Transport, RemoteNodeTransportNodeRPC, RemoteNodeTransportSSHExec))
		}
		if strings.HasPrefix(strings.TrimSpace(rn.Host), "-") || strings.HasPrefix(strings.TrimSpace(rn.User), "-") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s host/user must not start with '-'", nodeName))
		}
		if strings.ContainsAny(rn.Host, " \t\r\n\x00") || strings.ContainsAny(rn.User, " \t\r\n\x00") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s host/user must not contain whitespace or control characters", nodeName))
		}
		if strings.HasPrefix(strings.TrimSpace(rn.ControlPath), "-") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s.control_path must not start with '-'", nodeName))
		}
		if strings.HasPrefix(strings.TrimSpace(rn.IdentityFile), "-") || strings.ContainsAny(rn.IdentityFile, "\r\n\x00") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s.identity_file is invalid", nodeName))
		}

		hasUnixSocket := strings.TrimSpace(rn.UnixSocket) != ""
		if hasUnixSocket && (strings.HasPrefix(strings.TrimSpace(rn.UnixSocket), "-") || strings.ContainsAny(rn.UnixSocket, "\x00\r\n")) {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s.unix_socket must be a valid local socket path", nodeName))
		}
		if transport == RemoteNodeTransportSSHExec {
			if strings.TrimSpace(rn.Host) == "" && len(rn.Command) == 0 {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s with transport=%s requires host (or local command for testing)", nodeName, RemoteNodeTransportSSHExec))
			}
			if hasUnixSocket {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s with transport=%s cannot use unix_socket", nodeName, RemoteNodeTransportSSHExec))
			}
			validCmds := 0
			for i, cmdName := range rn.AllowedCommands {
				trimmed := strings.TrimSpace(cmdName)
				if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, " \t\r\n\x00") {
					return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s.allowed_commands[%d] %q is invalid", nodeName, i, cmdName))
				}
				validCmds++
			}
			if validCmds == 0 {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s with transport=%s requires at least one entry in allowed_commands", nodeName, RemoteNodeTransportSSHExec))
			}
			continue
		}

		hasRoots := strings.TrimSpace(rn.AllowedRoot) != "" || rn.HasDualRoots()
		if !hasRoots && len(rn.Command) == 0 && !hasUnixSocket {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("remote_nodes.%s requires allowed_root, allowed_repo_roots/allowed_worktree_roots, or unix_socket", nodeName))
		}
	}
	if err := c.validateExecutors(); err != nil {
		return err
	}
	if err := c.validateStore(); err != nil {
		return err
	}
	if err := c.validateNotifications(); err != nil {
		return err
	}
	return c.validateKnowledge()
}

func validateHTTPBaseURL(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q must be a valid http:// or https:// URL", field, raw))
	}
	return nil
}

func (c *Config) validatePrimaryAndFallbackExecutors() error {
	if err := validatePositiveDuration("executor.timeout", c.Executor.Timeout); err != nil {
		return err
	}
	if c.Executor.FailureThreshold < 0 {
		return errcode.ErrConfigInvalid.WithMsg("executor.failure_threshold must be >= 0")
	}
	if err := validateOptionalStreamDuration("executor.cooldown", c.Executor.Cooldown); err != nil {
		return err
	}
	if c.Executor.Cooldown != "" && !isDisabledDurationToken(strings.ToLower(strings.TrimSpace(c.Executor.Cooldown))) {
		if err := validatePositiveDuration("executor.cooldown", c.Executor.Cooldown); err != nil {
			return err
		}
	}
	if envName := strings.TrimSpace(c.Executor.APIKeyEnv); envName != "" && strings.ContainsAny(envName, " \t\r\n=") {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("executor.api_key_env %q must be a valid environment variable name", c.Executor.APIKeyEnv))
	}
	if nodeHost := strings.TrimSpace(c.Executor.NodeHost); nodeHost != "" {
		if _, ok := c.RemoteNodes[nodeHost]; !ok {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("executor.node_host %q does not exist in remote_nodes", nodeHost))
		}
	}
	if base := strings.TrimSpace(c.Executor.BaseURL); base != "" && !strings.HasPrefix(base, "${") {
		if err := validateHTTPBaseURL("executor.base_url", c.Executor.BaseURL); err != nil {
			return err
		}
	}
	for i, fb := range c.Executor.Fallbacks {
		prefix := fmt.Sprintf("executor.fallbacks[%d]", i)
		if strings.TrimSpace(fb.Model) == "" && strings.TrimSpace(fb.BaseURL) == "" {
			return errcode.ErrConfigInvalid.WithMsg(prefix + " requires at least model or base_url")
		}
		if base := strings.TrimSpace(fb.BaseURL); base != "" && !strings.HasPrefix(base, "${") {
			if err := validateHTTPBaseURL(prefix+".base_url", fb.BaseURL); err != nil {
				return err
			}
		}
		if envName := strings.TrimSpace(fb.APIKeyEnv); envName != "" && strings.ContainsAny(envName, " \t\r\n=") {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s.api_key_env %q must be a valid environment variable name", prefix, fb.APIKeyEnv))
		}
		if err := validatePositiveDuration(prefix+".timeout", fb.Timeout); err != nil {
			return err
		}
		if fb.FailureThreshold < 0 {
			return errcode.ErrConfigInvalid.WithMsg(prefix + ".failure_threshold must be >= 0")
		}
		if err := validateOptionalStreamDuration(prefix+".cooldown", fb.Cooldown); err != nil {
			return err
		}
		if fb.Cooldown != "" && !isDisabledDurationToken(strings.ToLower(strings.TrimSpace(fb.Cooldown))) {
			if err := validatePositiveDuration(prefix+".cooldown", fb.Cooldown); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Config) validateExecutors() error {
	if c.Executors.ACP == nil {
		return nil
	}
	if err := validatePositiveDuration("executors.acp.timeout", c.Executors.ACP.Timeout); err != nil {
		return err
	}
	if err := validatePositiveDuration("executors.acp.session_ttl", c.Executors.ACP.SessionTTL); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(c.Executors.ACP.ApprovalMode)) {
	case "", "auto", "read_only", "read-only", "deny_all", "deny-all", "deny", "interactive", "always-ask", "write":
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("executors.acp.approval_mode %q is invalid", c.Executors.ACP.ApprovalMode))
	}
	return nil
}

var reSQLIdent = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func (c *Config) validateStore() error {
	switch strings.ToLower(strings.TrimSpace(c.Store.Driver)) {
	case "", StoreDriverSQLite, StoreDriverPostgres:
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unsupported store.driver %q (expected sqlite or postgres)", c.Store.Driver))
	}
	if c.Store.MaxOpenConns < 0 {
		return errcode.ErrConfigInvalid.WithMsg("store.max_open_conns must be >= 0")
	}
	if c.Store.MaxIdleConns < 0 {
		return errcode.ErrConfigInvalid.WithMsg("store.max_idle_conns must be >= 0")
	}
	if ch := strings.TrimSpace(c.Store.NotifyChannel); ch != "" && !reSQLIdent.MatchString(ch) {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("store.notify_channel %q must be a valid SQL identifier", ch))
	}
	return nil
}

func (c *Config) validateNotifications() error {
	qh := c.Notifications.QuietHours
	startStr := strings.TrimSpace(qh.Start)
	endStr := strings.TrimSpace(qh.End)

	var (
		startH, startM int
		endH, endM     int
		hasStart       bool
		hasEnd         bool
	)
	if startStr != "" {
		h, m, ok := ParseClockHHMM(startStr)
		if !ok {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.quiet_hours.start %q must be in 24-hour HH:MM format (00:00..23:59)", qh.Start))
		}
		startH, startM, hasStart = h, m, true
	}
	if endStr != "" {
		h, m, ok := ParseClockHHMM(endStr)
		if !ok {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.quiet_hours.end %q must be in 24-hour HH:MM format (00:00..23:59)", qh.End))
		}
		endH, endM, hasEnd = h, m, true
	}
	if qh.Enabled {
		if !hasStart {
			return errcode.ErrConfigInvalid.WithMsg("notifications.quiet_hours.start is required when notifications.quiet_hours.enabled is true")
		}
		if !hasEnd {
			return errcode.ErrConfigInvalid.WithMsg("notifications.quiet_hours.end is required when notifications.quiet_hours.enabled is true")
		}
		if startH == endH && startM == endM {
			return errcode.ErrConfigInvalid.WithMsg("notifications.quiet_hours.start and end must not be equal")
		}
	}
	if tz := strings.TrimSpace(qh.Timezone); tz != "" {
		if _, err := LoadNotificationLocation(tz); err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.quiet_hours.timezone %q is invalid: %v", qh.Timezone, err)).Wrap(err)
		}
	}

	vd := c.Notifications.ValueDigest
	switch strings.ToLower(strings.TrimSpace(vd.Schedule)) {
	case "", ValueDigestScheduleDaily, ValueDigestScheduleWeekly:
	default:
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.value_digest.schedule %q is invalid (expected daily or weekly)", vd.Schedule))
	}
	if vd.Hour != nil && (*vd.Hour < 0 || *vd.Hour > 23) {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.value_digest.hour %d must be between 0 and 23", *vd.Hour))
	}
	if wd := strings.TrimSpace(vd.Weekday); wd != "" {
		if _, ok := ParseWeekday(wd); !ok {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.value_digest.weekday %q is invalid (expected sunday..saturday)", vd.Weekday))
		}
	}
	if tz := strings.TrimSpace(vd.Timezone); tz != "" {
		if _, err := LoadNotificationLocation(tz); err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("notifications.value_digest.timezone %q is invalid: %v", vd.Timezone, err)).Wrap(err)
		}
	}
	return nil
}

func (c *Config) validateAdmission() error {
	if c.Admission.MinLength != nil && *c.Admission.MinLength < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.min_length must be >= 0")
	}
	if c.Admission.MaxInlineChars < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.max_inline_chars must be >= 0")
	}
	if sw := strings.ToLower(strings.TrimSpace(c.Admission.StormWindow)); sw != "" && !isDisabledDurationToken(sw) {
		if _, err := time.ParseDuration(sw); err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.storm_window invalid duration %q: %v", c.Admission.StormWindow, err)).Wrap(err)
		}
	}
	if tw := strings.ToLower(strings.TrimSpace(c.Admission.ThreadBatchWindow)); tw != "" && !isDisabledDurationToken(tw) {
		d, err := time.ParseDuration(tw)
		if err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.thread_batch_window invalid duration %q: %v", c.Admission.ThreadBatchWindow, err)).Wrap(err)
		}
		if d < 0 {
			return errcode.ErrConfigInvalid.WithMsg("admission.thread_batch_window must be >= 0")
		}
	}
	if c.Admission.ThreadBatchMaxMessages < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.thread_batch_max_messages must be >= 0")
	}
	if c.Admission.WorkWorkers < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.work_workers must be >= 0")
	}
	for i, pat := range c.Admission.IgnorePatterns {
		if _, err := regexp.Compile(pat); err != nil {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.ignore_patterns[%d] invalid RE2 regex %q: %v", i, pat, err)).Wrap(err)
		}
	}
	if _, ok := NormalizeClassifierProtocol(c.Admission.Classifier.Protocol); !ok {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.classifier.protocol %q is unsupported (use auto, openai-completions, openai-responses, or anthropic-messages)", c.Admission.Classifier.Protocol))
	}
	if err := validatePositiveDuration("admission.classifier.timeout", c.Admission.Classifier.Timeout); err != nil {
		return err
	}
	if err := validateOptionalStreamDuration("admission.classifier.cache_ttl", c.Admission.Classifier.CacheTTL); err != nil {
		return err
	}
	if c.Admission.Classifier.CacheSize < 0 {
		return errcode.ErrConfigInvalid.WithMsg("admission.classifier.cache_size must be >= 0")
	}
	if c.Admission.Classifier.ConfidenceThreshold < 0 || c.Admission.Classifier.ConfidenceThreshold > 1 {
		return errcode.ErrConfigInvalid.WithMsg("admission.classifier.confidence_threshold must be between 0 and 1")
	}
	effVis := c.Vision
	if !effVis.Enabled && c.Admission.Vision != nil {
		effVis = *c.Admission.Vision
	}
	if effVis.MaxImages < 0 {
		return errcode.ErrConfigInvalid.WithMsg("vision.max_images must be >= 0")
	}
	if effVis.MaxImageBytes < 0 {
		return errcode.ErrConfigInvalid.WithMsg("vision.max_image_bytes must be >= 0")
	}
	return validatePositiveDuration("vision.timeout", effVis.Timeout)
}

func (c *Config) validateOutbox() error {
	if err := validatePositiveDuration("outbox.dedup_ttl", c.Outbox.DedupTTL); err != nil {
		return err
	}
	if err := validatePositiveDuration("outbox.deferred_ttl", c.Outbox.DeferredTTL); err != nil {
		return err
	}
	if c.Outbox.DeferredMaxItems < 0 {
		return errcode.ErrConfigInvalid.WithMsg("outbox.deferred_max_items must be >= 0")
	}
	if c.Outbox.RetentionDays < 0 {
		return errcode.ErrConfigInvalid.WithMsg("outbox.retention_days must be >= 0")
	}
	return nil
}

func (c *Config) validateRepos() error {
	for name, repo := range c.Repos {
		forge := strings.ToLower(strings.TrimSpace(repo.Forge))
		switch forge {
		case "", ForgeGitHub, ForgeGitCode, ForgeGitLab:
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.forge %q is unsupported (expected github, gitcode, or gitlab)", name, repo.Forge))
		}
		allowedSet := make(map[string]struct{}, len(repo.AllowedBases))
		for _, rawBase := range repo.AllowedBases {
			b := strings.TrimSpace(rawBase)
			if !isValidRepoBranchName(b) {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.allowed_bases contains invalid branch name %q", name, rawBase))
			}
			allowedSet[b] = struct{}{}
		}
		if def := strings.TrimSpace(repo.DefaultBranch); def != "" && len(allowedSet) > 0 {
			if _, ok := allowedSet[def]; !ok {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.default_branch %q must be included in allowed_bases", name, repo.DefaultBranch))
			}
		}
		seenCtx := make(map[string]string, len(repo.ContextRules))
		for _, rule := range repo.ContextRules {
			ctxKey := strings.TrimSpace(rule.Context)
			base := strings.TrimSpace(rule.Base)
			if ctxKey == "" {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules contains empty context", name))
			}
			if !isValidRepoBranchName(base) {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules[%q] has invalid base branch %q", name, ctxKey, rule.Base))
			}
			if len(allowedSet) > 0 {
				if _, ok := allowedSet[base]; !ok {
					return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules[%q] base %q must be included in allowed_bases", name, ctxKey, base))
				}
			}
			if prev, dup := seenCtx[ctxKey]; dup && prev != base {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("repos.%s.context_rules has conflicting bases for context %q", name, ctxKey))
			}
			seenCtx[ctxKey] = base
		}
	}
	return nil
}

var repoBranchNamePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,200}$`)

func isValidRepoBranchName(name string) bool {
	if name == "" ||
		strings.Contains(name, "..") ||
		strings.Contains(name, "//") ||
		strings.Contains(name, "@{") ||
		strings.HasPrefix(name, "/") ||
		strings.HasPrefix(name, "-") ||
		strings.HasPrefix(name, ".") ||
		strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, ".lock") {
		return false
	}
	return repoBranchNamePattern.MatchString(name)
}

func (c *Config) validateKnowledge() error {
	if c.Knowledge.Inject.TopK < 0 {
		return errcode.ErrConfigInvalid.WithMsg("knowledge.inject.top_k must be >= 0")
	}
	if c.Knowledge.Inject.MaxChars < 0 {
		return errcode.ErrConfigInvalid.WithMsg("knowledge.inject.max_chars must be >= 0")
	}
	if err := validatePositiveDuration("knowledge.embedding.timeout", c.Knowledge.Embedding.Timeout); err != nil {
		return err
	}
	if c.Knowledge.Enabled && len(c.Knowledge.Vaults) == 0 {
		return errcode.ErrConfigInvalid.WithMsg("knowledge.vaults must define at least one vault when knowledge.enabled is true")
	}
	seenIDs := make(map[string]struct{}, len(c.Knowledge.Vaults))
	for i, v := range c.Knowledge.Vaults {
		id := strings.TrimSpace(v.ID)
		if id == "" {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].id must not be empty", i))
		}
		if _, dup := seenIDs[id]; dup {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].id %q is duplicated", i, id))
		}
		seenIDs[id] = struct{}{}

		mode := strings.ToLower(strings.TrimSpace(v.Mode))
		switch mode {
		case VaultModeLocal:
			if c.Knowledge.Enabled && strings.TrimSpace(v.RootPath) == "" {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].root_path must not be empty for local mode", i))
			}
		case VaultModeGit:
			if c.Knowledge.Enabled && strings.TrimSpace(v.GitRemoteURL) == "" {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].git_remote_url must not be empty for git mode", i))
			}
			ws := strings.ToLower(strings.TrimSpace(v.GitWriteStrategy))
			switch ws {
			case "", GitWritePRBranch, GitWriteDirectPush, GitWriteReadonly:
			default:
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].git_write_strategy %q is invalid (expected pr_branch, direct_push, or readonly)", i, v.GitWriteStrategy))
			}
		default:
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("knowledge.vaults[%d].mode %q is invalid (expected local or git)", i, v.Mode))
		}
	}
	return nil
}

func validatePositiveDuration(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q is not a valid duration: %v", field, raw, err)).Wrap(err)
	}
	if d <= 0 {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q must be > 0", field, raw))
	}
	return nil
}

func validateOptionalStreamDuration(field, raw string) error {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || isDisabledDurationToken(s) {
		return nil
	}
	if _, err := time.ParseDuration(s); err != nil {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("%s %q is not a valid duration: %v", field, raw, err)).Wrap(err)
	}
	return nil
}

// ValidateAgentSoulFragments checks all configured workspace agent SOUL.md files for invalid, missing,
// or symlinked {{fragment:<name>}} directives and returns human-readable error descriptions.
func (c *Config) ValidateAgentSoulFragments() []string {
	if c == nil || len(c.Agents) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Agents))
	for name := range c.Agents {
		names = append(names, name)
	}
	sort.Strings(names)

	var problems []string
	for _, name := range names {
		ag := c.Agents[name]
		if strings.TrimSpace(ag.SoulFile) == "" {
			continue
		}
		b, err := os.ReadFile(ag.SoulFile) // #nosec G304 -- workspace-scoped agent persona file
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(b))
		if s == "" || !strings.Contains(s, "{{fragment:") {
			continue
		}
		var fragDirs []string
		if strings.TrimSpace(c.WorkspaceRoot) != "" {
			fragDirs = append(fragDirs, filepath.Join(c.WorkspaceRoot, "agents", "fragments"))
		} else {
			fragDirs = append(fragDirs, filepath.Join(filepath.Dir(filepath.Dir(ag.SoulFile)), "fragments"))
		}
		if _, expErr := ExpandPromptFragments(s, fragDirs...); expErr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, expErr))
		}
	}
	return problems
}
