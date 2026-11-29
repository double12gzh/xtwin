// Package logger wraps github.com/double12gzh/zap-demo/logger with X-Request-Id
// context propagation, secret redaction, and safe lazy initialization for XTwin.
package logger

import (
	"context"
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

var (
	initialized atomic.Bool

	reOpenAIKey = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{8,}\b`)
	reBearer    = regexp.MustCompile(`(?i)\b(Bearer\s+)([^\s,;]+)`)
	reKVSecret  = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|secret|password|token)(\s*[:=]\s*["']?)([^\s,"'&;]+)`)
)

// RedactSecrets scrubs common API keys, Bearer tokens, and secret key-value pairs from diagnostic text.
func RedactSecrets(raw string) string {
	if raw == "" {
		return ""
	}
	out := reOpenAIKey.ReplaceAllString(raw, "sk-***")
	out = reBearer.ReplaceAllString(out, "${1}***")
	out = reKVSecret.ReplaceAllString(out, "${1}${2}***")
	return out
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
