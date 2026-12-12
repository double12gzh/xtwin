package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultOpenAIBaseURL = "https://api.openai.com/v1"
	primaryProviderName  = "primary"
)

type resolvedProvider struct {
	Name             string
	BaseURL          string
	APIKeyEnv        string
	APIKey           string
	Model            string
	Timeout          time.Duration
	FailureThreshold int
	Cooldown         time.Duration
}

func (p resolvedProvider) key() string {
	return p.Name + "|" + p.BaseURL + "|" + p.Model
}

type providerBreakerState struct {
	consecutiveFailures int
	openUntil           time.Time
}

type providerAttempt struct {
	Provider   string
	Model      string
	BaseURL    string
	StatusCode int
	Reason     string
	Skipped    bool
	Succeeded  bool
}

// upstreamCallError preserves the underlying *errcode.ErrCode while carrying HTTP status,
// transience classification, and Retry-After guidance for failover and deferred backoff.
type upstreamCallError struct {
	err        error
	statusCode int
	transient  bool
	retryAfter time.Duration
}

func (e *upstreamCallError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *upstreamCallError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (e *upstreamCallError) RetryAfter() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryAfter
}

func isTransientStatus(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusRequestTimeout ||
		(status >= http.StatusInternalServerError && status <= 599)
}

func parseRetryAfterHeader(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs > 0 {
			return time.Duration(secs) * time.Second
		}
		return 0
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		if d := ts.UTC().Sub(now.UTC()); d > 0 {
			return d
		}
	}
	return 0
}

func isTransportFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func isTransientTransportError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return isTransportFailure(err)
}

func isTransientUpstreamError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	var uce *upstreamCallError
	if errors.As(err, &uce) {
		return uce.transient
	}
	return isTransientTransportError(ctx, err)
}

func upstreamStatusCode(err error) int {
	var uce *upstreamCallError
	if errors.As(err, &uce) {
		return uce.statusCode
	}
	return 0
}

func upstreamRetryAfter(err error) time.Duration {
	var uce *upstreamCallError
	if errors.As(err, &uce) {
		return uce.retryAfter
	}
	return 0
}

func mapUpstreamHTTPErrorWithRetry(status int, baseURL, rawBody, retryAfterHeader string, now time.Time) error {
	baseErr := mapUpstreamHTTPError(status, baseURL, rawBody)
	return &upstreamCallError{
		err:        baseErr,
		statusCode: status,
		transient:  isTransientStatus(status),
		retryAfter: parseRetryAfterHeader(retryAfterHeader, now),
	}
}

