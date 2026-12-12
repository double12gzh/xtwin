package execrt

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// ToolNameTaskHandoff is the qualified built-in tool name for guarded multi-agent task handoff.
	ToolNameTaskHandoff = "task__handoff"
	toolActionHandoff   = "handoff"

	handoffRoleImplement = "implement"
	handoffRoleReview    = "review"

	// ExecStatusComplete marks a completed task handoff or review verdict execution.
	ExecStatusComplete = "complete"
	// ExecStatusRejected marks a rejected task handoff or review verdict execution.
	ExecStatusRejected = "rejected"

	// ReviewRiskLow classifies docs-only changes as low review risk.
	ReviewRiskLow = "low"
	// ReviewRiskHigh classifies standard code changes as high review risk.
	ReviewRiskHigh = "high"
	// ReviewRiskXHigh classifies sensitive security/infra/kernel changes as extra-high review risk.
	ReviewRiskXHigh = "xhigh"

	defaultBareGitMaxPatchBytes = 256 * 1024

	// EnvTaskID carries the bound XTwin task ID into child agent subprocesses.
	EnvTaskID = "XTWIN_TASK_ID"
	// EnvCallerAgent carries the caller agent identity into child agent subprocesses.
	EnvCallerAgent = "XTWIN_CALLER_AGENT"
	// EnvCallerToken carries the signed caller identity token into child agent subprocesses.
	EnvCallerToken = "XTWIN_CALLER_TOKEN" //nolint:gosec // G101: environment variable name, not a secret
	// EnvMCPTools carries the allowed MCP tool filter into child agent subprocesses.
	EnvMCPTools = "XTWIN_MCP_TOOLS"
	// EnvWorkspace carries the resolved workspace path into child agent subprocesses.
	EnvWorkspace = "XTWIN_WORKSPACE"

	// DefaultCallerTokenTTL is the lifetime of short-lived HMAC-signed caller identity tokens.
	DefaultCallerTokenTTL = time.Hour

	callerTokenPrefix    = "xtc1."
	callerTokenSigDomain = "caller-v1:"
	callerHMACKeyFile    = ".caller-hmac-key"
	defaultWakeupTimeout = 5 * time.Minute
)

var (
	reHighRiskReviewPath = regexp.MustCompile(
		`(?i)(?:^|/)(?:auth|security|secret|credential|rbac|permission|policy_guard|command_guard|` +
			`handoff|outbox|approval|worktree_isolation|deploy|release|rollback|` +
			`migration|migrations/|schema|dockerfile|docker-compose|\.githooks/|\.github/workflows/|daemon/|service/|routes\.json|sync-manifest\.json)` +
			`|\.(?:sql|env)$`,
	)
	reDocsOnlyReviewPath = regexp.MustCompile(`(?i)(?:\.(?:md|txt|rst|adoc)$|(?:^|/)docs/)`)
)

