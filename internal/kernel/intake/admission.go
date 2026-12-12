package intake

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// DefaultAdmissionMaxInlineChars is the default inline character budget before Stage-1 truncation triggers.
	DefaultAdmissionMaxInlineChars = 16384

	// AdmissionDecisionAllow indicates an event passed Stage-1 admission (or offline preview admitted it).
	AdmissionDecisionAllow = "allow"
	// AdmissionDecisionIgnore indicates Stage-1 AdmissionFilter dropped an inbound event.
	AdmissionDecisionIgnore = "ignore"
	// AdmissionDecisionIgnored is the offline preview decision label for dropped/empty messages.
	AdmissionDecisionIgnored = "ignored"
	// AdmissionDecisionControl is the offline preview decision label for deterministic control commands.
	AdmissionDecisionControl = "control"
	// AdmissionDecisionObserveShadow is the offline preview decision label for observe shadow mode.
	AdmissionDecisionObserveShadow = "observe_shadow"

	// AuditActionAdmissionIgnored is the audit action emitted when Stage-1 admission drops an inbound event.
	AuditActionAdmissionIgnored = "event.admission_ignored"
	// AuditActionObserveShadow is the audit action emitted when an event executes in observe shadow mode.
	AuditActionObserveShadow = "event.observe_shadow"
)

var (
	reExplicitMention  = regexp.MustCompile(`(?m)(?:^|\s)@([a-zA-Z0-9_-]+)`)
	reAnyAtMention     = regexp.MustCompile(`(?:^|[\s,;:([{"'，、])@([^\s@,;:)}"'，。！？、]+)`)
	rePureCCPhrase     = regexp.MustCompile(`(?i)(?:\bcc\b|\bfyi\b|抄送|请知悉|知悉|同步一下|周知)`)
	reRequestOrAsk     = regexp.MustCompile(`(?i)(?:\?|？|\b(?:please\s+(?:check|fix|help|review|investigate|look)|can\s+you|could\s+you|why\s+is|how\s+to|what\s+is)\b|请问|帮忙|请协助|排查|看看|看下|为什么|怎么|修复|处理一下)`)
	reDeferredProvide  = regexp.MustCompile(`(?i)(?:^(?:wait(?:\s+a\s+(?:sec|second|min|minute|moment))?|hold\s+on|one\s+(?:sec|moment)|give\s+me\s+a\s+(?:sec|moment|minute))\b.*\b(?:grab|get|collect|fetch|pull|send|share|prepare)\b.*\b(?:log|logs|trace|screenshot|info|details)\b|(?:稍等|等下|等一下|稍后|马上).*(?:整理|捞|抓|发你|发出来|贴一下|提供|补充).*(?:日志|报错|截图|信息|堆栈)?)`)
	reBroadcastMention = regexp.MustCompile(`(?i)(?:^|[\s,;:([{"'，。！？、])@(?:所有人(?:\(所有人\))?|all(?:$|[\s)\]}"'，。！？、,:;!?]))`)
	reBroadcastTechURL = regexp.MustCompile(`(?i)https?://[^\s]*(?:grafana|gitlab|github|gitcode|sentry|kibana|loki|prometheus|jaeger|datadog|pagerduty|k8s|jenkins)[^\s]*`)
	reGenericURL       = regexp.MustCompile(`(?i)https?://\S+`)
	reBroadcastSignal  = regexp.MustCompile(`(?i)(?:\[图片消息\]|` + "```" + `|` +
		`(?:^|[\s,;:([{"'=])(?:dlid|live[_-]?id|trace[_-]?id|req(?:uest)?[_-]?id|span[_-]?id|job[_-]?id|task[_-]?id|dag[_-]?id)(?:$|[\s)\]}"',.;:!?=])|` +
		`(?:^|[\s,;:([{"'=])(?:job|task|dag|trace|req|request|live|seq|dlid)[_-][A-Za-z0-9_-]{2,}(?:$|[\s)\]}"',.;:!?])|` +
		`(?:http(?:/[0-9.]+)?\s*[:=]?\s*|status(?:\s*code)?\s*[:=]?\s*|code\s*[:=]?\s*|状态码\s*[:：]?\s*|错误码\s*[:：]?\s*|报\s*)(?:400|401|403|404|429|5\d{2})(?:$|[^A-Za-z0-9_])|` +
		`(?:^|[^A-Za-z0-9_])(?:502|503|504|429|5xx)(?:$|[^A-Za-z0-9_])|` +
		`(?:^|[^A-Za-z0-9_])(?:bug|error|exception|traceback|stack\s*trace|caused\s+by|panic|fatal|timeout|timed?\s*out|deadline\s+exceeded|connection\s+refused|failed|failure|crash(?:ed|loop)?|oom|oomkilled|unhealthy|degraded|outage|incident|alert|rollback|k8s|pod|goroutine)(?:$|[^A-Za-z0-9_])|` +
		`[A-Za-z0-9_]+(?:Exception|Error|Traceback)(?:$|[^A-Za-z0-9_])|` +
		`\S+\.(?:go|py|js|ts|java|rs|rb|cpp|c|h):\d+|` +
		`报错|错误|失败|异常|告警|报警|故障|宕机|断流|无声|卡死|卡住|超时|挂了|崩了|崩溃|跑不通|打不开|没反应|没生效|回滚|降级|排查|定位|查日志|查一下|查下|修一下|修复|压测)`)

	// PureAckSet lists normalized pure acknowledgement/greeting utterances filtered by Stage-1 admission.
	PureAckSet = map[string]struct{}{
		// English
		"ok":          {},
		"okay":        {},
		"k":           {},
		"kk":          {},
		"roger":       {},
		"ack":         {},
		"noted":       {},
		"got it":      {},
		"gotcha":      {},
		"copy":        {},
		"copy that":   {},
		"thanks":      {},
		"thank you":   {},
		"thx":         {},
		"ty":          {},
		"tks":         {},
		"np":          {},
		"no problem":  {},
		"sure":        {},
		"yes":         {},
		"yep":         {},
		"yup":         {},
		"alright":     {},
		"sounds good": {},
		"sgtm":        {},
		"lgtm":        {},
		"+1":          {},
		"ok thanks":   {},
		"ok thx":      {},
		// Chinese
		"收到":   {},
		"好的":   {},
		"好":    {},
		"好哒":   {},
		"好嘞":   {},
		"明白":   {},
		"知道了":  {},
		"了解":   {},
		"清楚":   {},
		"收到谢谢": {},
		"好的谢谢": {},
		"谢谢":   {},
		"感谢":   {},
		"多谢":   {},
		"辛苦了":  {},
		"辛苦":   {},
		"赞":    {},
		"可以":   {},
		"行":    {},
		"嗯":    {},
		"嗯嗯":   {},
		"哦":    {},
		"哦哦":   {},
		"ok了":  {},
		"收到啦":  {},
		// Emoji
		"👍":  {},
		"👍🏻": {},
		"👍🏼": {},
		"👍🏽": {},
		"👍🏾": {},
		"👍🏿": {},
		"👌":  {},
		"✅":  {},
		"🙏":  {},
		"👏":  {},
		"🎉":  {},
	}
)

