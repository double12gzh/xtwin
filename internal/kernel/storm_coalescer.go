package kernel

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

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameTaskHandbackFollowup splits a mis-grouped follow-up into an independent store.Task.
	ToolNameTaskHandbackFollowup = "task__handback_followup"
	toolServerTask               = "task"
	toolActionHandbackFollowup   = "handback_followup"

	metricStatusCoalesced = "coalesced"
	minSharedStormTokens  = 2
	minStormJaccard       = 0.5
)

var (
	reInstanceKV = regexp.MustCompile(`(?i)\b(x-trace-id|trace[_-]?id|x-request-id|req(?:uest)?[_-]?id|job[_-]?id|task[_-]?id|order[_-]?id)\s*[:=]\s*["']?([A-Za-z0-9._:/-]{2,128})["']?`)
	reHTTP5xx    = regexp.MustCompile(`(?i)\b(?:http[/\s_-]*)?(50\d)\b`)
	reSvcHyphen  = regexp.MustCompile(`(?i)\b([a-z][a-z0-9]*(?:-[a-z0-9]+)+)\b`)
	reErrIdent   = regexp.MustCompile(`\b([A-Za-z0-9_]*(?:Error|Exception|Panic|Fault|Failure|Timeout))\b`)
	reSafeTaskID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,96}$`)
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
	for rawKey, fam := range map[string]string{
		"trace_id": "trace_id",
		"req_id":   "request_id",
		"job_id":   "job_id",
		"task_id":  "task_id",
		"order_id": "order_id",
	} {
		if v := strings.ToLower(strings.TrimSpace(meta[rawKey])); v != "" {
			if _, exists := instances[fam]; !exists {
				instances[fam] = v
			}
		}
	}

	scrubbed := reInstanceKV.ReplaceAllString(text, " ")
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
	case "trace_id", "traceid", "x_trace_id":
		return "trace_id"
	case "req_id", "reqid", "request_id", "requestid", "x_request_id":
		return "request_id"
	case "job_id", "jobid":
		return "job_id"
	case "task_id", "taskid":
		return "task_id"
	case "order_id", "orderid":
		return "order_id"
	default:
		return ""
	}
}

// HasInstanceConflict returns true if a and b specify the same instance-ID family with different values.
func HasInstanceConflict(a, b map[string]string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for fam, valA := range a {
		if valB, ok := b[fam]; ok && valA != "" && valB != "" && valA != valB {
			return true
		}
	}
	return false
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
}

// Wait blocks until the leader flight completes or ctx is canceled.
func (f *StormFlight) Wait(ctx context.Context) error {
	select {
	case <-f.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Outcome returns the completed leader dispatch result, consolidated reply, leader threadID, and error.
func (f *StormFlight) Outcome() (sdk.DispatchResult, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result, f.reply, f.leader.ThreadID, f.err
}

// StormCoalescer deduplicates concurrent identical group alert bursts onto a single active leader execution.
type StormCoalescer struct {
	window time.Duration
	nowFn  func() time.Time

	mu      sync.Mutex
	flights map[string][]*StormFlight
}

// NewStormCoalescer creates a StormCoalescer with the given time window (disabled when window <= 0).
func NewStormCoalescer(window time.Duration) *StormCoalescer {
	return &StormCoalescer{
		window:  window,
		nowFn:   func() time.Time { return time.Now().UTC() },
		flights: make(map[string][]*StormFlight),
	}
}

// Enabled reports whether storm coalescing is active.
func (c *StormCoalescer) Enabled() bool {
	return c != nil && c.window > 0
}

// ActiveFollowerCount returns the number of followers currently attached across in-flight leaders.
func (c *StormCoalescer) ActiveFollowerCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for _, list := range c.flights {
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

// MatchesActiveFlight reports whether ev would coalesce onto a currently active leader flight without mutating state.
func (c *StormCoalescer) MatchesActiveFlight(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) bool {
	if !c.Enabled() {
		return false
	}
	sig := ExtractIncidentSignature(symptomText, rawMeta)
	if !sig.HasErrorSignal || len(sig.Tokens) < minSharedStormTokens {
		return false
	}
	now := c.nowFn()
	bucketKey := strings.ToLower(strings.TrimSpace(ev.Channel)) + "\x00" + strings.ToLower(strings.TrimSpace(agentName))

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cand := range c.flights[bucketKey] {
		cand.mu.Lock()
		matched := !cand.completed && now.Sub(cand.startedAt) <= c.window && ShouldCoalesceSignatures(cand.sig, sig)
		cand.mu.Unlock()
		if matched {
			return true
		}
	}
	return false
}

// AcquireOrCoalesce checks if ev matches an active in-flight incident on (channel, agentName).
// Returns (flight, true, false) when ev becomes an active leader, (flight, false, true) when coalesced
// into an existing leader, or (nil, false, false) when ev is not an eligible incident signal.
func (c *StormCoalescer) AcquireOrCoalesce(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) (flight *StormFlight, isLeader, coalesced bool) {
	if !c.Enabled() {
		return nil, false, false
	}
	sig := ExtractIncidentSignature(symptomText, rawMeta)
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

	c.mu.Lock()
	defer c.mu.Unlock()

	active := c.flights[bucketKey]
	kept := active[:0]
	for _, cand := range active {
		cand.mu.Lock()
		alive := !cand.completed && now.Sub(cand.startedAt) <= c.window
		if alive {
			kept = append(kept, cand)
			if ShouldCoalesceSignatures(cand.sig, sig) {
				cand.participants = append(cand.participants, part)
				cand.mu.Unlock()
				c.flights[bucketKey] = kept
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
	c.flights[bucketKey] = append(kept, leaderFlight)
	return leaderFlight, true, false
}

// CompleteFlight finalizes leaderFlight, removes it from active buckets, formats same-thread participant
// mentions onto reply, and wakes all waiting follower goroutines.
func (c *StormCoalescer) CompleteFlight(flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	if c == nil || flight == nil {
		return reply, nil
	}
	c.mu.Lock()
	flight.mu.Lock()
	if flight.completed {
		outReply := flight.reply
		var followers []StormParticipant
		if len(flight.participants) > 1 {
			followers = append([]StormParticipant(nil), flight.participants[1:]...)
		}
		flight.mu.Unlock()
		c.mu.Unlock()
		return outReply, followers
	}

	var followers []StormParticipant
	if len(flight.participants) > 1 {
		followers = append([]StormParticipant(nil), flight.participants[1:]...)
	}

	consolidated := reply
	if err == nil && len(followers) > 0 {
		mentions := formatSameThreadFollowerMentions(flight.leader, followers)
		if len(mentions) > 0 {
			consolidated = strings.TrimSpace(reply) + "\n\n(Coalesced identical incident reports: " + strings.Join(mentions, ", ") + ")"
		}
		if disp.Metadata == nil {
			disp.Metadata = make(map[string]string, 2)
		}
		disp.Metadata["storm_coalesced_count"] = strconv.Itoa(len(followers))
		disp.Output = consolidated
	}

	flight.completed = true
	flight.result = disp
	flight.reply = consolidated
	flight.err = err
	close(flight.done)

	list := c.flights[flight.bucketKey]
	rem := list[:0]
	for _, item := range list {
		if item != flight {
			rem = append(rem, item)
		}
	}
	if len(rem) == 0 {
		delete(c.flights, flight.bucketKey)
	} else {
		c.flights[flight.bucketKey] = rem
	}

	flight.mu.Unlock()
	c.mu.Unlock()
	return consolidated, followers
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

func formatCrossThreadFollowerReply(baseOutput string, ev sdk.Event) string {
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
	label := nonEmpty(p.ActorName, p.ActorID)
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
	return &TaskHandbackToolProvider{
		tasks:        tasks,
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
			Server:        toolServerTask,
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
				},
				"required": []string{"parent_task_id", "followup_text"},
			},
		},
	}, nil
}

type handbackFollowupArgs struct {
	ParentTaskID string `json:"parent_task_id"`
	FollowupText string `json:"followup_text"`
	Reason       string `json:"reason"`
}

type handbackFollowupOutput struct {
	TaskID       string `json:"task_id"`
	ParentTaskID string `json:"parent_task_id"`
	SourceRef    string `json:"source_ref"`
	Title        string `json:"title"`
	AgentName    string `json:"agent_name"`
	Reason       string `json:"reason,omitempty"`
	Deduplicated bool   `json:"deduplicated"`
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

	sum := sha256.Sum256([]byte(parentID + "\n" + followup))
	externalKey := "handback:" + parentID + ":" + hex.EncodeToString(sum[:8])
	sourceRef := "handback:" + parentID

	p.mu.Lock()
	defer p.mu.Unlock()

	if cachedID, ok := p.seen[externalKey]; ok {
		if existing, err := p.tasks.GetTask(ctx, cachedID); err == nil {
			return marshalHandbackOutput(existing, parentID, reason, true)
		}
	}

	if existingList, err := p.tasks.ListTasks(ctx, 200); err == nil {
		for _, item := range existingList {
			if item.SourceRef == sourceRef && item.ExternalID == externalKey {
				p.seen[externalKey] = item.ID
				return marshalHandbackOutput(item, parentID, reason, true)
			}
		}
	}

	agentName := nonEmpty(p.defaultAgent, "assistant")
	channel := "cli"
	if parentTask, err := p.tasks.GetTask(ctx, parentID); err == nil {
		if strings.TrimSpace(parentTask.AgentName) != "" {
			agentName = strings.TrimSpace(parentTask.AgentName)
		}
		if strings.TrimSpace(parentTask.Channel) != "" {
			channel = strings.TrimSpace(parentTask.Channel)
		}
	}

	title := truncateRunes(followup, 120)
	reqID := logger.RequestIDFromContext(ctx)
	created, err := p.tasks.CreateTask(ctx, title, agentName, "open", channel, externalKey, reqID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	updated, updErr := p.tasks.UpdateTask(ctx, created.ID, store.TaskPatch{
		SourceRef:  sourceRef,
		ExternalID: externalKey,
	})
	if updErr != nil {
		return sdk.ToolCallResult{}, updErr
	}
	p.seen[externalKey] = updated.ID

	if p.audits != nil && !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: reqID,
			Actor:     agentName,
			Action:    "task.handback_followup",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   fmt.Sprintf("parent=%s reason=%s", parentID, nonEmpty(reason, "split_followup")),
		})
	}
	return marshalHandbackOutput(updated, parentID, reason, false)
}

func marshalHandbackOutput(task store.Task, parentID, reason string, deduplicated bool) (sdk.ToolCallResult, error) {
	raw, err := json.Marshal(handbackFollowupOutput{
		TaskID:       task.ID,
		ParentTaskID: parentID,
		SourceRef:    task.SourceRef,
		Title:        task.Title,
		AgentName:    task.AgentName,
		Reason:       reason,
		Deduplicated: deduplicated,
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
