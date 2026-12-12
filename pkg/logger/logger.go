// Package logger wraps github.com/double12gzh/zap-demo/logger with X-Request-Id
// context propagation, secret redaction, and safe lazy initialization for XTwin.
package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	zaplogger "github.com/double12gzh/zap-demo/logger"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Re-export zap-demo types and constants.
type (
	// Config aliases zap-demo's structured logger configuration.
	Config = zaplogger.Config
	// LogLevel aliases zap-demo's log level enum.
	LogLevel = zaplogger.LogLevel
	// Logger aliases zap-demo's core logger handle.
	Logger = zaplogger.Logger
)

// Standard log levels, buffer flag, and request trace header constants.
const (
	LogLevelDebug = zaplogger.LogLevelDebug
	LogLevelInfo  = zaplogger.LogLevelInfo
	LogLevelWarn  = zaplogger.LogLevelWarn
	LogLevelError = zaplogger.LogLevelError

	DisableBuffer = zaplogger.DisableBuffer

	// RequestIDHeader is the canonical header and structured log field name for trace correlation.
	RequestIDHeader = "X-Request-Id"
)

type ctxRequestIDKey struct{}

const (
	maxRedactDepth           = 16
	redactedMask             = "***"
	redactedPrivateKeyMarker = "[REDACTED_PRIVATE_KEY]"
	bearerKeyword            = "bearer"
	pemBeginPrefix           = "-----BEGIN "
	pemPrivateKeyHint        = "PRIVATE KEY-----"
)

var (
	initialized atomic.Bool

	rePEMPrivateKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)

	// secretKeys lists recognized secret key names (longest first so prefix matching prefers specific keys).
	secretKeys = []string{
		"access_token",
		"access-token",
		"password",
		"api_key",
		"api-key",
		"secret",
		"token",
	}
)

// RedactSecrets scrubs common API keys, Bearer tokens, and secret key-value pairs from diagnostic text.
func RedactSecrets(raw string) string {
	if raw == "" {
		return ""
	}
	return redactSecretsDepth(raw, 0)
}

func redactSecretsDepth(raw string, depth int) string {
	if raw == "" {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && (trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"') && json.Valid([]byte(raw)) {
		return redactJSON(raw, depth)
	}
	return redactNonJSON(raw, depth)
}

func redactJSON(raw string, depth int) string {
	var out strings.Builder
	n := len(raw)
	lastCopied := 0

	for i := 0; i < n; {
		if raw[i] != '"' {
			i++
			continue
		}
		tokEnd := scanJSONStringEnd(raw, i)
		if tokEnd < 0 {
			break
		}

		afterWS := skipJSONWhitespace(raw, tokEnd)
		if afterWS < n && raw[afterWS] == ':' {
			var key string
			if err := json.Unmarshal([]byte(raw[i:tokEnd]), &key); err == nil && isSecretKey(key) {
				valStart := skipJSONWhitespace(raw, afterWS+1)
				if valStart < n && raw[valStart] == '"' {
					valEnd := scanJSONStringEnd(raw, valStart)
					if valEnd > valStart {
						var val string
						if err := json.Unmarshal([]byte(raw[valStart:valEnd]), &val); err == nil && val != "" {
							out.WriteString(raw[lastCopied:valStart])
							out.WriteByte('"')
							out.WriteString(redactedMask)
							out.WriteByte('"')
							lastCopied = valEnd
						}
						i = valEnd
						continue
					}
				}
			}
			i = afterWS + 1
			continue
		}

		if depth < maxRedactDepth {
			var decoded string
			if err := json.Unmarshal([]byte(raw[i:tokEnd]), &decoded); err == nil && decoded != "" {
				redacted := redactSecretsDepth(decoded, depth+1)
				if redacted != decoded {
					out.WriteString(raw[lastCopied:i])
					out.WriteString(marshalJSONStringNoEscapeHTML(redacted))
					lastCopied = tokEnd
				}
			}
		}
		i = tokEnd
	}

	if lastCopied == 0 {
		return raw
	}
	out.WriteString(raw[lastCopied:])
	return out.String()
}

func marshalJSONStringNoEscapeHTML(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		b, _ := json.Marshal(s)
		return string(b)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func scanJSONStringEnd(s string, start int) int {
	if start >= len(s) || s[start] != '"' {
		return -1
	}
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}

func skipJSONWhitespace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func skipHorizontalWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isUpperAlnum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isURLSchemeChar(b byte) bool {
	return isASCIILetter(b) || (b >= '0' && b <= '9') || b == '+' || b == '.' || b == '-'
}

func isURLWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	default:
		return false
	}
}

