// Package sdk defines the public, stable, non-invasive plugin contracts and
// compile-time extension registry for XTwin.
package sdk

import (
	"strings"
	"time"
)

// HealthState classifies the operational state of a component or plugin.
type HealthState string

// Supported health state levels.
const (
	HealthHealthy HealthState = "healthy"
	HealthWarning HealthState = "warning"
	HealthDanger  HealthState = "danger"
	HealthUnknown HealthState = "unknown"
)

// Shared channel event and outbound message metadata keys.
const (
	MetaKeyReplyTo          = "reply_to"
	MetaKeyRootMessageID    = "root_message_id"
	MetaKeySourceURL        = "source_url"
	MetaKeyChatType         = "chat_type"
	MetaKeyBotAddressed     = "bot_addressed"
	MetaKeyQuotedText       = "quoted_text"
	MetaKeyThreadName       = "thread_name"
	MetaKeyMentionedNames   = "mentioned_names"
	MetaKeyContextWindow    = "context_window"
	MetaKeyMessageID        = "message_id"
	MetaKeyInstructionsHash = "instructions_hash"
	MetaKeyMainCheckout     = "main_checkout"
	MetaKeyTaskID           = "task_id"
	MetaKeyExternalID       = "external_id"
	MetaKeySourceKind       = "source_kind"
	MetaKeySourceChatID     = "source_chat_id"
	MetaKeyActorID          = "actor_id"
	MetaKeyIdempotencyKey   = "idempotency_key"

	// Approval-card and menu interaction contract keys shared by the kernel, CLI, web confirm page, and IM adapters.
	MetaKeyApprovalID           = "approval_id"
	MetaKeyCallbackToken        = "callback_token"
	MetaKeySelectedOption       = "selected_option"
	MetaKeySelectedOptionIndex  = "selected_option_index"
	MetaKeyConfirmURL           = "confirm_url"
	MetaKeyMenuIntentID         = "menu_intent_id"
	MetaKeyIntentID             = "intent_id"
	MetaKeyMenuButtonsJSON      = "menu_buttons_json"
	MetaKeyExistingMessageID    = "existing_message_id"
	MetaKeyMentionCount         = "mention_count"
	MetaKeyEditedDraftReply     = "edited_draft_reply"
	MetaKeyContextValue         = "context_value"
	MetaKeyRiskLevel            = "risk_level"
	MetaKeyAllowSimilarEligible = "allow_similar_eligible"
	MetaKeyToolName             = "tool_name"
	MetaKeyAllowRuleID          = "allow_rule_id"

	// Async orchestration metadata and tracker sync contract keys.
	MetaKeyOrchestratorTarget          = "orchestrator_target"
	MetaKeyOrchestratorTargetPrefix    = "orchestrator_target_"
	MetaKeyHandoffTarget               = "handoff_target"
	EventKindTrackerReport             = "tracker_report"
	EventKindTrackerStatus             = "tracker_status"
	TrackerSyncFieldNoWake             = "no_wake"
	ApprovalOptionSendReply            = "📤 发送"
	ApprovalOptionAckClose             = "✅ 确认结单"
	ApprovalOptionHandoffFix           = "🛠️ 转交修复"
	MetaKeyHasExternalReplyTarget      = "has_external_reply_target"
	MetaKeyDeliveryTarget              = "delivery_target"
	MetaKeyHandback                    = "handback"
	MetaKeyHandbackReason              = "handback_reason"
	MetaKeyHandbackReleaseSubscription = "handback_release_subscription"

	// Executor and remote-node telemetry metadata keys.
	MetaKeyToolsUsed      = "tools_used"
	MetaKeyToolCallsCount = "tool_calls_count"
	MetaKeySessionRotated = "session_rotated"
	MetaKeyRemoteNode     = "remote_node"

	ChatTypeGroup  = "group"
	ChatTypeDirect = "direct"
)

// Canonical event source kinds carried in approval and radar payloads.
const (
	SourceKindIMGroup        = "im_group"
	SourceKindIMDirect       = "im_direct"
	SourceKindTrackerReport  = "tracker_report"
	SourceKindDocComment     = "doc_comment"
	SourceKindCommentMention = "comment_mention"
)

// Canonical human-in-the-loop approval kinds shared across channels, kernel, store, and CLI.
const (
	ApprovalKindTaskDispatch = "task_dispatch"
	ApprovalKindDraftReply   = "draft_reply"
	ApprovalKindKBPromote    = "kb_promote"
	ApprovalKindKBGraduate   = "kb_graduate"
	ApprovalKindToolApproval = "tool_approval"
	ApprovalKindDecisionGate = "decision_gate"
)