// AdmissionResult holds the pure, zero-side-effect Stage-1 AdmissionFilter verdict.
type AdmissionResult struct {
	Decision          string      `json:"decision"`
	Reason            string      `json:"reason,omitempty"`
	MatchedRule       string      `json:"matched_rule,omitempty"`
	Text              string      `json:"text"`
	Truncated         bool        `json:"truncated"`
	OriginalChars     int         `json:"original_chars"`
	InlineChars       int         `json:"inline_chars"`
	ExplicitAddressed bool        `json:"explicit_addressed"`
	Route             RouteResult `json:"route"`
}

// AdmissionPreview combines Stage-1 admission, deterministic routing, and agent admission_mode
// without executing any DB writes, disk archives, channel calls, or LLM requests.
type AdmissionPreview struct {
	Decision          string      `json:"decision"`
	MatchedRule       string      `json:"matched_rule"`
	Reason            string      `json:"reason"`
	TargetAgent       string      `json:"target_agent"`
	AdmissionEnabled  bool        `json:"admission_enabled"`
	AdmissionMode     string      `json:"admission_mode"`
	ObserveShadow     bool        `json:"observe_shadow"`
	Truncated         bool        `json:"truncated"`
	OriginalChars     int         `json:"original_chars"`
	InlineChars       int         `json:"inline_chars"`
	ExplicitAddressed bool        `json:"explicit_addressed"`
	Channel           string      `json:"channel"`
	Actor             string      `json:"actor"`
	OwnerAllowed      bool        `json:"owner_allowed"`
	Route             RouteResult `json:"route"`
}

// AdmissionFilter evaluates inbound event text using pure-Go RE2 rules before routing or LLM execution.
type AdmissionFilter struct {
	enabled               bool
	filterPureAck         bool
	filterPureCC          bool
	filterDeferredProvide bool
	minLength             int
	maxInlineChars        int
	maxOtherMentions      int
	ignorePatterns        []*regexp.Regexp
	router                *Router
}