func isOpenAIKeyChar(b byte) bool {
	return isWordChar(b) || b == '-'
}

func isBearerStop(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', ';', '}', '"', '\'', '\\', ']', ')':
		return true
	default:
		return false
	}
}

func isUnquotedKVStop(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', '"', '\'', '&', ';', '}', '\\', ']', ')':
		return true
	default:
		return false
	}
}

func isSecretKey(key string) bool {
	for _, k := range secretKeys {
		if strings.EqualFold(key, k) {
			return true
		}
	}
	return false
}

func matchSecretKeyPrefix(s string) (int, bool) {
	for _, k := range secretKeys {
		kl := len(k)
		if len(s) >= kl && strings.EqualFold(s[:kl], k) {
			if len(s) == kl || !isWordChar(s[kl]) {
				return kl, true
			}
		}
	}
	return 0, false
}

func findJSONSpan(s string, start int, failedBudget *int) (int, bool) {
	if *failedBudget <= 0 || start >= len(s) {
		return 0, false
	}
	open := s[start]
	if open != '{' && open != '[' {
		return 0, false
	}
	first := skipJSONWhitespace(s, start+1)
	if first >= len(s) {
		return 0, false
	}
	if open == '{' {
		if s[first] != '"' && s[first] != '}' {
			return 0, false
		}
	} else {
		switch s[first] {
		case '"', '{', '[', 't', 'f', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		default:
			return 0, false
		}
	}

	depth := 0
	steps := 0
	for i := start; i < len(s); i++ {
		if steps >= *failedBudget {
			*failedBudget = 0
			return 0, false
		}
		steps++
		switch s[i] {
		case '"':
			endStr := scanJSONStringEnd(s, i)
			if endStr < 0 {
				*failedBudget -= steps
				return 0, false
			}
			steps += endStr - i - 1
			i = endStr - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				candidate := s[start : i+1]
				if json.Valid([]byte(candidate)) {
					return i + 1, true
				}
				*failedBudget -= steps
				return 0, false
			}
			if depth < 0 {
				*failedBudget -= steps
				return 0, false
			}
		}
	}
	*failedBudget -= steps
	return 0, false
}

func scanQuotedValue(s string, qPos, bsCount int, q byte, allowYAML bool) (int, int, int, bool) {
	if qPos >= len(s) || s[qPos] != q {
		return 0, 0, 0, false
	}
	valStart := qPos + 1

	if q == '\'' && bsCount == 0 && allowYAML && valStart < len(s) && s[valStart] == '\'' {
		if valStart+1 >= len(s) || s[valStart+1] != '\'' {
			return valStart, valStart, valStart + 1, true
		}
	}

	effBS := bsCount
	mod := 0
	if effBS&(effBS+1) == 0 {
		mod = 2 * (effBS + 1)
	} else if effBS%2 == 0 {
		effBS = 0
		mod = 2
	}

	for j := valStart; j < len(s); j++ {
		c := s[j]
		if c == '\r' || c == '\n' {
			return 0, 0, 0, false
		}
		if c == '\\' {
			runStart := j
			for j+1 < len(s) && s[j+1] == '\\' {
				j++
			}
			runLen := j - runStart + 1
			next := j + 1
			if next < len(s) && s[next] == q {
				var isClosing bool
				if mod > 0 {
					isClosing = runLen%mod == effBS
				} else {
					isClosing = runLen == effBS
				}
				if isClosing {
					return valStart, next - effBS, next + 1, true
				}
				j = next
			}
			continue
		}
		if c == q {
			if q == '\'' && effBS == 0 && allowYAML && j+1 < len(s) && s[j+1] == '\'' {
				j++
				continue
			}
			if effBS == 0 {
				return valStart, j, j + 1, true
			}
		}
	}
	return 0, 0, 0, false
}

