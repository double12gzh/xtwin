package intake

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	classifierSignalGroupDLID      = "dlid"
	classifierSignalGroupTraceOrID = "trace_or_id"

	instanceFamilyTraceID   = "trace_id"
	instanceFamilyRequestID = "request_id"
	instanceFamilyJobID     = "job_id"
	instanceFamilyTaskID    = "task_id"
	instanceFamilyOrderID   = "order_id"
	instanceFamilyDLID      = "dlid"
	instanceFamilyDagID     = "dag_id"
	instanceFamilyLiveID    = "live_id"
	instanceFamilySeqID     = "seq_id"
	instanceFamilySpanID    = "span_id"

	// sourceFileLinePattern matches stackframe file:line references across common languages.
	sourceFileLinePattern = `\S+\.(?:go|py|js|ts|java|rs|rb|cpp|c|h):\d+`
	// codeFencePattern matches fenced code or log blocks.
	codeFencePattern = "```"
	// httpStatusPrefixPattern matches explicit HTTP/status/error-code prefixes before status codes.
	httpStatusPrefixPattern = `(?:http(?:/[0-9.]+)?\s*[:=_-]?\s*|status(?:\s*code)?\s*[:=]?\s*|code\s*[:=]?\s*|状态码\s*[:：]?\s*|错误码\s*[:：]?\s*|报\s*)`
	// coreErrorPhrasesPattern matches explicit English fault tokens shared by broadcast admission and quoted-context clues.
	coreErrorPhrasesPattern = `(?:^|[^A-Za-z0-9_])(?:error|exception|timeout|timed?\s*out|deadline\s+exceeded|connection\s+refused|failed|failure|panic|crash(?:ed|loop)?|oom|oomkilled)(?:$|[^A-Za-z0-9_])`
	// broadcastExtraEnTermsPattern matches additional English incident/triage terms checked on broadcast notices.
	broadcastExtraEnTermsPattern = `(?:^|[^A-Za-z0-9_])(?:bug|traceback|stack\s*trace|caused\s+by|fatal|unhealthy|degraded|outage|incident|alert|rollback|k8s|pod|goroutine)(?:$|[^A-Za-z0-9_])`
	// quotedCJKErrorTermsPattern matches CJK error terms treated as clues inside quoted or OCR context.
	quotedCJKErrorTermsPattern = `报错|异常|超时|失败|挂了`
	// broadcastCJKTermsPattern matches CJK error/triage terms checked on broadcast notices.
	broadcastCJKTermsPattern = `报错|错误|失败|异常|告警|报警|故障|宕机|断流|无声|卡死|卡住|超时|挂了|崩了|崩溃|跑不通|打不开|没反应|没生效|回滚|降级|排查|定位|查日志|查一下|查下|修一下|修复|压测`
)

// FaultIDFamily defines a fault or incident identifier family shared across Stage-1 broadcast
// filtering, Stage-2 classifier clue extraction, and storm coalescing.
type FaultIDFamily struct {
	// Family is the canonical instance-ID family key (for example "trace_id", "request_id", "dlid").
	Family string
	// KVPatterns lists RE2 key patterns matched before key-value separators (`:`, `=`, `：`).
	KVPatterns []string
	// MetaKeys lists event metadata keys mapped directly to this family.
	MetaKeys []string
	// Prefixes lists bare token prefixes matched in `<prefix>[_-]<suffix>` form.
	Prefixes []string
	// CanonicalAliases lists normalized key/prefix aliases (lowercase, '-' replaced with '_')
	// that resolve to Family.
	CanonicalAliases []string
	// ClassifierGroup selects the classifier signal prefix ("dlid" or "trace_or_id").
	ClassifierGroup string
	// AllowAlphaOnlyPrefixed permits prefixed tokens without digits (for example dlid_abc).
	AllowAlphaOnlyPrefixed bool
	// StripSelfPrefix strips "<family>_" / "<family>-" prefixes when normalizing values.
	StripSelfPrefix bool
	isExtra         bool
}