func (o *OpenAIExecutor) now() time.Time {
	if o != nil && o.nowFunc != nil {
		return o.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (o *OpenAIExecutor) resolveProviderChain(req sdk.DispatchRequest) []resolvedProvider {
	primaryBase := strings.TrimRight(strings.TrimSpace(o.cfg.BaseURL), "/")
	if primaryBase == "" {
		primaryBase = defaultOpenAIBaseURL
	}
	primaryModel := strings.TrimSpace(req.Model)
	if primaryModel == "" {
		primaryModel = strings.TrimSpace(o.cfg.Model)
	}
	primaryKeyEnv := o.apiKeyEnvName()
	primaryTimeout := o.cfg.TimeoutDuration()
	primaryThresh := o.cfg.EffectiveFailureThreshold()
	primaryCooldown := o.cfg.CooldownDuration()

	primary := resolvedProvider{
		Name:             primaryProviderName,
		BaseURL:          primaryBase,
		APIKeyEnv:        primaryKeyEnv,
		APIKey:           strings.TrimSpace(os.Getenv(primaryKeyEnv)),
		Model:            primaryModel,
		Timeout:          primaryTimeout,
		FailureThreshold: primaryThresh,
		Cooldown:         primaryCooldown,
	}

	chain := make([]resolvedProvider, 0, 1+len(o.cfg.Fallbacks))
	chain = append(chain, primary)

	for i, fb := range o.cfg.Fallbacks {
		name := strings.TrimSpace(fb.Name)
		if name == "" {
			name = fmt.Sprintf("fallback-%d", i+1)
		}
		baseURL := strings.TrimRight(strings.TrimSpace(fb.BaseURL), "/")
		if baseURL == "" {
			baseURL = primary.BaseURL
		}
		keyEnv := strings.TrimSpace(fb.APIKeyEnv)
		if keyEnv == "" {
			keyEnv = primary.APIKeyEnv
		}
		model := strings.TrimSpace(fb.Model)
		if model == "" {
			model = primary.Model
		}
		chain = append(chain, resolvedProvider{
			Name:             name,
			BaseURL:          baseURL,
			APIKeyEnv:        keyEnv,
			APIKey:           strings.TrimSpace(os.Getenv(keyEnv)),
			Model:            model,
			Timeout:          fb.TimeoutDuration(primaryTimeout),
			FailureThreshold: fb.EffectiveFailureThreshold(primaryThresh),
			Cooldown:         fb.CooldownDuration(primaryCooldown),
		})
	}
	return chain
}

func (o *OpenAIExecutor) allowProviderCall(p resolvedProvider) (bool, time.Time) {
	if o == nil {
		return true, time.Time{}
	}
	now := o.now()
	o.breakersMu.Lock()
	defer o.breakersMu.Unlock()
	if o.breakers == nil {
		return true, time.Time{}
	}
	st, ok := o.breakers[p.key()]
	if !ok || st == nil || st.openUntil.IsZero() {
		return true, time.Time{}
	}
	if now.Before(st.openUntil) {
		return false, st.openUntil
	}
	return true, time.Time{}
}

func (o *OpenAIExecutor) recordProviderSuccess(p resolvedProvider) {
	if o == nil {
		return
	}
	o.breakersMu.Lock()
	defer o.breakersMu.Unlock()
	if o.breakers == nil {
		return
	}
	if st, ok := o.breakers[p.key()]; ok && st != nil {
		st.consecutiveFailures = 0
		st.openUntil = time.Time{}
	}
}

func (o *OpenAIExecutor) recordProviderFailure(p resolvedProvider) (tripped bool, openUntil time.Time) {
	if o == nil {
		return false, time.Time{}
	}
	now := o.now()
	o.breakersMu.Lock()
	defer o.breakersMu.Unlock()
	if o.breakers == nil {
		o.breakers = make(map[string]*providerBreakerState)
	}
	key := p.key()
	st, ok := o.breakers[key]
	if !ok || st == nil {
		st = &providerBreakerState{}
		o.breakers[key] = st
	}
	st.consecutiveFailures++
	if p.FailureThreshold > 0 && st.consecutiveFailures >= p.FailureThreshold && p.Cooldown > 0 {
		st.openUntil = now.Add(p.Cooldown)
		return true, st.openUntil
	}
	return false, time.Time{}
}

func (o *OpenAIExecutor) callCompletionWithFailover(
	ctx context.Context,
	providers []resolvedProvider,
	startIdx int,
	reqBody chatCompletionReq,
	onProgress func(string),
) (chatCompletionResp, int, []providerAttempt, error) {
	if startIdx < 0 || startIdx >= len(providers) {
		startIdx = 0
	}
	attempts := make([]providerAttempt, 0, len(providers)-startIdx)
	var (
		lastErr       error
		maxRetryAfter time.Duration
		allCircuit    = true
	)

	for idx := startIdx; idx < len(providers); idx++ {
		if ctx.Err() != nil {
			return chatCompletionResp{}, idx, attempts, errcode.ErrExecutorFailed.Wrap(ctx.Err())
		}
		p := providers[idx]
		if p.Model == "" {
			allCircuit = false
			attempts = append(attempts, providerAttempt{
				Provider: p.Name,
				BaseURL:  p.BaseURL,
				Reason:   "missing model",
				Skipped:  true,
			})
			continue
		}
		if p.APIKey == "" && !isLocalEndpoint(p.BaseURL) {
			allCircuit = false
			missingErr := errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("missing API key in env %s", p.APIKeyEnv)).
				WithHint(fmt.Sprintf("export %s in your workspace .env file and retry", p.APIKeyEnv))
			if len(providers) == 1 {
				return chatCompletionResp{}, idx, attempts, missingErr
			}
			lastErr = missingErr
			attempts = append(attempts, providerAttempt{
				Provider: p.Name,
				Model:    p.Model,
				BaseURL:  p.BaseURL,
				Reason:   fmt.Sprintf("missing API key in env %s", p.APIKeyEnv),
				Skipped:  true,
			})
			continue
		}
		allowed, openUntil := o.allowProviderCall(p)
		if !allowed {
			attempts = append(attempts, providerAttempt{
				Provider: p.Name,
				Model:    p.Model,
				BaseURL:  p.BaseURL,
				Reason:   fmt.Sprintf("circuit open until %s", openUntil.UTC().Format(time.RFC3339)),
				Skipped:  true,
			})
			continue
		}
		allCircuit = false

		callReq := reqBody
		callReq.Model = p.Model

		var (
			parsed chatCompletionResp
			err    error
		)
		if o.cfg.ShouldStream() {
			parsed, err = o.callCompletionWithStreamTimeout(ctx, p.BaseURL, p.APIKey, p.Timeout, callReq, onProgress)
		} else {
			parsed, err = o.callCompletionWithTimeout(ctx, p.BaseURL, p.APIKey, p.Timeout, callReq)
		}
		if err == nil {
			o.recordProviderSuccess(p)
			attempts = append(attempts, providerAttempt{
				Provider:  p.Name,
				Model:     p.Model,
				BaseURL:   p.BaseURL,
				Reason:    "ok",
				Succeeded: true,
			})
			return parsed, idx, attempts, nil
		}

		if ctx.Err() != nil || !isTransientUpstreamError(ctx, err) {
			return chatCompletionResp{}, idx, attempts, err
		}

		tripped, trippedUntil := o.recordProviderFailure(p)
		statusCode := upstreamStatusCode(err)
		if ra := upstreamRetryAfter(err); ra > maxRetryAfter {
			maxRetryAfter = ra
		}
		reason := logger.RedactSecrets(err.Error())
		if tripped {
			logger.Warn(ctx, "openai provider circuit breaker opened",
				zap.String("provider", p.Name),
				zap.String("model", p.Model),
				zap.Time("open_until", trippedUntil),
				zap.String("error", reason),
			)
		}
		attempts = append(attempts, providerAttempt{
			Provider:   p.Name,
			Model:      p.Model,
			BaseURL:    p.BaseURL,
			StatusCode: statusCode,
			Reason:     reason,
		})
		lastErr = err

		if idx+1 < len(providers) {
			next := providers[idx+1]
			logger.Warn(ctx, "openai provider transient error, failing over to fallback provider",
				zap.String("failed_provider", p.Name),
				zap.String("failed_model", p.Model),
				zap.Int("status_code", statusCode),
				zap.String("next_provider", next.Name),
				zap.String("next_model", next.Model),
				zap.String("error", reason),
			)
			if onProgress != nil {
				onProgress(fmt.Sprintf("Provider %s (%s) unavailable, switching to %s (%s)", p.Name, p.Model, next.Name, next.Model))
			}
		}
	}

	if allCircuit && lastErr == nil {
		return chatCompletionResp{}, len(providers) - 1, attempts, errcode.ErrExecutorFailed.
			WithMsg("all configured providers are in circuit-breaker cooldown").
			WithHint("wait briefly for cooldown expiry or check upstream provider health")
	}
	if lastErr == nil {
		return chatCompletionResp{}, len(providers) - 1, attempts, errcode.ErrExecutorFailed.
			WithMsg("no eligible OpenAI-compatible provider available")
	}
	if maxRetryAfter > 0 && upstreamRetryAfter(lastErr) == 0 {
		lastErr = &upstreamCallError{
			err:        lastErr,
			statusCode: upstreamStatusCode(lastErr),
			transient:  true,
			retryAfter: maxRetryAfter,
		}
	}
	return chatCompletionResp{}, len(providers) - 1, attempts, lastErr
}

// SetAuditStore configures an optional AuditStore for structured provider failover audit entries.
func (o *OpenAIExecutor) SetAuditStore(as store.AuditStore) {
	if o == nil {
		return
	}
	if store.IsNil(as) {
		as = nil
	}
	o.auditMu.Lock()
	o.auditStore = as
	o.auditMu.Unlock()
}

func (o *OpenAIExecutor) getAuditStore() store.AuditStore {
	if o == nil {
		return nil
	}
	o.auditMu.RLock()
	as := o.auditStore
	o.auditMu.RUnlock()
	if as != nil {
		return as
	}
	if st, ok := o.getSessionStore().(store.AuditStore); ok && !store.IsNil(st) {
		return st
	}
	return nil
}

func (o *OpenAIExecutor) recordFallbackAudit(
	ctx context.Context,
	req sdk.DispatchRequest,
	primary resolvedProvider,
	winning resolvedProvider,
	attempts []providerAttempt,
	succeeded bool,
	start time.Time,
) {
	as := o.getAuditStore()
	if as == nil {
		return
	}
	reqID := logger.RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = strings.TrimSpace(req.RequestID)
	}
	status := "ok"
	summary := fmt.Sprintf("failover %s(%s) -> %s(%s) after %d attempt(s): %s",
		primary.Name, primary.Model, winning.Name, winning.Model, len(attempts), formatFallbackTrace(attempts))
	if !succeeded {
		status = "error"
		summary = fmt.Sprintf("failover exhausted from %s(%s) after %d attempt(s): %s",
			primary.Name, primary.Model, len(attempts), formatFallbackTrace(attempts))
	}
	if err := as.RecordAudit(ctx, store.AuditEntry{
		RequestID:  reqID,
		Actor:      nonEmptyOr(req.AgentName, "system"),
		Action:     "executor.fallback",
		Target:     nonEmptyOr(req.AgentName, o.Name()),
		Status:     status,
		Summary:    logger.RedactSecrets(truncateUTF8Bytes(summary, 500, "...")),
		DurationMS: time.Since(start).Milliseconds(),
	}); err != nil {
		logger.Warn(ctx, "failed recording openai provider fallback audit entry", zap.Error(err))
	}
}

func formatFallbackTrace(attempts []providerAttempt) string {
	if len(attempts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(attempts))
	for _, a := range attempts {
		label := a.Provider
		if a.Model != "" {
			label += "(" + a.Model + ")"
		}
		switch {
		case a.Succeeded:
			parts = append(parts, label+":ok")
		case a.StatusCode > 0:
			parts = append(parts, fmt.Sprintf("%s:HTTP %d", label, a.StatusCode))
		case a.Skipped:
			parts = append(parts, fmt.Sprintf("%s:skipped(%s)", label, truncateUTF8Bytes(a.Reason, 64, "...")))
		default:
			parts = append(parts, fmt.Sprintf("%s:%s", label, truncateUTF8Bytes(a.Reason, 64, "...")))
		}
	}
	return strings.Join(parts, "; ")
}

func lastFailureReason(attempts []providerAttempt) string {
	for i := len(attempts) - 1; i >= 0; i-- {
		if !attempts[i].Succeeded && strings.TrimSpace(attempts[i].Reason) != "" {
			return attempts[i].Reason
		}
	}
	return ""
}