// CallerTokenClaims represents the signed caller identity payload injected into child agent subprocesses.
type CallerTokenClaims struct {
	AgentName string `json:"agent"`
	TaskID    string `json:"task_id,omitempty"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	Nonce     string `json:"nonce"`
}

type callerTokenContextKey struct{}
type callerHMACKeyContextKey struct{}

// WithCallerToken attaches a signed caller identity token to ctx for downstream verification.
func WithCallerToken(ctx context.Context, token string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, callerTokenContextKey{}, trimmed)
}

// CallerTokenFromContext extracts the signed caller identity token attached to ctx, or "".
func CallerTokenFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(callerTokenContextKey{}).(string)
	return strings.TrimSpace(v)
}

// WithCallerHMACKey attaches an explicit HMAC verification key to ctx for review/handoff gates.
func WithCallerHMACKey(ctx context.Context, key []byte) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(key) == 0 {
		return ctx
	}
	cp := append([]byte(nil), key...)
	return context.WithValue(ctx, callerHMACKeyContextKey{}, cp)
}

func callerHMACKeyFromContext(ctx context.Context) []byte {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(callerHMACKeyContextKey{}).([]byte)
	return v
}

var (
	fallbackCallerHMACOnce sync.Once
	fallbackCallerHMACKey  []byte
	callerHMACKeyFileMu    sync.Mutex
)

func processFallbackCallerHMACKey() ([]byte, error) {
	var genErr error
	fallbackCallerHMACOnce.Do(func() {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			genErr = errcode.ErrInternal.WithMsg("failed generating fallback caller HMAC key").Wrap(err)
			return
		}
		fallbackCallerHMACKey = buf
	})
	if genErr != nil {
		return nil, genErr
	}
	if len(fallbackCallerHMACKey) != 32 {
		return nil, errcode.ErrInternal.WithMsg("fallback caller HMAC key unavailable")
	}
	return fallbackCallerHMACKey, nil
}

// ResolveCallerHMACKey returns the 32-byte HMAC signing key for dataDir (persisting
// `<dataDir>/.caller-hmac-key` with 0600 permissions) or a process-wide ephemeral key when dataDir is empty.
func ResolveCallerHMACKey(dataDir string) ([]byte, error) {
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		return processFallbackCallerHMACKey()
	}

	callerHMACKeyFileMu.Lock()
	defer callerHMACKeyFileMu.Unlock()

	if err := os.MkdirAll(trimmed, 0o750); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed creating workspace data directory for caller HMAC key").Wrap(err)
	}
	keyPath := filepath.Join(trimmed, callerHMACKeyFile)
	if raw, ok := readCallerHMACKeyFile(keyPath); ok {
		return raw, nil
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed generating caller HMAC key").Wrap(err)
	}
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- workspace dataDir path
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if raw, ok := readCallerHMACKeyFile(keyPath); ok {
				return raw, nil
			}
		}
		return nil, errcode.ErrInternal.WithMsg("failed persisting caller HMAC key").Wrap(err)
	}
	_, wErr := f.Write(buf)
	cErr := f.Close()
	if wErr != nil {
		return nil, errcode.ErrInternal.WithMsg("failed writing caller HMAC key").Wrap(wErr)
	}
	if cErr != nil {
		return nil, errcode.ErrInternal.WithMsg("failed closing caller HMAC key").Wrap(cErr)
	}
	return buf, nil
}

func readCallerHMACKeyFile(targetPath string) ([]byte, bool) {
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil || lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(targetPath) // #nosec G304 -- Lstat-verified regular file in workspace dataDir
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	return raw, true
}

// NewCallerTokenMinter returns a signer function bound to dataDir's HMAC key for child executor injection.
func NewCallerTokenMinter(dataDir string) func(agentName, taskID string) (string, error) {
	return func(agentName, taskID string) (string, error) {
		key, err := ResolveCallerHMACKey(dataDir)
		if err != nil {
			return "", err
		}
		return MintCallerToken(key, agentName, taskID, DefaultCallerTokenTTL)
	}
}

// MintCallerToken creates a short-lived HMAC-SHA256 signed caller identity token for (agentName, taskID).
func MintCallerToken(key []byte, agentName, taskID string, ttl time.Duration) (string, error) {
	if len(key) == 0 {
		return "", errcode.ErrConfigInvalid.WithMsg("caller HMAC key must not be empty")
	}
	agent := strings.TrimSpace(agentName)
	if agent == "" {
		return "", errcode.ErrParamMissing.WithMsg("caller agent name is required to mint caller token")
	}
	if ttl <= 0 {
		ttl = DefaultCallerTokenTTL
	}
	var nonceBuf [8]byte
	if _, err := rand.Read(nonceBuf[:]); err != nil {
		return "", errcode.ErrInternal.WithMsg("failed generating caller token nonce").Wrap(err)
	}
	now := time.Now().UTC()
	claims := CallerTokenClaims{
		AgentName: agent,
		TaskID:    strings.TrimSpace(taskID),
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(ttl).Unix(),
		Nonce:     hex.EncodeToString(nonceBuf[:]),
	}
	rawJSON, err := json.Marshal(claims)
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(callerTokenSigDomain + payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return callerTokenPrefix + payloadB64 + "." + sigB64, nil
}

// VerifyCallerToken validates an HMAC-SHA256 signed caller identity token against key and now.
func VerifyCallerToken(key []byte, token string, now time.Time) (CallerTokenClaims, error) {
	if len(key) == 0 {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token verification key is not configured")
	}
	trimmed := strings.TrimSpace(token)
	if !strings.HasPrefix(trimmed, callerTokenPrefix) {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token format")
	}
	rest := strings.TrimPrefix(trimmed, callerTokenPrefix)
	payloadB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.ContainsRune(sigB64, '.') {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("malformed caller token")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token signature encoding").Wrap(err)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(callerTokenSigDomain + payloadB64))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, expectedSig) {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token HMAC signature mismatch")
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token payload encoding").Wrap(err)
	}
	var claims CallerTokenClaims
	if err := json.Unmarshal(rawJSON, &claims); err != nil {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("invalid caller token claims").Wrap(err)
	}
	claims.AgentName = strings.TrimSpace(claims.AgentName)
	claims.TaskID = strings.TrimSpace(claims.TaskID)
	if claims.AgentName == "" {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token missing agent identity")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUnix := now.Unix()
	if claims.ExpiresAt <= 0 || nowUnix > claims.ExpiresAt {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token has expired")
	}
	if claims.IssuedAt > nowUnix+60 {
		return CallerTokenClaims{}, errcode.ErrUnauthorized.WithMsg("caller token issued_at is in the future")
	}
	return claims, nil
}

// EnsureDispatchTask guarantees a persisted store.Task binding for an agent dispatch
// regardless of whether isolated worktrees are enabled (Solo or Team mode).
func EnsureDispatchTask(
	ctx context.Context,
	tasks store.TaskStore,
	agentName, title, channel, reqID string,
	meta map[string]string,
) (store.Task, error) {
	if store.IsNil(tasks) {
		return store.Task{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured")
	}
	existingID := ""
	if meta != nil {
		existingID = strings.TrimSpace(meta[sdk.MetaKeyTaskID])
	}
	if existingID != "" {
		task, err := tasks.GetTask(ctx, existingID)
		if err == nil {
			return task, nil
		}
		if !errcode.ErrTaskNotFound.Is(err) {
			return store.Task{}, err
		}
	}
	taskTitle := guard.TruncateRunes(guard.NonEmpty(strings.TrimSpace(title), "Agent dispatch: "+guard.NonEmpty(strings.TrimSpace(agentName), "default")), 96)
	created, err := tasks.CreateTask(
		ctx,
		taskTitle,
		guard.NonEmpty(strings.TrimSpace(agentName), "default"),
		store.TaskStatusInProgress,
		guard.NonEmpty(strings.TrimSpace(channel), "cli"),
		"",
		strings.TrimSpace(reqID),
	)
	if err != nil {
		return store.Task{}, err
	}
	if meta != nil {
		meta[sdk.MetaKeyTaskID] = created.ID
	}
	return created, nil
}

// HandoffDispatchReceipt captures the persistent dispatch record produced by local `task__handoff`.
type HandoffDispatchReceipt struct {
	ReceiptID  string `json:"receipt_id"`
	TaskID     string `json:"task_id"`
	FromAgent  string `json:"from_agent"`
	ToAgent    string `json:"to_agent"`
	Role       string `json:"role"`
	CommitSHA  string `json:"commit_sha,omitempty"`
	Verdict    string `json:"verdict,omitempty"`
	HopCount   int    `json:"hop_count"`
	Summary    string `json:"summary"`
	Channel    string `json:"channel,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	CreatedAt  string `json:"created_at"`
	WakeupMode string `json:"wakeup_mode"`
}