// defaultFaultIDKeys defines the built-in fault-ID families recognized across Stage-1 admission
// broadcast filtering, Stage-2 intent classification clues, and storm coalescing.
// Workspaces can extend this baseline via AdmissionConfig.ExtraFaultIDKeys without editing Go code.
var defaultFaultIDKeys = []FaultIDFamily{
	{
		Family:                 instanceFamilyDLID,
		KVPatterns:             []string{"dlid"},
		MetaKeys:               []string{"dlid"},
		Prefixes:               []string{"dlid"},
		CanonicalAliases:       []string{"dlid"},
		ClassifierGroup:        classifierSignalGroupDLID,
		AllowAlphaOnlyPrefixed: true,
		StripSelfPrefix:        true,
	},
	{
		Family:           instanceFamilyLiveID,
		KVPatterns:       []string{`live[_-]?id`},
		MetaKeys:         []string{"live_id"},
		Prefixes:         []string{"live"},
		CanonicalAliases: []string{"live", "live_id", "liveid"},
		ClassifierGroup:  classifierSignalGroupDLID,
	},
	{
		Family:           instanceFamilyTraceID,
		KVPatterns:       []string{"x-trace-id", `trace[_-]?id`},
		MetaKeys:         []string{"trace_id"},
		Prefixes:         []string{"trace"},
		CanonicalAliases: []string{"trace", "trace_id", "traceid", "x_trace_id"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilyRequestID,
		KVPatterns:       []string{"x-request-id", `req(?:uest)?[_-]?id`},
		MetaKeys:         []string{"req_id"},
		Prefixes:         []string{"req", "request"},
		CanonicalAliases: []string{"req", "request", "req_id", "reqid", "request_id", "requestid", "x_request_id"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilySpanID,
		KVPatterns:       []string{`span[_-]?id`},
		MetaKeys:         []string{"span_id"},
		Prefixes:         []string{"span"},
		CanonicalAliases: []string{"span", "span_id", "spanid"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilyJobID,
		KVPatterns:       []string{`job[_-]?id`},
		MetaKeys:         []string{"job_id"},
		Prefixes:         []string{"job"},
		CanonicalAliases: []string{"job", "job_id", "jobid"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilyTaskID,
		KVPatterns:       []string{`task[_-]?id`},
		MetaKeys:         []string{"task_id"},
		Prefixes:         []string{"task"},
		CanonicalAliases: []string{"task", "task_id", "taskid"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilyDagID,
		KVPatterns:       []string{`dag[_-]?id`},
		MetaKeys:         []string{"dag_id"},
		Prefixes:         []string{"dag"},
		CanonicalAliases: []string{"dag", "dag_id", "dagid"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilyOrderID,
		KVPatterns:       []string{`order[_-]?id`},
		MetaKeys:         []string{"order_id"},
		CanonicalAliases: []string{"order", "order_id", "orderid"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
	{
		Family:           instanceFamilySeqID,
		KVPatterns:       []string{`seq(?:uence)?[_-]?id`},
		MetaKeys:         []string{"seq_id"},
		Prefixes:         []string{"seq", "sentence"},
		CanonicalAliases: []string{"seq", "sentence", "sequence", "seq_id", "sequence_id"},
		ClassifierGroup:  classifierSignalGroupTraceOrID,
	},
}

var (
	reValidFaultIDKey  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reBroadcastTechURL = regexp.MustCompile(`(?i)https?://[^\s]*(?:grafana|gitlab|github|gitcode|sentry|kibana|loki|prometheus|jaeger|datadog|pagerduty|k8s|jenkins)[^\s]*`)
	reFaultHTTP5xx     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])(?:` + httpStatusPrefixPattern + `)?(5\d{2}|5xx)(?:$|[^A-Za-z0-9_])`)
	reFaultStacktrace  = regexp.MustCompile(`(?i)(?:panic:|goroutine\s+\d+|traceback\s*\(|stack\s*trace|caused\s+by:|` +
		sourceFileLinePattern + `|[A-Za-z0-9_]+(?:Exception|Error)(?:\s+in\s+|\s*:|\s+at\s+)|` + codeFencePattern + `)`)
	reQuotedErrorPhrase = regexp.MustCompile(`(?i)` + coreErrorPhrasesPattern + `|` + quotedCJKErrorTermsPattern)
	reCoalescerHTTP50x  = regexp.MustCompile(`(?i)\b(?:http[/\s_-]*)?(50\d)\b`)
	reErrIdent          = regexp.MustCompile(`\b([A-Za-z0-9_]*(?:Error|Exception|Panic|Fault|Failure|Timeout))\b`)

	defaultFaultSignals = mustNewDefaultFaultSignalSet()
)

// FaultSignalSet holds compiled fault-ID, HTTP 5xx, stacktrace, and observability-URL matchers
// built from defaultFaultIDKeys plus optional tenant/domain-specific ExtraFaultIDKeys.
type FaultSignalSet struct {
	families             []FaultIDFamily
	aliasToFamily        map[string]FaultIDFamily
	metaKeyOrder         []string
	metaKeyToFamily      map[string]FaultIDFamily
	reInstanceKV         *regexp.Regexp
	rePrefixedInstanceID *regexp.Regexp
	reBroadcastSignal    *regexp.Regexp
}

func mustNewDefaultFaultSignalSet() *FaultSignalSet {
	fs, err := compileFaultSignalSet(nil)
	if err != nil {
		panic(fmt.Sprintf("intake: invalid default fault signal table: %v", err))
	}
	return fs
}

// NewFaultSignalSet compiles a FaultSignalSet combining defaultFaultIDKeys with optional
// tenant/domain-specific extraKeys from AdmissionConfig.ExtraFaultIDKeys.
func NewFaultSignalSet(extraKeys []string) (*FaultSignalSet, error) {
	if len(extraKeys) == 0 {
		return defaultFaultSignals, nil
	}
	return compileFaultSignalSet(extraKeys)
}

func compileFaultSignalSet(extraKeys []string) (*FaultSignalSet, error) {
	families := make([]FaultIDFamily, 0, len(defaultFaultIDKeys)+len(extraKeys))
	families = append(families, defaultFaultIDKeys...)

	aliasToFamily := make(map[string]FaultIDFamily, len(defaultFaultIDKeys)*4+len(extraKeys)*2)
	registerAliases := func(fam FaultIDFamily) {
		aliasToFamily[normalizeFaultKey(fam.Family)] = fam
		for _, a := range fam.CanonicalAliases {
			if norm := normalizeFaultKey(a); norm != "" {
				aliasToFamily[norm] = fam
			}
		}
		for _, mk := range fam.MetaKeys {
			if norm := normalizeFaultKey(mk); norm != "" {
				if _, exists := aliasToFamily[norm]; !exists {
					aliasToFamily[norm] = fam
				}
			}
		}
	}
	for _, fam := range families {
		registerAliases(fam)
	}

	for i, raw := range extraKeys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if !reValidFaultIDKey.MatchString(trimmed) {
			return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf(
				"admission.extra_fault_id_keys[%d] invalid key %q: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$",
				i, raw,
			))
		}
		canon := normalizeFaultKey(trimmed)
		if _, exists := aliasToFamily[canon]; exists {
			continue
		}

		lowerKey := strings.ToLower(trimmed)
		metaKeys := []string{lowerKey}
		if canon != lowerKey {
			metaKeys = append(metaKeys, canon)
		}

		aliases := []string{canon}
		var prefixes []string
		if strings.HasSuffix(canon, "_id") {
			base := strings.TrimSuffix(canon, "_id")
			if len(base) >= 2 && base != "id" {
				if _, used := aliasToFamily[base]; !used {
					prefixes = append(prefixes, regexp.QuoteMeta(base))
					aliases = append(aliases, base)
				}
			}
		} else if len(canon) >= 2 {
			prefixes = append(prefixes, regexp.QuoteMeta(canon))
		}

		extraFam := FaultIDFamily{
			Family:           canon,
			KVPatterns:       []string{buildFlexibleKeyPattern(trimmed)},
			MetaKeys:         metaKeys,
			Prefixes:         prefixes,
			CanonicalAliases: aliases,
			ClassifierGroup:  classifierSignalGroupTraceOrID,
			isExtra:          true,
		}
		families = append(families, extraFam)
		registerAliases(extraFam)
	}

	metaKeyToFamily := make(map[string]FaultIDFamily, len(families)*2)
	metaKeyOrder := make([]string, 0, len(families)*2)
	kvPatterns := make([]string, 0, len(families)*2)
	prefixes := make([]string, 0, len(families)*2)

	for _, fam := range families {
		for _, mk := range fam.MetaKeys {
			lowMK := strings.ToLower(strings.TrimSpace(mk))
			if lowMK == "" {
				continue
			}
			if _, exists := metaKeyToFamily[lowMK]; !exists {
				metaKeyToFamily[lowMK] = fam
				metaKeyOrder = append(metaKeyOrder, lowMK)
			}
		}
		kvPatterns = append(kvPatterns, fam.KVPatterns...)
		prefixes = append(prefixes, fam.Prefixes...)
	}

	kvAlt := strings.Join(kvPatterns, "|")
	prefixAlt := strings.Join(prefixes, "|")

	reKV, err := regexp.Compile(`(?i)\b(` + kvAlt + `)\s*[:=：]\s*["']?([A-Za-z0-9._:/-]{2,128})["']?`)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed to compile fault KV pattern: %v", err)).Wrap(err)
	}
	rePrefixed, err := regexp.Compile(`(?i)\b(` + prefixAlt + `)[_-]([A-Za-z0-9_.-]{2,64})\b`)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed to compile fault prefix pattern: %v", err)).Wrap(err)
	}

	broadcastPattern := `(?i)(?:\[图片消息\]|` + codeFencePattern + `|` +
		`(?:^|[^A-Za-z0-9_-])(?:` + kvAlt + `)(?:$|[^A-Za-z0-9_-])|` +
		`(?:^|[^A-Za-z0-9_-])(?:` + prefixAlt + `)[_-][A-Za-z0-9_-]{2,}(?:$|[^A-Za-z0-9_-])|` +
		`(?:^|[^A-Za-z0-9_])` + httpStatusPrefixPattern + `(?:400|401|403|404|429|5\d{2})(?:$|[^A-Za-z0-9_])|` +
		`(?:^|[^A-Za-z0-9_])(?:502|503|504|429|5xx)(?:$|[^A-Za-z0-9_])|` +
		coreErrorPhrasesPattern + `|` +
		broadcastExtraEnTermsPattern + `|` +
		`[A-Za-z0-9_]+(?:Exception|Error|Traceback)(?:$|[^A-Za-z0-9_])|` +
		sourceFileLinePattern + `|` +
		broadcastCJKTermsPattern + `)`
	reBroadcast, err := regexp.Compile(broadcastPattern)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("failed to compile broadcast fault signal pattern: %v", err)).Wrap(err)
	}

	return &FaultSignalSet{
		families:             families,
		aliasToFamily:        aliasToFamily,
		metaKeyOrder:         metaKeyOrder,
		metaKeyToFamily:      metaKeyToFamily,
		reInstanceKV:         reKV,
		rePrefixedInstanceID: rePrefixed,
		reBroadcastSignal:    reBroadcast,
	}, nil
}

func normalizeFaultKey(raw string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", "_"))
}

func buildFlexibleKeyPattern(key string) string {
	parts := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(key)), func(r rune) bool {
		return r == '_' || r == '-'
	})
	if len(parts) <= 1 {
		return regexp.QuoteMeta(strings.ToLower(strings.TrimSpace(key)))
	}
	escaped := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			escaped = append(escaped, regexp.QuoteMeta(p))
		}
	}
	return strings.Join(escaped, `[_-]?`)
}