// HealthReport is the unified health check card emitted by core checks and plugins.
type HealthReport struct {
	Name       string      `json:"name"`
	Kind       string      `json:"kind"`
	State      HealthState `json:"state"`
	Detail     string      `json:"detail"`
	ActionHint string      `json:"action_hint,omitempty"`
}

// Canonical event attachment kinds and fallback placeholders.
const (
	AttachmentKindImage        = "image"
	AttachmentKindFile         = "file"
	PlaceholderImageAttachment = "[image attachment]"
)

// AttachmentRef describes an inbound media or file attachment carried on an Event.
type AttachmentRef struct {
	Kind      string `json:"kind"` // image | file
	FileID    string `json:"file_id,omitempty"`
	URL       string `json:"url,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`
	Name      string `json:"name,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// Event is the unified incoming message or trigger envelope entering the microkernel.
type Event struct {
	ID               string            `json:"id"`
	RequestID        string            `json:"request_id"`
	Channel          string            `json:"channel"`
	ActorID          string            `json:"actor_id"`
	ActorName        string            `json:"actor_name,omitempty"`
	ThreadID         string            `json:"thread_id,omitempty"`
	Kind             string            `json:"kind"` // message | card | comment | trigger | cli
	Text             string            `json:"text"`
	UntrustedPayload string            `json:"untrusted_payload,omitempty"`
	Attachments      []AttachmentRef   `json:"attachments,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	Timestamp        time.Time         `json:"timestamp"`
}

// ToolDefinition describes one callable tool exposed by an MCP server or built-in provider.
type ToolDefinition struct {
	Server        string         `json:"server"`
	Name          string         `json:"name"`
	QualifiedName string         `json:"qualified_name"`
	Description   string         `json:"description,omitempty"`
	InputSchema   map[string]any `json:"input_schema,omitempty"`
}

// ToolCallResult is the normalized result returned from invoking a tool.
type ToolCallResult struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

// DispatchRequest is the sanitized, policy-checked work unit passed to an Executor.
type DispatchRequest struct {
	RequestID        string            `json:"request_id"`
	AgentName        string            `json:"agent_name"`
	Channel          string            `json:"channel,omitempty"`
	ThreadID         string            `json:"thread_id,omitempty"`
	CWD              string            `json:"cwd,omitempty"`
	Model            string            `json:"model,omitempty"`
	ToolsAllowlist   []string          `json:"tools_allowlist,omitempty"`
	SystemPrompt     string            `json:"system_prompt,omitempty"`
	Instruction      string            `json:"instruction"`
	UntrustedContent string            `json:"untrusted_content"`
	RenderedPrompt   string            `json:"rendered_prompt"`
	RenderMode       string            `json:"render_mode"` // markdown | compact
	Metadata         map[string]string `json:"metadata,omitempty"`
	Tools            []ToolDefinition  `json:"tools,omitempty"`
}