func redactNonJSON(raw string, depth int) string {
	var out strings.Builder
	n := len(raw)
	lastCopied := 0
	failedJSONBudget := max(n*4, 4096)
	hasPEM := strings.Contains(raw, pemPrivateKeyHint)
	hasURL := strings.Contains(raw, "://")
	urlCheckMinI := 0

	for i := 0; i < n; {
		b := raw[i]

		if depth < maxRedactDepth && (b == '{' || b == '[') && failedJSONBudget > 0 {
			if end, ok := findJSONSpan(raw, i, &failedJSONBudget); ok {
				redacted := redactJSON(raw[i:end], depth+1)
				if redacted != raw[i:end] {
					out.WriteString(raw[lastCopied:i])
					out.WriteString(redacted)
					lastCopied = end
				}
				i = end
				continue
			}
		}

		if b == '\\' || b == '"' || b == '\'' {
			if nextI, replStart, replEnd, replacement, handled := tryScanQuotedKV(raw, i, depth, &failedJSONBudget); handled {
				if replEnd > replStart {
					out.WriteString(raw[lastCopied:replStart])
					out.WriteString(replacement)
					lastCopied = replEnd
				}
				i = nextI
				continue
			}
		}

		if depth < maxRedactDepth && (b == '"' || (b == '\'' && (i == 0 || !isWordChar(raw[i-1])))) {
			if valStart, valEnd, closeEnd, ok := scanQuotedValue(raw, i, 0, b, b == '\''); ok {
				if valEnd > valStart {
					inner := raw[valStart:valEnd]
					redacted := redactSecretsDepth(inner, depth+1)
					if redacted != inner {
						out.WriteString(raw[lastCopied:valStart])
						out.WriteString(redacted)
						lastCopied = valEnd
					}
				}
				i = closeEnd
				continue
			}
		}

		if hasPEM && b == '-' && strings.HasPrefix(raw[i:], pemBeginPrefix) {
			if loc := rePEMPrivateKeyBlock.FindStringIndex(raw[i:]); len(loc) == 2 && loc[0] == 0 {
				out.WriteString(raw[lastCopied:i])
				out.WriteString(redactedPrivateKeyMarker)
				lastCopied = i + loc[1]
				i += loc[1]
				continue
			}
		}

		if hasURL && i >= urlCheckMinI && isASCIILetter(b) {
			repl, end, nextMinI, ok := scanURLUserInfoSecret(raw, i)
			if nextMinI > urlCheckMinI {
				urlCheckMinI = nextMinI
			}
			if ok {
				out.WriteString(raw[lastCopied:i])
				out.WriteString(repl)
				lastCopied = end
				i = end
				continue
			}
		}

		if i == 0 || !isWordChar(raw[i-1]) {
			if (b == 'B' || b == 'b') && hasBearerWordPrefix(raw, i) {
				nextI, replStart, replEnd, replacement, changed := scanBearer(raw, i)
				if changed {
					out.WriteString(raw[lastCopied:replStart])
					out.WriteString(replacement)
					lastCopied = replEnd
				}
				if nextI > i {
					i = nextI
					continue
				}
			}

			if keyLen, ok := matchSecretKeyPrefix(raw[i:]); ok {
				if nextI, replStart, replEnd, replacement, changed := scanUnquotedKeySecretValue(raw, i+keyLen, depth, &failedJSONBudget); nextI > i {
					if changed {
						out.WriteString(raw[lastCopied:replStart])
						out.WriteString(replacement)
						lastCopied = replEnd
					}
					i = nextI
					continue
				}
			}

			if repl, end, ok := scanPrefixedSecretToken(raw, i); ok {
				out.WriteString(raw[lastCopied:i])
				out.WriteString(repl)
				lastCopied = end
				i = end
				continue
			}
		}

		i++
	}

	if lastCopied == 0 {
		return raw
	}
	out.WriteString(raw[lastCopied:])
	return out.String()
}