// HandoffWakeupFunc asynchronously wakes the downstream `to_agent` after local `task__handoff`.
type HandoffWakeupFunc func(ctx context.Context, receipt HandoffDispatchReceipt) error

// TaskHandoffToolProvider exposes `task__handoff(task_id, to_agent, summary, commit_sha, role, verdict)`.
type TaskHandoffToolProvider struct {
	tasks              store.TaskStore
	audits             store.AuditStore
	effects            store.EffectStore
	schedules          store.ScheduledActionStore
	maxHops            int
	mu                 sync.RWMutex
	dataDir            string
	hmacKey            []byte
	requireCallerToken bool
	wakeup             HandoffWakeupFunc
	wg                 sync.WaitGroup
}

// NewTaskHandoffToolProvider constructs a concurrency-safe TaskHandoffToolProvider.
func NewTaskHandoffToolProvider(tasks store.TaskStore, audits store.AuditStore, maxHops int) *TaskHandoffToolProvider {
	if store.IsNil(tasks) {
		return nil
	}
	if maxHops <= 0 {
		maxHops = 8
	}
	p := &TaskHandoffToolProvider{
		tasks:   tasks,
		audits:  audits,
		maxHops: maxHops,
	}
	if es, ok := tasks.(store.EffectStore); ok && !store.IsNil(es) {
		p.effects = es
	}
	if ss, ok := tasks.(store.ScheduledActionStore); ok && !store.IsNil(ss) {
		p.schedules = ss
	}
	return p
}

// SetDataDir sets the workspace data directory used to load `<dataDir>/.caller-hmac-key`.
func (p *TaskHandoffToolProvider) SetDataDir(dataDir string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.dataDir = strings.TrimSpace(dataDir)
	p.mu.Unlock()
}

// SetHMACKey overrides the HMAC verification key (primarily for testing).
func (p *TaskHandoffToolProvider) SetHMACKey(key []byte) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if len(key) > 0 {
		p.hmacKey = append([]byte(nil), key...)
	} else {
		p.hmacKey = nil
	}
	p.mu.Unlock()
}

// SetRequireCallerToken configures whether `task__handoff` rejects calls lacking a signed caller token.
func (p *TaskHandoffToolProvider) SetRequireCallerToken(required bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.requireCallerToken = required
	p.mu.Unlock()
}

// SetWakeupFunc configures the asynchronous downstream `to_agent` wakeup handler.
func (p *TaskHandoffToolProvider) SetWakeupFunc(fn HandoffWakeupFunc) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.wakeup = fn
	p.mu.Unlock()
}

// WaitWakeups blocks until all in-flight asynchronous wakeup goroutines finish.
func (p *TaskHandoffToolProvider) WaitWakeups() {
	if p == nil {
		return
	}
	p.wg.Wait()
}

// ListTools returns the `task__handoff` tool definition.
func (p *TaskHandoffToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.tasks == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        guard.ToolServerTask,
			Name:          toolActionHandoff,
			QualifiedName: ToolNameTaskHandoff,
			Description:   "Hand off a task to another agent with loop-bounded hop_count, distinct-reviewer commit SHA, three-state verdict tracking, persistent dispatch receipt, and async downstream wakeup.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "Target task identifier (e.g. T-001).",
					},
					"to_agent": map[string]any{
						"type":        "string",
						"description": "Destination agent name receiving the handoff.",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Concise handoff summary describing changes or review findings.",
					},
					"commit_sha": map[string]any{
						"type":        "string",
						"description": "Git commit SHA implemented or reviewed in this handoff.",
					},
					"role": map[string]any{
						"type":        "string",
						"enum":        []string{handoffRoleImplement, handoffRoleReview},
						"description": "Handoff stage role: 'implement' or 'review'.",
					},
					"verdict": map[string]any{
						"type":        "string",
						"enum":        []string{store.ReviewVerdictApprove, store.ReviewVerdictRequestChanges, store.ReviewVerdictBlocked},
						"description": "Three-state review verdict when role='review': 'APPROVE', 'REQUEST_CHANGES', or 'BLOCKED' (defaults to 'APPROVE').",
					},
					"caller_agent": map[string]any{
						"type":        "string",
						"description": "Optional asserted caller agent name (must match signed caller_token).",
					},
					"caller_token": map[string]any{
						"type":        "string",
						"description": "Optional HMAC-signed caller identity token from XTWIN_CALLER_TOKEN.",
					},
				},
				"required": []string{"task_id", "to_agent", "summary", "role"},
			},
		},
	}, nil
}