// NewAdmissionFilter compiles AdmissionConfig patterns using Go's RE2 engine.
func NewAdmissionFilter(cfg config.AdmissionConfig, router *Router) (*AdmissionFilter, error) {
	minLen := cfg.MinLengthValue()
	if minLen < 0 {
		return nil, errcode.ErrConfigInvalid.WithMsg("admission.min_length must be >= 0")
	}
	if cfg.MaxInlineChars < 0 {
		return nil, errcode.ErrConfigInvalid.WithMsg("admission.max_inline_chars must be >= 0")
	}
	if cfg.MaxOtherMentions < 0 {
		return nil, errcode.ErrConfigInvalid.WithMsg("admission.max_other_mentions must be >= 0")
	}
	maxInline := cfg.MaxInlineChars
	if maxInline <= 0 {
		maxInline = DefaultAdmissionMaxInlineChars
	}

	compiled := make([]*regexp.Regexp, 0, len(cfg.IgnorePatterns))
	for i, pat := range cfg.IgnorePatterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("admission.ignore_patterns[%d] invalid RE2 regex %q: %v", i, pat, err)).Wrap(err)
		}
		compiled = append(compiled, re)
	}

	return &AdmissionFilter{
		enabled:               cfg.Enabled,
		filterPureAck:         cfg.PureAckEnabled(),
		filterPureCC:          cfg.FilterPureCC,
		filterDeferredProvide: cfg.FilterDeferredProvide,
		minLength:             minLen,
		maxInlineChars:        maxInline,
		maxOtherMentions:      cfg.MaxOtherMentions,
		ignorePatterns:        compiled,
		router:                router,
	}, nil
}

// EvaluateOpsEnv evaluates mounted DispatchPolicy ops_guard extensions (if any) for ev.
func (f *AdmissionFilter) EvaluateOpsEnv(ev sdk.Event, requestedEnv string) guard.OpsGuardDecision {
	if f == nil || f.router == nil {
		return guard.OpsGuardDecision{Allowed: true}
	}
	route := f.router.routeEvent(ev, false)
	dec, handled := f.router.EvaluateSyncDispatchPolicies(sdk.DispatchPolicyRequest{
		Stage:        sdk.DispatchPolicyStageOpsGuard,
		Event:        ev,
		Text:         ev.Text,
		AgentName:    route.AgentName,
		RequestedEnv: requestedEnv,
		Metadata:     ev.Metadata,
	})
	if !handled || !dec.Block {
		return guard.OpsGuardDecision{Allowed: true}
	}
	return guard.OpsGuardDecision{
		Allowed:     false,
		Rejected:    true,
		IsOpsAction: true,
		IsProd:      dec.BlockCode == guard.ReasonOpsProdForbidden,
		ReasonCode:  dec.BlockCode,
		Reason:      dec.BlockReason,
		Err:         errcode.ErrGateBlocked.WithMsg(dec.BlockReason),
	}
}

// Evaluate applies Stage-1 deterministic filtering purely in-memory with zero side effects.
func (f *AdmissionFilter) Evaluate(rawText string) AdmissionResult {
	return f.EvaluateEvent(sdk.Event{Text: rawText})
}

// EvaluateEvent applies Stage-1 deterministic filtering and event-aware routing purely in-memory,
// isolating the user's new utterance from any quoted reply history.
func (f *AdmissionFilter) EvaluateEvent(ev sdk.Event) AdmissionResult {
	return f.evaluateEvent(ev, false)
}

// EvaluateEventForSubscription applies Stage-1 admission while optionally bypassing group noise
// heuristics for an active/resumable owner-subscribed thread, preserving empty-message drops
// and max_inline_chars truncation bounds.
func (f *AdmissionFilter) EvaluateEventForSubscription(ev sdk.Event, bypassNoiseFilters bool) AdmissionResult {
	return f.evaluateEvent(ev, bypassNoiseFilters)
}