func tryScanQuotedKV(raw string, i, depth int, failedJSONBudget *int) (nextI, replStart, replEnd int, replacement string, handled bool) {
	n := len(raw)
	bsKey := 0
	for i+bsKey < n && raw[i+bsKey] == '\\' {
		bsKey++
	}
	kq := i + bsKey
	if kq >= n || (raw[kq] != '"' && raw[kq] != '\'') {
		return 0, 0, 0, "", false
	}
	qKey := raw[kq]
	if bsKey == 0 && qKey == '\'' && i > 0 && isWordChar(raw[i-1]) {
		return 0, 0, 0, "", false
	}

	keyStart, keyEnd, kqCloseEnd, ok := scanQuotedValue(raw, kq, bsKey, qKey, false)
	if !ok {
		return 0, 0, 0, "", false
	}
	sepPos := skipHorizontalWS(raw, kqCloseEnd)
	if sepPos >= n || (raw[sepPos] != ':' && raw[sepPos] != '=') {
		return 0, 0, 0, "", false
	}
	valPos := skipHorizontalWS(raw, sepPos+1)
	if valPos >= n {
		return n, 0, 0, "", true
	}

	key := raw[keyStart:keyEnd]
	if isSecretKey(key) {
		if depth < maxRedactDepth && (raw[valPos] == '{' || raw[valPos] == '[') && failedJSONBudget != nil && *failedJSONBudget > 0 {
			if _, ok := findJSONSpan(raw, valPos, failedJSONBudget); ok {
				return valPos, 0, 0, "", true
			}
		}
		vNext, vReplStart, vReplEnd, vRepl, changed := scanSecretValue(raw, valPos)
		if changed {
			return vNext, vReplStart, vReplEnd, vRepl, true
		}
		return vNext, 0, 0, "", true
	}

	// Non-secret quoted key: if its value is a quoted/escaped-quoted string, consume it
	// cleanly so trailing "<secret_key>: " inside the value never crosses the closing quote.
	bsVal := 0
	for valPos+bsVal < n && raw[valPos+bsVal] == '\\' {
		bsVal++
	}
	vq := valPos + bsVal
	if vq < n && (raw[vq] == '"' || raw[vq] == '\'') {
		if vStart, vEnd, vCloseEnd, vOK := scanQuotedValue(raw, vq, bsVal, raw[vq], raw[vq] == '\'' && bsVal == 0); vOK {
			if depth < maxRedactDepth && vEnd > vStart {
				inner := raw[vStart:vEnd]
				redacted := redactSecretsDepth(inner, depth+1)
				if redacted != inner {
					return vCloseEnd, vStart, vEnd, redacted, true
				}
			}
			return vCloseEnd, 0, 0, "", true
		}
	}
	return valPos, 0, 0, "", true
}

