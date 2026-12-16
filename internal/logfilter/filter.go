package logfilter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	defaultMaxFilteredEntries = 5
	maxSignatureScanChars     = 300
	maxSignatureChars         = 120
	maxMessageChars           = 240
)

// DefaultNoisePatterns contains generic transport/cancellation patterns safe as defaults across services.
var DefaultNoisePatterns = []string{
	"context canceled",
	"context deadline exceeded",
	"RST_STREAM",
}

// DefaultWaitingFatalReasons lists Kubernetes container waiting reasons treated as fatal anomalies.
var DefaultWaitingFatalReasons = []string{
	"CrashLoopBackOff",
	"ImagePullBackOff",
	"ErrImagePull",
	"CreateContainerConfigError",
	"CreateContainerError",
	"InvalidImageName",
	"RunContainerError",
}

// Policy defines configurable noise allowlists and fatal waiting reasons for log & health filtering.
type Policy struct {
	LogNoisePatterns    []string `json:"log_noise_patterns" yaml:"log_noise_patterns"`
	LogNoiseRegexes     []string `json:"log_noise_regexes" yaml:"log_noise_regexes"`
	WaitingFatalReasons []string `json:"waiting_fatal_reasons" yaml:"waiting_fatal_reasons"`
}

// Entry represents a normalized log entry.
type Entry struct {
	Time    string `json:"time,omitempty"`
	Pod     string `json:"pod,omitempty"`
	Message string `json:"message"`
}

// Filter classifies non-error log levels, filters allowlisted noise, and deduplicates error entries.
type Filter struct {
	noiseLower   []string
	noiseRegexes []*regexp.Regexp
	fatalReasons map[string]struct{}
}

