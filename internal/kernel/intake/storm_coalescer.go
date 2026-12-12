package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameTaskHandbackFollowup splits a mis-grouped follow-up into an independent store.Task.
	ToolNameTaskHandbackFollowup = "task__handback_followup"
	toolActionHandbackFollowup   = "handback_followup"

	// MetricStatusCoalesced is the dispatch/audit status recorded for coalesced storm followers.
	MetricStatusCoalesced = "coalesced"
	minSharedStormTokens  = 2
	minStormJaccard       = 0.5

	// Three-state followup gate verdicts.
	FollowupVerdictSameTopic        = "same_topic_followup"
	FollowupVerdictNewTopic         = "new_topic"
	FollowupVerdictResolvedOrIgnore = "resolved_or_ignore"

	instanceFamilyJobID = "job_id"
	instanceFamilyDLID  = "dlid"
)

var (
	reInstanceKV          = regexp.MustCompile(`(?i)\b(x-trace-id|trace[_-]?id|x-request-id|req(?:uest)?[_-]?id|job[_-]?id|task[_-]?id|order[_-]?id|dlid|dag[_-]?id|live[_-]?id|seq(?:uence)?[_-]?id|span[_-]?id)\s*[:=：]\s*["']?([A-Za-z0-9._:/-]{2,128})["']?`)
	rePrefixedInstanceID  = regexp.MustCompile(`(?i)\b(dlid|job|task|dag|trace|request|req|live|sentence|seq)[_-]([A-Za-z0-9_.-]{2,64})\b`)
	reHTTP5xx             = regexp.MustCompile(`(?i)\b(?:http[/\s_-]*)?(50\d)\b`)
	reSvcHyphen           = regexp.MustCompile(`(?i)\b([a-z][a-z0-9]*(?:-[a-z0-9]+)+)\b`)
	reErrIdent            = regexp.MustCompile(`\b([A-Za-z0-9_]*(?:Error|Exception|Panic|Fault|Failure|Timeout))\b`)
	reSafeTaskID          = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,96}$`)
	reFollowupResolved    = regexp.MustCompile(`(?i)(?:已经好了|已好了|好了(?:不用|不需要|没事)|不用看了|不用看啦|不用查了|不用查啦|不用管了|已恢复|已经恢复|恢复了|恢复正常|已解决|已经解决|我自己搞定了|自己搞定了|搞定了|没事了|误报|虚惊一场|算了不用|先不用看|先不用查|不用排查了|\b(?:resolved|fixed\s+now|self[- ]resolved|false\s+alarm|never\s*mind|nevermind|ignore\s+this|no\s+longer\s+(?:an\s+issue|needed)|all\s+good\s+now)\b)`)
	reFollowupStillBroken = regexp.MustCompile(`(?i)(?:没好|还没好|未好|未恢复|没恢复|还没恢复|没有(?:好|恢复|解决)|无法(?:恢复|解决)|不能(?:恢复|解决)|未能(?:恢复|解决)|尚未(?:恢复|解决)|仍未|还是没有|没解决|未解决|又报错|又挂|还是报|还是失败|依然报错|仍然报错|还是不行|还有问题|另一个|顺便问|顺便查|\b(?:still\s+(?:broken|failing|erroring|down)|not\s+(?:fixed|resolved)|another\s+(?:issue|error|bug))\b)`)
	reFollowupInterrog    = regexp.MustCompile(`(?i)(?:[?？]|吗|么|呢|什么时候|啥时候|多久|能否|能不能|是否|有没有|是不是|怎么还没|\b(?:why|when|how|can\s+you|could\s+you)\b)`)
)

var cjkSymptomMap = []struct {
	phrase    string
	canonical string
}{
	{"网关超时", "err:timeout"},
	{"连接超时", "err:timeout"},
	{"请求超时", "err:timeout"},
	{"超时", "err:timeout"},
	{"拒绝连接", "err:conn_refused"},
	{"连接失败", "err:conn_failed"},
	{"内存溢出", "err:oom"},
	{"死锁", "err:deadlock"},
	{"空指针", "err:nil_pointer"},
	{"服务不可用", "err:unavailable"},
	{"不可用", "err:unavailable"},
	{"宕机", "err:down"},
	{"崩溃", "err:crash"},
	{"限流", "err:rate_limit"},
	{"过载", "err:overload"},
}

var cjkStopPhrases = []string{
	"异常", "报错", "告警", "失败", "错误", "故障", "问题",
	"麻烦", "帮看", "看看", "一下", "请问", "现在", "出现", "一直", "偶现",
}

var asciiComponentStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "into": {}, "this": {}, "that": {},
	"have": {}, "has": {}, "had": {}, "are": {}, "was": {}, "were": {}, "can": {}, "could": {},
	"not": {}, "but": {}, "all": {}, "any": {}, "our": {}, "your": {}, "you": {}, "who": {},
	"why": {}, "how": {}, "when": {}, "where": {}, "what": {},
	"http": {}, "https": {}, "url": {}, "uri": {}, "tcp": {}, "udp": {},
	"please": {}, "help": {}, "check": {}, "look": {}, "investigate": {}, "review": {},
	"error": {}, "errors": {}, "err": {}, "fail": {}, "failed": {}, "failure": {}, "fault": {},
	"alert": {}, "alerts": {}, "alarm": {}, "issue": {}, "problem": {}, "bug": {}, "incident": {},
	"request": {}, "requests": {}, "req": {}, "response": {}, "status": {}, "code": {},
	"msg": {}, "message": {}, "log": {}, "logs": {}, "line": {}, "time": {}, "now": {},
	"ops": {}, "bot": {}, "dev": {}, "ask": {}, "pm": {}, "service": {}, "server": {}, "gateway": {},
}

var asciiErrorAliases = map[string]string{
	"panic":                "err:panic",
	"timeout":              "err:timeout",
	"timedout":             "err:timeout",
	"etimedout":            "err:timeout",
	"deadline_exceeded":    "err:timeout",
	"deadlock":             "err:deadlock",
	"econnrefused":         "err:conn_refused",
	"connection_refused":   "err:conn_refused",
	"oom":                  "err:oom",
	"oomkilled":            "err:oom",
	"out_of_memory":        "err:oom",
	"crashloopbackoff":     "err:crash",
	"sigsegv":              "err:crash",
	"nullpointerexception": "err:nil_pointer",
	"nil_pointer":          "err:nil_pointer",
	"unavailable":          "err:unavailable",
	"service_unavailable":  "err:unavailable",
	"bad_gateway":          "err:502",
	"gateway_timeout":      "err:timeout",
	"rate_limit":           "err:rate_limit",
	"too_many_requests":    "err:rate_limit",
}

// IncidentSignature holds normalized symptom/service tokens and per-family instance IDs.
type IncidentSignature struct {
	Tokens           []string          `json:"tokens"`
	InstanceIDs      map[string]string `json:"instance_ids,omitempty"`
	HasErrorSignal   bool              `json:"has_error_signal"`
	HasTargetContext bool              `json:"has_target_context,omitempty"`
}

// StormParticipant identifies an actor/message attached to an active StormFlight.
type StormParticipant struct {
	ActorID   string `json:"actor_id"`
	ActorName string `json:"actor_name,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// ExtractIncidentSignature extracts normalized error/service tokens and per-family instance IDs.