// UsageMetrics records token consumption when reported by an Executor.
type UsageMetrics struct {
	Model               string  `json:"model,omitempty"`
	Provider            string  `json:"provider,omitempty"`
	PromptTokens        int     `json:"prompt_tokens,omitempty"`
	CompletionTokens    int     `json:"completion_tokens,omitempty"`
	CacheReadTokens     int     `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int     `json:"cache_creation_tokens,omitempty"`
	TotalTokens         int     `json:"total_tokens,omitempty"`
	CostUSD             float64 `json:"cost_usd,omitempty"`
}

// ExecutorCapabilities declares the runtime capabilities supported by an Executor
// so the microkernel, scheduler, and diagnostics can adapt behavior declaratively
// instead of hardcoding executor names.
type ExecutorCapabilities struct {
	SupportsSessions       bool `json:"supports_sessions"`
	SupportsStreaming      bool `json:"supports_streaming"`
	SupportsSteer          bool `json:"supports_steer"`
	SupportsAbort          bool `json:"supports_abort"`
	SupportsToolsAllowlist bool `json:"supports_tools_allowlist"`
	SupportsCWD            bool `json:"supports_cwd"`
	SupportsSystemPrompt   bool `json:"supports_system_prompt"`
	SupportsUsageMetrics   bool `json:"supports_usage_metrics"`
	RequiresSubprocess     bool `json:"requires_subprocess"`
	AsyncDispatch          bool `json:"async_dispatch"`
}

// SupportsTaskBinding reports whether dispatches to an executor with these
// capabilities represent active work that warrants binding a local store task
// when isolated worktrees are not already creating one.
func (c ExecutorCapabilities) SupportsTaskBinding() bool {
	if c.AsyncDispatch {
		return false
	}
	return c.SupportsSessions ||
		c.SupportsStreaming ||
		c.SupportsSteer ||
		c.SupportsAbort ||
		c.SupportsToolsAllowlist ||
		c.SupportsCWD ||
		c.SupportsSystemPrompt ||
		c.SupportsUsageMetrics ||
		c.RequiresSubprocess
}

// EnabledNames returns a deterministic slice of capability identifiers enabled on c.
func (c ExecutorCapabilities) EnabledNames() []string {
	var names []string
	if c.SupportsSessions {
		names = append(names, "sessions")
	}
	if c.SupportsStreaming {
		names = append(names, "streaming")
	}
	if c.SupportsSteer {
		names = append(names, "steer")
	}
	if c.SupportsAbort {
		names = append(names, "abort")
	}
	if c.SupportsToolsAllowlist {
		names = append(names, "tools_allowlist")
	}
	if c.SupportsCWD {
		names = append(names, "cwd")
	}
	if c.SupportsSystemPrompt {
		names = append(names, "system_prompt")
	}
	if c.SupportsUsageMetrics {
		names = append(names, "usage_metrics")
	}
	if c.RequiresSubprocess {
		names = append(names, "subprocess")
	}
	if c.AsyncDispatch {
		names = append(names, "async_dispatch")
	}
	return names
}

// ChannelCapabilities declares the optional capability families supported by a
// Channel so the microkernel, scheduler, CLI server, and diagnostics can adapt
// outbound and inbound behavior declaratively instead of probing fragmented
// optional interfaces everywhere.
type ChannelCapabilities struct {
	// Messaging & delivery family.
	SupportsInboundListen bool `json:"supports_inbound_listen"`
	SupportsOwnerDM       bool `json:"supports_owner_dm"`
	SupportsStreamStatus  bool `json:"supports_stream_status"`

	// Interactive card & action lifecycle family.
	SupportsInteractiveCards bool `json:"supports_interactive_cards"`
	SupportsMenuCardContext  bool `json:"supports_menu_card_context"`
	SupportsCardRef          bool `json:"supports_card_ref"`
	SupportsProgressCards    bool `json:"supports_progress_cards"`

	// Media & context enrichment family.
	SupportsEventEnrichment bool `json:"supports_event_enrichment"`
	SupportsAttachments     bool `json:"supports_attachments"`

	// Thread context & comment lifecycle family.
	SupportsCommentReplies bool `json:"supports_comment_replies"`
	SupportsThreadActivity bool `json:"supports_thread_activity"`
}

// SupportsMessagingDelivery reports whether the channel provides inbound listening,
// operator DM routing, or in-memory stream connectivity reporting beyond Send.
func (c ChannelCapabilities) SupportsMessagingDelivery() bool {
	return c.SupportsInboundListen || c.SupportsOwnerDM || c.SupportsStreamStatus
}

// SupportsCardLifecycle reports whether the channel supports interactive cards,
// menu card update context, callback reference normalization, or progress cards.
func (c ChannelCapabilities) SupportsCardLifecycle() bool {
	return c.SupportsInteractiveCards || c.SupportsMenuCardContext || c.SupportsCardRef || c.SupportsProgressCards
}

// SupportsMediaEnrichment reports whether the channel supports pre-dispatch event
// context enrichment or inbound attachment downloading.
func (c ChannelCapabilities) SupportsMediaEnrichment() bool {
	return c.SupportsEventEnrichment || c.SupportsAttachments
}

// SupportsThreadContext reports whether the channel supports read-only thread
// activity polling or external document/table comment replies.
func (c ChannelCapabilities) SupportsThreadContext() bool {
	return c.SupportsThreadActivity || c.SupportsCommentReplies
}

// EnabledNames returns a deterministic slice of capability identifiers enabled on c.
func (c ChannelCapabilities) EnabledNames() []string {
	var names []string
	if c.SupportsInboundListen {
		names = append(names, "inbound_listen")
	}
	if c.SupportsOwnerDM {
		names = append(names, "owner_dm")
	}
	if c.SupportsStreamStatus {
		names = append(names, "stream_status")
	}
	if c.SupportsInteractiveCards {
		names = append(names, "interactive_cards")
	}
	if c.SupportsMenuCardContext {
		names = append(names, "menu_card_context")
	}
	if c.SupportsCardRef {
		names = append(names, "card_ref")
	}
	if c.SupportsProgressCards {
		names = append(names, "progress_cards")
	}
	if c.SupportsEventEnrichment {
		names = append(names, "event_enrichment")
	}
	if c.SupportsAttachments {
		names = append(names, "attachments")
	}
	if c.SupportsCommentReplies {
		names = append(names, "comment_replies")
	}
	if c.SupportsThreadActivity {
		names = append(names, "thread_activity")
	}
	return names
}

// AttentionPromptKind constants classify structured human-attention prompts.
const (
	AttentionKindQuestion = "question"
	AttentionKindApproval = "approval"
	AttentionKindConfirm  = "confirm"
	AttentionKindInput    = "input"
	AttentionKindBlocker  = "blocker"
)

// Attention describes an optional structured human-in-the-loop prompt emitted
// by an Executor or task when one concrete decision or clarification is needed.
type Attention struct {
	Kind      string   `json:"kind,omitempty"`       // question | approval | confirm | input | blocker
	Question  string   `json:"question"`             // single concrete question for the operator
	Detail    string   `json:"detail,omitempty"`     // concise context or rationale
	Options   []string `json:"options,omitempty"`    // optional discrete choices
	Default   string   `json:"default,omitempty"`    // optional recommended/default choice
	Urgency   string   `json:"urgency,omitempty"`    // low | normal | high
	ActionURL string   `json:"action_url,omitempty"` // optional deep link / confirm URL
	RefID     string   `json:"ref_id,omitempty"`     // optional correlated task/approval/effect ID
}

// Normalize returns a trimmed copy of a, or nil when no meaningful prompt fields are set.
func (a *Attention) Normalize() *Attention {
	if a == nil {
		return nil
	}
	out := Attention{
		Kind:      strings.TrimSpace(a.Kind),
		Question:  strings.TrimSpace(a.Question),
		Detail:    strings.TrimSpace(a.Detail),
		Default:   strings.TrimSpace(a.Default),
		Urgency:   strings.TrimSpace(a.Urgency),
		ActionURL: strings.TrimSpace(a.ActionURL),
		RefID:     strings.TrimSpace(a.RefID),
	}
	for _, raw := range a.Options {
		if opt := strings.TrimSpace(raw); opt != "" {
			out.Options = append(out.Options, opt)
		}
	}
	if out.Question == "" && out.Detail == "" && len(out.Options) == 0 {
		return nil
	}
	if out.Kind == "" {
		out.Kind = AttentionKindQuestion
	}
	return &out
}

// DispatchResult is returned by an Executor after handling a DispatchRequest.
type DispatchResult struct {
	Executor     string            `json:"executor"`
	AgentName    string            `json:"agent_name"`
	Output       string            `json:"output"`
	ExternalID   string            `json:"external_id,omitempty"`
	AsyncPending bool              `json:"async_pending,omitempty"`
	Attention    *Attention        `json:"attention,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	Usage        *UsageMetrics     `json:"usage,omitempty"`
	DurationMS   int64             `json:"duration_ms"`
}