var (
	leadingTimestampRe  = regexp.MustCompile(`^\s*\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)\]?`)
	jsonNonErrorLevelRe = regexp.MustCompile(`(?i)"(?:level|lvl|severity)"\s*:\s*"(info|debug|trace)"`)
	jsonMsgFieldRe      = regexp.MustCompile(`(?i)"msg"\s*:`)
	plainDirectNonErrRe = regexp.MustCompile(`(?i)^(?:\[(?:INFO|DEBUG|TRACE)\]|(?:INFO|DEBUG|TRACE)(?:\s*[:|-]|\s)|(?:level|lvl|severity)\s*=\s*(?:info|debug|trace)(?:\s|$))`)
	plainSegNonErrRe    = regexp.MustCompile(`(?i)^(?:-\s+)?([^\n]{1,260}?)\s+-\s+(?:INFO|DEBUG|TRACE)(?:\s*[:|-]|\s)`)
	plainHeaderSegRe    = regexp.MustCompile(`(?i)^(?:[\w./\[\]:@-]+|(?:logid|trace[_-]?id|req(?:uest)?[_-]?id|pid|tid|worker|thread)\s*[:=]\s*[\w./:@-]+)$`)
	plainErrorWordRe    = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:error|err|fatal|critical|crit|panic|warn|warning|traceback|exception)(?:$|[^a-z])`)
	digitRunRe          = regexp.MustCompile(`\d+`)
)

// LoadPolicy loads a YAML or JSON logfilter Policy from disk.
func LoadPolicy(path string) (*Policy, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	raw, err := os.ReadFile(cleaned) // #nosec G304 -- user-supplied whitelist policy file path
	if err != nil {
		return nil, fmt.Errorf("failed reading logfilter policy %q: %w", cleaned, err)
	}
	var p Policy
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid logfilter policy %q: %w", cleaned, err)
	}
	return &p, nil
}

// New constructs a Filter from an optional Policy (falling back to neutral defaults when empty).
func New(policy *Policy) (*Filter, error) {
	patterns := DefaultNoisePatterns
	reasons := DefaultWaitingFatalReasons
	var rawRegexes []string

	if policy != nil {
		if len(policy.LogNoisePatterns) > 0 {
			patterns = policy.LogNoisePatterns
		}
		if len(policy.WaitingFatalReasons) > 0 {
			reasons = policy.WaitingFatalReasons
		}
		rawRegexes = policy.LogNoiseRegexes
	}

	noiseLower := make([]string, 0, len(patterns))
	for _, p := range patterns {
		if trimmed := strings.ToLower(strings.TrimSpace(p)); trimmed != "" {
			noiseLower = append(noiseLower, trimmed)
		}
	}

	compiled := make([]*regexp.Regexp, 0, len(rawRegexes))
	for _, expr := range rawRegexes {
		trimmed := strings.TrimSpace(expr)
		if trimmed == "" {
			continue
		}
		re, err := regexp.Compile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid log_noise_regex %q: %w", trimmed, err)
		}
		compiled = append(compiled, re)
	}

	fatalSet := make(map[string]struct{}, len(reasons))
	for _, r := range reasons {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			fatalSet[trimmed] = struct{}{}
		}
	}

	return &Filter{
		noiseLower:   noiseLower,
		noiseRegexes: compiled,
		fatalReasons: fatalSet,
	}, nil
}

// PatternCount returns the total number of configured noise substring and regex rules.
func (f *Filter) PatternCount() int {
	if f == nil {
		return 0
	}
	return len(f.noiseLower) + len(f.noiseRegexes)
}

// IsFatalWaitingReason reports whether a container waiting reason is configured as fatal.
func (f *Filter) IsFatalWaitingReason(reason string) bool {
	if f == nil {
		return false
	}
	_, ok := f.fatalReasons[strings.TrimSpace(reason)]
	return ok
}

// SplitLeadingTimestamp strips a single leading ISO/log timestamp prefix, returning (ts, remainder).
func SplitLeadingTimestamp(line string) (string, string) {
	loc := leadingTimestampRe.FindStringSubmatchIndex(line)
	if len(loc) < 4 {
		return "", strings.TrimLeft(line, " \t\r\n")
	}
	after := line[loc[1]:]
	if after == "" {
		return "", strings.TrimLeft(line, " \t\r\n")
	}
	switch after[0] {
	case ' ', '\t', '\r', '\n', '{':
		ts := line[loc[2]:loc[3]]
		return ts, strings.TrimLeft(after, " \t\r\n")
	default:
		return "", strings.TrimLeft(line, " \t\r\n")
	}
}

// IsNonErrorLevel reports whether a structured JSON or plain-text log line explicitly declares INFO/DEBUG/TRACE.
func IsNonErrorLevel(line string) bool {
	body := strings.TrimLeft(line, " \t\r\n")
	for i := 0; i < 2; i++ {
		ts, rest := SplitLeadingTimestamp(body)
		if ts == "" || rest == "" {
			break
		}
		body = rest
	}
	if strings.HasPrefix(body, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err == nil && obj != nil {
			level := extractLowerLevel(obj)
			return isNonErrorLevelName(level)
		}
		return matchTruncatedJSONNonErrorLevel(body)
	}
	return isPlainNonErrorLevel(body)
}

func matchTruncatedJSONNonErrorLevel(body string) bool {
	prefix := body
	if len(prefix) > 240 {
		prefix = prefix[:240]
	}
	lvlLoc := jsonNonErrorLevelRe.FindStringIndex(prefix)
	if len(lvlLoc) < 2 {
		return false
	}
	if msgLoc := jsonMsgFieldRe.FindStringIndex(prefix); len(msgLoc) >= 2 && msgLoc[0] < lvlLoc[0] {
		return false
	}
	return true
}

func extractLowerLevel(obj map[string]any) string {
	for _, key := range []string{"level", "lvl", "severity"} {
		if raw, ok := obj[key]; ok {
			if s, isStr := raw.(string); isStr {
				if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func isNonErrorLevelName(level string) bool {
	switch level {
	case "info", "debug", "trace":
		return true
	default:
		return false
	}
}

func isPlainNonErrorLevel(body string) bool {
	if plainDirectNonErrRe.MatchString(body) {
		return true
	}
	m := plainSegNonErrRe.FindStringSubmatch(body)
	if len(m) < 2 {
		return false
	}
	rawSegments := strings.Split(m[1], " - ")
	segments := make([]string, 0, len(rawSegments))
	for _, seg := range rawSegments {
		if trimmed := strings.TrimSpace(seg); trimmed != "" {
			segments = append(segments, trimmed)
		}
	}
	if len(segments) == 0 || len(segments) > 4 {
		return false
	}
	for _, seg := range segments {
		if !plainHeaderSegRe.MatchString(seg) {
			return false
		}
		if !strings.Contains(seg, "/") && !strings.Contains(strings.ToLower(seg), ".py") && plainErrorWordRe.MatchString(seg) {
			return false
		}
	}
	return true
}

// IsNoise reports whether a log line is empty, explicitly non-error level, or matches a configured noise rule.
func (f *Filter) IsNoise(line string) bool {
	if strings.TrimSpace(line) == "" {
		return true
	}
	if IsNonErrorLevel(line) {
		return true
	}
	if f == nil {
		return false
	}
	low := strings.ToLower(line)
	for _, pat := range f.noiseLower {
		if strings.Contains(low, pat) {
			return true
		}
	}
	for _, re := range f.noiseRegexes {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

// DedupSignature produces a normalized signature by collapsing numeric runs before slicing.
func DedupSignature(line string) string {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) > maxSignatureScanChars {
		trimmed = trimmed[:maxSignatureScanChars]
	}
	normalized := digitRunRe.ReplaceAllString(trimmed, "#")
	if len(normalized) > maxSignatureChars {
		normalized = normalized[:maxSignatureChars]
	}
	return normalized
}

// FilterEntries removes noise lines, extracts missing timestamps, deduplicates by signature, and caps results.
func (f *Filter) FilterEntries(entries []Entry, maxResults int) []Entry {
	if maxResults <= 0 {
		maxResults = defaultMaxFilteredEntries
	}
	out := make([]Entry, 0, min(len(entries), maxResults))
	seen := make(map[string]struct{}, maxResults)
	for _, entry := range entries {
		line := entry.Message
		if line == "" || f.IsNoise(line) {
			continue
		}
		ts := strings.TrimSpace(entry.Time)
		if ts == "" {
			extractedTS, payload := SplitLeadingTimestamp(line)
			if extractedTS != "" && payload != "" {
				ts = extractedTS
				line = payload
			}
		}
		sig := DedupSignature(line)
		if _, dup := seen[sig]; dup {
			continue
		}
		seen[sig] = struct{}{}

		msg := strings.TrimSpace(line)
		if len(msg) > maxMessageChars {
			msg = msg[:maxMessageChars]
		}
		out = append(out, Entry{
			Time:    ts,
			Pod:     strings.TrimSpace(entry.Pod),
			Message: msg,
		})
		if len(out) >= maxResults {
			break
		}
	}
	return out
}