func (s *FaultSignalSet) lookupFamily(raw string) (FaultIDFamily, bool) {
	if s == nil {
		return FaultIDFamily{}, false
	}
	fam, ok := s.aliasToFamily[normalizeFaultKey(raw)]
	return fam, ok
}

// HasMetadataFaultID reports whether meta contains any non-empty fault-ID key in this set.
func (s *FaultSignalSet) HasMetadataFaultID(meta map[string]string) bool {
	if s == nil || len(meta) == 0 {
		return false
	}
	for _, mk := range s.metaKeyOrder {
		if strings.TrimSpace(meta[mk]) != "" {
			return true
		}
	}
	for k, v := range meta {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if _, ok := s.metaKeyToFamily[strings.ToLower(strings.TrimSpace(k))]; ok {
			return true
		}
	}
	return false
}

// HasTechURL reports whether text contains an observability or source-forge URL.
func (s *FaultSignalSet) HasTechURL(text string) bool {
	return reBroadcastTechURL.MatchString(text)
}

// MatchesBroadcastSignal reports whether text carries any concrete technical, fault-ID, HTTP status,
// stacktrace, or incident/triage signal that should prevent broadcast notice suppression.
func (s *FaultSignalSet) MatchesBroadcastSignal(text string) bool {
	if s == nil || s.reBroadcastSignal == nil {
		return false
	}
	return s.reBroadcastSignal.MatchString(text)
}