// FollowupRequest carries fenced follow-up context to append to an existing external orchestration session.
type FollowupRequest struct {
	RequestID  string            `json:"request_id,omitempty"`
	TaskID     string            `json:"task_id,omitempty"`
	ExternalID string            `json:"external_id"`
	AgentName  string            `json:"agent_name,omitempty"`
	Channel    string            `json:"channel,omitempty"`
	ThreadID   string            `json:"thread_id,omitempty"`
	Content    string            `json:"content"`
	Wake       bool              `json:"wake,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// FollowupResult summarizes the outcome of appending a follow-up to an external orchestration session.
type FollowupResult struct {
	ExternalID string            `json:"external_id"`
	Status     string            `json:"status,omitempty"`
	Output     string            `json:"output,omitempty"`
	Woke       bool              `json:"woke,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	DurationMS int64             `json:"duration_ms,omitempty"`
}

// HandoffRequest delegates an externally orchestrated task to another specialist agent.
type HandoffRequest struct {
	RequestID  string            `json:"request_id,omitempty"`
	TaskID     string            `json:"task_id,omitempty"`
	ExternalID string            `json:"external_id"`
	FromAgent  string            `json:"from_agent,omitempty"`
	ToAgent    string            `json:"to_agent"`
	Role       string            `json:"role,omitempty"`
	Summary    string            `json:"summary"`
	Wake       bool              `json:"wake,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// HandoffResult summarizes an external orchestrator handoff outcome.
type HandoffResult struct {
	ExternalID string            `json:"external_id"`
	ToAgent    string            `json:"to_agent"`
	Status     string            `json:"status,omitempty"`
	Output     string            `json:"output,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	DurationMS int64             `json:"duration_ms,omitempty"`
}