func (f *AdmissionFilter) evaluateEvent(ev sdk.Event, bypassNoiseFilters bool) AdmissionResult {
	rawText := ev.Text
	utteranceRaw, _ := guard.SplitQuotedUtterance(ev)

	var route RouteResult
	if f != nil && f.router != nil {
		route = f.router.routeEvent(ev, false)
	} else {
		route = (&Router{}).routeEvent(ev, false)
	}

	origRunes := utf8.RuneCountInString(rawText)
	if route.BlockedExclusive && !bypassNoiseFilters {
		return AdmissionResult{
			Decision:      AdmissionDecisionIgnore,
			Reason:        "exclusive_thread",
			MatchedRule:   "exclusive_thread",
			Text:          rawText,
			OriginalChars: origRunes,
			InlineChars:   origRunes,
			Route:         route,
		}
	}

	if f == nil || !f.enabled {
		return AdmissionResult{
			Decision:      AdmissionDecisionAllow,
			Text:          rawText,
			OriginalChars: origRunes,
			InlineChars:   origRunes,
			Route:         route,
		}
	}

	hasAttachments := len(ev.Attachments) > 0
	trimmed := strings.TrimSpace(utteranceRaw)
	if trimmed == "" && hasAttachments {
		trimmed = sdk.PlaceholderImageAttachment
		if strings.TrimSpace(rawText) == "" {
			rawText = sdk.PlaceholderImageAttachment
			origRunes = utf8.RuneCountInString(rawText)
		}
	}
	// Control commands (/status, /help, /menu, /digest, /gate, card menu_intent_id callbacks, etc.)
	// always bypass Stage-1 filtering even when ev.Text is empty on an interactive card callback.
	if route.Mode == RouteModeControl {
		return AdmissionResult{
			Decision:      AdmissionDecisionAllow,
			Text:          rawText,
			OriginalChars: origRunes,
			InlineChars:   origRunes,
			Route:         route,
		}
	}

	if trimmed == "" {
		return AdmissionResult{
			Decision:      AdmissionDecisionIgnore,
			Reason:        "empty_message",
			MatchedRule:   "empty_message",
			Text:          rawText,
			OriginalChars: origRunes,
			InlineChars:   origRunes,
			Route:         route,
		}
	}

	isPrefixCommand := route.Prefix != ""
	explicitAddressed := isPrefixCommand || route.MatchedLayer == MatchedLayerMentionAlias || f.HasExplicitAgentMention(utteranceRaw)
	if !explicitAddressed && ev.Metadata != nil {
		explicitAddressed = f.HasExplicitAgentMention(ev.Metadata[sdk.MetaKeyMentionedNames])
	}

	if !bypassNoiseFilters {
		if !hasAttachments && f.filterPureAck && !isPrefixCommand {
			if _, isAck := PureAckSet[NormalizeAckText(trimmed)]; isAck {
				return AdmissionResult{
					Decision:          AdmissionDecisionIgnore,
					Reason:            "pure_ack",
					MatchedRule:       "pure_ack",
					Text:              rawText,
					OriginalChars:     origRunes,
					InlineChars:       origRunes,
					ExplicitAddressed: explicitAddressed,
					Route:             route,
				}
			}
		}

		if !hasAttachments && f.filterPureCC && !isPrefixCommand && isPureCCNoise(ev, trimmed) {
			return AdmissionResult{
				Decision:          AdmissionDecisionIgnore,
				Reason:            "pure_cc",
				MatchedRule:       "filter_pure_cc",
				Text:              rawText,
				OriginalChars:     origRunes,
				InlineChars:       origRunes,
				ExplicitAddressed: explicitAddressed,
				Route:             route,
			}
		}

		if !hasAttachments && f.filterDeferredProvide && !isPrefixCommand && IsDeferredProvideAck(trimmed) {
			return AdmissionResult{
				Decision:          AdmissionDecisionIgnore,
				Reason:            "deferred_provide",
				MatchedRule:       "filter_deferred_provide",
				Text:              rawText,
				OriginalChars:     origRunes,
				InlineChars:       origRunes,
				ExplicitAddressed: explicitAddressed,
				Route:             route,
			}
		}

		if !hasAttachments && !explicitAddressed && isBroadcastNonTechNotice(ev, trimmed) {
			return AdmissionResult{
				Decision:          AdmissionDecisionIgnore,
				Reason:            "broadcast_notice",
				MatchedRule:       "broadcast_notice",
				Text:              rawText,
				OriginalChars:     origRunes,
				InlineChars:       origRunes,
				ExplicitAddressed: explicitAddressed,
				Route:             route,
			}
		}

		if guard.IsGroupEvent(ev) && !hasAttachments && f.maxOtherMentions > 0 && !isPrefixCommand && !explicitAddressed {
			if countOtherMentions(ev, trimmed) > f.maxOtherMentions {
				return AdmissionResult{
					Decision:          AdmissionDecisionIgnore,
					Reason:            "too_many_mentions",
					MatchedRule:       "max_other_mentions",
					Text:              rawText,
					OriginalChars:     origRunes,
					InlineChars:       origRunes,
					ExplicitAddressed: explicitAddressed,
					Route:             route,
				}
			}
		}

		if !hasAttachments && f.minLength > 0 && !explicitAddressed {
			if utf8.RuneCountInString(trimmed) < f.minLength {
				return AdmissionResult{
					Decision:          AdmissionDecisionIgnore,
					Reason:            "min_length",
					MatchedRule:       "min_length",
					Text:              rawText,
					OriginalChars:     origRunes,
					InlineChars:       origRunes,
					ExplicitAddressed: explicitAddressed,
					Route:             route,
				}
			}
		}

		if !explicitAddressed {
			for i, re := range f.ignorePatterns {
				if re.MatchString(trimmed) {
					return AdmissionResult{
						Decision:          AdmissionDecisionIgnore,
						Reason:            "ignore_pattern",
						MatchedRule:       fmt.Sprintf("ignore_patterns[%d]", i),
						Text:              rawText,
						OriginalChars:     origRunes,
						InlineChars:       origRunes,
						ExplicitAddressed: explicitAddressed,
						Route:             route,
					}
				}
			}
		}
	}

	if origRunes > f.maxInlineChars {
		outText := rawText
		inlineRunes := origRunes
		truncated := false

		if isPrefixCommand {
			prefix := route.Prefix + " "
			prefixRunes := utf8.RuneCountInString(prefix)
			if f.maxInlineChars > prefixRunes {
				bodyTruncated, didTrunc, _, _ := TruncateInlineText(route.Body, f.maxInlineChars-prefixRunes)
				if didTrunc {
					outText = prefix + bodyTruncated
					inlineRunes = utf8.RuneCountInString(outText)
					truncated = true
				}
			}
		}
		if !truncated {
			outText, truncated, _, inlineRunes = TruncateInlineText(rawText, f.maxInlineChars)
		}
		if truncated {
			evCopy := ev
			evCopy.Text = outText
			if f.router != nil {
				route = f.router.routeEvent(evCopy, false)
			} else {
				route = (&Router{}).routeEvent(evCopy, false)
			}
			return AdmissionResult{
				Decision:          AdmissionDecisionAllow,
				MatchedRule:       "max_inline_chars",
				Text:              outText,
				Truncated:         true,
				OriginalChars:     origRunes,
				InlineChars:       inlineRunes,
				ExplicitAddressed: explicitAddressed,
				Route:             route,
			}
		}
	}

	return AdmissionResult{
		Decision:          AdmissionDecisionAllow,
		Text:              rawText,
		OriginalChars:     origRunes,
		InlineChars:       origRunes,
		ExplicitAddressed: explicitAddressed,
		Route:             route,
	}
}

