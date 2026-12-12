package intake

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var reSvcHyphen = regexp.MustCompile(`(?i)\b([a-z][a-z0-9]*(?:-[a-z0-9]+)+)\b`)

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

// ExtractIncidentSignature extracts normalized error/service tokens and per-family instance IDs.
func ExtractIncidentSignature(text string, meta map[string]string) IncidentSignature {
	return ExtractIncidentSignatureWithHints(text, meta, nil)
}

// ExtractIncidentSignatureWithHints extracts normalized error/service tokens, per-family instance IDs,
// and optional per-route domain keyword hints into the incident signature.
func ExtractIncidentSignatureWithHints(text string, meta map[string]string, hints []string) IncidentSignature {
	instances, scrubbed := defaultFaultSignals.ExtractInstanceIDs(text, meta, asciiComponentStopwords)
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

	for _, m := range reCoalescerHTTP50x.FindAllStringSubmatch(scrubbed, -1) {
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
