package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// EnvOutboxAuthToken is the environment variable carrying a valid kernel Outbox
	// one-time authorization token when an external mutating CLI command is authorized.
	EnvOutboxAuthToken = "XTWIN_OUTBOX_AUTH_TOKEN" //nolint:gosec // G101: environment variable name, not a secret

	// EnvWorkerBinDir records the managed worker-bin shim directory injected into PATH.
	EnvWorkerBinDir = "XTWIN_WORKER_BIN_DIR"

	// MetaKeyWorkerBinDir is the DispatchRequest.Metadata key propagating the managed
	// worker-bin shim directory from the kernel to subprocess executors.
	MetaKeyWorkerBinDir = "worker_bin_dir"

	// MetaKeyOutboxAuthToken is the DispatchRequest.Metadata key propagating a one-time
	// kernel Outbox authorization token to subprocess executors when authorized.
	MetaKeyOutboxAuthToken = "outbox_auth_token" //nolint:gosec // G101: metadata key name, not a secret

	// DefaultAgentMaxConcurrent is the default per-agent concurrency cap for long-running
	// coding sessions (such as pi or omp) when agents.<name>.max_concurrent is unset or <= 0.
	DefaultAgentMaxConcurrent = 4

	// DefaultHumanExpressSlots is the default +1 express slot reserved above regular
	// concurrency limits for human-priority wakeups and interactive user requests.
	DefaultHumanExpressSlots = 1

	// DefaultWorkWorkers is the default worker concurrency for the regular work ingress lane.
	DefaultWorkWorkers = 4

	// DefaultCommandGuardExitCode is the default exit code returned when a shimmed command
	// is blocked for lacking kernel Outbox authorization.
	DefaultCommandGuardExitCode = 126

	workerBinDirBaseName = "worker-bin"
)