type taskHandoffArgs struct {
	TaskID      string `json:"task_id"`
	ToAgent     string `json:"to_agent"`
	Summary     string `json:"summary"`
	CommitSHA   string `json:"commit_sha"`
	Role        string `json:"role"`
	Verdict     string `json:"verdict"`
	CallerAgent string `json:"caller_agent"`
	CallerToken string `json:"caller_token"`
}

// TaskHandoffOutput is the JSON payload returned by the task__handoff built-in tool.
type TaskHandoffOutput struct {
	TaskID          string `json:"task_id"`
	FromAgent       string `json:"from_agent"`
	ToAgent         string `json:"to_agent"`
	Role            string `json:"role"`
	HopCount        int    `json:"hop_count"`
	MaxHops         int    `json:"max_hops"`
	CoderAgent      string `json:"coder_agent,omitempty"`
	ReviewedBy      string `json:"reviewed_by,omitempty"`
	ReviewSHA       string `json:"review_sha,omitempty"`
	Verdict         string `json:"verdict,omitempty"`
	ReviewRecorded  bool   `json:"review_recorded"`
	VerdictRecorded bool   `json:"verdict_recorded"`
	Approved        bool   `json:"approved"`
	ExecutionStatus string `json:"execution_status,omitempty"`
	ReceiptID       string `json:"receipt_id,omitempty"`
	WakeupMode      string `json:"wakeup_mode,omitempty"`
	WakeupActionID  string `json:"wakeup_action_id,omitempty"`
	Summary         string `json:"summary"`
}

func (p *TaskHandoffToolProvider) resolveHMACKey(ctx context.Context) ([]byte, error) {
	if ctxKey := callerHMACKeyFromContext(ctx); len(ctxKey) > 0 {
		return ctxKey, nil
	}
	p.mu.RLock()
	key := append([]byte(nil), p.hmacKey...)
	dataDir := p.dataDir
	p.mu.RUnlock()
	if len(key) > 0 {
		return key, nil
	}
	return ResolveCallerHMACKey(dataDir)
}

func (p *TaskHandoffToolProvider) verifyCallerIdentity(ctx context.Context, taskID, claimedAgent, explicitToken, fallbackAgent string) (string, error) {
	p.mu.RLock()
	requireToken := p.requireCallerToken
	p.mu.RUnlock()

	token := guard.NonEmpty(strings.TrimSpace(explicitToken), CallerTokenFromContext(ctx))
	claimed := strings.TrimSpace(claimedAgent)
	ctxAgent := sdk.AgentNameFromContext(ctx)

	if claimed != "" && token == "" {
		return "", errcode.ErrUnauthorized.WithMsg("caller_agent spoofing rejected: signed caller_token is required when caller_agent is specified")
	}
	if requireToken && token == "" {
		return "", errcode.ErrUnauthorized.WithMsg("task__handoff requires a valid signed caller_token")
	}
	if token != "" {
		key, keyErr := p.resolveHMACKey(ctx)
		if keyErr != nil {
			return "", keyErr
		}
		claims, vErr := VerifyCallerToken(key, token, time.Now().UTC())
		if vErr != nil {
			return "", vErr
		}
		if claims.TaskID != "" && claims.TaskID != taskID {
			return "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("caller_token task_id %q does not match %q", claims.TaskID, taskID))
		}
		if claimed != "" && claimed != claims.AgentName {
			return "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("caller_agent %q does not match signed caller_token identity %q", claimed, claims.AgentName))
		}
		if ctxAgent != "" && ctxAgent != claims.AgentName {
			return "", errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("context agent %q does not match signed caller_token identity %q", ctxAgent, claims.AgentName))
		}
		return claims.AgentName, nil
	}

	return guard.NonEmpty(ctxAgent, fallbackAgent), nil
}