func countOtherMentions(ev sdk.Event, utterance string) int {
	distinct := make(map[string]struct{})
	addTarget := func(raw string) {
		clean := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@")))
		if clean == "" || clean == "all" || clean == "所有人" || clean == "所有人(所有人)" {
			return
		}
		distinct[clean] = struct{}{}
	}
	for _, m := range reAnyAtMention.FindAllStringSubmatch(utterance, -1) {
		if len(m) >= 2 {
			addTarget(m[1])
		}
	}
	if ev.Metadata != nil {
		if rawNames := strings.TrimSpace(ev.Metadata[sdk.MetaKeyMentionedNames]); rawNames != "" {
			for _, part := range strings.FieldsFunc(rawNames, func(r rune) bool {
				return r == ',' || r == ';' || r == '，' || r == '；'
			}) {
				addTarget(part)
			}
		}
	}
	count := len(distinct)
	isAtMe := strings.EqualFold(strings.TrimSpace(ev.Kind), "mention")
	if !isAtMe && ev.Metadata != nil {
		evType := strings.ToLower(strings.TrimSpace(ev.Metadata["event_type"]))
		isAtMe = strings.Contains(evType, "_at")
	}
	if isAtMe && count > 0 {
		count--
	}
	return count
}

func isPureCCNoise(ev sdk.Event, utterance string) bool {
	if ev.Metadata != nil && strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeDirect) {
		return false
	}
	mentionCount := len(reAnyAtMention.FindAllStringSubmatch(utterance, -1))
	if ev.Metadata != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(ev.Metadata["mention_count"])); err == nil && n > mentionCount {
			mentionCount = n
		}
	}
	if mentionCount < 3 {
		return false
	}
	if !rePureCCPhrase.MatchString(utterance) {
		return false
	}
	return !reRequestOrAsk.MatchString(utterance)
}

// IsDeferredProvideAck reports whether utterance is a short "I'll grab logs/info in a moment" deferral.
func IsDeferredProvideAck(utterance string) bool {
	if utf8.RuneCountInString(utterance) > 80 {
		return false
	}
	if strings.Contains(utterance, "```") || strings.Contains(utterance, "\n") || strings.ContainsAny(utterance, "?？") {
		return false
	}
	return reDeferredProvide.MatchString(strings.TrimSpace(utterance))
}

// isBroadcastNonTechNotice returns true for `@所有人` / `@all` administrative broadcast notices
// that carry no fault, trace/dlid, HTTP 5xx, stacktrace, or incident/triage signals.
func isBroadcastNonTechNotice(ev sdk.Event, utterance string) bool {
	if ev.Metadata != nil && strings.TrimSpace(ev.Metadata["dlid"]) != "" {
		return false
	}
	hasBroadcastMention := reBroadcastMention.MatchString(utterance)
	if !hasBroadcastMention && ev.Metadata != nil {
		hasBroadcastMention = reBroadcastMention.MatchString(ev.Metadata[sdk.MetaKeyMentionedNames])
	}
	if !hasBroadcastMention {
		return false
	}
	if reBroadcastTechURL.MatchString(utterance) {
		return false
	}
	bareNoURLs := strings.TrimSpace(reGenericURL.ReplaceAllString(reBroadcastMention.ReplaceAllString(utterance, " "), " "))
	if bareNoURLs == "" {
		return true
	}
	return !reBroadcastSignal.MatchString(bareNoURLs)
}