var (
	reCommandGuardBinary = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	reCommandGuardEnvVar = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// CommandGuardConfig declares a PATH shim rule for an external CLI binary
// invoked inside child worker processes (pi, omp, cli).
type CommandGuardConfig struct {
	Name             string            `json:"name,omitempty" yaml:"name,omitempty"`
	Binary           string            `json:"binary" yaml:"binary"`
	Enabled          *bool             `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	ScopeTokens      []string          `json:"scope_tokens,omitempty" yaml:"scope_tokens,omitempty"`
	BlockedTokens    []string          `json:"blocked_tokens,omitempty" yaml:"blocked_tokens,omitempty"`
	BlockedSequences [][]string        `json:"blocked_sequences,omitempty" yaml:"blocked_sequences,omitempty"`
	AllowFlags       []string          `json:"allow_flags,omitempty" yaml:"allow_flags,omitempty"`
	AuthEnvVar       string            `json:"auth_env_var,omitempty" yaml:"auth_env_var,omitempty"`
	ExitCode         int               `json:"exit_code,omitempty" yaml:"exit_code,omitempty"`
	DenyMessage      string            `json:"deny_message,omitempty" yaml:"deny_message,omitempty"`
	InjectEnv        map[string]string `json:"inject_env,omitempty" yaml:"inject_env,omitempty"`
}

// IsEnabled reports whether this command guard rule is active (defaults to true when Enabled is nil).
func (g CommandGuardConfig) IsEnabled() bool {
	return g.Enabled == nil || *g.Enabled
}

// EffectiveAuthEnvVar returns AuthEnvVar defaulting to EnvOutboxAuthToken.
func (g CommandGuardConfig) EffectiveAuthEnvVar() string {
	if s := strings.TrimSpace(g.AuthEnvVar); s != "" {
		return s
	}
	return EnvOutboxAuthToken
}

// EffectiveExitCode returns ExitCode defaulting to DefaultCommandGuardExitCode (126).
func (g CommandGuardConfig) EffectiveExitCode() int {
	if g.ExitCode > 0 && g.ExitCode <= 255 {
		return g.ExitCode
	}
	return DefaultCommandGuardExitCode
}

// EffectiveMaxConcurrent returns MaxConcurrent defaulting to DefaultAgentMaxConcurrent (4).
func (a AgentConfig) EffectiveMaxConcurrent() int {
	if a.MaxConcurrent > 0 {
		return a.MaxConcurrent
	}
	return DefaultAgentMaxConcurrent
}

// HumanExpressSlotEnabled reports whether the +1 human-priority express slot is enabled
// for this agent (defaults to true when unset).
func (a AgentConfig) HumanExpressSlotEnabled() bool {
	return a.HumanExpressSlot == nil || *a.HumanExpressSlot
}

// EffectiveHumanExpressSlots returns the +1 express slot count for this agent, honoring
// per-agent overrides when explicitly set or falling back to globalEnabled otherwise.
func (a AgentConfig) EffectiveHumanExpressSlots(globalEnabled bool) int {
	if a.HumanExpressSlot != nil {
		if *a.HumanExpressSlot {
			return DefaultHumanExpressSlots
		}
		return 0
	}
	if globalEnabled {
		return DefaultHumanExpressSlots
	}
	return 0
}

// EffectiveMaxConcurrentWithExpress returns EffectiveMaxConcurrent plus the agent's
// express slot allowance when enabled.
func (a AgentConfig) EffectiveMaxConcurrentWithExpress() int {
	return a.EffectiveMaxConcurrent() + a.EffectiveHumanExpressSlots(true)
}

// DefaultCommandGuards returns the built-in zero-tenant-hardcoding guard rules
// preventing worker subprocesses from directly sending mutating chat messages outside XTwin Outbox.
func DefaultCommandGuards() []CommandGuardConfig {
	return []CommandGuardConfig{
		{
			Name:        "dws-chat-write-guard",
			Binary:      "dws",
			ScopeTokens: []string{"chat"},
			BlockedTokens: []string{
				"+messages-send",
				"+messages-reply",
				"+send-to-group",
				"+broadcast",
				"messages-send",
				"messages-reply",
				"send-to-group",
				"broadcast",
			},
			BlockedSequences: [][]string{
				{"message", "send"},
				{"message", "reply"},
				{"message", "send-to-group"},
				{"message", "broadcast"},
				{"messages", "send"},
				{"messages", "reply"},
				{"messages", "send-to-group"},
				{"messages", "broadcast"},
			},
			AllowFlags:  []string{"--dry-run"},
			AuthEnvVar:  EnvOutboxAuthToken,
			ExitCode:    DefaultCommandGuardExitCode,
			DenyMessage: "mutating dws chat send/reply/broadcast command blocked outside kernel Outbox authorization; pass --dry-run or route through XTwin approval outbox",
			InjectEnv: map[string]string{
				"DWS_DISABLE_KEYCHAIN": "1",
			},
		},
	}
}

// EffectiveCommandGuards merges DefaultCommandGuards with user-configured rules and
// filters out disabled rules. Matching Name (or Binary when Name is empty) overrides defaults.
func EffectiveCommandGuards(configured []CommandGuardConfig) []CommandGuardConfig {
	merged := DefaultCommandGuards()
	for _, raw := range configured {
		rule := normalizeCommandGuard(raw)
		if rule.Name == "" && rule.Binary == "" {
			continue
		}
		replaced := false
		for i := range merged {
			if rule.Name != "" && strings.EqualFold(merged[i].Name, rule.Name) {
				merged[i] = mergeGuardOverride(merged[i], rule)
				replaced = true
				break
			}
			if rule.Name == "" && strings.EqualFold(merged[i].Binary, rule.Binary) {
				merged[i] = mergeGuardOverride(merged[i], rule)
				replaced = true
				break
			}
		}
		if !replaced {
			merged = append(merged, rule)
		}
	}

	out := make([]CommandGuardConfig, 0, len(merged))
	for _, g := range merged {
		if g.IsEnabled() && strings.TrimSpace(g.Binary) != "" {
			out = append(out, normalizeCommandGuard(g))
		}
	}
	return out
}

func mergeGuardOverride(base, override CommandGuardConfig) CommandGuardConfig {
	out := base
	if override.Name != "" {
		out.Name = override.Name
	}
	if override.Binary != "" {
		out.Binary = override.Binary
	}
	if override.Enabled != nil {
		out.Enabled = override.Enabled
	}
	if len(override.ScopeTokens) > 0 {
		out.ScopeTokens = append([]string(nil), override.ScopeTokens...)
	}
	if len(override.BlockedTokens) > 0 {
		out.BlockedTokens = append([]string(nil), override.BlockedTokens...)
	}
	if len(override.BlockedSequences) > 0 {
		out.BlockedSequences = cloneTokenSequences(override.BlockedSequences)
	}
	if len(override.AllowFlags) > 0 {
		out.AllowFlags = append([]string(nil), override.AllowFlags...)
	}
	if override.AuthEnvVar != "" {
		out.AuthEnvVar = override.AuthEnvVar
	}
	if override.ExitCode != 0 {
		out.ExitCode = override.ExitCode
	}
	if override.DenyMessage != "" {
		out.DenyMessage = override.DenyMessage
	}
	if len(override.InjectEnv) > 0 {
		cp := make(map[string]string, len(override.InjectEnv))
		for k, v := range override.InjectEnv {
			cp[k] = v
		}
		out.InjectEnv = cp
	}
	return out
}

func normalizeCommandGuard(g CommandGuardConfig) CommandGuardConfig {
	g.Name = strings.TrimSpace(g.Name)
	g.Binary = strings.TrimSpace(g.Binary)
	g.AuthEnvVar = strings.TrimSpace(g.AuthEnvVar)
	g.DenyMessage = strings.TrimSpace(g.DenyMessage)
	g.ScopeTokens = cleanCommandTokens(g.ScopeTokens)
	g.BlockedTokens = cleanCommandTokens(g.BlockedTokens)
	g.BlockedSequences = cloneTokenSequences(g.BlockedSequences)
	g.AllowFlags = cleanCommandTokens(g.AllowFlags)
	return g
}

func cleanCommandTokens(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, t := range in {
		if s := strings.TrimSpace(t); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func cloneTokenSequences(in [][]string) [][]string {
	if len(in) == 0 {
		return nil
	}
	out := make([][]string, 0, len(in))
	for _, seq := range in {
		cleaned := cleanCommandTokens(seq)
		if len(cleaned) > 0 {
			out = append(out, cleaned)
		}
	}
	return out
}

// ValidateCommandGuards verifies that all command guard entries use safe binary basenames,
// valid environment variable identifiers, and bounded exit codes.
func ValidateCommandGuards(guards []CommandGuardConfig) error {
	for i, g := range guards {
		bin := strings.TrimSpace(g.Binary)
		if bin == "" {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d].binary must not be empty", i))
		}
		if !reCommandGuardBinary.MatchString(bin) || bin == "." || bin == ".." {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d].binary %q must be a safe executable basename", i, g.Binary))
		}
		if envName := strings.TrimSpace(g.AuthEnvVar); envName != "" && !reCommandGuardEnvVar.MatchString(envName) {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d].auth_env_var %q is not a valid env identifier", i, g.AuthEnvVar))
		}
		if g.ExitCode < 0 || g.ExitCode > 255 {
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d].exit_code must be between 0 and 255", i))
		}
		for k := range g.InjectEnv {
			if !reCommandGuardEnvVar.MatchString(strings.TrimSpace(k)) {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d].inject_env key %q is not a valid env identifier", i, k))
			}
		}
		for _, tok := range append(append([]string(nil), g.ScopeTokens...), g.BlockedTokens...) {
			if strings.ContainsRune(tok, '\x00') {
				return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d] contains NUL byte in token", i))
			}
		}
		for _, seq := range g.BlockedSequences {
			for _, tok := range seq {
				if strings.ContainsRune(tok, '\x00') {
					return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("command_guards[%d] contains NUL byte in sequence", i))
				}
			}
		}
	}
	return nil
}

// PrependPathDir prepends dir to PATH in env, deduplicating any existing entries for dir
// or managed worker-bin directories to prevent shim recursion.
func PrependPathDir(env []string, dir string) []string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return env
	}
	cleanDir := filepath.Clean(trimmed)
	var existingPath string
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "PATH" {
			existingPath = v
			continue
		}
		out = append(out, entry)
	}

	parts := []string{cleanDir}
	for _, p := range strings.Split(existingPath, string(os.PathListSeparator)) {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		cp := filepath.Clean(p)
		if cp == cleanDir || filepath.Base(cp) == workerBinDirBaseName {
			continue
		}
		parts = append(parts, p)
	}
	out = append(out, "PATH="+strings.Join(parts, string(os.PathListSeparator)))
	return out
}

// StripEnvVars removes all entries whose key matches any of keys from env.
func StripEnvVars(env []string, keys ...string) []string {
	if len(keys) == 0 {
		return env
	}
	drop := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			drop[trimmed] = struct{}{}
		}
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, blocked := drop[k]; blocked {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}

// ApplyCommandGuardEnv prepares a child environment for shimmed execution:
// when workerBinDir is non-empty, it prepends workerBinDir to PATH and sets XTWIN_WORKER_BIN_DIR;
// it also sets XTWIN_OUTBOX_AUTH_TOKEN only when outboxToken is explicitly provided.
func ApplyCommandGuardEnv(env []string, workerBinDir, outboxToken string) []string {
	out := env
	if wb := strings.TrimSpace(workerBinDir); wb != "" {
		cleanWB := filepath.Clean(wb)
		out = StripEnvVars(out, EnvWorkerBinDir)
		out = PrependPathDir(out, cleanWB)
		out = append(out, EnvWorkerBinDir+"="+cleanWB)
	}
	if tok := strings.TrimSpace(outboxToken); tok != "" {
		out = StripEnvVars(out, EnvOutboxAuthToken)
		out = append(out, EnvOutboxAuthToken+"="+tok)
	}
	return out
}

// AgentConcurrencyAcquireFunc acquires one per-agent concurrency slot and returns an idempotent release func.
type AgentConcurrencyAcquireFunc func(ctx context.Context, agentName string) (release func(), err error)

type agentConcurrencyLimiterKey struct{}

// WithAgentConcurrencyLimiter returns a derived context carrying fn for per-agent session concurrency control.
func WithAgentConcurrencyLimiter(ctx context.Context, fn AgentConcurrencyAcquireFunc) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, agentConcurrencyLimiterKey{}, fn)
}

// AgentConcurrencyLimiterFromContext extracts the AgentConcurrencyAcquireFunc attached to ctx, or nil if unset.
func AgentConcurrencyLimiterFromContext(ctx context.Context) AgentConcurrencyAcquireFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(agentConcurrencyLimiterKey{}).(AgentConcurrencyAcquireFunc)
	return fn
}

// AcquireAgentConcurrency acquires one concurrency slot for agentName from ctx.
// When no limiter is attached to ctx, it returns a no-op release function.
func AcquireAgentConcurrency(ctx context.Context, agentName string) (func(), error) {
	noop := func() {}
	if ctx == nil {
		return noop, nil
	}
	fn := AgentConcurrencyLimiterFromContext(ctx)
	if fn == nil {
		return noop, nil
	}
	rel, err := fn(ctx, agentName)
	if err != nil {
		return nil, err
	}
	if rel == nil {
		return noop, nil
	}
	return sync.OnceFunc(rel), nil
}

type humanPriorityContextKey struct{}

// WithHumanPriority marks ctx as carrying human-interactive priority (or explicitly
// background when priority is false) for express-slot concurrency scheduling.
func WithHumanPriority(ctx context.Context, priority bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, humanPriorityContextKey{}, priority)
}

// HasHumanPriority reports whether WithHumanPriority was explicitly attached to ctx.
func HasHumanPriority(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(humanPriorityContextKey{}).(bool)
	return ok
}

// IsHumanPriority reports whether ctx carries human-interactive priority, falling back
// to sdk.IsInteractiveExecution(ctx) when WithHumanPriority was not explicitly attached.
func IsHumanPriority(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if v, ok := ctx.Value(humanPriorityContextKey{}).(bool); ok {
		return v
	}
	return sdk.IsInteractiveExecution(ctx)
}