func scanUnquotedKeySecretValue(raw string, keyEnd, depth int, failedJSONBudget *int) (nextI, replStart, replEnd int, replacement string, changed bool) {
	n := len(raw)
	sepPos := skipHorizontalWS(raw, keyEnd)
	if sepPos >= n || (raw[sepPos] != ':' && raw[sepPos] != '=') {
		return 0, 0, 0, "", false
	}
	valPos := skipHorizontalWS(raw, sepPos+1)
	if valPos >= n {
		return n, 0, 0, "", false
	}
	if depth < maxRedactDepth && (raw[valPos] == '{' || raw[valPos] == '[') && failedJSONBudget != nil && *failedJSONBudget > 0 {
		if _, ok := findJSONSpan(raw, valPos, failedJSONBudget); ok {
			return valPos, 0, 0, "", false
		}
	}
	return scanSecretValue(raw, valPos)
}

func hasBearerWordPrefix(s string, i int) bool {
	kwLen := len(bearerKeyword)
	return len(s[i:]) >= kwLen &&
		strings.EqualFold(s[i:i+kwLen], bearerKeyword) &&
		(i+kwLen == len(s) || !isWordChar(s[i+kwLen]))
}

func scanSecretValue(raw string, valPos int) (nextI, replStart, replEnd int, replacement string, changed bool) {
	n := len(raw)
	if valPos >= n {
		return n, 0, 0, "", false
	}
	bsPrefix := 0
	for valPos+bsPrefix < n && raw[valPos+bsPrefix] == '\\' {
		bsPrefix++
	}
	qPos := valPos + bsPrefix

	if qPos < n && (raw[qPos] == '"' || raw[qPos] == '\'') {
		q := raw[qPos]
		if vStart, vEnd, closeEnd, ok := scanQuotedValue(raw, qPos, bsPrefix, q, q == '\'' && bsPrefix == 0); ok {
			if vEnd == vStart {
				return closeEnd, 0, 0, "", false
			}
			return closeEnd, vStart, vEnd, redactedMask, true
		}
		afterQ := qPos + 1
		if afterQ >= n || isUnquotedKVStop(raw[afterQ]) {
			return afterQ, 0, 0, "", false
		}
		end := afterQ
		for end < n && !isUnquotedKVStop(raw[end]) {
			end++
		}
		return end, afterQ, end, redactedMask, true
	}

	if bsPrefix == 0 && hasBearerWordPrefix(raw, valPos) {
		bNext, bReplStart, bReplEnd, bRepl, bChanged := scanBearer(raw, valPos)
		if bNext > valPos+len(bearerKeyword) {
			return bNext, bReplStart, bReplEnd, bRepl, bChanged
		}
	}

	if qPos >= n || isUnquotedKVStop(raw[qPos]) {
		return qPos, 0, 0, "", false
	}
	if strings.HasPrefix(raw[qPos:], pemBeginPrefix) {
		if loc := rePEMPrivateKeyBlock.FindStringIndex(raw[qPos:]); len(loc) == 2 && loc[0] == 0 {
			return qPos + loc[1], qPos, qPos + loc[1], redactedPrivateKeyMarker, true
		}
	}
	end := qPos
	for end < n && !isUnquotedKVStop(raw[end]) {
		end++
	}
	return end, qPos, end, redactedMask, true
}

func scanBearer(raw string, i int) (nextI, replStart, replEnd int, replacement string, changed bool) {
	n := len(raw)
	kwLen := len(bearerKeyword)
	p := skipHorizontalWS(raw, i+kwLen)
	if p == i+kwLen {
		return i + kwLen, 0, 0, "", false
	}
	if p >= n {
		return p, 0, 0, "", false
	}

	bsPrefix := 0
	for p+bsPrefix < n && raw[p+bsPrefix] == '\\' {
		bsPrefix++
	}
	qPos := p + bsPrefix

	if qPos < n && (raw[qPos] == '"' || raw[qPos] == '\'') {
		q := raw[qPos]
		if vStart, vEnd, closeEnd, ok := scanQuotedValue(raw, qPos, bsPrefix, q, q == '\'' && bsPrefix == 0); ok {
			if vEnd == vStart {
				return closeEnd, 0, 0, "", false
			}
			return closeEnd, vStart, vEnd, redactedMask, true
		}
		afterQ := qPos + 1
		if afterQ >= n || isBearerStop(raw[afterQ]) {
			return afterQ, 0, 0, "", false
		}
		end := afterQ
		for end < n && !isBearerStop(raw[end]) {
			end++
		}
		return end, afterQ, end, redactedMask, true
	}

	if qPos >= n || isBearerStop(raw[qPos]) {
		return qPos, 0, 0, "", false
	}
	end := qPos
	for end < n && !isBearerStop(raw[end]) {
		end++
	}
	return end, qPos, end, redactedMask, true
}