// ExtractClassifierSignals detects concrete fault clues (stacktrace, trace/request/job IDs,
// dlid, HTTP 5xx, observability links) without firing on vague phrases in message bodies.
// When includeQuotedErrorPhrases is true, explicit error phrases are also treated as clues.
func (s *FaultSignalSet) ExtractClassifierSignals(text string, meta map[string]string, includeQuotedErrorPhrases bool) []string {
	if s == nil {
		s = defaultFaultSignals
	}
	var signals []string
	seen := make(map[string]struct{}, 6)
	add := func(sig string) {
		trimmed := strings.TrimSpace(sig)
		if trimmed == "" {
			return
		}
		if _, ok := seen[trimmed]; ok {
			return
		}
		seen[trimmed] = struct{}{}
		signals = append(signals, trimmed)
	}

	if meta != nil {
		if dlid := strings.TrimSpace(meta[instanceFamilyDLID]); dlid != "" {
			add("dlid:" + guard.TruncateRunes(dlid, 40))
		}
		if tid := strings.TrimSpace(meta[instanceFamilyTraceID]); tid != "" {
			add("trace_id:" + guard.TruncateRunes(tid, 40))
		}
		for _, mk := range s.metaKeyOrder {
			if mk == instanceFamilyDLID || mk == instanceFamilyTraceID {
				continue
			}
			fam := s.metaKeyToFamily[mk]
			if !fam.isExtra {
				continue
			}
			if val := strings.TrimSpace(meta[mk]); val != "" {
				add(classifierSignalPrefix(fam) + guard.TruncateRunes(val, 40))
			}
		}
	}

	trimmedText := strings.TrimSpace(text)
	if trimmedText == "" {
		return signals
	}

	for _, m := range s.reInstanceKV.FindAllStringSubmatch(trimmedText, -1) {
		if len(m) < 3 {
			continue
		}
		val := strings.Trim(strings.TrimSpace(m[2]), `.,;)]}"'`)
		if val == "" {
			continue
		}
		fam, ok := s.lookupFamily(m[1])
		if !ok {
			continue
		}
		add(classifierSignalPrefix(fam) + guard.TruncateRunes(val, 40))
	}
	scrubbed := s.reInstanceKV.ReplaceAllString(trimmedText, " ")

	for _, m := range s.rePrefixedInstanceID.FindAllStringSubmatch(scrubbed, -1) {
		if len(m) == 0 {
			continue
		}
		tok := strings.Trim(strings.TrimSpace(m[0]), `.,;)]}"'`)
		if tok != "" {
			add("trace_or_id:" + guard.TruncateRunes(tok, 40))
		}
	}
	if m := reFaultHTTP5xx.FindStringSubmatch(trimmedText); len(m) > 1 && m[1] != "" {
		add("http_" + strings.ToLower(m[1]))
	}
	if reFaultStacktrace.MatchString(trimmedText) {
		add("stacktrace")
	}
	if reBroadcastTechURL.MatchString(trimmedText) {
		add("observability_url")
	}
	if includeQuotedErrorPhrases && reQuotedErrorPhrase.MatchString(trimmedText) {
		add("quoted_error")
	}
	return signals
}