// DraftTicketRequest creates an unassigned/backlog external ticket without waking an agent yet.
type DraftTicketRequest struct {
	RequestID        string            `json:"request_id,omitempty"`
	AgentName        string            `json:"agent_name,omitempty"`
	Title            string            `json:"title,omitempty"`
	Channel          string            `json:"channel,omitempty"`
	ThreadID         string            `json:"thread_id,omitempty"`
	ActorID          string            `json:"actor_id,omitempty"`
	UntrustedContent string            `json:"untrusted_content,omitempty"`
	RenderedPrompt   string            `json:"rendered_prompt,omitempty"`
	Status           string            `json:"status,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// DraftTicketResult summarizes an external draft ticket creation outcome.
type DraftTicketResult struct {
	Executor   string            `json:"executor"`
	ExternalID string            `json:"external_id"`
	URL        string            `json:"url,omitempty"`
	Status     string            `json:"status,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	DurationMS int64             `json:"duration_ms,omitempty"`
}

// HookStage identifies when a governance Hook runs in the microkernel pipeline.
type HookStage string

// Standard hook lifecycle stages.
const (
	HookStageBeforeRoute    HookStage = "before_route"
	HookStageBeforeDispatch HookStage = "before_dispatch"
	HookStageAfterResult    HookStage = "after_result"
	HookStageOnAudit        HookStage = "on_audit"
)

// HookPayload carries the contextual snapshot passed to a Hook plugin.
type HookPayload struct {
	Stage      HookStage         `json:"stage"`
	RequestID  string            `json:"request_id"`
	Channel    string            `json:"channel,omitempty"`
	ActorID    string            `json:"actor_id,omitempty"`
	AgentName  string            `json:"agent_name,omitempty"`
	Text       string            `json:"text,omitempty"`
	Output     string            `json:"output,omitempty"`
	Action     string            `json:"action,omitempty"`
	Status     string            `json:"status,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	DurationMS int64             `json:"duration_ms,omitempty"`
}

// HookDecision is the verdict returned by a Hook plugin.
type HookDecision struct {
	Allow              bool              `json:"allow"`
	DenyReason         string            `json:"deny_reason,omitempty"`
	MutatedText        string            `json:"mutated_text,omitempty"`
	ExtraMeta          map[string]string `json:"extra_meta,omitempty"`
	ShortCircuit       bool              `json:"short_circuit,omitempty"`
	ShortCircuitStatus string            `json:"short_circuit_status,omitempty"`
	ShortCircuitReply  string            `json:"short_circuit_reply,omitempty"`
	OverrideAgent      string            `json:"override_agent,omitempty"`
}

// PluginKind categorizes what extension point a plugin implements.
type PluginKind string

// Supported plugin kinds.
const (
	PluginKindHook            PluginKind = "hook"
	PluginKindExecutor        PluginKind = "executor"
	PluginKindChannel         PluginKind = "channel"
	PluginKindTracker         PluginKind = "tracker"
	PluginKindForge           PluginKind = "forge"
	PluginKindJob             PluginKind = "job"
	PluginKindPack            PluginKind = "pack" // L1 declarative persona / skill pack
	PluginKindApprovalHandler PluginKind = "approval_handler"
	PluginKindDispatchPolicy  PluginKind = "dispatch_policy"
)

// DispatchPolicyStage identifies which microkernel pipeline stage is consulting a DispatchPolicy.
type DispatchPolicyStage string

// Standard dispatch policy evaluation stages.
const (
	DispatchPolicyStageRoute            DispatchPolicyStage = "route"
	DispatchPolicyStagePostClassify     DispatchPolicyStage = "post_classify"
	DispatchPolicyStageOpsGuard         DispatchPolicyStage = "ops_guard"
	DispatchPolicyStageDecisionGate     DispatchPolicyStage = "decision_gate"
	DispatchPolicyStageDraftOptions     DispatchPolicyStage = "draft_options"
	DispatchPolicyStageApprovalDispatch DispatchPolicyStage = "approval_dispatch"
)

// DispatchPolicyRequest carries normalized event, route, and metadata context
// evaluated by pluggable DispatchPolicy extensions without coupling to kernel internals.
type DispatchPolicyRequest struct {
	Stage            DispatchPolicyStage `json:"stage"`
	Event            Event               `json:"event"`
	Text             string              `json:"text,omitempty"`
	AgentName        string              `json:"agent_name,omitempty"`
	RouteIntent      string              `json:"route_intent,omitempty"`
	RouteAction      string              `json:"route_action,omitempty"`
	RequestedIntent  string              `json:"requested_intent,omitempty"`
	RequestedEnv     string              `json:"requested_env,omitempty"`
	PolicyDowngraded bool                `json:"policy_downgraded,omitempty"`
	OverrideAgent    string              `json:"override_agent,omitempty"`
	Reason           string              `json:"reason,omitempty"`
	HasExternalRef   bool                `json:"has_external_ref,omitempty"`
	Metadata         map[string]string   `json:"metadata,omitempty"`
	ActionMetadata   map[string]string   `json:"action_metadata,omitempty"`
	EditedDraftReply string              `json:"edited_draft_reply,omitempty"`
}

// DispatchPolicyDecision captures route mutations, guard verdicts, and domain options
// returned by a DispatchPolicy extension.
type DispatchPolicyDecision struct {
	Handled          bool              `json:"handled,omitempty"`
	Block            bool              `json:"block,omitempty"`
	BlockCode        string            `json:"block_code,omitempty"`
	BlockReason      string            `json:"block_reason,omitempty"`
	EffectiveIntent  string            `json:"effective_intent,omitempty"`
	RouteAction      string            `json:"route_action,omitempty"`
	StopBoundary     string            `json:"stop_boundary,omitempty"`
	ReadOnly         *bool             `json:"read_only,omitempty"`
	PolicyDowngraded *bool             `json:"policy_downgraded,omitempty"`
	PolicyReason     string            `json:"policy_reason,omitempty"`
	AuditAction      string            `json:"audit_action,omitempty"`
	AuditStatus      string            `json:"audit_status,omitempty"`
	AuditReason      string            `json:"audit_reason,omitempty"`
	MutatedText      string            `json:"mutated_text,omitempty"`
	MetaSet          map[string]string `json:"meta_set,omitempty"`
	MetaDelete       []string          `json:"meta_delete,omitempty"`
	DecisionOptions  []string          `json:"decision_options,omitempty"`
	DraftOptions     []string          `json:"draft_options,omitempty"`
}

// ApprovalRecord is a storage-agnostic projection of a persisted approval record
// passed to ApprovalHandler extensions without leaking internal store models.
type ApprovalRecord struct {
	ID                string            `json:"id"`
	Kind              string            `json:"kind"`
	Status            string            `json:"status"`
	TargetAgent       string            `json:"target_agent"`
	Subject           string            `json:"subject"`
	Channel           string            `json:"channel,omitempty"`
	ThreadID          string            `json:"thread_id,omitempty"`
	RequestID         string            `json:"request_id,omitempty"`
	TargetFingerprint string            `json:"target_fingerprint,omitempty"`
	TaskID            string            `json:"task_id,omitempty"`
	Prompt            string            `json:"prompt,omitempty"`
	DraftReply        string            `json:"draft_reply,omitempty"`
	OriginalText      string            `json:"original_text,omitempty"`
	Question          string            `json:"question,omitempty"`
	SourceKind        string            `json:"source_kind,omitempty"`
	SourceChatID      string            `json:"source_chat_id,omitempty"`
	SourceMessageID   string            `json:"source_message_id,omitempty"`
	SourceURL         string            `json:"source_url,omitempty"`
	Options           []string          `json:"options,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`
}

