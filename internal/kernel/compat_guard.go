package kernel

import (
	"context"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Re-exported constants from internal/kernel/guard for backward compatibility.
const (
	// IntentTriage identifies the Stage-2 triage intent classification.
	IntentTriage = guard.IntentTriage
	// IntentCodeFix identifies the Stage-2 code_fix intent classification.
	IntentCodeFix = guard.IntentCodeFix
	// IntentDecision identifies the Stage-2 decision intent classification.
	IntentDecision = guard.IntentDecision

	// MetaTrustedControlPlane marks an internal authenticated control-plane action (Web/CLI)
	// when paired with an unforgeable trustedControlPlaneKey in context.Context.
	MetaTrustedControlPlane = guard.MetaTrustedControlPlane

	// ReasonCodeFixUnauthorizedDowngraded indicates an unauthorized code_fix request was downgraded to triage.
	ReasonCodeFixUnauthorizedDowngraded = guard.ReasonCodeFixUnauthorizedDowngraded
	// ReasonCodeFixAuthorized indicates a code_fix request passed actor authorization.
	ReasonCodeFixAuthorized = guard.ReasonCodeFixAuthorized

	// ReasonOpsProdForbidden indicates an automated ops mutation targeted production and was blocked.
	ReasonOpsProdForbidden = guard.ReasonOpsProdForbidden
	// ReasonOpsEnvNotAllowlist indicates an ops mutation targeted an environment outside allowed_ops_envs.
	ReasonOpsEnvNotAllowlist = guard.ReasonOpsEnvNotAllowlist
	// ReasonAutoReplyDisabled indicates automatic reply is disabled by route or metadata policy.
	ReasonAutoReplyDisabled = guard.ReasonAutoReplyDisabled
	// ReasonAutoReplyObserve indicates the target route is in observe admission mode.
	ReasonAutoReplyObserve = guard.ReasonAutoReplyObserve
	// ReasonAutoReplyPaused indicates the workspace gate is currently paused.
	ReasonAutoReplyPaused = guard.ReasonAutoReplyPaused
	// ReasonAutoReplyDecision indicates decision intent requires manual owner review.
	ReasonAutoReplyDecision = guard.ReasonAutoReplyDecision
	// ReasonMandateMissingRoute indicates the target route name is empty during mandate verification.
	ReasonMandateMissingRoute = guard.ReasonMandateMissingRoute
	// ReasonMandateRouteMissing indicates the target route is missing or disabled in live config.
	ReasonMandateRouteMissing = guard.ReasonMandateRouteMissing
	// ReasonMandatePaused indicates the workspace is paused during pre-send mandate verification.
	ReasonMandatePaused = guard.ReasonMandatePaused
	// ReasonMandateObserveOnly indicates the route switched out of auto admission mode.
	ReasonMandateObserveOnly = guard.ReasonMandateObserveOnly
	// ReasonMandateAutoReplyOff indicates route auto_reply is disabled during mandate verification.
	ReasonMandateAutoReplyOff = guard.ReasonMandateAutoReplyOff
	// ReasonMandateDrift indicates the live route mandate fingerprint drifted from the recorded one.
	ReasonMandateDrift = guard.ReasonMandateDrift

	// StopBoundaryDraftMR restricts code_fix execution to producing a draft merge/pull request.
	StopBoundaryDraftMR = guard.StopBoundaryDraftMR
	// StopBoundaryReadOnly restricts execution to read-only inspection.
	StopBoundaryReadOnly = guard.StopBoundaryReadOnly

	// MetaKeyStopBoundary stores the effective execution stop boundary in dispatch metadata.
	MetaKeyStopBoundary = guard.MetaKeyStopBoundary
	// MetaKeyAutoFixStopBoundary stores the auto-fix stop boundary in dispatch metadata.
	MetaKeyAutoFixStopBoundary = guard.MetaKeyAutoFixStopBoundary
	// MetaKeyCodeFixDowngraded indicates whether a code_fix request was downgraded to triage.
	MetaKeyCodeFixDowngraded = guard.MetaKeyCodeFixDowngraded
	// MetaKeyCodeFixPolicyReason records the code_fix policy decision reason code.
	MetaKeyCodeFixPolicyReason = guard.MetaKeyCodeFixPolicyReason
	// MetaKeyReadOnly marks dispatch metadata as read-only.
	MetaKeyReadOnly = guard.MetaKeyReadOnly
	// MetaKeyAutoReply records whether automatic outbound reply is allowed.
	MetaKeyAutoReply = guard.MetaKeyAutoReply
	// MetaKeyMandateFingerprint stores the computed route mandate fingerprint.
	MetaKeyMandateFingerprint = guard.MetaKeyMandateFingerprint

	controlChannelCLI  = guard.ControlChannelCLI
	controlChannelWeb  = guard.ControlChannelWeb
	metaFlagTrue       = guard.MetaFlagTrue
	metaFlagFalse      = guard.MetaFlagFalse
	metaVisionOCRText  = guard.MetaVisionOCRText
	defaultReplyPrefix = guard.DefaultReplyPrefix
	toolServerTask     = guard.ToolServerTask
	compactFenceOpen   = guard.CompactFenceOpen
	compactFenceClose  = guard.CompactFenceClose
)

// CommandGuardManager generates and maintains declarative POSIX shell PATH shims in a
// managed worker-bin directory and mints single-use kernel Outbox authorization tokens.
type CommandGuardManager = guard.CommandGuardManager

// CodeFixPolicyDecision captures the deterministic authorization result for a code_fix request.
type CodeFixPolicyDecision = guard.CodeFixPolicyDecision

// OpsGuardDecision captures the deterministic environment check result for an ops/deploy request.
type OpsGuardDecision = guard.OpsGuardDecision

// AutoReplyPolicyDecision summarizes whether automatic outbound reply is allowed for a route.
type AutoReplyPolicyDecision = guard.AutoReplyPolicyDecision

// RouteMandate captures the structural authorization policy snapshot for a route at ingress/draft creation.
type RouteMandate = guard.RouteMandate

// MandateVerificationResult holds the outcome of pre-send Mandate fingerprint re-verification.
type MandateVerificationResult = guard.MandateVerificationResult

// SLAThresholdAlert represents a single once-per-threshold SLA escalation alert for an external task.
type SLAThresholdAlert = guard.SLAThresholdAlert

// SLAEvalResult summarizes one SLA evaluation pass across long-running external tasks.
type SLAEvalResult = guard.SLAEvalResult

// SLAEvaluator evaluates long-running external tasks against configured SLA reminder thresholds
// (defaulting to 8m and 30m) and guarantees idempotent once-per-threshold delivery.
type SLAEvaluator = guard.SLAEvaluator

// PromptPayload cleanly separates untrusted external input from trusted execution instructions.
type PromptPayload = guard.PromptPayload

// WithOutboxCommandAuthorization marks ctx as explicitly authorized by the kernel Outbox
// to mint a one-time command-guard authorization token for guarded CLI side effects.
func WithOutboxCommandAuthorization(ctx context.Context) context.Context {
	return guard.WithOutboxCommandAuthorization(ctx)
}

// IsOutboxCommandAuthorized reports whether ctx carries kernel Outbox command authorization.
func IsOutboxCommandAuthorized(ctx context.Context) bool {
	return guard.IsOutboxCommandAuthorized(ctx)
}

// NewCommandGuardManager constructs a CommandGuardManager for workerBinDir and tokenDir.
// Empty tokenDir defaults to a sibling "worker-tokens" directory next to workerBinDir.
func NewCommandGuardManager(workerBinDir, tokenDir string, configured []config.CommandGuardConfig) (*CommandGuardManager, error) {
	return guard.NewCommandGuardManager(workerBinDir, tokenDir, configured)
}

// EvaluateCommandArgs evaluates args for binary against guards in Go, mirroring the
// enforcement logic of the generated POSIX shell shims.
func EvaluateCommandArgs(guards []config.CommandGuardConfig, binary string, args []string, hasValidToken bool) (allowed bool, exitCode int, reason string) {
	return guard.EvaluateCommandArgs(guards, binary, args, hasValidToken)
}

// DetectCodeFixRequest reports whether an event explicitly requests code modification or MR/PR creation.
func DetectCodeFixRequest(utterance string, meta map[string]string) bool {
	return guard.DetectCodeFixRequest(utterance, meta)
}

// EvaluateCodeFixPolicy enforces per-route code_fix_allowlist and configured owner IDs.
func EvaluateCodeFixPolicy(
	ev sdk.Event,
	agentName string,
	agentCfg config.AgentConfig,
	ownerIDs []string,
	requestedIntent string,
) CodeFixPolicyDecision {
	return guard.EvaluateCodeFixPolicy(ev, agentName, agentCfg, ownerIDs, requestedIntent)
}

// IsOpsMutationRequest reports whether utterance or metadata represents an automated ops/deploy mutation.
func IsOpsMutationRequest(utterance string, meta map[string]string) bool {
	return guard.IsOpsMutationRequest(utterance, meta)
}

// ExtractOpsEnvFromEvent extracts the requested target environment from explicit parameter,
// event metadata, or ops mutation text.
func ExtractOpsEnvFromEvent(ev sdk.Event, requestedEnv string) string {
	return guard.ExtractOpsEnvFromEvent(ev, requestedEnv)
}

// EvaluateOpsEnvGuard deterministically enforces allowed_ops_envs (defaulting to ["dev", "test", "uat"])
// and unconditionally rejects prod/production automated ops mutations.
func EvaluateOpsEnvGuard(cfg *config.Config, agentName string, ev sdk.Event, requestedEnv string) OpsGuardDecision {
	return guard.EvaluateOpsEnvGuard(cfg, agentName, ev, requestedEnv)
}

// EvaluateAutoReplyPolicy evaluates per-route AgentConfig.AutoReply along with admission_mode,
// workspace pause state, and decision/manual intent flags.
func EvaluateAutoReplyPolicy(
	cfg *config.Config,
	agentName string,
	gate store.GateState,
	meta map[string]string,
) AutoReplyPolicyDecision {
	return guard.EvaluateAutoReplyPolicy(cfg, agentName, gate, meta)
}

// BuildRouteMandate constructs a normalized RouteMandate snapshot from live Config and GateState.
func BuildRouteMandate(cfg *config.Config, agentName string, gate store.GateState) (RouteMandate, bool) {
	return guard.BuildRouteMandate(cfg, agentName, gate)
}

// ComputeRouteMandateFingerprint computes a deterministic 32-char lowercase hex SHA-256 digest
// over the canonical structural fields of RouteMandate.
func ComputeRouteMandateFingerprint(m RouteMandate) string {
	return guard.ComputeRouteMandateFingerprint(m)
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
	return guard.RevalidatePreSendMandate(cfg, agentName, gate, recordedFingerprint, requireAutoReply)
}

// NewSLAEvaluator constructs an SLAEvaluator backed by optional persistent AlertCooldownStore
// plus an in-memory once-per-threshold guard.
func NewSLAEvaluator(cfg *config.Config, cooldowns store.AlertCooldownStore) *SLAEvaluator {
	return guard.NewSLAEvaluator(cfg, cooldowns)
}

// SplitQuotedUtterance separates the user's new utterance from any quoted reply context
// carried in ev.Metadata["quoted_text"] or leading Markdown `> ` quote lines.
func SplitQuotedUtterance(ev sdk.Event) (utterance, quoted string) {
	return guard.SplitQuotedUtterance(ev)
}

// WithDeferredReplay marks ctx as originating from DeferredReplayerJob so in-flight
// dedup collisions return ErrEventInFlight instead of a silent "duplicate" status.
func WithDeferredReplay(ctx context.Context) context.Context {
	return guard.WithDeferredReplay(ctx)
}

func nonEmpty(v, fallback string) string {
	return guard.NonEmpty(v, fallback)
}

func truncateRunes(s string, maxLen int) string {
	return guard.TruncateRunes(s, maxLen)
}

func constantTimeEqualHex(a, b string) bool {
	return guard.ConstantTimeEqualHex(a, b)
}

func isGroupEvent(ev sdk.Event) bool {
	return guard.IsGroupEvent(ev)
}

func extractEventThreadTitle(ev sdk.Event) string {
	return guard.ExtractEventThreadTitle(ev)
}

func isTerminalStage2TaskStatus(status string) bool {
	return guard.IsTerminalStage2TaskStatus(status)
}

func hasConfiguredOwnerIDs(ids []string) bool {
	return guard.HasConfiguredOwnerIDs(ids)
}

func isDeferredReplayContext(ctx context.Context) bool {
	return guard.IsDeferredReplayContext(ctx)
}

func lookupAgentConfigCaseInsensitive(agents map[string]config.AgentConfig, name string) (config.AgentConfig, bool) {
	return guard.LookupAgentConfigCaseInsensitive(agents, name)
}

func lookupAgentConfigNamedCaseInsensitive(agents map[string]config.AgentConfig, name string) (string, config.AgentConfig, bool) {
	return guard.LookupAgentConfigNamedCaseInsensitive(agents, name)
}

func parseTaskCreatedAt(raw string) (time.Time, error) {
	return guard.ParseTaskCreatedAt(raw)
}

func isActorAllowedForCodeFix(ev sdk.Event, allowlist, ownerIDs []string) bool {
	return guard.IsActorAllowedForCodeFix(ev, allowlist, ownerIDs)
}