func classifierSignalPrefix(fam FaultIDFamily) string {
	if fam.ClassifierGroup == classifierSignalGroupDLID {
		return classifierSignalGroupDLID + ":"
	}
	return classifierSignalGroupTraceOrID + ":"
}

// ExtractInstanceIDs extracts canonical per-family instance IDs from text and metadata,
// returning the instance map plus text with matched key=value ID assignments scrubbed.
func (s *FaultSignalSet) ExtractInstanceIDs(text string, meta map[string]string, stopwords map[string]struct{}) (map[string]string, string) {
	if s == nil {
		s = defaultFaultSignals
	}
	instances := make(map[string]string)
	for _, m := range s.reInstanceKV.FindAllStringSubmatch(text, -1) {
		if len(m) < 3 {
			continue
		}
		fam, ok := s.lookupFamily(m[1])
		val := strings.ToLower(strings.Trim(strings.TrimSpace(m[2]), `.,;)]}"'`))
		if ok && val != "" {
			instances[fam.Family] = val
		}
	}
	scrubbed := s.reInstanceKV.ReplaceAllString(text, " ")

	if len(meta) > 0 {
		for _, mk := range s.metaKeyOrder {
			if v := strings.ToLower(strings.TrimSpace(meta[mk])); v != "" {
				fam := s.metaKeyToFamily[mk]
				if _, exists := instances[fam.Family]; !exists {
					instances[fam.Family] = normalizeInstanceValue(fam, v)
				}
			}
		}
		extraMetaKeys := make([]string, 0, len(meta))
		for k := range meta {
			extraMetaKeys = append(extraMetaKeys, k)
		}
		sort.Strings(extraMetaKeys)
		for _, k := range extraMetaKeys {
			v := strings.ToLower(strings.TrimSpace(meta[k]))
			if v == "" {
				continue
			}
			if fam, ok := s.metaKeyToFamily[strings.ToLower(strings.TrimSpace(k))]; ok {
				if _, exists := instances[fam.Family]; !exists {
					instances[fam.Family] = normalizeInstanceValue(fam, v)
				}
			}
		}
	}

	for _, m := range s.rePrefixedInstanceID.FindAllStringSubmatch(scrubbed, -1) {
		if len(m) < 3 {
			continue
		}
		fam, ok := s.lookupFamily(m[1])
		cleanSuffix := strings.Trim(strings.TrimSpace(m[2]), `.,;)]}"'_-`)
		if !ok || cleanSuffix == "" || !isValidPrefixedInstanceSuffix(fam, cleanSuffix, stopwords) {
			continue
		}
		if _, exists := instances[fam.Family]; !exists {
			instances[fam.Family] = normalizeInstanceValue(fam, strings.ToLower(cleanSuffix))
		}
	}
	return instances, scrubbed
}

func normalizeInstanceValue(fam FaultIDFamily, rawVal string) string {
	val := strings.ToLower(strings.Trim(strings.TrimSpace(rawVal), "._-"))
	if fam.StripSelfPrefix {
		for _, sep := range []string{"_", "-"} {
			pfx := fam.Family + sep
			if strings.HasPrefix(val, pfx) {
				val = strings.Trim(strings.TrimPrefix(val, pfx), "._-")
				break
			}
		}
	}
	return val
}

func isValidPrefixedInstanceSuffix(fam FaultIDFamily, suffix string, stopwords map[string]struct{}) bool {
	low := strings.ToLower(strings.TrimSpace(suffix))
	if low == "" || low == "id" || low == "ids" {
		return false
	}
	if _, stop := stopwords[low]; stop {
		return false
	}
	if fam.AllowAlphaOnlyPrefixed {
		return len(low) >= 2
	}
	for i := 0; i < len(low); i++ {
		if low[i] >= '0' && low[i] <= '9' {
			return true
		}
	}
	return false
}