type prefixedTokenRule struct {
	prefix          string
	minSuffix       int
	allowDash       bool
	upperAlnumOnly  bool
	requireEndBound bool
}

var prefixedTokenRules = []prefixedTokenRule{
	{prefix: "sk-", minSuffix: 8, allowDash: true},
	{prefix: "glpat-", minSuffix: 8, allowDash: true},
	{prefix: "github_pat_", minSuffix: 6},
	{prefix: "ghp_", minSuffix: 6},
	{prefix: "gho_", minSuffix: 6},
	{prefix: "ghu_", minSuffix: 6},
	{prefix: "ghs_", minSuffix: 6},
	{prefix: "ghr_", minSuffix: 6},
	{prefix: "xoxb-", minSuffix: 6, allowDash: true},
	{prefix: "xoxp-", minSuffix: 6, allowDash: true},
	{prefix: "AKIA", minSuffix: 8, upperAlnumOnly: true, requireEndBound: true},
}

func scanURLUserInfoSecret(raw string, i int) (repl string, end, nextMinI int, ok bool) {
	n := len(raw)
	if i >= n || !isASCIILetter(raw[i]) {
		return "", 0, i + 1, false
	}
	j := i + 1
	for j < n && isURLSchemeChar(raw[j]) {
		j++
	}
	if !strings.HasPrefix(raw[j:], "://") {
		return "", 0, j + 1, false
	}
	userStart := j + 3
	k := userStart
	for k < n && raw[k] != '/' && !isURLWhitespace(raw[k]) && raw[k] != ':' && raw[k] != '@' {
		k++
	}
	if k >= n || raw[k] != ':' {
		return "", 0, userStart, false
	}
	passStart := k + 1
	m := passStart
	for m < n && raw[m] != '/' && !isURLWhitespace(raw[m]) && raw[m] != '@' {
		m++
	}
	if m == passStart || m >= n || raw[m] != '@' {
		return "", 0, userStart, false
	}
	return raw[i:k] + ":" + redactedMask + "@", m + 1, m + 1, true
}

func scanPrefixedSecretToken(raw string, i int) (string, int, bool) {
	rem := raw[i:]
	for _, rule := range prefixedTokenRules {
		if !strings.HasPrefix(rem, rule.prefix) {
			continue
		}
		start := i + len(rule.prefix)
		j := start
		for j < len(raw) {
			c := raw[j]
			var valid bool
			switch {
			case rule.upperAlnumOnly:
				valid = isUpperAlnum(c)
			case rule.allowDash:
				valid = isOpenAIKeyChar(c)
			default:
				valid = isWordChar(c)
			}
			if !valid {
				break
			}
			j++
		}
		if rule.allowDash {
			for j > start && !isWordChar(raw[j-1]) {
				j--
			}
		}
		if j-start < rule.minSuffix {
			continue
		}
		if rule.requireEndBound && j < len(raw) && isWordChar(raw[j]) {
			continue
		}
		return rule.prefix + redactedMask, j, true
	}
	return "", 0, false
}

// BoolPtr returns a pointer to b for explicit Config boolean overrides.
func BoolPtr(b bool) *bool {
	return zaplogger.BoolPtr(b)
}

