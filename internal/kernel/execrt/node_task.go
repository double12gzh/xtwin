package execrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/node"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// NodeTaskSessionExecutor identifies AgentSession rows tracking detached node-hosted tasks.
	NodeTaskSessionExecutor = "node_task"

	nodeTaskSessionKeyPrefix   = "node_task:"
	defaultNodeAttachWaitMS    = 1000
	defaultNodeAttachMaxChunks = 256
	defaultNodeFinalizeTimeout = 5 * time.Second
	defaultNodeSessionsLimit   = 500
	nodeTaskStatusDone         = "done"
	nodeTaskStatusFailed       = "failed"
	nodeTaskStatusInProgress   = "in_progress"
)

// ErrNodeTaskDetached indicates the client disconnected or ctx was canceled while the
// node-hosted task remains running in the background for later re-attachment.
var ErrNodeTaskDetached = errors.New("node task detached while still running")

// NodeTaskBinding captures the durable correlation state needed to re-attach a detached
// node task across client or `xtwin serve` restarts using existing AgentSession fields.
type NodeTaskBinding struct {
	NodeName  string `json:"node_name"`
	Handle    string `json:"handle"`
	TaskID    string `json:"task_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Actor     string `json:"actor,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
	Executor  string `json:"executor,omitempty"`
	Model     string `json:"model,omitempty"`
	Channel   string `json:"channel,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	AfterSeq  int64  `json:"after_seq,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
}

// SessionKey returns the deterministic AgentSession primary key for this binding.
func (b NodeTaskBinding) SessionKey() string {
	return nodeTaskSessionKeyPrefix + strings.TrimSpace(b.NodeName) + ":" + strings.TrimSpace(b.Handle)
}

// NodeTaskStartRequest describes a detached task launch and attach lifecycle.
type NodeTaskStartRequest struct {
	NodeName  string
	TaskID    string
	RequestID string
	Actor     string
	AgentName string
	Executor  string
	Model     string
	Channel   string
	ThreadID  string
	Title     string
	Params    node.TaskStartParams
	OnChunk   func(node.TaskOutputChunk)
}

// NodeTaskOutcome holds the drained output, completion status, and token usage of a hosted task.
type NodeTaskOutcome struct {
	NodeName     string            `json:"node_name"`
	Handle       string            `json:"handle"`
	TaskID       string            `json:"task_id,omitempty"`
	RequestID    string            `json:"request_id,omitempty"`
	Actor        string            `json:"actor,omitempty"`
	AgentName    string            `json:"agent_name,omitempty"`
	Executor     string            `json:"executor,omitempty"`
	Model        string            `json:"model,omitempty"`
	Channel      string            `json:"channel,omitempty"`
	ThreadID     string            `json:"thread_id,omitempty"`
	Status       string            `json:"status"`
	ExitCode     int               `json:"exit_code"`
	Error        string            `json:"error,omitempty"`
	Stdout       string            `json:"stdout,omitempty"`
	Stderr       string            `json:"stderr,omitempty"`
	Output       string            `json:"output,omitempty"`
	NextSeq      int64             `json:"next_seq"`
	Truncated    bool              `json:"truncated,omitempty"`
	DroppedBytes int64             `json:"dropped_bytes,omitempty"`
	DurationMS   int64             `json:"duration_ms,omitempty"`
	Usage        *sdk.UsageMetrics `json:"usage,omitempty"`
	Reattached   bool              `json:"reattached,omitempty"`
}

// NodeTaskManagerOptions configures NodeTaskManager for starting, persisting,
// re-attaching, and finalizing node-hosted tasks.
type NodeTaskManagerOptions struct {
	Nodes         map[string]config.RemoteNodeConfig
	Sessions      store.SessionStore
	Tasks         store.TaskStore
	Usage         store.UsageStore
	Audit         store.AuditStore
	Budget        config.BudgetConfig
	AttachWaitMS  int
	ClientFactory func(name string, cfg config.RemoteNodeConfig) (*node.Client, error)
}