// HasExplicitAgentMention reports whether text contains an explicit @<agent> mention for any registered agent.
func (f *AdmissionFilter) HasExplicitAgentMention(text string) bool {
	if f == nil || f.router == nil {
		return false
	}
	matches := reExplicitMention.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if len(m) > 1 && f.router.HasAgent(m[1]) {
			return true
		}
	}
	return false
}

// TruncateWithResource formats raw using the filter's max_inline_chars budget and Head 65% + Tail 35%
// truncation while preserving any direct agent route prefix and embedding resourceID in the middle marker.
func (f *AdmissionFilter) TruncateWithResource(raw string, route RouteResult, resourceID string) string {
	maxInline := DefaultAdmissionMaxInlineChars
	if f != nil && f.maxInlineChars > 0 {
		maxInline = f.maxInlineChars
	}
	if route.Mode == RouteModeDirect && route.Prefix != "" {
		prefix := route.Prefix + " "
		prefixRunes := utf8.RuneCountInString(prefix)
		if maxInline > prefixRunes {
			bodyTruncated, didTrunc, _, _ := TruncateInlineTextWithResource(route.Body, maxInline-prefixRunes, resourceID)
			if didTrunc {
				return prefix + bodyTruncated
			}
		}
	}
	out, _, _, _ := TruncateInlineTextWithResource(raw, maxInline, resourceID)
	return out
}

// TruncateInlineText performs UTF-8 rune-safe Head (65%) + Tail (35%) truncation so stack-bottom
// panic and root-cause lines are preserved alongside leading context.
func TruncateInlineText(raw string, maxInline int) (truncatedText string, truncated bool, origRunes int, inlineRunes int) {
	return TruncateInlineTextWithResource(raw, maxInline, "")
}

// TruncateInlineTextWithResource performs UTF-8 rune-safe Head (65%) + Tail (35%) truncation,
// embedding resourceID in the middle marker when non-empty.
func TruncateInlineTextWithResource(raw string, maxInline int, resourceID string) (truncatedText string, truncated bool, origRunes int, inlineRunes int) {
	if maxInline <= 0 {
		maxInline = DefaultAdmissionMaxInlineChars
	}
	runes := []rune(raw)
	origRunes = len(runes)
	if origRunes <= maxInline {
		return raw, false, origRunes, origRunes
	}

	resID := strings.TrimSpace(resourceID)
	buildMarker := func(omitted int) string {
		if resID != "" {
			return fmt.Sprintf("\n...[truncated %d chars; resource_id=%s]...\n", omitted, resID)
		}
		return fmt.Sprintf("\n...[truncated %d/%d chars]...\n", omitted, origRunes)
	}

	worstMarker := buildMarker(origRunes)
	worstMarkerRunes := utf8.RuneCountInString(worstMarker)
	if maxInline > worstMarkerRunes+4 {
		keep := maxInline - worstMarkerRunes
		marker := buildMarker(origRunes - keep)
		actualMarkerRunes := utf8.RuneCountInString(marker)
		if keep+actualMarkerRunes > maxInline {
			keep = maxInline - actualMarkerRunes
			marker = buildMarker(origRunes - keep)
		}
		headKeep := (keep * 65) / 100
		if headKeep < 1 {
			headKeep = 1
		}
		tailKeep := keep - headKeep
		if tailKeep < 1 {
			tailKeep = 1
			headKeep = keep - 1
		}
		out := string(runes[:headKeep]) + marker + string(runes[origRunes-tailKeep:])
		return out, true, origRunes, utf8.RuneCountInString(out)
	}

	if maxInline > 4 {
		avail := maxInline - 3
		headKeep := (avail * 65) / 100
		if headKeep < 1 {
			headKeep = 1
		}
		tailKeep := avail - headKeep
		if tailKeep < 1 {
			tailKeep = 1
			headKeep = avail - 1
		}
		out := string(runes[:headKeep]) + "..." + string(runes[origRunes-tailKeep:])
		return out, true, origRunes, utf8.RuneCountInString(out)
	}
	if maxInline == 4 {
		out := string(runes[:1]) + "..."
		return out, true, origRunes, utf8.RuneCountInString(out)
	}
	out := string(runes[:maxInline])
	return out, true, origRunes, utf8.RuneCountInString(out)
}