// CallTool executes `task__handoff`, atomically enforcing max_handoff_hops, distinct-agent review,
// three-state review verdict invariants, persistent dispatch receipt recording, and async downstream wakeup.
func (p *TaskHandoffToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.tasks == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured for task__handoff")
	}
	if qualifiedName != ToolNameTaskHandoff {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task handoff tool %q", qualifiedName))
	}

	var args taskHandoffArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__handoff").Wrap(err)
	}
	taskID := strings.TrimSpace(args.TaskID)
	toAgent := strings.TrimSpace(args.ToAgent)
	summary := strings.TrimSpace(args.Summary)
	role := strings.ToLower(strings.TrimSpace(args.Role))
	commitSHA := strings.TrimSpace(args.CommitSHA)

	if taskID == "" || toAgent == "" || summary == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("task_id, to_agent, and summary are required")
	}
	if role != handoffRoleImplement && role != handoffRoleReview {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("role must be 'implement' or 'review'")
	}

	verdict := ""
	if role == handoffRoleReview {
		if strings.TrimSpace(args.Verdict) != "" {
			var vErr error
			verdict, vErr = store.NormalizeReviewVerdict(args.Verdict)
			if vErr != nil {
				return sdk.ToolCallResult{}, vErr
			}
		} else {
			verdict = store.ReviewVerdictApprove
		}
	}

	before, err := p.tasks.GetTask(ctx, taskID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	currentAgent, authErr := p.verifyCallerIdentity(ctx, taskID, args.CallerAgent, args.CallerToken, before.AgentName)
	if authErr != nil {
		if !store.IsNil(p.audits) {
			_ = p.audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     guard.NonEmpty(guard.NonEmpty(strings.TrimSpace(args.CallerAgent), sdk.AgentNameFromContext(ctx)), "agent"),
				Action:    "task.handoff",
				Target:    taskID,
				Status:    "unauthorized",
				Summary:   logger.RedactSecrets(authErr.Error()),
			})
		}
		return sdk.ToolCallResult{}, authErr
	}

	updated, err := p.tasks.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     taskID,
		ActorAgent: currentAgent,
		ToAgent:    toAgent,
		Role:       role,
		CommitSHA:  commitSHA,
		Verdict:    verdict,
		Summary:    summary,
		MaxHops:    p.maxHops,
	})
	if err != nil {
		if !store.IsNil(p.audits) {
			_ = p.audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     guard.NonEmpty(currentAgent, "agent"),
				Action:    "task.handoff",
				Target:    taskID,
				Status:    "blocked",
				Summary:   logger.RedactSecrets(err.Error()),
			})
		}
		return sdk.ToolCallResult{}, err
	}

	reviewRecorded := role == handoffRoleReview &&
		updated.ReviewedBy != "" &&
		updated.ReviewSHA != "" &&
		updated.ReviewVerdict != "" &&
		updated.ReviewedBy == currentAgent &&
		updated.ReviewedBy != updated.CoderAgent
	outVerdict := ""
	approved := false
	execStatus := ExecStatusComplete
	if role == handoffRoleReview {
		if reviewRecorded {
			outVerdict = updated.ReviewVerdict
			approved = updated.ReviewVerdict == store.ReviewVerdictApprove
		} else {
			execStatus = ExecStatusRejected
		}
	}

	receipt, receiptID, wakeupActionID := p.recordReceiptAndWakeup(ctx, updated, currentAgent, toAgent, role, commitSHA, outVerdict, summary)

	if !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     guard.NonEmpty(currentAgent, "agent"),
			Action:    "task.handoff",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   logger.RedactSecrets(fmt.Sprintf("role=%s from=%s to=%s hop=%d/%d sha=%s verdict=%s receipt=%s wakeup=%s: %s", role, currentAgent, toAgent, updated.HopCount, p.maxHops, commitSHA, outVerdict, receiptID, receipt.WakeupMode, summary)),
		})
	}

	raw, err := json.Marshal(TaskHandoffOutput{
		TaskID:          updated.ID,
		FromAgent:       currentAgent,
		ToAgent:         updated.AgentName,
		Role:            role,
		HopCount:        updated.HopCount,
		MaxHops:         p.maxHops,
		CoderAgent:      updated.CoderAgent,
		ReviewedBy:      updated.ReviewedBy,
		ReviewSHA:       updated.ReviewSHA,
		Verdict:         outVerdict,
		ReviewRecorded:  reviewRecorded,
		VerdictRecorded: reviewRecorded,
		Approved:        approved,
		ExecutionStatus: execStatus,
		ReceiptID:       receiptID,
		WakeupMode:      receipt.WakeupMode,
		WakeupActionID:  wakeupActionID,
		Summary:         summary,
	})
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

func (p *TaskHandoffToolProvider) recordReceiptAndWakeup(
	ctx context.Context,
	updated store.Task,
	fromAgent, toAgent, role, commitSHA, verdict, summary string,
) (HandoffDispatchReceipt, string, string) {
	p.mu.RLock()
	wakeupFn := p.wakeup
	p.mu.RUnlock()

	now := time.Now().UTC()
	wakeupMode := "scheduled"
	if wakeupFn != nil {
		wakeupMode = "async"
	} else if p.schedules == nil {
		wakeupMode = "none"
	}

	receipt := HandoffDispatchReceipt{
		TaskID:     updated.ID,
		FromAgent:  fromAgent,
		ToAgent:    updated.AgentName,
		Role:       role,
		CommitSHA:  commitSHA,
		Verdict:    verdict,
		HopCount:   updated.HopCount,
		Summary:    summary,
		Channel:    updated.Channel,
		RequestID:  logger.RequestIDFromContext(ctx),
		CreatedAt:  now.Format(time.RFC3339),
		WakeupMode: wakeupMode,
	}

	receiptID := fmt.Sprintf("HO-%s-%d", updated.ID, updated.HopCount)
	receipt.ReceiptID = receiptID
	receiptBytes, _ := json.Marshal(receipt)

	if p.effects != nil {
		idemKey := fmt.Sprintf("handoff:%s:hop:%d:%s", updated.ID, updated.HopCount, toAgent)
		if eff, _, resErr := p.effects.ReserveEffect(ctx, "task.handoff_dispatch", idemKey, string(receiptBytes), 1, false); resErr == nil {
			receiptID = eff.ID
			receipt.ReceiptID = receiptID
			receiptBytes, _ = json.Marshal(receipt)
			_, _ = p.effects.FinalizeEffect(ctx, eff.ID, store.EffectStatusSucceeded, string(receiptBytes))
		}
	}

	var wakeupActionID string
	if wakeupFn != nil {
		wakeCtx := context.WithoutCancel(ctx)
		rCopy := receipt
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			runCtx, cancel := context.WithTimeout(wakeCtx, defaultWakeupTimeout)
			defer cancel()
			if wErr := wakeupFn(runCtx, rCopy); wErr != nil {
				logger.Warn(runCtx, "async task handoff wakeup failed",
					zap.String("task_id", updated.ID),
					zap.String("to_agent", updated.AgentName),
					zap.String("error", logger.RedactSecrets(wErr.Error())),
				)
				if !store.IsNil(p.audits) {
					_ = p.audits.RecordAudit(runCtx, store.AuditEntry{
						RequestID: logger.RequestIDFromContext(runCtx),
						Actor:     guard.NonEmpty(fromAgent, "handoff"),
						Action:    "task.handoff_wakeup",
						Target:    updated.ID,
						Status:    "error",
						Summary:   logger.RedactSecrets(wErr.Error()),
					})
				}
			}
		}()
	} else if p.schedules != nil {
		prompt := fmt.Sprintf("Handoff from %s for task %s (role=%s): %s", guard.NonEmpty(fromAgent, "agent"), updated.ID, role, summary)
		if created, sErr := p.schedules.CreateScheduledAction(ctx, store.ScheduledAction{
			Kind:        "task_handoff_wakeup",
			TargetAgent: updated.AgentName,
			Channel:     updated.Channel,
			Prompt:      prompt,
			PayloadJSON: string(receiptBytes),
			RunAt:       now.Format(time.RFC3339),
			CreatedBy:   guard.NonEmpty(fromAgent, "handoff"),
		}); sErr == nil {
			wakeupActionID = created.ID
		}
	}

	return receipt, receiptID, wakeupActionID
}