// NodeTaskManager manages detached `internal/node` task lifecycles and post-restart
// re-attachment so `xtwin serve` restarts never lose running local-socket tasks or usage logs.
type NodeTaskManager struct {
	nodes         map[string]config.RemoteNodeConfig
	sessions      store.SessionStore
	tasks         store.TaskStore
	usage         store.UsageStore
	audit         store.AuditStore
	budget        config.BudgetConfig
	attachWaitMS  int
	clientFactory func(name string, cfg config.RemoteNodeConfig) (*node.Client, error)

	mu      sync.Mutex
	clients map[string]*node.Client
}

// NewNodeTaskManager constructs a NodeTaskManager with the given node configs and store interfaces.
func NewNodeTaskManager(opts NodeTaskManagerOptions) *NodeTaskManager {
	nodes := make(map[string]config.RemoteNodeConfig, len(opts.Nodes))
	for k, v := range opts.Nodes {
		if clean := strings.TrimSpace(k); clean != "" {
			nodes[clean] = v
		}
	}
	waitMS := opts.AttachWaitMS
	if waitMS <= 0 {
		waitMS = defaultNodeAttachWaitMS
	}
	factory := opts.ClientFactory
	if factory == nil {
		factory = node.NewClient
	}
	return &NodeTaskManager{
		nodes:         nodes,
		sessions:      opts.Sessions,
		tasks:         opts.Tasks,
		usage:         opts.Usage,
		audit:         opts.Audit,
		budget:        opts.Budget,
		attachWaitMS:  waitMS,
		clientFactory: factory,
		clients:       make(map[string]*node.Client, len(nodes)),
	}
}

// Close closes all active node RPC client connections without terminating detached tasks on the host.
func (m *NodeTaskManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for name, cli := range m.clients {
		if err := cli.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(m.clients, name)
	}
	return firstErr
}

func (m *NodeTaskManager) clientFor(nodeName string) (*node.Client, error) {
	if m == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("node task manager is nil")
	}
	name := strings.TrimSpace(nodeName)
	if name == "" {
		return nil, errcode.ErrParamMissing.WithMsg("node_name is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cli, ok := m.clients[name]; ok && cli != nil {
		return cli, nil
	}
	cfg, ok := m.nodes[name]
	if !ok {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("unknown remote node %q", name))
	}
	cli, err := m.clientFactory(name, cfg)
	if err != nil {
		return nil, err
	}
	m.clients[name] = cli
	return cli, nil
}

// StartAndAttach launches a detached task on req.NodeName, persists the re-attach binding,
// and streams buffered output until completion or client disconnect.
func (m *NodeTaskManager) StartAndAttach(ctx context.Context, req NodeTaskStartRequest) (NodeTaskOutcome, error) {
	cli, err := m.clientFor(req.NodeName)
	if err != nil {
		return NodeTaskOutcome{}, err
	}

	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		reqID = logger.RequestIDFromContext(ctx)
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" && m.tasks != nil && strings.TrimSpace(req.Title) != "" {
		created, cErr := m.tasks.CreateTask(
			ctx,
			guard.TruncateRunes(strings.TrimSpace(req.Title), 96),
			guard.NonEmpty(strings.TrimSpace(req.AgentName), "assistant"),
			nodeTaskStatusInProgress,
			guard.NonEmpty(strings.TrimSpace(req.Channel), "cli"),
			"",
			reqID,
		)
		if cErr != nil {
			return NodeTaskOutcome{}, cErr
		}
		taskID = created.ID
	} else if taskID != "" && m.tasks != nil {
		_, _ = m.tasks.UpdateTask(ctx, taskID, store.TaskPatch{Status: nodeTaskStatusInProgress})
	}

	startRes, err := cli.TaskStart(ctx, req.Params)
	if err != nil {
		return NodeTaskOutcome{}, err
	}

	binding := NodeTaskBinding{
		NodeName:  strings.TrimSpace(req.NodeName),
		Handle:    startRes.Handle,
		TaskID:    taskID,
		RequestID: reqID,
		Actor:     strings.TrimSpace(req.Actor),
		AgentName: strings.TrimSpace(req.AgentName),
		Executor:  guard.NonEmpty(strings.TrimSpace(req.Executor), NodeTaskSessionExecutor),
		Model:     strings.TrimSpace(req.Model),
		Channel:   strings.TrimSpace(req.Channel),
		ThreadID:  strings.TrimSpace(req.ThreadID),
		CWD:       guard.NonEmpty(startRes.CWD, req.Params.CWD),
		StartedAt: startRes.StartedAt,
	}

	if err := m.persistBinding(ctx, binding); err != nil {
		return NodeTaskOutcome{}, err
	}

	return m.attachUntilDone(ctx, cli, binding, false, req.OnChunk)
}

