// Package errcode defines structured error codes, CLI exit codes, and actionable diagnostics for XTwin.
// Code ranges: 0=ok, 1xxx=params/config, 2xxx=auth/gate/policy, 3xxx=internal/plugin/runtime, 4xxx=state/locks.
package errcode

import "errors"

// ErrCode represents a structured XTwin error with a numeric code, actionable hint, and CLI exit code.
type ErrCode struct {
	Code       int    `json:"code"`
	Category   string `json:"category,omitempty"`
	Msg        string `json:"msg"`
	ActionHint string `json:"action_hint,omitempty"`
	ExitCode   int    `json:"-"`
	Cause      error  `json:"-"`
}

// Error implements the error interface.
func (e *ErrCode) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil && e.Msg == "" {
		return e.Cause.Error()
	}
	return e.Msg
}

// Unwrap returns the underlying cause for errors.Is / errors.As.
func (e *ErrCode) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is matches another ErrCode by numeric Code so wrapped variants match sentinel codes.
func (e *ErrCode) Is(target error) bool {
	var other *ErrCode
	if errors.As(target, &other) && other != nil {
		return e.Code == other.Code
	}
	return false
}

// WithMsg returns a copy of e with a custom message.
func (e *ErrCode) WithMsg(msg string) *ErrCode {
	cp := *e
	cp.Msg = msg
	return &cp
}

// WithHint returns a copy of e with an actionable remediation hint.
func (e *ErrCode) WithHint(hint string) *ErrCode {
	cp := *e
	cp.ActionHint = hint
	return &cp
}

// Wrap returns a copy of e carrying an underlying cause error.
func (e *ErrCode) Wrap(err error) *ErrCode {
	cp := *e
	cp.Cause = err
	if err != nil && cp.Msg == "" {
		cp.Msg = err.Error()
	}
	return &cp
}

// EffectiveExitCode returns the process exit code associated with e (defaults to 1 for non-zero codes).
func (e *ErrCode) EffectiveExitCode() int {
	if e == nil || e.Code == 0 {
		return 0
	}
	if e.ExitCode > 0 {
		return e.ExitCode
	}
	return 1
}

// New constructs a new ErrCode with default exit code 1 (or 0 when code == 0).
func New(code int, category, msg string) *ErrCode {
	exitCode := 1
	if code == 0 {
		exitCode = 0
	}
	return &ErrCode{Code: code, Category: category, Msg: msg, ExitCode: exitCode}
}

// OK represents a successful operation.
var OK = &ErrCode{Code: 0, Category: "ok", Msg: "success", ExitCode: 0}

// 1xxx: Parameter & workspace configuration errors.
var (
	ErrParamMissing   = &ErrCode{Code: 1001, Category: "param_missing", Msg: "missing required parameter", ExitCode: 1}
	ErrParamInvalid   = &ErrCode{Code: 1002, Category: "param_invalid", Msg: "invalid parameter value", ExitCode: 1}
	ErrConfigNotFound = &ErrCode{Code: 1003, Category: "config_not_found", Msg: "workspace config not found", ActionHint: "run 'xtwin init --preset solo --dir ./my-twin' to create a workspace", ExitCode: 1}
	ErrConfigInvalid  = &ErrCode{Code: 1004, Category: "config_invalid", Msg: "invalid workspace configuration", ActionHint: "check config.yaml syntax and run 'xtwin doctor'", ExitCode: 1}
)

// 2xxx: Auth, policy hook & approval gate errors.
var (
	ErrUnauthorized     = &ErrCode{Code: 2001, Category: "unauthorized", Msg: "operator is not in allowed owner_ids", ExitCode: 1}
	ErrGateBlocked      = &ErrCode{Code: 2002, Category: "gate_blocked", Msg: "execution blocked by approval gate or pause switch", ActionHint: "inspect gate status via 'xtwin gate status' or approve manually", ExitCode: 1}
	ErrHookDenied       = &ErrCode{Code: 2003, Category: "hook_denied", Msg: "request blocked by governance hook plugin", ExitCode: 1}
	ErrBudgetExceeded   = &ErrCode{Code: 2004, Category: "budget_exceeded", Msg: "monthly token budget limit exceeded", ActionHint: "inspect spend via 'xtwin usage summary' or adjust budget.monthly_limit_usd in config.yaml", ExitCode: 1}
	ErrSecurityHighRisk = &ErrCode{Code: 2005, Category: "security_high_risk", Msg: "security scan reported high-risk findings", ActionHint: "review findings in the scan report and remediate redline risks before installing", ExitCode: 2}
)

// 3xxx: Internal, executor & plugin runtime errors.
var (
	ErrInternal       = &ErrCode{Code: 3001, Category: "internal_error", Msg: "internal execution error", ExitCode: 1}
	ErrExecutorFailed = &ErrCode{Code: 3002, Category: "executor_failed", Msg: "executor invocation failed", ActionHint: "run 'xtwin doctor' to verify executor credentials and connectivity", ExitCode: 1}
	ErrPluginInvalid  = &ErrCode{Code: 3003, Category: "plugin_invalid", Msg: "invalid plugin manifest or configuration", ExitCode: 1}
	ErrPluginFailed   = &ErrCode{Code: 3004, Category: "plugin_failed", Msg: "plugin invocation failed", ExitCode: 1}
	ErrDoctorFailed   = &ErrCode{Code: 3005, Category: "doctor_failed", Msg: "one or more health checks reported danger", ExitCode: 1}
	ErrStoreCorrupt   = &ErrCode{Code: 3006, Category: "store_corrupt", Msg: "storage integrity check failed or database file is corrupt", ActionHint: "inspect preserved .corrupt.<unix> snapshot and restore from backup via 'xtwin store restore <backup.db>'", ExitCode: 3}
)

// 4xxx: Domain state & resource lock errors.
var (
	ErrSlotLocked          = &ErrCode{Code: 4001, Category: "slot_locked", Msg: "resource slot is already locked", ExitCode: 2}
	ErrSlotMismatch        = &ErrCode{Code: 4002, Category: "slot_mismatch", Msg: "resource slot holder does not match", ExitCode: 2}
	ErrTaskNotFound        = &ErrCode{Code: 4003, Category: "task_not_found", Msg: "task not found", ExitCode: 1}
	ErrEffectRejected      = &ErrCode{Code: 4004, Category: "effect_rejected", Msg: "external side effect was deterministically rejected", ExitCode: 1}
	ErrEffectUncertain     = &ErrCode{Code: 4005, Category: "effect_uncertain", Msg: "external side effect outcome is uncertain; manual reconciliation required", ActionHint: "inspect via 'xtwin effect list --status uncertain' and reconcile with evidence", ExitCode: 2}
	ErrFingerprintMismatch = &ErrCode{Code: 4006, Category: "fingerprint_mismatch", Msg: "approval target fingerprint no longer matches current execution target", ActionHint: "request a fresh approval for the updated target", ExitCode: 2}
)