// ApprovalPlan classifies how an ActionEvent transitions an approval before any
// store state mutation commits (zero external I/O during planning).
type ApprovalPlan struct {
	Handled           bool   `json:"handled"`
	TargetStatus      string `json:"target_status,omitempty"` // approved | deferred | rejected | resolved_by_owner
	SkipExecutionGate bool   `json:"skip_execution_gate,omitempty"`
}

// FollowupApprovalRequest specifies a local task and follow-up approval created from an existing approval.
type FollowupApprovalRequest struct {
	SourceApprovalID string            `json:"source_approval_id"`
	Title            string            `json:"title"`
	TargetAgent      string            `json:"target_agent"`
	Channel          string            `json:"channel,omitempty"`
	ThreadID         string            `json:"thread_id,omitempty"`
	ActorID          string            `json:"actor_id,omitempty"`
	Kind             string            `json:"kind,omitempty"`
	Prompt           string            `json:"prompt"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// ActionEvent represents a channel-agnostic human decision (card click, button press, or CLI approval).
type ActionEvent struct {
	ApprovalID       string            `json:"approval_id"`
	Action           string            `json:"action"` // approve | defer | reject
	ActorID          string            `json:"actor_id"`
	CallbackToken    string            `json:"callback_token,omitempty"`
	Channel          string            `json:"channel,omitempty"`
	ThreadID         string            `json:"thread_id,omitempty"`
	EditedDraftReply string            `json:"edited_draft_reply,omitempty"`
	SelectedOption   string            `json:"selected_option,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
}

// ApprovalCard describes a pending human-in-the-loop approval rendered by an InteractiveChannel.
type ApprovalCard struct {
	ApprovalID           string            `json:"approval_id"`
	Kind                 string            `json:"kind"`
	Title                string            `json:"title"`
	Subject              string            `json:"subject"`
	AgentName            string            `json:"agent_name,omitempty"`
	Summary              string            `json:"summary,omitempty"`
	Question             string            `json:"question,omitempty"`
	Options              []string          `json:"options,omitempty"`
	AllowSimilarEligible bool              `json:"allow_similar_eligible,omitempty"`
	Attention            *Attention        `json:"attention,omitempty"`
	Metadata             map[string]string `json:"metadata,omitempty"`
}