// InitLogger initializes the global zap-demo logger singleton.
func InitLogger(cfg *Config) error {
	err := zaplogger.InitLogger(cfg)
	if err == nil {
		initialized.Store(true)
	}
	return err
}

// InitForRuntime initializes file-backed rotating logs under logDir.
// When toConsole is false (CLI mode), console output is disabled so stdout stays pure JSON.
func InitForRuntime(logDir string, toConsole bool, level LogLevel) error {
	if level == "" {
		level = LogLevelInfo
	}
	cfg := &Config{
		Level:         level,
		Console:       BoolPtr(toConsole),
		BufferSize:    DisableBuffer,
		MaxSize:       50,
		MaxBackups:    5,
		MaxAge:        14,
		Compress:      BoolPtr(true),
		DisableCaller: BoolPtr(false),
		TraceKey:      RequestIDHeader,
	}
	if strings.TrimSpace(logDir) != "" {
		if err := os.MkdirAll(logDir, 0o750); err == nil {
			cfg.Filename = filepath.Join(logDir, "xtwin.log")
			cfg.ErrorFilename = filepath.Join(logDir, "xtwin-error.log")
		}
	}
	return InitLogger(cfg)
}

func ensureInitialized() {
	if initialized.Load() {
		return
	}
	_ = InitLogger(&Config{
		Level:      LogLevelInfo,
		Filename:   filepath.Join(os.TempDir(), "xtwin-fallback.log"),
		Console:    BoolPtr(false),
		BufferSize: DisableBuffer,
		TraceKey:   RequestIDHeader,
	})
}

// NewRequestID generates a compact traceable request identifier with an optional prefix.
func NewRequestID(prefix string) string {
	short := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	p := strings.TrimSpace(prefix)
	if p == "" {
		return "req-" + short
	}
	return p + "-" + short
}

// WithRequestID binds reqID to ctx, overriding any parent X-Request-Id cleanly.
func WithRequestID(ctx context.Context, reqID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(reqID)
	if id == "" {
		id = NewRequestID("req")
	}
	if existing := RequestIDFromContext(ctx); existing == id {
		return ctx
	}
	return context.WithValue(ctx, ctxRequestIDKey{}, id)
}

func attachRequestIDField(ctx context.Context) context.Context {
	if reqID := RequestIDFromContext(ctx); reqID != "" {
		return zaplogger.StoreFieldsInContext(ctx, zap.String(RequestIDHeader, reqID))
	}
	return ctx
}

// EnsureRequestID reuses an existing X-Request-Id in ctx or generates and attaches a new one.
func EnsureRequestID(ctx context.Context, prefix string) (context.Context, string) {
	if existing := RequestIDFromContext(ctx); existing != "" {
		return ctx, existing
	}
	id := NewRequestID(prefix)
	return WithRequestID(ctx, id), id
}

// RequestIDFromContext extracts the X-Request-Id string stored in ctx, or "" if absent.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(ctxRequestIDKey{}).(string); ok {
		return v
	}
	return ""
}

// Info logs a structured info message carrying all context fields (including X-Request-Id).
func Info(ctx context.Context, msg string, fields ...zap.Field) {
	ensureInitialized()
	zaplogger.Info(attachRequestIDField(ctx), msg, fields...)
}

// Debug logs a structured debug message carrying all context fields.
func Debug(ctx context.Context, msg string, fields ...zap.Field) {
	ensureInitialized()
	zaplogger.Debug(attachRequestIDField(ctx), msg, fields...)
}

// Warn logs a structured warn message carrying all context fields.
func Warn(ctx context.Context, msg string, fields ...zap.Field) {
	ensureInitialized()
	zaplogger.Warn(attachRequestIDField(ctx), msg, fields...)
}

// Error logs a structured error message carrying all context fields.
func Error(ctx context.Context, msg string, fields ...zap.Field) {
	ensureInitialized()
	zaplogger.Error(attachRequestIDField(ctx), msg, fields...)
}