// Health reports healthy status for the in-process task handoff tool provider.
func (p *TaskHandoffToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close waits for active asynchronous handoff wakeups to finish.
func (p *TaskHandoffToolProvider) Close() error {
	p.WaitWakeups()
	return nil
}

// ReviewVerdictOutcome captures the persisted terminal business result of recording a three-state review verdict.
type ReviewVerdictOutcome struct {
	Task            store.Task `json:"task"`
	Verdict         string     `json:"verdict"`
	VerdictRecorded bool       `json:"verdict_recorded"`
	Approved        bool       `json:"approved"`
	ExecutionStatus string     `json:"execution_status"`
}

// RecordReviewVerdictWithOutbox persists a three-state review verdict through the Outbox EffectRunner.
// Recording APPROVE, REQUEST_CHANGES, or BLOCKED is treated as an effective business terminal state
// (Outbox succeeded with VerdictRecorded=true), while deterministic validation/self-review rejections
// finalize as Outbox dropped — never Outbox unknown.
func RecordReviewVerdictWithOutbox(
	ctx context.Context,
	outbox *EffectRunner,
	tasks store.TaskStore,
	idempotencyKey string,
	req store.TaskHandoffRequest,
) (ReviewVerdictOutcome, EffectOutcome, error) {
	if outbox == nil || store.IsNil(tasks) {
		return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrConfigInvalid.WithMsg("outbox and task store are required to record review verdict")
	}
	req.Role = handoffRoleReview
	if strings.TrimSpace(req.TaskID) == "" || strings.TrimSpace(req.ToAgent) == "" {
		return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrParamMissing.WithMsg("task_id and to_agent are required")
	}
	if tok := CallerTokenFromContext(ctx); tok != "" {
		key := callerHMACKeyFromContext(ctx)
		if len(key) == 0 {
			var kErr error
			key, kErr = ResolveCallerHMACKey("")
			if kErr != nil {
				return ReviewVerdictOutcome{}, EffectOutcome{}, kErr
			}
		}
		claims, vErr := VerifyCallerToken(key, tok, time.Now().UTC())
		if vErr != nil {
			return ReviewVerdictOutcome{}, EffectOutcome{}, vErr
		}
		if claims.TaskID != "" && claims.TaskID != strings.TrimSpace(req.TaskID) {
			return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrUnauthorized.WithMsg("caller_token task_id mismatch")
		}
		if actor := strings.TrimSpace(req.ActorAgent); actor != "" && actor != claims.AgentName {
			return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrUnauthorized.WithMsg("actor_agent does not match signed caller_token")
		}
		if strings.TrimSpace(req.ActorAgent) == "" {
			req.ActorAgent = claims.AgentName
		}
	}
	verdict, vErr := store.NormalizeReviewVerdict(req.Verdict)
	if vErr != nil {
		return ReviewVerdictOutcome{}, EffectOutcome{}, vErr
	}
	req.Verdict = verdict

	var outcome ReviewVerdictOutcome
	effOut, err := outbox.Run(ctx, "task.review_verdict", idempotencyKey, map[string]string{
		"task_id":    strings.TrimSpace(req.TaskID),
		"commit_sha": strings.TrimSpace(req.CommitSHA),
		"verdict":    verdict,
	}, func(runCtx context.Context) (string, error) {
		updated, hErr := tasks.HandoffTask(runCtx, req)
		if hErr != nil {
			if errcode.ErrTaskNotFound.Is(hErr) || errcode.ErrGateBlocked.Is(hErr) {
				return "", errcode.ErrEffectRejected.WithMsg(hErr.Error()).Wrap(hErr)
			}
			return "", hErr
		}
		actor := strings.TrimSpace(req.ActorAgent)
		if updated.ReviewedBy == "" || updated.ReviewSHA == "" || updated.ReviewVerdict == "" ||
			(actor != "" && updated.ReviewedBy != actor) || updated.ReviewedBy == updated.CoderAgent {
			return "", errcode.ErrGateBlocked.
				WithMsg(fmt.Sprintf("task %s review verdict %s was not recorded (distinct reviewer and commit_sha required)", updated.ID, verdict)).
				Wrap(errcode.ErrEffectRejected)
		}
		outcome = ReviewVerdictOutcome{
			Task:            updated,
			Verdict:         updated.ReviewVerdict,
			VerdictRecorded: true,
			Approved:        updated.ReviewVerdict == store.ReviewVerdictApprove,
			ExecutionStatus: ExecStatusComplete,
		}
		raw, mErr := json.Marshal(outcome)
		if mErr != nil {
			return "", errcode.ErrInternal.Wrap(mErr)
		}
		return string(raw), nil
	})
	if err != nil {
		return ReviewVerdictOutcome{}, effOut, err
	}
	if effOut.Cached && effOut.ResultJSON != "" {
		if uErr := json.Unmarshal([]byte(effOut.ResultJSON), &outcome); uErr != nil {
			return ReviewVerdictOutcome{}, effOut, errcode.ErrStoreCorrupt.WithMsg("cached review verdict result is corrupt").Wrap(uErr)
		}
	}
	return outcome, effOut, nil
}

// VerifyTaskReviewGate verifies that task has an explicit APPROVE verdict recorded by an agent
// distinct from coder_agent at the exact currentHeadSHA before allowing push, PR creation, or merge.
// All rejections wrap errcode.ErrEffectRejected inside errcode.ErrGateBlocked so Outbox callers never mark effects unknown.
func VerifyTaskReviewGate(task store.Task, currentHeadSHA string) error {
	head := strings.TrimSpace(currentHeadSHA)
	if head == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review gate requires a non-empty current HEAD commit SHA", task.ID)).
			WithHint("pass --head-sha <commit> or run inside the task's Git repository").
			Wrap(errcode.ErrEffectRejected)
	}
	reviewer := strings.TrimSpace(task.ReviewedBy)
	coder := strings.TrimSpace(task.CoderAgent)
	if reviewer == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s requires review by a distinct agent before PR/merge", task.ID)).
			WithHint("hand off task via task__handoff(..., role='review', verdict='APPROVE') from a separate reviewer agent").
			Wrap(errcode.ErrEffectRejected)
	}
	if reviewer == coder {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s reviewer %q must be distinct from coder_agent %q", task.ID, reviewer, coder)).
			WithHint("assign an independent reviewer agent distinct from coder_agent").
			Wrap(errcode.ErrEffectRejected)
	}
	if strings.TrimSpace(task.ReviewSHA) != head {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review_sha %q does not match current HEAD %q", task.ID, task.ReviewSHA, head)).
			WithHint("re-run reviewer handoff against the latest HEAD commit SHA").
			Wrap(errcode.ErrEffectRejected)
	}
	verdict := strings.ToUpper(strings.TrimSpace(task.ReviewVerdict))
	if verdict != store.ReviewVerdictApprove {
		if verdict == store.ReviewVerdictRequestChanges || verdict == store.ReviewVerdictBlocked {
			return errcode.ErrGateBlocked.
				WithMsg(fmt.Sprintf("task %s review verdict is %s; only APPROVE permits push/PR", task.ID, verdict)).
				WithHint("address review findings and obtain an APPROVE verdict on the latest HEAD commit SHA").
				Wrap(errcode.ErrEffectRejected)
		}
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review verdict %q is not APPROVE", task.ID, task.ReviewVerdict)).
			WithHint("record an explicit APPROVE review verdict via task__handoff(..., role='review', verdict='APPROVE')").
			Wrap(errcode.ErrEffectRejected)
	}
	return nil
}