func ExtractIncidentSignature(text string, meta map[string]string) IncidentSignature {
	return ExtractIncidentSignatureWithHints(text, meta, nil)
}

// ExtractIncidentSignatureWithHints extracts normalized error/service tokens, per-family instance IDs,
// and optional per-route domain keyword hints into the incident signature.
func ExtractIncidentSignatureWithHints(text string, meta map[string]string, hints []string) IncidentSignature {
	instances := make(map[string]string)
	for _, m := range reInstanceKV.FindAllStringSubmatch(text, -1) {
		if len(m) < 3 {
			continue
		}
		fam := canonicalInstanceFamily(m[1])
		val := strings.ToLower(strings.Trim(strings.TrimSpace(m[2]), `.,;)]}"'`))
		if fam != "" && val != "" {
			instances[fam] = val
		}
	}
	scrubbed := reInstanceKV.ReplaceAllString(text, " ")
	for rawKey, fam := range map[string]string{
		"trace_id": "trace_id",
		"req_id":   "request_id",
		"job_id":   instanceFamilyJobID,
		"task_id":  "task_id",
		"order_id": "order_id",
		"dlid":     instanceFamilyDLID,
		"dag_id":   "dag_id",
		"live_id":  "live_id",
		"seq_id":   "seq_id",
		"span_id":  "span_id",
	} {
		if v := strings.ToLower(strings.TrimSpace(meta[rawKey])); v != "" {
			if _, exists := instances[fam]; !exists {
				instances[fam] = normalizeInstanceValue(fam, v)
			}
		}
	}
	for _, m := range rePrefixedInstanceID.FindAllStringSubmatch(scrubbed, -1) {
		if len(m) < 3 {
			continue
		}
		fam := canonicalInstanceFamily(m[1])
		cleanSuffix := strings.Trim(strings.TrimSpace(m[2]), `.,;)]}"'_-`)
		if fam == "" || cleanSuffix == "" || !isValidPrefixedInstanceSuffix(fam, cleanSuffix) {
			continue
		}
		if _, exists := instances[fam]; !exists {
			instances[fam] = normalizeInstanceValue(fam, strings.ToLower(cleanSuffix))
		}
	}
	tokenSet := make(map[string]struct{})
	hasErr := false
	hasTarget := len(instances) > 0
	addTok := func(tok string, isErr bool) {
		if tok == "" {
			return
		}
		tokenSet[tok] = struct{}{}
		if isErr {
			hasErr = true
		} else {
			hasTarget = true
		}
	}

	for _, m := range reHTTP5xx.FindAllStringSubmatch(scrubbed, -1) {
		if len(m) >= 2 {
			addTok("err:"+m[1], true)
		}
	}
	for _, m := range reErrIdent.FindAllStringSubmatch(scrubbed, -1) {
		if len(m) >= 2 {
			low := strings.ToLower(m[1])
			if canon, ok := asciiErrorAliases[low]; ok {
				addTok(canon, true)
			} else if low != "error" && low != "failure" {
				addTok("err:"+low, true)
			}
		}
	}

	for _, m := range reSvcHyphen.FindAllStringSubmatch(scrubbed, -1) {
		if len(m) >= 2 {
			cand := strings.ToLower(m[1])
			if strings.HasPrefix(cand, "x-") || strings.HasPrefix(cand, "utf-") || strings.HasPrefix(cand, "sha-") {
				continue
			}
			addTok("svc:"+cand, false)
		}
	}

	withoutHyphenSvcs := reSvcHyphen.ReplaceAllString(scrubbed, " ")
	lowerText := strings.ToLower(withoutHyphenSvcs)
	normalizedPhrases := strings.NewReplacer(
		"nil pointer", "nil_pointer",
		"connection refused", "connection_refused",
		"deadline exceeded", "deadline_exceeded",
		"out of memory", "out_of_memory",
		"service unavailable", "service_unavailable",
		"bad gateway", "bad_gateway",
		"gateway timeout", "gateway_timeout",
		"timed out", "timedout",
		"too many requests", "too_many_requests",
		"rate limit", "rate_limit",
	).Replace(lowerText)

	wordSplitter := func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_')
	}
	for _, w := range strings.FieldsFunc(normalizedPhrases, wordSplitter) {
		if canon, ok := asciiErrorAliases[w]; ok {
			addTok(canon, true)
			continue
		}
		if len(w) < 3 || isDigitsOnly(w) {
			continue
		}
		if _, stop := asciiComponentStopwords[w]; stop {
			continue
		}
		if _, errIdent := tokenSet["err:"+w]; errIdent {
			continue
		}
		addTok("id:"+w, false)
	}

	cjkWork := scrubbed
	for _, item := range cjkSymptomMap {
		if strings.Contains(cjkWork, item.phrase) {
			addTok(item.canonical, true)
			cjkWork = strings.ReplaceAll(cjkWork, item.phrase, " ")
		}
	}
	for _, stop := range cjkStopPhrases {
		cjkWork = strings.ReplaceAll(cjkWork, stop, " ")
	}
	for _, bg := range extractCJKBigrams(cjkWork) {
		addTok("cjk:"+bg, false)
	}
	if len(hints) > 0 {
		lowRaw := strings.ToLower(text)
		for _, hint := range hints {
			norm := strings.ToLower(strings.TrimSpace(hint))
			if norm != "" && strings.Contains(lowRaw, norm) {
				addTok("hint:"+norm, false)
			}
		}
	}

	tokens := make([]string, 0, len(tokenSet))
	for tok := range tokenSet {
		tokens = append(tokens, tok)
	}
	sort.Strings(tokens)

	var outInst map[string]string
	if len(instances) > 0 {
		outInst = instances
	}
	return IncidentSignature{
		Tokens:           tokens,
		InstanceIDs:      outInst,
		HasErrorSignal:   hasErr,
		HasTargetContext: hasTarget,
	}
}