// ActionOutcome is the normalized visual update returned after processing an ActionEvent.
type ActionOutcome struct {
	ApprovalID string `json:"approval_id"`
	Status     string `json:"status"` // approved | deferred | rejected | already_decided
	Title      string `json:"title"`
	Theme      string `json:"theme"` // green | orange | grey | red
	Body       string `json:"body"`
}

// TrackerCompletionReport carries a structured completion report from an externally orchestrated task.
type TrackerCompletionReport struct {
	Summary       string   `json:"summary,omitempty"`
	DraftReply    string   `json:"draft_reply,omitempty"`
	FullBody      string   `json:"full_body,omitempty"`
	AgentName     string   `json:"agent_name,omitempty"`
	Options       []string `json:"options,omitempty"`
	HandoffTarget string   `json:"handoff_target,omitempty"`
	ArtifactURL   string   `json:"artifact_url,omitempty"`
	CompletedAt   string   `json:"completed_at,omitempty"`
}

// TrackerRecord is a normalized row/issue snapshot returned by a WatchableTracker.
type TrackerRecord struct {
	RecordID   string                   `json:"record_id"`
	Title      string                   `json:"title"`
	Status     string                   `json:"status"`
	URL        string                   `json:"url,omitempty"`
	TaskID     string                   `json:"task_id,omitempty"`
	ExternalID string                   `json:"external_id,omitempty"`
	Report     *TrackerCompletionReport `json:"report,omitempty"`
	Alert      *AlertNotice             `json:"alert,omitempty"`
	Fields     map[string]any           `json:"fields,omitempty"`
	Hash       string                   `json:"hash"`
}

// AlertNotice represents a cooldown-guarded operational alert emitted by a background Job.
type AlertNotice struct {
	Key        string      `json:"key"`
	Severity   HealthState `json:"severity"` // warning | danger
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	ActionHint string      `json:"action_hint,omitempty"`
}