// ReviewRiskAssessment summarizes changed-file path-based review risk grading (`low | high | xhigh`).
type ReviewRiskAssessment struct {
	RiskTier        string   `json:"risk_tier"`
	ReasoningEffort string   `json:"reasoning_effort"`
	MatchedHighRisk []string `json:"matched_high_risk,omitempty"`
	Files           []string `json:"files,omitempty"`
}

// ClassifyReviewRiskTier grades changed file paths into `low`, `high`, or `xhigh` review risk tiers.
func ClassifyReviewRiskTier(paths []string) ReviewRiskAssessment {
	clean := make([]string, 0, len(paths))
	matchedHigh := make([]string, 0)
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		clean = append(clean, p)
		if reHighRiskReviewPath.MatchString(p) {
			matchedHigh = append(matchedHigh, p)
		}
	}
	if len(matchedHigh) > 0 {
		return ReviewRiskAssessment{
			RiskTier:        ReviewRiskXHigh,
			ReasoningEffort: ReviewRiskXHigh,
			MatchedHighRisk: matchedHigh,
			Files:           clean,
		}
	}
	if len(clean) > 0 && allPathsMatch(clean, reDocsOnlyReviewPath) {
		return ReviewRiskAssessment{
			RiskTier:        ReviewRiskLow,
			ReasoningEffort: "medium",
			Files:           clean,
		}
	}
	return ReviewRiskAssessment{
		RiskTier:        ReviewRiskHigh,
		ReasoningEffort: ReviewRiskHigh,
		Files:           clean,
	}
}