// EvaluateAdmissionPreview evaluates Stage-1 AdmissionFilter, Router.Parse, and agent admission_mode
// purely in-memory with zero DB writes, zero disk archives, zero channel calls, and zero LLM requests.
func EvaluateAdmissionPreview(cfg config.Config, router *Router, plugins DeclarativeProvider, ev sdk.Event) (AdmissionPreview, error) {
	if router == nil {
		router = NewRouter(&cfg)
		if plugins != nil {
			router.RegisterAgents(plugins.DeclarativeAgents())
		}
	}
	filter, err := NewAdmissionFilter(cfg.Admission, router)
	if err != nil {
		return AdmissionPreview{}, err
	}

	adm := filter.EvaluateEvent(ev)
	route := adm.Route
	channel := guard.NonEmpty(strings.TrimSpace(ev.Channel), "cli")
	actor := strings.TrimSpace(ev.ActorID)
	ownerAllowed := guard.HasConfiguredOwnerIDs(cfg.Gate.OwnerIDs) && router.IsOwnerAllowed(actor)

	truncated := adm.Truncated
	matchedRule := adm.MatchedRule
	if !truncated && cfg.Admission.Enabled && ev.UntrustedPayload != "" {
		if _, payloadTrunc, _, _ := TruncateInlineText(ev.UntrustedPayload, filter.maxInlineChars); payloadTrunc {
			truncated = true
			if matchedRule == "" {
				matchedRule = "max_inline_chars"
			}
		}
	}

	preview := AdmissionPreview{
		MatchedRule:       matchedRule,
		AdmissionEnabled:  cfg.Admission.Enabled,
		Truncated:         truncated,
		OriginalChars:     adm.OriginalChars,
		InlineChars:       adm.InlineChars,
		ExplicitAddressed: adm.ExplicitAddressed,
		Channel:           channel,
		Actor:             actor,
		OwnerAllowed:      ownerAllowed,
		Route:             route,
	}

	if adm.Decision == AdmissionDecisionIgnore || route.Mode == RouteModeIgnore {
		preview.Decision = AdmissionDecisionIgnored
		preview.MatchedRule = guard.NonEmpty(matchedRule, guard.NonEmpty(route.Action, "empty_message"))
		preview.Reason = guard.NonEmpty(adm.Reason, guard.NonEmpty(route.Action, "empty_message"))
		return preview, nil
	}

	if route.Mode == RouteModeControl {
		preview.Decision = AdmissionDecisionControl
		preview.Reason = "deterministic control command: " + route.Action
		return preview, nil
	}

	targetAgent := route.AgentName
	admMode := ResolveAgentAdmissionMode(&cfg, plugins, targetAgent)
	observeShadow := admMode == config.AdmissionModeObserve

	preview.TargetAgent = targetAgent
	preview.AdmissionMode = admMode
	preview.ObserveShadow = observeShadow
	if observeShadow {
		preview.Decision = AdmissionDecisionObserveShadow
		preview.Reason = fmt.Sprintf("agent %q is configured with admission_mode=observe", targetAgent)
	} else {
		preview.Decision = AdmissionDecisionAllow
		if truncated {
			preview.Reason = fmt.Sprintf("admitted for agent %q (inline text truncated from %d to %d chars)", targetAgent, adm.OriginalChars, adm.InlineChars)
		} else {
			preview.Reason = fmt.Sprintf("admitted for agent %q", targetAgent)
		}
	}
	return preview, nil
}

// RouteDryRunResult captures a zero-side-effect single-event evaluation of Stage-1 admission,
// layered event routing, agent admission_mode, and optional Stage-2 IntentClassifier.
type RouteDryRunResult struct {
	Allowed           bool                  `json:"allowed"`
	Decision          string                `json:"decision"`
	MatchedLayer      string                `json:"matched_layer"`
	MatchedRule       string                `json:"matched_rule,omitempty"`
	Reason            string                `json:"reason,omitempty"`
	TargetAgent       string                `json:"target_agent"`
	Mode              string                `json:"mode"`
	AdmissionMode     string                `json:"admission_mode,omitempty"`
	ObserveShadow     bool                  `json:"observe_shadow,omitempty"`
	OwnerAllowed      bool                  `json:"owner_allowed"`
	ExplicitAddressed bool                  `json:"explicit_addressed"`
	Route             RouteResult           `json:"route"`
	Stage2Intent      *IntentClassification `json:"stage2_intent,omitempty"`
	LatencyUS         int64                 `json:"latency_us"`
}