func isDigitsOnly(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func extractCJKBigrams(text string) []string {
	var run []rune
	var out []string
	flush := func() {
		if len(run) >= 2 {
			for i := 0; i+1 < len(run) && len(out) < 16; i++ {
				out = append(out, string(run[i:i+2]))
			}
		}
		run = run[:0]
	}
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func canonicalInstanceFamily(raw string) string {
	low := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", "_"))
	switch low {
	case "trace", "trace_id", "traceid", "x_trace_id":
		return "trace_id"
	case "req", "request", "req_id", "reqid", "request_id", "requestid", "x_request_id":
		return "request_id"
	case "job", instanceFamilyJobID, "jobid":
		return instanceFamilyJobID
	case "task", "task_id", "taskid":
		return "task_id"
	case "order", "order_id", "orderid":
		return "order_id"
	case instanceFamilyDLID:
		return instanceFamilyDLID
	case "dag", "dag_id", "dagid":
		return "dag_id"
	case "live", "live_id", "liveid":
		return "live_id"
	case "seq", "sentence", "sequence", "seq_id", "sequence_id":
		return "seq_id"
	case "span", "span_id", "spanid":
		return "span_id"
	default:
		return ""
	}
}

func normalizeInstanceValue(family, rawVal string) string {
	val := strings.ToLower(strings.Trim(strings.TrimSpace(rawVal), "._-"))
	if family == instanceFamilyDLID {
		for _, pfx := range []string{"dlid_", "dlid-"} {
			if strings.HasPrefix(val, pfx) {
				val = strings.Trim(strings.TrimPrefix(val, pfx), "._-")
				break
			}
		}
	}
	return val
}

func isValidPrefixedInstanceSuffix(family, suffix string) bool {
	low := strings.ToLower(strings.TrimSpace(suffix))
	if low == "" || low == "id" || low == "ids" {
		return false
	}
	if _, stop := asciiComponentStopwords[low]; stop {
		return false
	}
	if family == instanceFamilyDLID {
		return len(low) >= 2
	}
	for i := 0; i < len(low); i++ {
		if low[i] >= '0' && low[i] <= '9' {
			return true
		}
	}
	return false
}

// ConflictingInstanceIDFamilies returns sorted instance-ID family names where a and b specify differing values.
func ConflictingInstanceIDFamilies(a, b map[string]string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	var conflicts []string
	for fam, valA := range a {
		if valB, ok := b[fam]; ok && valA != "" && valB != "" && valA != valB {
			conflicts = append(conflicts, fam)
		}
	}
	sort.Strings(conflicts)
	return conflicts
}

// HasInstanceConflict returns true if a and b specify the same instance-ID family with different values.
func HasInstanceConflict(a, b map[string]string) bool {
	return len(ConflictingInstanceIDFamilies(a, b)) > 0
}

// FollowupCandidateTask represents an active in-progress candidate task/issue evaluated by the followup gate.
type FollowupCandidateTask struct {
	TaskID      string            `json:"task_id"`
	ExternalID  string            `json:"external_id,omitempty"`
	Title       string            `json:"title"`
	Description string            `json:"description,omitempty"`
	ActorID     string            `json:"actor_id,omitempty"`
	ActorName   string            `json:"actor_name,omitempty"`
	ThreadID    string            `json:"thread_id,omitempty"`
	MessageIDs  []string          `json:"message_ids,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// FollowupGateDecision captures the three-state deterministic followup classification verdict
// and any split or 0-token self-healing close side effect.
type FollowupGateDecision struct {
	Verdict           string            `json:"verdict"` // same_topic_followup | new_topic | resolved_or_ignore
	Reason            string            `json:"reason"`
	Source            string            `json:"source"`
	ShouldSplit       bool              `json:"should_split,omitempty"`
	ShouldCloseZero   bool              `json:"should_close_zero,omitempty"`
	ConflictingIDs    []string          `json:"conflicting_ids,omitempty"`
	SharedInstanceIDs map[string]string `json:"shared_instance_ids,omitempty"`
	SplitTaskID       string            `json:"split_task_id,omitempty"`
	ClosedTaskID      string            `json:"closed_task_id,omitempty"`
}

// EvaluateFollowupGate evaluates an inbound followup event against an active candidate task across
// three deterministic states: same_topic_followup, new_topic, or resolved_or_ignore.
func EvaluateFollowupGate(ev sdk.Event, candidate FollowupCandidateTask) FollowupGateDecision {
	utterance, _ := guard.SplitQuotedUtterance(ev)
	msgText := strings.TrimSpace(utterance)
	if msgText == "" {
		msgText = strings.TrimSpace(ev.Text)
	}
	hasMedia := len(ev.Attachments) > 0
	evSig := ExtractIncidentSignature(msgText, ev.Metadata)

	if isDeterministicFollowupResolvedOrIgnore(msgText, evSig.InstanceIDs, hasMedia) {
		return FollowupGateDecision{
			Verdict:         FollowupVerdictResolvedOrIgnore,
			Reason:          "message signals self-resolved, false alarm, or pure ack; closing with 0 tokens",
			Source:          "deterministic",
			ShouldCloseZero: true,
		}
	}

	candBlob := strings.TrimSpace(strings.Join([]string{
		candidate.TaskID,
		candidate.ExternalID,
		candidate.Title,
		candidate.Description,
	}, " "))
	candSig := ExtractIncidentSignature(candBlob, candidate.Metadata)

	if conflicts := ConflictingInstanceIDFamilies(evSig.InstanceIDs, candSig.InstanceIDs); len(conflicts) > 0 {
		return FollowupGateDecision{
			Verdict:        FollowupVerdictNewTopic,
			Reason:         fmt.Sprintf("mutually exclusive instance/job ID conflict on %s; splitting into new ticket", strings.Join(conflicts, ", ")),
			Source:         "deterministic",
			ShouldSplit:    true,
			ConflictingIDs: conflicts,
		}
	}

	if isExplicitReplyToCandidate(ev, candidate) {
		return FollowupGateDecision{
			Verdict: FollowupVerdictSameTopic,
			Reason:  "explicit reply to candidate task message",
			Source:  "deterministic",
		}
	}

	if shared := sharedInstanceIDMap(evSig.InstanceIDs, candSig.InstanceIDs); len(shared) > 0 {
		return FollowupGateDecision{
			Verdict:           FollowupVerdictSameTopic,
			Reason:            "shared unique instance/job identifier without conflict",
			Source:            "deterministic",
			SharedInstanceIDs: shared,
		}
	}

	if ShouldCoalesceSignatures(evSig, candSig) {
		return FollowupGateDecision{
			Verdict: FollowupVerdictSameTopic,
			Reason:  "matching incident symptom tokens without instance conflict",
			Source:  "deterministic",
		}
	}

	if isSameFollowupSender(ev, candidate) {
		return FollowupGateDecision{
			Verdict: FollowupVerdictSameTopic,
			Reason:  "same sender continuation inside active followup window",
			Source:  "deterministic",
		}
	}

	return FollowupGateDecision{
		Verdict:     FollowupVerdictNewTopic,
		Reason:      "distinct sender without reply reference or shared incident/instance clues",
		Source:      "deterministic",
		ShouldSplit: true,
	}
}

// ApplyFollowupGate evaluates the three-state followup gate and applies deterministic store actions:
// - new_topic (e.g. mutually exclusive job/instance ID conflict): idempotently splits a new task via handback.
// - resolved_or_ignore: executes a 0-token self-healing close on the candidate task.
func ApplyFollowupGate(
	ctx context.Context,
	tasks store.TaskStore,
	audits store.AuditStore,
	defaultAgent string,
	ev sdk.Event,
	candidate FollowupCandidateTask,
) (FollowupGateDecision, error) {
	dec := EvaluateFollowupGate(ev, candidate)
	parentID := strings.TrimSpace(candidate.TaskID)
	if store.IsNil(tasks) || parentID == "" {
		return dec, nil
	}

	switch dec.Verdict {
	case FollowupVerdictNewTopic:
		if !dec.ShouldSplit {
			return dec, nil
		}
		followupText := strings.TrimSpace(ev.Text)
		if followupText == "" {
			followupText, _ = guard.SplitQuotedUtterance(ev)
		}
		if followupText == "" {
			followupText = "Split followup"
		}
		res, _, err := splitHandbackFollowupTask(ctx, tasks, audits, defaultAgent, parentID, followupText, dec.Reason, nil)
		if err != nil {
			return dec, err
		}
		dec.SplitTaskID = res.ID
		return dec, nil

	case FollowupVerdictResolvedOrIgnore:
		if !dec.ShouldCloseZero {
			return dec, nil
		}
		if err := tasks.UpdateTaskStatus(ctx, parentID, store.TaskStatusClosed, "", 0, "", ""); err != nil {
			return dec, err
		}
		dec.ClosedTaskID = parentID
		if audits != nil && !store.IsNil(audits) {
			_ = audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     guard.NonEmpty(strings.TrimSpace(ev.ActorID), "system"),
				Action:    "task.followup_self_heal_close",
				Target:    parentID,
				Status:    store.TaskStatusClosed,
				Summary:   dec.Reason,
			})
		}
		return dec, nil

	default:
		return dec, nil
	}
}

func isDeterministicFollowupResolvedOrIgnore(text string, instances map[string]string, hasMedia bool) bool {
	bare := strings.TrimSpace(reAnyAtMention.ReplaceAllString(text, " "))
	if bare == "" {
		return !hasMedia
	}
	if len(instances) == 0 && !hasMedia {
		if _, isAck := PureAckSet[NormalizeAckText(bare)]; isAck {
			return true
		}
		if IsDeferredProvideAck(bare) {
			return true
		}
	}
	if reFollowupResolved.MatchString(bare) &&
		!reFollowupStillBroken.MatchString(bare) &&
		!reFollowupInterrog.MatchString(bare) {
		return true
	}
	return false
}

func isExplicitReplyToCandidate(ev sdk.Event, candidate FollowupCandidateTask) bool {
	if ev.Metadata == nil {
		return false
	}
	replyTo := strings.TrimSpace(guard.NonEmpty(ev.Metadata[sdk.MetaKeyReplyTo], ev.Metadata["reply_to_message_id"]))
	if replyTo == "" {
		return false
	}
	for _, mid := range candidate.MessageIDs {
		if strings.TrimSpace(mid) == replyTo {
			return true
		}
	}
	if candidate.Metadata != nil {
		for _, k := range []string{"message_id", "last_message_id"} {
			if strings.TrimSpace(candidate.Metadata[k]) == replyTo {
				return true
			}
		}
		for _, tok := range strings.Split(candidate.Metadata["message_ids"], ",") {
			if strings.TrimSpace(tok) == replyTo {
				return true
			}
		}
	}
	return false
}

func isSameFollowupSender(ev sdk.Event, candidate FollowupCandidateTask) bool {
	evActor := strings.TrimSpace(ev.ActorID)
	candActor := strings.TrimSpace(candidate.ActorID)
	if candActor == "" && candidate.Metadata != nil {
		candActor = strings.TrimSpace(guard.NonEmpty(candidate.Metadata["sender_user_id"], candidate.Metadata["requested_by_user_id"]))
	}
	if evActor != "" && candActor != "" {
		return evActor == candActor
	}
	evName := strings.TrimSpace(ev.ActorName)
	candName := strings.TrimSpace(candidate.ActorName)
	if candName == "" && candidate.Metadata != nil {
		candName = strings.TrimSpace(candidate.Metadata["sender"])
	}
	return evName != "" && candName != "" && evName == candName
}

func sharedInstanceIDMap(a, b map[string]string) map[string]string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	var shared map[string]string
	for fam, valA := range a {
		if valB, ok := b[fam]; ok && valA != "" && valA == valB {
			if shared == nil {
				shared = make(map[string]string)
			}
			shared[fam] = valA
		}
	}
	return shared
}

// ShouldCoalesceSignatures evaluates error signal presence, zero instance-ID conflict,
// shared target/component overlap, >= 2 shared normalized tokens, and Jaccard similarity >= 0.5.
func ShouldCoalesceSignatures(a, b IncidentSignature) bool {
	if !a.HasErrorSignal || !b.HasErrorSignal {
		return false
	}
	if HasInstanceConflict(a.InstanceIDs, b.InstanceIDs) {
		return false
	}
	if len(a.Tokens) < minSharedStormTokens || len(b.Tokens) < minSharedStormTokens {
		return false
	}
	setA := make(map[string]struct{}, len(a.Tokens))
	for _, t := range a.Tokens {
		setA[t] = struct{}{}
	}
	shared := 0
	sharedTarget := 0
	union := len(setA)
	for _, t := range b.Tokens {
		if _, ok := setA[t]; ok {
			shared++
			if !strings.HasPrefix(t, "err:") {
				sharedTarget++
			}
		} else {
			union++
		}
	}
	if shared < minSharedStormTokens || union == 0 {
		return false
	}
	if (a.HasTargetContext || b.HasTargetContext) && sharedTarget == 0 && !hasSharedInstanceID(a.InstanceIDs, b.InstanceIDs) {
		return false
	}
	return float64(shared)/float64(union) >= minStormJaccard
}

func hasSharedInstanceID(a, b map[string]string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for fam, valA := range a {
		if valB, ok := b[fam]; ok && valA != "" && valA == valB {
			return true
		}
	}
	return false
}

// StormFlight tracks an active in-flight leader incident execution and its coalesced followers.
type StormFlight struct {
	bucketKey string
	leader    StormParticipant
	sig       IncidentSignature
	startedAt time.Time
	done      chan struct{}

	mu           sync.Mutex
	completed    bool
	participants []StormParticipant
	result       sdk.DispatchResult
	reply        string
	err          error

	flightID  string
	waitFn    func(context.Context) error
	outcomeFn func() (sdk.DispatchResult, string, string, error)
}

// Wait blocks until the leader flight completes or ctx is canceled.
func (f *StormFlight) Wait(ctx context.Context) error {
	if f == nil {
		return nil
	}
	if f.waitFn != nil {
		return f.waitFn(ctx)
	}
	select {
	case <-f.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Outcome returns the completed leader dispatch result, consolidated reply, leader threadID, and error.
func (f *StormFlight) Outcome() (sdk.DispatchResult, string, string, error) {
	if f == nil {
		return sdk.DispatchResult{}, "", "", nil
	}
	if f.outcomeFn != nil {
		return f.outcomeFn()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result, f.reply, f.leader.ThreadID, f.err
}

// StormCoordinator abstracts active storm flight tracking and follower coalescing
// between zero-overhead single-node in-memory state and distributed multi-replica backends.
type StormCoordinator interface {
	ActiveFollowerCount(ctx context.Context, now time.Time) int
	MatchesActiveFlight(ctx context.Context, bucketKey string, sig IncidentSignature, now time.Time, window time.Duration) bool
	AcquireOrCoalesce(ctx context.Context, bucketKey string, part StormParticipant, sig IncidentSignature, now time.Time, window time.Duration) (flight *StormFlight, isLeader, coalesced bool)
	CompleteFlight(ctx context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant)
}

type inMemoryStormCoordinator struct {
	mu      sync.Mutex
	flights map[string][]*StormFlight
}

func newInMemoryStormCoordinator() *inMemoryStormCoordinator {
	return &inMemoryStormCoordinator{
		flights: make(map[string][]*StormFlight),
	}
}

func (m *inMemoryStormCoordinator) ActiveFollowerCount(_ context.Context, _ time.Time) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	total := 0
	for _, list := range m.flights {
		for _, fl := range list {
			fl.mu.Lock()
			if !fl.completed && len(fl.participants) > 1 {
				total += len(fl.participants) - 1
			}
			fl.mu.Unlock()
		}
	}
	return total
}

func (m *inMemoryStormCoordinator) MatchesActiveFlight(_ context.Context, bucketKey string, sig IncidentSignature, now time.Time, window time.Duration) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cand := range m.flights[bucketKey] {
		cand.mu.Lock()
		matched := !cand.completed && now.Sub(cand.startedAt) <= window && ShouldCoalesceSignatures(cand.sig, sig)
		cand.mu.Unlock()
		if matched {
			return true
		}
	}
	return false
}

func (m *inMemoryStormCoordinator) AcquireOrCoalesce(_ context.Context, bucketKey string, part StormParticipant, sig IncidentSignature, now time.Time, window time.Duration) (flight *StormFlight, isLeader, coalesced bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	active := m.flights[bucketKey]
	kept := active[:0]
	for _, cand := range active {
		cand.mu.Lock()
		alive := !cand.completed && now.Sub(cand.startedAt) <= window
		if alive {
			kept = append(kept, cand)
			if ShouldCoalesceSignatures(cand.sig, sig) {
				cand.participants = append(cand.participants, part)
				cand.mu.Unlock()
				m.flights[bucketKey] = kept
				return cand, false, true
			}
		}
		cand.mu.Unlock()
	}

	leaderFlight := &StormFlight{
		bucketKey:    bucketKey,
		leader:       part,
		sig:          sig,
		startedAt:    now,
		done:         make(chan struct{}),
		participants: []StormParticipant{part},
	}
	m.flights[bucketKey] = append(kept, leaderFlight)
	return leaderFlight, true, false
}

func (m *inMemoryStormCoordinator) CompleteFlight(_ context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	if m == nil || flight == nil {
		return reply, nil
	}
	m.mu.Lock()
	flight.mu.Lock()
	if flight.completed {
		outReply := flight.reply
		var followers []StormParticipant
		if len(flight.participants) > 1 {
			followers = append([]StormParticipant(nil), flight.participants[1:]...)
		}
		flight.mu.Unlock()
		m.mu.Unlock()
		return outReply, followers
	}

	var followers []StormParticipant
	if len(flight.participants) > 1 {
		followers = append([]StormParticipant(nil), flight.participants[1:]...)
	}

	disp, consolidated := buildConsolidatedStormReply(flight.leader, followers, disp, reply, err)

	flight.completed = true
	flight.result = disp
	flight.reply = consolidated
	flight.err = err
	close(flight.done)

	list := m.flights[flight.bucketKey]
	rem := list[:0]
	for _, item := range list {
		if item != flight {
			rem = append(rem, item)
		}
	}
	if len(rem) == 0 {
		delete(m.flights, flight.bucketKey)
	} else {
		m.flights[flight.bucketKey] = rem
	}

	flight.mu.Unlock()
	m.mu.Unlock()
	return consolidated, followers
}

func buildConsolidatedStormReply(leader StormParticipant, followers []StormParticipant, disp sdk.DispatchResult, reply string, err error) (sdk.DispatchResult, string) {
	consolidated := reply
	if err == nil && len(followers) > 0 {
		mentions := formatSameThreadFollowerMentions(leader, followers)
		if len(mentions) > 0 {
			consolidated = strings.TrimSpace(reply) + "\n\n(Coalesced identical incident reports: " + strings.Join(mentions, ", ") + ")"
		}
		if disp.Metadata == nil {
			disp.Metadata = make(map[string]string, 2)
		}
		disp.Metadata["storm_coalesced_count"] = strconv.Itoa(len(followers))
		disp.Output = consolidated
	}
	return disp, consolidated
}

// StormCoalescer deduplicates concurrent identical group alert bursts onto a single active leader execution.
type StormCoalescer struct {
	window time.Duration
	nowFn  func() time.Time

	coordMu sync.RWMutex
	coord   StormCoordinator
}

// NewStormCoalescer creates a StormCoalescer with the given time window (disabled when window <= 0).
func NewStormCoalescer(window time.Duration) *StormCoalescer {
	return NewStormCoalescerWithCoordinator(window, nil)
}

// NewStormCoalescerWithCoordinator creates a StormCoalescer backed by coord (defaulting to
// the zero-overhead in-memory coordinator when coord is nil).
func NewStormCoalescerWithCoordinator(window time.Duration, coord StormCoordinator) *StormCoalescer {
	if coord == nil {
		coord = newInMemoryStormCoordinator()
	}
	return &StormCoalescer{
		window: window,
		nowFn:  func() time.Time { return time.Now().UTC() },
		coord:  coord,
	}
}

// SetCoordinator replaces the active StormCoordinator backend at runtime.
func (c *StormCoalescer) SetCoordinator(coord StormCoordinator) {
	if c == nil {
		return
	}
	if coord == nil {
		coord = newInMemoryStormCoordinator()
	}
	c.coordMu.Lock()
	c.coord = coord
	c.coordMu.Unlock()
}

// Coordinator returns the active StormCoordinator backend.
func (c *StormCoalescer) Coordinator() StormCoordinator {
	if c == nil {
		return nil
	}
	c.coordMu.RLock()
	coord := c.coord
	c.coordMu.RUnlock()
	if coord == nil {
		return newInMemoryStormCoordinator()
	}
	return coord
}

// Enabled reports whether storm coalescing is active.
func (c *StormCoalescer) Enabled() bool {
	return c != nil && c.window > 0
}

// EvaluateFollowupGate exposes the three-state deterministic followup gate on StormCoalescer.
func (c *StormCoalescer) EvaluateFollowupGate(ev sdk.Event, candidate FollowupCandidateTask) FollowupGateDecision {
	return EvaluateFollowupGate(ev, candidate)
}

// ActiveFollowerCount returns the number of followers currently attached across in-flight leaders.
func (c *StormCoalescer) ActiveFollowerCount() int {
	if c == nil {
		return 0
	}
	now := time.Now().UTC()
	if c.nowFn != nil {
		now = c.nowFn()
	}
	return c.Coordinator().ActiveFollowerCount(context.Background(), now)
}

// MatchesActiveFlight reports whether ev would coalesce onto a currently active leader flight without mutating state.
func (c *StormCoalescer) MatchesActiveFlight(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) bool {
	return c.MatchesActiveFlightWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, nil)
}

// MatchesActiveFlightContext reports whether ev would coalesce onto an active leader flight, propagating ctx.
func (c *StormCoalescer) MatchesActiveFlightContext(ctx context.Context, ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) bool {
	return c.MatchesActiveFlightWithHintsContext(ctx, ev, agentName, symptomText, rawMeta, nil)
}

// MatchesActiveFlightWithHints reports whether ev matches an active leader flight using optional route keyword hints.
func (c *StormCoalescer) MatchesActiveFlightWithHints(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) bool {
	return c.MatchesActiveFlightWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, hints)
}

// MatchesActiveFlightWithHintsContext reports whether ev matches an active leader flight, propagating ctx.
func (c *StormCoalescer) MatchesActiveFlightWithHintsContext(ctx context.Context, ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) bool {
	if !c.Enabled() {
		return false
	}
	sig := ExtractIncidentSignatureWithHints(symptomText, rawMeta, hints)
	if !sig.HasErrorSignal || len(sig.Tokens) < minSharedStormTokens {
		return false
	}
	now := c.nowFn()
	bucketKey := strings.ToLower(strings.TrimSpace(ev.Channel)) + "\x00" + strings.ToLower(strings.TrimSpace(agentName))
	return c.Coordinator().MatchesActiveFlight(ctx, bucketKey, sig, now, c.window)
}

// AcquireOrCoalesce checks if ev matches an active in-flight incident on (channel, agentName).
// Returns (flight, true, false) when ev becomes an active leader, (flight, false, true) when coalesced
// into an existing leader, or (nil, false, false) when ev is not an eligible incident signal.
func (c *StormCoalescer) AcquireOrCoalesce(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) (flight *StormFlight, isLeader, coalesced bool) {
	return c.AcquireOrCoalesceWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, nil)
}

// AcquireOrCoalesceWithHints behaves like AcquireOrCoalesce and incorporates optional route keyword hints
// when extracting the incident signature.
func (c *StormCoalescer) AcquireOrCoalesceWithHints(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) (flight *StormFlight, isLeader, coalesced bool) {
	return c.AcquireOrCoalesceWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, hints)
}

// AcquireOrCoalesceWithHintsContext behaves like AcquireOrCoalesceWithHints while propagating ctx.
func (c *StormCoalescer) AcquireOrCoalesceWithHintsContext(ctx context.Context, ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) (flight *StormFlight, isLeader, coalesced bool) {
	if !c.Enabled() {
		return nil, false, false
	}
	sig := ExtractIncidentSignatureWithHints(symptomText, rawMeta, hints)
	if !sig.HasErrorSignal || len(sig.Tokens) < minSharedStormTokens {
		return nil, false, false
	}

	now := c.nowFn()
	bucketKey := strings.ToLower(strings.TrimSpace(ev.Channel)) + "\x00" + strings.ToLower(strings.TrimSpace(agentName))
	part := StormParticipant{
		ActorID:   strings.TrimSpace(ev.ActorID),
		ActorName: strings.TrimSpace(ev.ActorName),
		ThreadID:  strings.TrimSpace(ev.ThreadID),
		MessageID: strings.TrimSpace(rawMeta["message_id"]),
		RequestID: strings.TrimSpace(ev.RequestID),
	}

	return c.Coordinator().AcquireOrCoalesce(ctx, bucketKey, part, sig, now, c.window)
}

// CompleteFlight finalizes leaderFlight, removes it from active buckets, formats same-thread participant
// mentions onto reply, and wakes all waiting follower goroutines.
func (c *StormCoalescer) CompleteFlight(flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	return c.CompleteFlightContext(context.Background(), flight, disp, reply, err)
}

// CompleteFlightContext finalizes leaderFlight while propagating ctx to the coordinator backend.
func (c *StormCoalescer) CompleteFlightContext(ctx context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	if c == nil || flight == nil {
		return reply, nil
	}
	return c.Coordinator().CompleteFlight(ctx, flight, disp, reply, err)
}

func formatSameThreadFollowerMentions(leader StormParticipant, followers []StormParticipant) []string {
	seen := make(map[string]struct{}, len(followers))
	out := make([]string, 0, len(followers))
	for _, f := range followers {
		if f.ThreadID != leader.ThreadID {
			continue
		}
		handle := participantMentionHandle(f)
		if handle == "" {
			continue
		}
		low := strings.ToLower(handle)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, handle)
	}
	return out
}

// FormatCrossThreadFollowerReply prefixes baseOutput with the follower's @mention handle when available.
func FormatCrossThreadFollowerReply(baseOutput string, ev sdk.Event) string {
	handle := participantMentionHandle(StormParticipant{
		ActorID:   ev.ActorID,
		ActorName: ev.ActorName,
	})
	body := strings.TrimSpace(baseOutput)
	if handle == "" {
		return body
	}
	return handle + " " + body
}

func participantMentionHandle(p StormParticipant) string {
	label := guard.NonEmpty(p.ActorName, p.ActorID)
	if label == "" {
		return ""
	}
	if strings.HasPrefix(label, "@") {
		return label
	}
	return "@" + label
}

// TaskHandbackToolProvider exposes the built-in `task__handback_followup` tool for idempotently
// splitting a mis-grouped follow-up out of a parent task into a fresh independent store.Task.
type TaskHandbackToolProvider struct {
	tasks        store.TaskStore
	subs         store.ThreadSubscriptionStore
	audits       store.AuditStore
	defaultAgent string

	mu   sync.Mutex
	seen map[string]string
}

// NewTaskHandbackToolProvider constructs a concurrency-safe TaskHandbackToolProvider.
func NewTaskHandbackToolProvider(tasks store.TaskStore, defaultAgent string, audits store.AuditStore) *TaskHandbackToolProvider {
	if store.IsNil(tasks) {
		return nil
	}
	var subs store.ThreadSubscriptionStore
	if ss, ok := tasks.(store.ThreadSubscriptionStore); ok && !store.IsNil(ss) {
		subs = ss
	}
	return &TaskHandbackToolProvider{
		tasks:        tasks,
		subs:         subs,
		audits:       audits,
		defaultAgent: strings.TrimSpace(defaultAgent),
		seen:         make(map[string]string),
	}
}

// ListTools returns the `task__handback_followup` tool definition.
func (p *TaskHandbackToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.tasks == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        guard.ToolServerTask,
			Name:          toolActionHandbackFollowup,
			QualifiedName: ToolNameTaskHandbackFollowup,
			Description:   "Idempotently split a mis-grouped follow-up message out of parent_task_id into a fresh independent task so nothing is lost.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"parent_task_id": map[string]any{
						"type":        "string",
						"description": "Parent task or incident identifier from which the follow-up is being split.",
					},
					"followup_text": map[string]any{
						"type":        "string",
						"description": "Concrete follow-up request or distinct symptom to track as its own task.",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Reason why this follow-up is distinct from parent_task_id.",
					},
					"channel": map[string]any{
						"type":        "string",
						"description": "Optional channel of the thread subscription to release.",
					},
					"thread_id": map[string]any{
						"type":        "string",
						"description": "Optional thread ID of the thread subscription to release.",
					},
					"release_subscription": map[string]any{
						"type":        "boolean",
						"description": "Whether to release owner thread subscription(s) bound to parent_task_id back to normal evaluation (default true).",
					},
				},
				"required": []string{"parent_task_id", "followup_text"},
			},
		},
	}, nil
}

type handbackFollowupArgs struct {
	ParentTaskID        string `json:"parent_task_id"`
	FollowupText        string `json:"followup_text"`
	Reason              string `json:"reason"`
	Channel             string `json:"channel"`
	ThreadID            string `json:"thread_id"`
	ReleaseSubscription *bool  `json:"release_subscription,omitempty"`
}

type handbackFollowupOutput struct {
	TaskID                string `json:"task_id"`
	ParentTaskID          string `json:"parent_task_id"`
	SourceRef             string `json:"source_ref"`
	Title                 string `json:"title"`
	AgentName             string `json:"agent_name"`
	Reason                string `json:"reason,omitempty"`
	Deduplicated          bool   `json:"deduplicated"`
	ReleasedSubscriptions int    `json:"released_subscriptions,omitempty"`
}

// CallTool executes `task__handback_followup` idempotently.
func (p *TaskHandbackToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.tasks == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured for task tools")
	}
	if qualifiedName != ToolNameTaskHandbackFollowup {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task tool %q", qualifiedName))
	}

	var args handbackFollowupArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__handback_followup").Wrap(err)
	}
	parentID := strings.TrimSpace(args.ParentTaskID)
	if parentID == "" || !reSafeTaskID.MatchString(parentID) {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("parent_task_id is required and must match ^[A-Za-z0-9._:-]{1,96}$")
	}
	followup := strings.TrimSpace(args.FollowupText)
	if followup == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("followup_text is required")
	}
	reason := strings.TrimSpace(args.Reason)

	p.mu.Lock()
	defer p.mu.Unlock()

	updated, deduplicated, err := splitHandbackFollowupTask(ctx, p.tasks, p.audits, p.defaultAgent, parentID, followup, reason, p.seen)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	releaseSub := args.ReleaseSubscription == nil || *args.ReleaseSubscription
	var released int
	if releaseSub && !store.IsNil(p.subs) {
		released = releaseOwnerSubscriptionsForHandback(ctx, p.subs, p.audits, parentID, args.Channel, args.ThreadID, reason)
	}
	return marshalHandbackOutput(updated, parentID, reason, deduplicated, released)
}

func splitHandbackFollowupTask(
	ctx context.Context,
	tasks store.TaskStore,
	audits store.AuditStore,
	defaultAgent string,
	parentID string,
	followup string,
	reason string,
	seen map[string]string,
) (store.Task, bool, error) {
	if !reSafeTaskID.MatchString(parentID) {
		return store.Task{}, false, errcode.ErrParamInvalid.WithMsg("parent_task_id is required and must match ^[A-Za-z0-9._:-]{1,96}$")
	}

	sum := sha256.Sum256([]byte(parentID + "\n" + followup))
	externalKey := "handback:" + parentID + ":" + hex.EncodeToString(sum[:8])
	sourceRef := "handback:" + parentID

	if seen != nil {
		if cachedID, ok := seen[externalKey]; ok {
			if existing, err := tasks.GetTask(ctx, cachedID); err == nil {
				return existing, true, nil
			}
		}
	}

	if existingList, err := tasks.ListTasks(ctx, 200); err == nil {
		for _, item := range existingList {
			if item.SourceRef == sourceRef && item.ExternalID == externalKey {
				if seen != nil {
					seen[externalKey] = item.ID
				}
				return item, true, nil
			}
		}
	}

	agentName := guard.NonEmpty(defaultAgent, "assistant")
	channel := "cli"
	if parentTask, err := tasks.GetTask(ctx, parentID); err == nil {
		if strings.TrimSpace(parentTask.AgentName) != "" {
			agentName = strings.TrimSpace(parentTask.AgentName)
		}
		if strings.TrimSpace(parentTask.Channel) != "" {
			channel = strings.TrimSpace(parentTask.Channel)
		}
	}

	title := guard.TruncateRunes(followup, 120)
	reqID := logger.RequestIDFromContext(ctx)
	created, err := tasks.CreateTask(ctx, title, agentName, "open", channel, externalKey, reqID)
	if err != nil {
		return store.Task{}, false, err
	}
	updated, updErr := tasks.UpdateTask(ctx, created.ID, store.TaskPatch{
		SourceRef:  sourceRef,
		ExternalID: externalKey,
	})
	if updErr != nil {
		return store.Task{}, false, updErr
	}
	if seen != nil {
		seen[externalKey] = updated.ID
	}

	if audits != nil && !store.IsNil(audits) {
		_ = audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: reqID,
			Actor:     agentName,
			Action:    "task.handback_followup",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   fmt.Sprintf("parent=%s reason=%s", parentID, guard.NonEmpty(reason, "split_followup")),
		})
	}
	return updated, false, nil
}

func releaseOwnerSubscriptionsForHandback(
	ctx context.Context,
	subs store.ThreadSubscriptionStore,
	audits store.AuditStore,
	parentID, channel, threadID, reason string,
) int {
	if store.IsNil(subs) {
		return 0
	}
	ch := strings.TrimSpace(channel)
	th := strings.TrimSpace(threadID)
	var released int
	if ch != "" && th != "" {
		if n, err := subs.DeleteThreadSubscription(ctx, ch, th, parentID); err == nil {
			released += int(n)
		}
	} else if list, err := subs.ListThreadSubscriptionsByTask(ctx, parentID); err == nil {
		for _, sub := range list {
			if sub.Role != store.ThreadSubscriptionRoleOwner || sub.StoppedByHuman {
				continue
			}
			if n, delErr := subs.DeleteThreadSubscription(ctx, sub.Channel, sub.ThreadID, parentID); delErr == nil {
				released += int(n)
			}
		}
	}
	if released > 0 && !store.IsNil(audits) {
		_ = audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     "executor",
			Action:    "subscription.handback",
			Target:    parentID,
			Status:    "ok",
			Summary:   fmt.Sprintf("released=%d reason=%s", released, guard.NonEmpty(reason, "handback")),
		})
	}
	return released
}

func marshalHandbackOutput(task store.Task, parentID, reason string, deduplicated bool, released int) (sdk.ToolCallResult, error) {
	raw, err := json.Marshal(handbackFollowupOutput{
		TaskID:                task.ID,
		ParentTaskID:          parentID,
		SourceRef:             task.SourceRef,
		Title:                 task.Title,
		AgentName:             task.AgentName,
		Reason:                reason,
		Deduplicated:          deduplicated,
		ReleasedSubscriptions: released,
	})
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

// Health returns nil so built-in task tools do not add noise to external MCP diagnostics.
func (p *TaskHandbackToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for TaskHandbackToolProvider.
func (p *TaskHandbackToolProvider) Close() error {
	return nil
}