func allPathsMatch(paths []string, re *regexp.Regexp) bool {
	for _, p := range paths {
		if !re.MatchString(p) {
			return false
		}
	}
	return true
}

// BareGitDiffReview holds the output of a zero-checkout bare-Git `git log` / `git show <base>..<sha>` review.
type BareGitDiffReview struct {
	RepoPath     string               `json:"repo_path"`
	BaseRef      string               `json:"base_ref"`
	HeadRef      string               `json:"head_ref"`
	Commits      []string             `json:"commits"`
	ChangedFiles []string             `json:"changed_files"`
	DiffPatch    string               `json:"diff_patch"`
	Truncated    bool                 `json:"truncated,omitempty"`
	Risk         ReviewRiskAssessment `json:"risk"`
}

// InspectBareGitDiffReview runs zero-checkout `git log`, `git diff --name-only`, and `git show <base>..<sha>`
// against repoPath (bare or normal repository) without checking out any branch or mutating working-tree files.
func InspectBareGitDiffReview(ctx context.Context, repoPath, baseRef, headRef string, maxPatchBytes int) (BareGitDiffReview, error) {
	trimmedRepo := strings.TrimSpace(repoPath)
	if trimmedRepo == "" {
		return BareGitDiffReview{}, errcode.ErrParamMissing.WithMsg("repository path is required")
	}
	base, err := validateGitReviewRef(baseRef, "base_ref")
	if err != nil {
		return BareGitDiffReview{}, err
	}
	head, err := validateGitReviewRef(headRef, "head_ref")
	if err != nil {
		return BareGitDiffReview{}, err
	}
	absRepo, err := filepath.Abs(trimmedRepo)
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrParamInvalid.WithMsg("failed resolving repository path").Wrap(err)
	}
	absRepo = filepath.Clean(absRepo)

	if err := gitutil.ScanDangerousRepoConfig(absRepo); err != nil {
		return BareGitDiffReview{}, err
	}
	if err := scanBareRepoConfigIfPresent(absRepo); err != nil {
		return BareGitDiffReview{}, err
	}

	if maxPatchBytes <= 0 {
		maxPatchBytes = defaultBareGitMaxPatchBytes
	}
	cleanEnv := gitutil.CleanGitEnv(os.Environ())
	revRange := base + ".." + head

	logOut, err := runReviewGit(ctx, cleanEnv, absRepo, "log", "--oneline", "--no-decorate", revRange, "--")
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git log failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(logOut))))).
			Wrap(err)
	}
	filesOut, err := runReviewGit(ctx, cleanEnv, absRepo, "diff", "--name-only", revRange, "--")
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git diff --name-only failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(filesOut))))).
			Wrap(err)
	}
	showOut, err := runReviewGit(ctx, cleanEnv, absRepo, "show", "--no-color", revRange)
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git show failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(showOut))))).
			Wrap(err)
	}

	commits := splitNonEmptyLines(string(logOut))
	changedFiles := splitNonEmptyLines(string(filesOut))
	patch := string(showOut)
	truncated := false
	if len(patch) > maxPatchBytes {
		patch = patch[:maxPatchBytes]
		truncated = true
	}

	return BareGitDiffReview{
		RepoPath:     absRepo,
		BaseRef:      base,
		HeadRef:      head,
		Commits:      commits,
		ChangedFiles: changedFiles,
		DiffPatch:    patch,
		Truncated:    truncated,
		Risk:         ClassifyReviewRiskTier(changedFiles),
	}, nil
}

func validateGitReviewRef(raw, field string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errcode.ErrParamMissing.WithMsg(fmt.Sprintf("%s is required", field))
	}
	if strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git ref for %s: %q", field, raw))
	}
	return ref, nil
}

func scanBareRepoConfigIfPresent(absRepo string) error {
	if _, err := os.Lstat(filepath.Join(absRepo, ".git")); err == nil {
		return nil
	}
	cfgPath := filepath.Join(absRepo, "config")
	fi, err := os.Lstat(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errcode.ErrSecurityHighRisk.WithMsg("failed inspecting bare repository config").Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("bare repository config must be a regular non-symlink file")
	}
	raw, readErr := os.ReadFile(cfgPath) // #nosec G304 -- Lstat-verified local repository config file
	if readErr != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("failed reading bare repository config").Wrap(readErr)
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
			continue
		}
		key, val, hasEq := strings.Cut(trimmed, "=")
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.ToLower(strings.TrimSpace(val))
		switch k {
		case "fsmonitor":
			if !hasEq || (v != "" && v != "false" && v != "0" && v != "no" && v != "off") {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous bare repository config directive rejected: core.fsmonitor")
			}
		case "sshcommand", "askpass", "editor", "pager", "extraheader":
			if !hasEq || v != "" {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("dangerous bare repository config directive rejected: %s", k))
			}
		case "allow":
			if !hasEq || v == "always" {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous bare repository config directive rejected: protocol.ext.allow=always")
			}
		}
	}
	return nil
}

func runReviewGit(ctx context.Context, cleanEnv []string, absRepo string, args ...string) ([]byte, error) {
	release, err := sdk.AcquireSubprocess(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	fullArgs := append([]string{"-C", absRepo}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...) // #nosec G204 -- validated local repository and safe ref range arguments
	cmd.Env = cleanEnv
	return cmd.CombinedOutput()
}

func splitNonEmptyLines(raw string) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