// EvaluateRouteDryRun runs a strictly zero-side-effect dry-run of AdmissionFilter + Router + optional Stage-2 classifier.
func EvaluateRouteDryRun(
	ctx context.Context,
	cfg config.Config,
	router *Router,
	plugins DeclarativeProvider,
	classifier IntentClassifier,
	ev sdk.Event,
) (RouteDryRunResult, error) {
	start := time.Now()
	preview, err := EvaluateAdmissionPreview(cfg, router, plugins, ev)
	if err != nil {
		return RouteDryRunResult{}, err
	}

	allowed := preview.Decision != AdmissionDecisionIgnored
	var stage2 *IntentClassification
	chatType := ""
	if ev.Metadata != nil {
		chatType = strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType])
	}
	if allowed &&
		preview.Route.Mode != RouteModeControl &&
		preview.Route.Prefix == "" &&
		strings.EqualFold(chatType, sdk.ChatTypeGroup) &&
		classifier != nil &&
		classifier.Enabled() {
		utteranceOnly, _ := guard.SplitQuotedUtterance(ev)
		hasClue := strings.TrimSpace(ev.UntrustedPayload) != "" || len(ev.Attachments) > 0
		verdict := classifier.Classify(ctx, utteranceOnly, hasClue)
		stage2 = &verdict
		if !verdict.FellOpen && verdict.Intent == IntentIgnore {
			allowed = false
			preview.Decision = AdmissionDecisionIgnored
			preview.MatchedRule = "stage2_ignore"
			preview.Reason = fmt.Sprintf("intent=ignore confidence=%.2f", verdict.Confidence)
			preview.TargetAgent = ""
		} else if !verdict.FellOpen && router != nil {
			router.ApplyDispatchPolicies(ctx, ev, &preview.Route, nil, sdk.DispatchPolicyStagePostClassify, utteranceOnly, verdict.Intent)
		}
	}

	if allowed && router != nil {
		if dec, handled := router.EvaluateDispatchPolicies(ctx, sdk.DispatchPolicyRequest{
			Stage:     sdk.DispatchPolicyStageOpsGuard,
			Event:     ev,
			Text:      ev.Text,
			AgentName: preview.TargetAgent,
			Metadata:  ev.Metadata,
		}); handled && dec.Block {
			allowed = false
			preview.Decision = AdmissionDecisionIgnored
			preview.MatchedRule = dec.BlockCode
			preview.Reason = dec.BlockReason
		}
	}

	latencyUS := time.Since(start).Microseconds()
	if latencyUS < 0 {
		latencyUS = 0
	}
	mode := preview.Route.Mode
	if !allowed {
		mode = RouteModeIgnore
	}
	return RouteDryRunResult{
		Allowed:           allowed,
		Decision:          preview.Decision,
		MatchedLayer:      preview.Route.MatchedLayer,
		MatchedRule:       preview.MatchedRule,
		Reason:            preview.Reason,
		TargetAgent:       preview.TargetAgent,
		Mode:              mode,
		AdmissionMode:     preview.AdmissionMode,
		ObserveShadow:     preview.ObserveShadow,
		OwnerAllowed:      preview.OwnerAllowed,
		ExplicitAddressed: preview.ExplicitAddressed,
		Route:             preview.Route,
		Stage2Intent:      stage2,
		LatencyUS:         latencyUS,
	}, nil
}

// ResolveAgentAdmissionMode resolves the effective admission_mode for agentName across cfg and optional plugins.
func ResolveAgentAdmissionMode(cfg *config.Config, plugins DeclarativeProvider, agentName string) string {
	trimmed := strings.TrimSpace(agentName)
	if trimmed == "" {
		return config.AdmissionModeAuto
	}
	if cfg != nil {
		if mode := lookupAgentAdmissionMode(cfg.Agents, trimmed); mode != "" {
			return mode
		}
	}
	if plugins != nil {
		if mode := lookupAgentAdmissionMode(plugins.DeclarativeAgents(), trimmed); mode != "" {
			return mode
		}
	}
	return config.AdmissionModeAuto
}

func lookupAgentAdmissionMode(agents map[string]config.AgentConfig, agentName string) string {
	if len(agents) == 0 {
		return ""
	}
	if ag, ok := agents[agentName]; ok {
		if mode := strings.ToLower(strings.TrimSpace(ag.AdmissionMode)); mode != "" {
			return mode
		}
		return ""
	}
	keys := make([]string, 0, len(agents))
	for k := range agents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.EqualFold(k, agentName) {
			if mode := strings.ToLower(strings.TrimSpace(agents[k].AdmissionMode)); mode != "" {
				return mode
			}
			return ""
		}
	}
	return ""
}

// NormalizeAckText normalizes an acknowledgement utterance for deterministic PureAckSet matching.
func NormalizeAckText(trimmed string) string {
	fields := strings.Fields(strings.ToLower(trimmed))
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	for {
		next := strings.TrimRight(joined, ".。!！~～ ")
		if next == joined {
			return next
		}
		joined = next
	}
}

// SanitizeRequestID normalizes reqID into a safe filename/resource identifier token.
func SanitizeRequestID(reqID string) string {
	trimmed := strings.TrimSpace(reqID)
	if trimmed == "" {
		return "event"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "event"
	}
	return out
}
