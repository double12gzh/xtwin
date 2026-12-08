// Package execrt implements XTwin's execution runtime primitives: outbox effect runner,
// subprocess and agent concurrency budgets, 3-lane ingress dispatcher, and guarded multi-agent task handoff.
package execrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// OutboxFinalizeTimeout bounds Phase-3 Outbox finalization transactions.
const OutboxFinalizeTimeout = 5 * time.Second

// EffectFunc executes an external side effect outside any SQLite transaction and
// returns an optional JSON result payload.
type EffectFunc func(ctx context.Context) (resultJSON string, err error)

// EffectRunOptions configures per-call Outbox reservation and retry behavior.
type EffectRunOptions struct {
	MaxAttempts       int
	AllowRetryDropped bool
}

// EffectOutcome summarizes the result of executing or replaying an Outbox effect.
type EffectOutcome struct {
	Effect     store.Effect `json:"effect"`
	ResultJSON string       `json:"result_json,omitempty"`
	Cached     bool         `json:"cached"`
}

// EffectRunner enforces the strict 3-phase Outbox transaction boundary:
// short ReserveEffect TX -> external I/O outside TX -> short FinalizeEffect TX.
type EffectRunner struct {
	store store.EffectStore
}

// NewEffectRunner constructs an EffectRunner backed by the given Outbox effect store.
func NewEffectRunner(st store.EffectStore) *EffectRunner {
	if store.IsNil(st) {
		st = nil
	}
	return &EffectRunner{store: st}
}

// Run executes an idempotent external side effect with default single-attempt policy.
func (r *EffectRunner) Run(ctx context.Context, kind, idempotencyKey string, payload any, fn EffectFunc) (EffectOutcome, error) {
	return r.RunWithOptions(ctx, kind, idempotencyKey, payload, EffectRunOptions{}, fn)
}

// RunWithOptions executes an idempotent external side effect using explicit Outbox options.
func (r *EffectRunner) RunWithOptions(ctx context.Context, kind, idempotencyKey string, payload any, opts EffectRunOptions, fn EffectFunc) (EffectOutcome, error) {
	if r == nil || r.store == nil {
		return EffectOutcome{}, errcode.ErrInternal.WithMsg("effect runner requires initialized store")
	}
	if fn == nil {
		return EffectOutcome{}, errcode.ErrParamMissing.WithMsg("effect callback function is required")
	}
	ctx, _ = logger.EnsureRequestID(ctx, "eff")

	payloadJSON, err := marshalEffectPayloadJSON(payload)
	if err != nil {
		return EffectOutcome{}, err
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}

	// Phase 1: short self-contained ReserveEffect transaction.
	eff, cached, err := r.store.ReserveEffect(ctx, kind, idempotencyKey, payloadJSON, maxAttempts, opts.AllowRetryDropped)
	if err != nil {
		return EffectOutcome{Effect: eff, ResultJSON: eff.ResultJSON}, err
	}
	if cached {
		return EffectOutcome{
			Effect:     eff,
			ResultJSON: eff.ResultJSON,
			Cached:     true,
		}, nil
	}

	// Phase 2: execute external side effect completely outside any SQLite transaction.
	resultJSON, execErr := executeEffectProtected(ctx, fn)

	// Phase 3: short FinalizeEffect transaction using non-canceled context so running rows never linger.
	finCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), OutboxFinalizeTimeout)
	defer cancel()

	if execErr == nil {
		normRes := normalizeEffectResultJSON(resultJSON)
		fin, finErr := r.store.FinalizeEffect(finCtx, eff.ID, store.EffectStatusSucceeded, normRes)
		if finErr != nil {
			logger.Error(ctx, "failed finalizing succeeded outbox effect",
				zap.String("effect_id", eff.ID),
				zap.String("effect_kind", kind),
				zap.Error(finErr),
			)
			return EffectOutcome{Effect: eff, ResultJSON: normRes}, errcode.ErrEffectUncertain.
				WithMsg(logger.RedactSecrets(finErr.Error())).
				Wrap(redactCauseError(finErr))
		}
		return EffectOutcome{
			Effect:     fin,
			ResultJSON: fin.ResultJSON,
			Cached:     false,
		}, nil
	}

	errJSON := marshalEffectErrorJSON(execErr.Error())
	if isDeterministicEffectRejection(execErr) {
		fin, finErr := r.store.FinalizeEffect(finCtx, eff.ID, store.EffectStatusDropped, errJSON)
		if finErr != nil {
			logger.Warn(ctx, "failed finalizing dropped outbox effect",
				zap.String("effect_id", eff.ID),
				zap.String("effect_kind", kind),
				zap.Error(finErr),
			)
			return EffectOutcome{Effect: eff}, errcode.ErrEffectUncertain.
				WithMsg(logger.RedactSecrets(finErr.Error())).
				Wrap(redactCauseError(finErr))
		}
		return EffectOutcome{Effect: fin, ResultJSON: fin.ResultJSON}, redactDeterministicError(execErr)
	}

	fin, finErr := r.store.FinalizeEffect(finCtx, eff.ID, store.EffectStatusUnknown, errJSON)
	outEff := fin
	if finErr != nil {
		outEff = eff
		logger.Warn(ctx, "failed finalizing uncertain outbox effect",
			zap.String("effect_id", eff.ID),
			zap.String("effect_kind", kind),
			zap.Error(finErr),
		)
	}
	redactedMsg := logger.RedactSecrets(execErr.Error())
	logger.Warn(ctx, "outbox effect ended with uncertain outcome",
		zap.String("effect_id", eff.ID),
		zap.String("effect_kind", kind),
		zap.String("error", redactedMsg),
	)
	return EffectOutcome{Effect: outEff, ResultJSON: outEff.ResultJSON}, errcode.ErrEffectUncertain.
		WithMsg(redactedMsg).
		Wrap(redactCauseError(execErr))
}