// AttachTask re-attaches to an existing detached task binding, drains buffered output,
// and finalizes task status + usage_logs upon completion.
func (m *NodeTaskManager) AttachTask(ctx context.Context, binding NodeTaskBinding, onChunk func(node.TaskOutputChunk)) (NodeTaskOutcome, error) {
	cli, err := m.clientFor(binding.NodeName)
	if err != nil {
		return NodeTaskOutcome{}, err
	}
	return m.attachUntilDone(ctx, cli, binding, true, onChunk)
}

// ListPendingBindings returns all active detached node task bindings persisted in SessionStore.
func (m *NodeTaskManager) ListPendingBindings(ctx context.Context) ([]NodeTaskBinding, error) {
	if m == nil || m.sessions == nil || len(m.nodes) == 0 {
		return nil, nil
	}
	rows, err := m.sessions.ListSessions(ctx, defaultNodeSessionsLimit)
	if err != nil {
		return nil, err
	}
	out := make([]NodeTaskBinding, 0, len(rows))
	for _, row := range rows {
		if row.Executor != NodeTaskSessionExecutor || !strings.HasPrefix(row.SessionKey, nodeTaskSessionKeyPrefix) {
			continue
		}
		var b NodeTaskBinding
		if jErr := json.Unmarshal([]byte(row.SessionID), &b); jErr != nil {
			logger.Warn(ctx, "ignoring malformed persisted node task binding",
				zap.String("session_key", row.SessionKey),
				zap.Error(jErr),
			)
			continue
		}
		if strings.TrimSpace(b.NodeName) == "" || strings.TrimSpace(b.Handle) == "" {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

// ReattachPending scans persisted detached node task bindings and re-attaches each active task
// concurrently until completion or ctx cancellation.
func (m *NodeTaskManager) ReattachPending(
	ctx context.Context,
	onChunk func(NodeTaskBinding, node.TaskOutputChunk),
	onComplete func(NodeTaskOutcome),
) ([]NodeTaskOutcome, error) {
	bindings, err := m.ListPendingBindings(ctx)
	if err != nil || len(bindings) == 0 {
		return nil, err
	}

	var (
		mu       sync.Mutex
		outcomes = make([]NodeTaskOutcome, 0, len(bindings))
		firstErr error
		wg       sync.WaitGroup
	)
	for _, b := range bindings {
		wg.Add(1)
		go func(binding NodeTaskBinding) {
			defer wg.Done()
			var chunkCB func(node.TaskOutputChunk)
			if onChunk != nil {
				chunkCB = func(ch node.TaskOutputChunk) {
					onChunk(binding, ch)
				}
			}
			out, attachErr := m.AttachTask(ctx, binding, chunkCB)
			mu.Lock()
			if attachErr != nil {
				if firstErr == nil {
					firstErr = attachErr
				}
			} else {
				outcomes = append(outcomes, out)
			}
			mu.Unlock()
			if attachErr == nil && onComplete != nil {
				onComplete(out)
			}
		}(b)
	}
	wg.Wait()
	return outcomes, firstErr
}

func (m *NodeTaskManager) persistBinding(ctx context.Context, binding NodeTaskBinding) error {
	if m.sessions == nil {
		return nil
	}
	raw, err := json.Marshal(binding)
	if err != nil {
		return errcode.ErrInternal.WithMsg("failed encoding node task binding").Wrap(err)
	}
	return m.sessions.UpsertSession(ctx, store.AgentSession{
		SessionKey:       binding.SessionKey(),
		Executor:         NodeTaskSessionExecutor,
		AgentName:        binding.AgentName,
		SessionID:        string(raw),
		CWD:              binding.CWD,
		InstructionsHash: binding.TaskID,
	})
}

func (m *NodeTaskManager) deleteBinding(ctx context.Context, binding NodeTaskBinding) {
	if m.sessions == nil {
		return
	}
	if err := m.sessions.DeleteSession(ctx, binding.SessionKey()); err != nil {
		logger.Warn(ctx, "failed deleting completed node task binding",
			zap.String("session_key", binding.SessionKey()),
			zap.Error(err),
		)
	}
}

func (m *NodeTaskManager) attachUntilDone(
	ctx context.Context,
	cli *node.Client,
	binding NodeTaskBinding,
	reattached bool,
	onChunk func(node.TaskOutputChunk),
) (NodeTaskOutcome, error) {
	afterSeq := binding.AfterSeq
	var (
		stdoutBuf    strings.Builder
		stderrBuf    strings.Builder
		combinedBuf  strings.Builder
		truncated    bool
		droppedBytes int64
	)

	for {
		if ctx.Err() != nil {
			return NodeTaskOutcome{}, fmt.Errorf("%w: %w", ErrNodeTaskDetached, ctx.Err())
		}
		res, err := cli.TaskAttach(ctx, node.TaskAttachParams{
			Handle:    binding.Handle,
			AfterSeq:  afterSeq,
			WaitMS:    m.attachWaitMS,
			MaxChunks: defaultNodeAttachMaxChunks,
		})
		if err != nil {
			if errors.Is(err, errcode.ErrTaskNotFound) {
				m.handleLostTask(ctx, binding, err)
				return NodeTaskOutcome{}, err
			}
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
				return NodeTaskOutcome{}, fmt.Errorf("%w: %w", ErrNodeTaskDetached, err)
			}
			return NodeTaskOutcome{}, err
		}

		if res.Truncated {
			truncated = true
		}
		if res.DroppedBytes > droppedBytes {
			droppedBytes = res.DroppedBytes
		}
		for _, ch := range res.Chunks {
			combinedBuf.WriteString(ch.Data)
			if ch.Stream == "stderr" {
				stderrBuf.WriteString(ch.Data)
			} else {
				stdoutBuf.WriteString(ch.Data)
			}
			if onChunk != nil {
				onChunk(ch)
			}
		}
		if res.NextSeq > afterSeq {
			afterSeq = res.NextSeq
		}

		if res.Completed && len(res.Chunks) < defaultNodeAttachMaxChunks {
			model := strings.TrimSpace(res.Model)
			if model == "" {
				model = binding.Model
			}
			outcome := NodeTaskOutcome{
				NodeName:     binding.NodeName,
				Handle:       binding.Handle,
				TaskID:       binding.TaskID,
				RequestID:    binding.RequestID,
				Actor:        binding.Actor,
				AgentName:    binding.AgentName,
				Executor:     guard.NonEmpty(binding.Executor, NodeTaskSessionExecutor),
				Model:        model,
				Channel:      binding.Channel,
				ThreadID:     binding.ThreadID,
				Status:       res.Status,
				ExitCode:     res.ExitCode,
				Error:        res.Error,
				Stdout:       stdoutBuf.String(),
				Stderr:       stderrBuf.String(),
				Output:       combinedBuf.String(),
				NextSeq:      afterSeq,
				Truncated:    truncated,
				DroppedBytes: droppedBytes,
				DurationMS:   res.DurationMS,
				Usage:        res.Usage,
				Reattached:   reattached,
			}
			m.finalizeCompletedTask(ctx, binding, outcome)
			return outcome, nil
		}
	}
}

func (m *NodeTaskManager) handleLostTask(ctx context.Context, binding NodeTaskBinding, cause error) {
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultNodeFinalizeTimeout)
	defer cancel()

	if m.tasks != nil && strings.TrimSpace(binding.TaskID) != "" {
		_, _ = m.tasks.UpdateTask(finalCtx, binding.TaskID, store.TaskPatch{Status: nodeTaskStatusFailed})
	}
	if m.audit != nil {
		_ = m.audit.RecordAudit(finalCtx, store.AuditEntry{
			RequestID: binding.RequestID,
			Actor:     guard.NonEmpty(binding.Actor, "system"),
			Action:    "node_task.lost",
			Target:    guard.NonEmpty(binding.TaskID, binding.Handle),
			Status:    nodeTaskStatusFailed,
			Summary:   logger.RedactSecrets(cause.Error()),
		})
	}
	m.deleteBinding(finalCtx, binding)
}

func (m *NodeTaskManager) finalizeCompletedTask(ctx context.Context, binding NodeTaskBinding, outcome NodeTaskOutcome) {
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultNodeFinalizeTimeout)
	defer cancel()

	if m.usage != nil && outcome.Usage != nil {
		costUSD := m.budget.CalculateCost(outcome.Model, outcome.Usage)
		if costUSD == 0 && outcome.Usage.CostUSD > 0 {
			costUSD = outcome.Usage.CostUSD
		}
		entry := store.UsageEntry{
			RequestID:           outcome.RequestID,
			Actor:               guard.NonEmpty(outcome.Actor, "system"),
			AgentName:           outcome.AgentName,
			Executor:            guard.NonEmpty(outcome.Executor, NodeTaskSessionExecutor),
			Model:               outcome.Model,
			PromptTokens:        outcome.Usage.PromptTokens,
			CompletionTokens:    outcome.Usage.CompletionTokens,
			CacheReadTokens:     outcome.Usage.CacheReadTokens,
			CacheCreationTokens: outcome.Usage.CacheCreationTokens,
			TotalTokens:         outcome.Usage.TotalTokens,
			CostUSD:             costUSD,
		}
		if err := m.usage.RecordUsage(finalCtx, entry); err != nil {
			logger.Warn(finalCtx, "failed recording node task usage entry",
				zap.String("handle", outcome.Handle),
				zap.Error(err),
			)
		}
	}

	if m.tasks != nil && strings.TrimSpace(outcome.TaskID) != "" {
		targetStatus := nodeTaskStatusFailed
		if outcome.Status == node.TaskStateSucceeded {
			targetStatus = nodeTaskStatusDone
		}
		if _, err := m.tasks.UpdateTask(finalCtx, outcome.TaskID, store.TaskPatch{Status: targetStatus}); err != nil {
			logger.Warn(finalCtx, "failed updating completed node task status",
				zap.String("task_id", outcome.TaskID),
				zap.Error(err),
			)
		}
	}

	if m.audit != nil {
		_ = m.audit.RecordAudit(finalCtx, store.AuditEntry{
			RequestID:  outcome.RequestID,
			Actor:      guard.NonEmpty(outcome.Actor, "system"),
			Action:     "node_task.complete",
			Target:     guard.NonEmpty(outcome.TaskID, outcome.Handle),
			Status:     outcome.Status,
			Summary:    fmt.Sprintf("node=%s handle=%s exit=%d reattached=%v", outcome.NodeName, outcome.Handle, outcome.ExitCode, outcome.Reattached),
			DurationMS: outcome.DurationMS,
		})
	}

	m.deleteBinding(finalCtx, binding)
}