// JobResult summarizes one execution tick of a 0-Token background Job.
type JobResult struct {
	JobName        string            `json:"job_name"`
	DryRun         bool              `json:"dry_run,omitempty"`
	Checked        int               `json:"checked"`
	Changed        int               `json:"changed"`
	Summary        string            `json:"summary"`
	NextCursorTime string            `json:"next_cursor_time,omitempty"`
	NextCursorID   string            `json:"next_cursor_id,omitempty"`
	Alerts         []AlertNotice     `json:"alerts,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	DurationMS     int64             `json:"duration_ms"`
}

// StatusCardSpec describes a mutable in-place status card lifecycle payload.
type StatusCardSpec struct {
	Target         string `json:"target,omitempty"`
	SurfaceID      string `json:"surface_id,omitempty"`
	CardID         string `json:"card_id,omitempty"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Status         string `json:"status,omitempty"` // processing | inputting | finish | error
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// PRSummary is the normalized Pull Request / Merge Request view returned by any Forge adapter.
type PRSummary struct {
	Forge     string `json:"forge"`
	Owner     string `json:"owner"`
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Merged    bool   `json:"merged"`
	MergedAt  string `json:"merged_at,omitempty"`
	Head      string `json:"head,omitempty"`
	Base      string `json:"base,omitempty"`
	HTMLURL   string `json:"html_url"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// CreatePRRequest specifies parameters for opening a Pull Request on a Forge.
type CreatePRRequest struct {
	Owner        string `json:"owner"`
	Repo         string `json:"repo"`
	Head         string `json:"head"`
	Base         string `json:"base"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	Draft        bool   `json:"draft,omitempty"`
	CoAuthoredBy string `json:"co_authored_by,omitempty"`
	CoWorkTreeIn string `json:"co_worktree_in,omitempty"`
}

// PRCreateResult captures the idempotent outcome of CreateOrReusePR, including
// a prefilled 1-click web creation URL when credentials are missing.
type PRCreateResult struct {
	PR                 PRSummary `json:"pr"`
	Status             string    `json:"status"` // created | reused | credentials_missing
	Reused             bool      `json:"reused,omitempty"`
	CredentialsMissing bool      `json:"credentials_missing,omitempty"`
	PrefilledURL       string    `json:"prefilled_url,omitempty"`
}

// IssueSummary is the normalized issue view returned by an IssueForge adapter.
type IssueSummary struct {
	Forge       string   `json:"forge"`
	Owner       string   `json:"owner"`
	Repo        string   `json:"repo"`
	Number      int      `json:"number"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	State       string   `json:"state"`
	Labels      []string `json:"labels,omitempty"`
	HTMLURL     string   `json:"html_url,omitempty"`
	UpdatedAt   string   `json:"updated_at,omitempty"`
}

// LinkIssueRequest specifies parameters for posting a cross-repo `Refs <proj>#<iid>` link on a Forge issue.
type LinkIssueRequest struct {
	Owner      string `json:"owner"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	RefProject string `json:"ref_project,omitempty"`
	RefNumber  int    `json:"ref_number,omitempty"`
	RefURL     string `json:"ref_url,omitempty"`
	Note       string `json:"note,omitempty"`
}

// CloseIssueRequest specifies parameters for idempotently closing a Forge issue with an optional audit note.
type CloseIssueRequest struct {
	Owner     string   `json:"owner"`
	Repo      string   `json:"repo"`
	Number    int      `json:"number"`
	Note      string   `json:"note,omitempty"`
	AddLabels []string `json:"add_labels,omitempty"`
}

// CreateIssueRequest specifies parameters for opening or reusing a Forge issue.
type CreateIssueRequest struct {
	Owner          string   `json:"owner"`
	Repo           string   `json:"repo"`
	Title          string   `json:"title"`
	Description    string   `json:"description,omitempty"`
	Labels         []string `json:"labels,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
}

// UpdateIssueRequest specifies fields to mutate on an existing Forge issue.
type UpdateIssueRequest struct {
	Owner       string   `json:"owner"`
	Repo        string   `json:"repo"`
	Number      int      `json:"number"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	State       string   `json:"state,omitempty"` // open | closed
}

// IssueCreateResult captures the idempotent outcome of CreateOrReuseIssue.
type IssueCreateResult struct {
	Issue  IssueSummary `json:"issue"`
	Status string       `json:"status"` // created | reused
	Reused bool         `json:"reused,omitempty"`
}

// PRComment represents a review or discussion comment on a Pull Request.
type PRComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at,omitempty"`
}

// PluginTransport specifies how XTwin communicates with an external plugin.
type PluginTransport string

// Supported plugin transports.
const (
	TransportBuiltin     PluginTransport = "builtin"
	TransportDeclarative PluginTransport = "declarative"
	TransportWebhook     PluginTransport = "webhook"
	TransportStdio       PluginTransport = "stdio"
)

// PluginManifest mirrors plugins/<name>/plugin.yaml.
type PluginManifest struct {
	APIVersion  string            `json:"api_version" yaml:"api_version"`
	Name        string            `json:"name" yaml:"name"`
	Version     string            `json:"version" yaml:"version"`
	Kind        PluginKind        `json:"kind" yaml:"kind"`
	Transport   PluginTransport   `json:"transport" yaml:"transport"`
	Description string            `json:"description,omitempty" yaml:"description,omitempty"`
	Endpoint    string            `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`
	Command     []string          `json:"command,omitempty" yaml:"command,omitempty"`
	Hooks       []HookStage       `json:"hooks,omitempty" yaml:"hooks,omitempty"`
	Timeout     string            `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	FailOpen    bool              `json:"fail_open,omitempty" yaml:"fail_open,omitempty"`
	Env         map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	// L1 declarative pack fields (zero-code persona, route, and SKILL.md injection).
	AgentName        string   `json:"agent_name,omitempty" yaml:"agent_name,omitempty"`
	RoutePrefix      string   `json:"route_prefix,omitempty" yaml:"route_prefix,omitempty"`
	RouteLabel       string   `json:"route_label,omitempty" yaml:"route_label,omitempty"`
	MentionAliases   []string `json:"mention_aliases,omitempty" yaml:"mention_aliases,omitempty"`
	MatchChannels    []string `json:"match_channels,omitempty" yaml:"match_channels,omitempty"`
	MatchThreads     []string `json:"match_threads,omitempty" yaml:"match_threads,omitempty"`
	MatchThreadNames []string `json:"match_thread_names,omitempty" yaml:"match_thread_names,omitempty"`
	MatchKeywords    []string `json:"match_keywords,omitempty" yaml:"match_keywords,omitempty"`
	ExclusiveThread  bool     `json:"exclusive_thread,omitempty" yaml:"exclusive_thread,omitempty"`
	SoulFile         string   `json:"soul_file,omitempty" yaml:"soul_file,omitempty"`
	SkillFiles       []string `json:"skill_files,omitempty" yaml:"skill_files,omitempty"`
	AttachTo         []string `json:"attach_to,omitempty" yaml:"attach_to,omitempty"`
	SourcePath       string   `json:"source_path,omitempty" yaml:"-"`
}