type redactedSentinelError struct {
	msg        string
	code       int
	isCanceled bool
	isDeadline bool
}

func (e *redactedSentinelError) Error() string {
	return e.msg
}

func (e *redactedSentinelError) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	if e.isCanceled && errors.Is(target, context.Canceled) {
		return true
	}
	if e.isDeadline && errors.Is(target, context.DeadlineExceeded) {
		return true
	}
	if e.code != 0 {
		var other *errcode.ErrCode
		if errors.As(target, &other) && other != nil {
			return e.code == other.Code
		}
	}
	return false
}

func isDeterministicEffectRejection(err error) bool {
	return errors.Is(err, errcode.ErrEffectRejected) ||
		errors.Is(err, errcode.ErrConfigInvalid) ||
		errors.Is(err, errcode.ErrParamMissing) ||
		errors.Is(err, errcode.ErrParamInvalid) ||
		errors.Is(err, errcode.ErrUnauthorized)
}

func redactDeterministicError(err error) error {
	if err == nil {
		return nil
	}
	var ec *errcode.ErrCode
	if errors.As(err, &ec) && ec != nil {
		cp := *ec
		cp.Msg = logger.RedactSecrets(err.Error())
		if ec.ActionHint != "" {
			cp.ActionHint = logger.RedactSecrets(ec.ActionHint)
		}
		if ec.Cause != nil {
			cp.Cause = redactCauseError(ec.Cause)
		}
		return &cp
	}
	return redactCauseError(err)
}

func redactCauseError(err error) error {
	if err == nil {
		return nil
	}
	redacted := logger.RedactSecrets(err.Error())
	var sentinelCode *errcode.ErrCode
	matchedCode := 0
	if errors.As(err, &sentinelCode) && sentinelCode != nil {
		matchedCode = sentinelCode.Code
	}
	isCanceled := errors.Is(err, context.Canceled)
	isDeadline := errors.Is(err, context.DeadlineExceeded)
	if matchedCode == 0 && !isCanceled && !isDeadline {
		return errors.New(redacted)
	}
	return &redactedSentinelError{
		msg:        redacted,
		code:       matchedCode,
		isCanceled: isCanceled,
		isDeadline: isDeadline,
	}
}

func executeEffectProtected(ctx context.Context, fn EffectFunc) (resultJSON string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic recovered: %s", logger.RedactSecrets(fmt.Sprintf("%v", rec)))
		}
	}()
	return fn(ctx)
}

func marshalEffectPayloadJSON(payload any) (string, error) {
	switch v := payload.(type) {
	case nil:
		return "{}", nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return "{}", nil
		}
		if json.Valid([]byte(trimmed)) {
			return trimmed, nil
		}
		raw, err := json.Marshal(map[string]string{"raw": v})
		if err != nil {
			return "", errcode.ErrInternal.Wrap(err)
		}
		return string(raw), nil
	case []byte:
		trimmed := strings.TrimSpace(string(v))
		if trimmed == "" {
			return "{}", nil
		}
		if json.Valid([]byte(trimmed)) {
			return trimmed, nil
		}
		raw, err := json.Marshal(map[string]string{"raw": string(v)})
		if err != nil {
			return "", errcode.ErrInternal.Wrap(err)
		}
		return string(raw), nil
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return "", errcode.ErrInternal.Wrap(err)
		}
		return string(raw), nil
	}
}

func normalizeEffectResultJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed
	}
	encoded, err := json.Marshal(map[string]string{"raw": trimmed})
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func marshalEffectErrorJSON(msg string) string {
	encoded, err := json.Marshal(map[string]string{"error": logger.RedactSecrets(strings.TrimSpace(msg))})
	if err != nil {
		return `{"error":"effect failed"}`
	}
	return string(encoded)
}
