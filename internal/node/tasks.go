package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type taskManager struct {
	serverCtx       context.Context
	bufferBytes     int
	retention       time.Duration
	maxRetained     int
	allowedCommands []string

	mu    sync.Mutex
	tasks map[string]*hostedTask
	order []string
	wg    sync.WaitGroup
}

func newTaskManager(serverCtx context.Context, opts ServerOptions) *taskManager {
	bufBytes := opts.TaskBufferBytes
	if bufBytes <= 0 {
		bufBytes = defaultTaskBufferBytes
	}
	if bufBytes > maxTaskBufferBytes {
		bufBytes = maxTaskBufferBytes
	}
	retention := opts.TaskRetention
	if retention <= 0 {
		retention = defaultTaskRetention
	}
	maxRetained := opts.MaxRetainedTasks
	if maxRetained <= 0 {
		maxRetained = defaultMaxRetainedTasks
	}
	var allowedCmds []string
	for _, c := range opts.AllowedTaskCommands {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			allowedCmds = append(allowedCmds, trimmed)
		}
	}
	return &taskManager{
		serverCtx:       serverCtx,
		bufferBytes:     bufBytes,
		retention:       retention,
		maxRetained:     maxRetained,
		allowedCommands: allowedCmds,
		tasks:           make(map[string]*hostedTask),
	}
}

func (m *taskManager) CloseAndWait() {
	if m == nil {
		return
	}
	m.mu.Lock()
	active := make([]*hostedTask, 0, len(m.tasks))
	for _, t := range m.tasks {
		active = append(active, t)
	}
	m.mu.Unlock()

	for _, t := range active {
		t.requestCancel("node host shutting down")
	}
	m.wg.Wait()
}

func (m *taskManager) isCommandAllowed(command string) bool {
	if len(m.allowedCommands) == 0 {
		return true
	}
	base := filepath.Base(command)
	for _, allowed := range m.allowedCommands {
		if command == allowed || base == allowed {
			return true
		}
	}
	return false
}

func (m *taskManager) pruneLocked(now time.Time) {
	if len(m.order) == 0 {
		return
	}
	kept := make([]string, 0, len(m.order))
	completedCount := 0
	for _, h := range m.order {
		t, ok := m.tasks[h]
		if !ok {
			continue
		}
		t.mu.Lock()
		done := t.completed
		finishedAt := t.finishedAt
		t.mu.Unlock()
		if done && m.retention > 0 && !finishedAt.IsZero() && now.Sub(finishedAt) > m.retention {
			delete(m.tasks, h)
			continue
		}
		if done {
			completedCount++
		}
		kept = append(kept, h)
	}
	if completedCount > m.maxRetained {
		toDrop := completedCount - m.maxRetained
		trimmed := make([]string, 0, len(kept))
		for _, h := range kept {
			if toDrop > 0 {
				t := m.tasks[h]
				t.mu.Lock()
				done := t.completed
				t.mu.Unlock()
				if done {
					delete(m.tasks, h)
					toDrop--
					continue
				}
			}
			trimmed = append(trimmed, h)
		}
		kept = trimmed
	}
	m.order = kept
}

func newTaskHandle() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", errcode.ErrInternal.WithMsg("failed generating task handle").Wrap(err)
	}
	return "ntask_" + hex.EncodeToString(buf[:]), nil
}

func (s *stdioServer) handleTaskStart(rawParams json.RawMessage) (TaskStartResult, error) {
	if s.readonly {
		return TaskStartResult{}, errcode.ErrUnauthorized.WithMsg("node.task_start is prohibited when node is running with --readonly")
	}
	var p TaskStartParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return TaskStartResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	cmdBin := strings.TrimSpace(p.Command)
	if cmdBin == "" {
		return TaskStartResult{}, errcode.ErrParamMissing.WithMsg("command is required")
	}
	if strings.ContainsAny(cmdBin, "\x00\r\n") {
		return TaskStartResult{}, errcode.ErrParamInvalid.WithMsg("command contains invalid control characters")
	}
	for _, arg := range p.Args {
		if strings.ContainsRune(arg, '\x00') {
			return TaskStartResult{}, errcode.ErrParamInvalid.WithMsg("args must not contain NUL bytes")
		}
	}
	if !s.tasks.isCommandAllowed(cmdBin) {
		return TaskStartResult{}, errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("command %q is not in node allowed_task_commands", cmdBin)).
			Wrap(errcode.ErrEffectRejected)
	}

	handle := strings.TrimSpace(p.Handle)
	if handle != "" {
		if !reSafeSlug.MatchString(handle) {
			return TaskStartResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid task handle %q", p.Handle))
		}
		s.tasks.mu.Lock()
		existing, exists := s.tasks.tasks[handle]
		s.tasks.mu.Unlock()
		if exists {
			existing.mu.Lock()
			res := TaskStartResult{
				Handle:    existing.handle,
				Status:    existing.status,
				PID:       existing.pid,
				CWD:       existing.cwd,
				StartedAt: existing.startedAt.Format(time.RFC3339Nano),
				Reused:    true,
			}
			existing.mu.Unlock()
			return res, nil
		}
	} else {
		var hErr error
		handle, hErr = newTaskHandle()
		if hErr != nil {
			return TaskStartResult{}, hErr
		}
	}

	cwdRoots := s.worktreeRoots
	if len(cwdRoots) == 0 {
		cwdRoots = s.combinedRoots
	}
	targetCWD := strings.TrimSpace(p.CWD)
	if targetCWD == "" && len(cwdRoots) > 0 {
		targetCWD = cwdRoots[0]
	}
	resolvedCWD, _, cwdErr := s.resolveConfinedExisting(targetCWD, cwdRoots)
	if cwdErr != nil {
		return TaskStartResult{}, cwdErr
	}

	lockdown, lockErr := guard.PrepareSubprocessLockdown(guard.SubprocessLockdownSpec{
		ExecutorName: "node",
		CWD:          resolvedCWD,
		RequireCWD:   true,
		AllowedRoots: cwdRoots,
		ReadOnly:     s.readonly,
		BaseEnv:      os.Environ(),
		ExplicitEnv:  p.Env,
	})
	if lockErr != nil {
		return TaskStartResult{}, lockErr
	}

	return s.tasks.startTask(handle, cmdBin, p.Args, lockdown.CWD, lockdown.Env, p.Stdin, p.TimeoutSec, p.Metadata)
}

func (s *stdioServer) handleTaskAttach(ctx context.Context, rawParams json.RawMessage) (TaskAttachResult, error) {
	var p TaskAttachParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return TaskAttachResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	return s.tasks.attach(ctx, p)
}

func (s *stdioServer) handleTaskStatus(rawParams json.RawMessage) (TaskStatusResult, error) {
	var p TaskStatusParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return TaskStatusResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	return s.tasks.status(p.Handle)
}

func (s *stdioServer) handleTaskCancel(rawParams json.RawMessage) (TaskCancelResult, error) {
	if s.readonly {
		return TaskCancelResult{}, errcode.ErrUnauthorized.WithMsg("node.task_cancel is prohibited when node is running with --readonly")
	}
	var p TaskCancelParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return TaskCancelResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	return s.tasks.cancel(p.Handle, p.Reason)
}

func (m *taskManager) startTask(
	handle, cmdBin string,
	args []string,
	cwd string,
	env []string,
	stdinPayload string,
	timeoutSec int,
	metadata map[string]string,
) (TaskStartResult, error) {
	var (
		taskCtx    context.Context
		taskCancel context.CancelFunc
	)
	if timeoutSec > 0 {
		taskCtx, taskCancel = context.WithTimeout(m.serverCtx, time.Duration(timeoutSec)*time.Second)
	} else {
		taskCtx, taskCancel = context.WithCancel(m.serverCtx)
	}

	cmd := exec.CommandContext(taskCtx, cmdBin, args...) // #nosec G204 -- direct binary invocation validated against node lockdown & confined CWD
	cmd.Dir = cwd
	cmd.Env = env
	cmd.WaitDelay = taskCancelGracePeriod
	configureDetachedTaskCmd(cmd)
	if stdinPayload != "" {
		cmd.Stdin = strings.NewReader(stdinPayload)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		taskCancel()
		return TaskStartResult{}, errcode.ErrInternal.WithMsg("failed creating stdout pipe").Wrap(err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		taskCancel()
		return TaskStartResult{}, errcode.ErrInternal.WithMsg("failed creating stderr pipe").Wrap(err)
	}

	if err := cmd.Start(); err != nil {
		taskCancel()
		return TaskStartResult{}, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed starting task command: %s", logger.RedactSecrets(err.Error()))).Wrap(err)
	}

	now := time.Now().UTC()
	var metaCopy map[string]string
	if len(metadata) > 0 {
		metaCopy = make(map[string]string, len(metadata))
		for k, v := range metadata {
			metaCopy[k] = v
		}
	}

	ht := &hostedTask{
		handle:         handle,
		command:        cmdBin,
		cwd:            cwd,
		metadata:       metaCopy,
		notify:         make(chan struct{}),
		status:         TaskStateRunning,
		pid:            cmd.Process.Pid,
		pgid:           taskProcessGroupID(cmd),
		startedAt:      now,
		cancel:         taskCancel,
		maxBufferBytes: m.bufferBytes,
		earliestSeq:    1,
	}

	m.mu.Lock()
	m.pruneLocked(now)
	if existing, exists := m.tasks[handle]; exists {
		m.mu.Unlock()
		terminateTaskProcessGroup(ht.pgid)
		taskCancel()
		_ = cmd.Wait()
		existing.mu.Lock()
		res := TaskStartResult{
			Handle:    existing.handle,
			Status:    existing.status,
			PID:       existing.pid,
			CWD:       existing.cwd,
			StartedAt: existing.startedAt.Format(time.RFC3339Nano),
			Reused:    true,
		}
		existing.mu.Unlock()
		return res, nil
	}
	m.tasks[handle] = ht
	m.order = append(m.order, handle)
	m.mu.Unlock()

	m.wg.Add(1)
	go m.superviseTask(taskCtx, ht, cmd, stdoutPipe, stderrPipe, taskCancel)

	return TaskStartResult{
		Handle:    ht.handle,
		Status:    TaskStateRunning,
		PID:       ht.pid,
		CWD:       ht.cwd,
		StartedAt: now.Format(time.RFC3339Nano),
	}, nil
}

func (m *taskManager) superviseTask(
	taskCtx context.Context,
	ht *hostedTask,
	cmd *exec.Cmd,
	stdoutPipe io.ReadCloser,
	stderrPipe io.ReadCloser,
	taskCancel context.CancelFunc,
) {
	defer m.wg.Done()
	defer taskCancel()

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		ht.consumeStream(stdoutPipe, "stdout", true)
	}()
	go func() {
		defer ioWG.Done()
		ht.consumeStream(stderrPipe, "stderr", false)
	}()

	ioWG.Wait()
	waitErr := cmd.Wait()

	finished := time.Now().UTC()
	ht.mu.Lock()
	ht.finishedAt = finished
	ht.completed = true
	switch {
	case ht.cancelRequested:
		ht.status = TaskStateCanceled
		if ht.errMsg == "" {
			if ht.cancelReason != "" {
				ht.errMsg = ht.cancelReason
			} else {
				ht.errMsg = "task canceled"
			}
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			ht.exitCode = exitErr.ExitCode()
		} else if waitErr != nil {
			ht.exitCode = -1
		}
	case waitErr == nil:
		ht.status = TaskStateSucceeded
		ht.exitCode = 0
	default:
		ht.status = TaskStateFailed
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			ht.exitCode = exitErr.ExitCode()
		} else {
			ht.exitCode = -1
		}
		if errors.Is(taskCtx.Err(), context.DeadlineExceeded) {
			ht.errMsg = "task timed out"
		} else {
			ht.errMsg = logger.RedactSecrets(waitErr.Error())
		}
	}
	ht.broadcastLocked()
	ht.mu.Unlock()
}

func (m *taskManager) getTask(handle string) (*hostedTask, error) {
	h := strings.TrimSpace(handle)
	if h == "" {
		return nil, errcode.ErrParamMissing.WithMsg("handle is required")
	}
	m.mu.Lock()
	t, ok := m.tasks[h]
	m.mu.Unlock()
	if !ok {
		return nil, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("hosted task %q not found", h))
	}
	return t, nil
}

func (m *taskManager) status(handle string) (TaskStatusResult, error) {
	t, err := m.getTask(handle)
	if err != nil {
		return TaskStatusResult{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statusSnapshotLocked(), nil
}

func (m *taskManager) cancel(handle, reason string) (TaskCancelResult, error) {
	t, err := m.getTask(handle)
	if err != nil {
		return TaskCancelResult{}, err
	}
	alreadyDone, status := t.requestCancel(strings.TrimSpace(reason))
	return TaskCancelResult{
		Handle:      handle,
		Status:      status,
		Canceled:    !alreadyDone,
		AlreadyDone: alreadyDone,
	}, nil
}

func (m *taskManager) attach(ctx context.Context, p TaskAttachParams) (TaskAttachResult, error) {
	t, err := m.getTask(p.Handle)
	if err != nil {
		return TaskAttachResult{}, err
	}

	waitMS := p.WaitMS
	if waitMS < 0 {
		waitMS = 0
	}
	if waitMS > maxTaskAttachWaitMS {
		waitMS = maxTaskAttachWaitMS
	}
	maxChunks := p.MaxChunks
	if maxChunks <= 0 {
		maxChunks = defaultTaskAttachMaxChunks
	}
	if maxChunks > 1024 {
		maxChunks = 1024
	}

	var timer *time.Timer
	if waitMS > 0 {
		timer = time.NewTimer(time.Duration(waitMS) * time.Millisecond)
		defer timer.Stop()
	}

	for {
		t.mu.Lock()
		res, ready := t.collectAttachLocked(p.AfterSeq, maxChunks)
		if ready || waitMS == 0 {
			t.mu.Unlock()
			return res, nil
		}
		ch := t.notify
		t.mu.Unlock()

		select {
		case <-ctx.Done():
			return TaskAttachResult{}, ctx.Err()
		case <-ch:
		case <-timer.C:
			t.mu.Lock()
			res, _ := t.collectAttachLocked(p.AfterSeq, maxChunks)
			t.mu.Unlock()
			return res, nil
		}
	}
}

type hostedTask struct {
	handle   string
	command  string
	cwd      string
	metadata map[string]string

	mu              sync.Mutex
	notify          chan struct{}
	status          string
	completed       bool
	cancelRequested bool
	cancelReason    string
	pid             int
	pgid            int
	exitCode        int
	errMsg          string
	model           string
	usage           sdk.UsageMetrics
	hasUsage        bool
	startedAt       time.Time
	finishedAt      time.Time
	cancel          context.CancelFunc

	maxBufferBytes int
	chunks         []TaskOutputChunk
	bufferedBytes  int64
	totalBytes     int64
	droppedBytes   int64
	nextSeq        int64
	earliestSeq    int64
	// earliestHeadTrimmed reports whether the earliest retained chunk lost its leading
	// bytes to ring-buffer eviction, so readers that have not yet consumed it observe truncation.
	earliestHeadTrimmed bool
}

func (t *hostedTask) broadcastLocked() {
	close(t.notify)
	t.notify = make(chan struct{})
}

func (t *hostedTask) requestCancel(reason string) (alreadyDone bool, status string) {
	t.mu.Lock()
	if t.completed {
		st := t.status
		t.mu.Unlock()
		return true, st
	}
	t.cancelRequested = true
	if reason != "" {
		t.cancelReason = reason
	}
	pgid := t.pgid
	cancelFn := t.cancel
	t.mu.Unlock()

	terminateTaskProcessGroup(pgid)
	if cancelFn != nil {
		cancelFn()
	}
	go func(g int) {
		time.Sleep(taskCancelGracePeriod)
		forceKillTaskProcessGroup(g)
	}(pgid)
	return false, TaskStateCanceled
}

func (t *hostedTask) appendOutput(stream, data string) {
	if data == "" {
		return
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	t.mu.Lock()
	defer t.mu.Unlock()

	for data != "" {
		part := data
		if len(part) > defaultTaskChunkBytes {
			part = data[:defaultTaskChunkBytes]
			data = data[defaultTaskChunkBytes:]
		} else {
			data = ""
		}
		t.totalBytes += int64(len(part))

		if len(part) > t.maxBufferBytes {
			t.droppedBytes += t.bufferedBytes + int64(len(part)-t.maxBufferBytes)
			t.bufferedBytes = 0
			t.chunks = nil
			part = part[len(part)-t.maxBufferBytes:]
			t.earliestHeadTrimmed = true
		} else {
			for t.bufferedBytes+int64(len(part)) > int64(t.maxBufferBytes) && len(t.chunks) > 0 {
				dropped := int64(len(t.chunks[0].Data))
				t.droppedBytes += dropped
				t.bufferedBytes -= dropped
				t.chunks = t.chunks[1:]
				t.earliestHeadTrimmed = false
			}
		}

		t.nextSeq++
		t.chunks = append(t.chunks, TaskOutputChunk{
			Seq:       t.nextSeq,
			Stream:    stream,
			Data:      part,
			Timestamp: nowStr,
		})
		t.bufferedBytes += int64(len(part))
		if len(t.chunks) > 0 {
			t.earliestSeq = t.chunks[0].Seq
		} else {
			t.earliestSeq = t.nextSeq + 1
		}
	}
	t.broadcastLocked()
}

func (t *hostedTask) consumeStream(r io.Reader, stream string, inspectUsage bool) {
	buf := make([]byte, defaultTaskChunkBytes)
	var lineBuf bytes.Buffer
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := string(buf[:n])
			t.appendOutput(stream, chunk)
			if inspectUsage {
				t.scanUsageBytes(&lineBuf, buf[:n])
			}
		}
		if err != nil {
			if inspectUsage && lineBuf.Len() > 0 {
				t.parseUsageLine(lineBuf.Bytes())
				lineBuf.Reset()
			}
			return
		}
	}
}

func (t *hostedTask) scanUsageBytes(lineBuf *bytes.Buffer, data []byte) {
	for _, b := range data {
		if b == '\n' {
			t.parseUsageLine(lineBuf.Bytes())
			lineBuf.Reset()
			continue
		}
		if lineBuf.Len() < maxRPCLineBytes {
			_ = lineBuf.WriteByte(b)
		}
	}
}

func (t *hostedTask) parseUsageLine(raw []byte) {
	trimmed := bytes.TrimSpace(bytes.TrimRight(raw, "\r"))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	model, usage, ok := extractUsageFromJSONLine(trimmed)
	if !ok && model == "" {
		return
	}
	t.mu.Lock()
	if model != "" {
		t.model = model
	}
	if ok {
		t.hasUsage = true
		t.usage.PromptTokens += usage.PromptTokens
		t.usage.CompletionTokens += usage.CompletionTokens
		t.usage.CacheReadTokens += usage.CacheReadTokens
		t.usage.CacheCreationTokens += usage.CacheCreationTokens
		t.usage.TotalTokens += usage.TotalTokens
		t.usage.CostUSD += usage.CostUSD
	}
	t.mu.Unlock()
}

func (t *hostedTask) durationMSLocked() int64 {
	if t.startedAt.IsZero() {
		return 0
	}
	end := t.finishedAt
	if end.IsZero() {
		end = time.Now().UTC()
	}
	return end.Sub(t.startedAt).Milliseconds()
}

func (t *hostedTask) usageCopyLocked() *sdk.UsageMetrics {
	if !t.hasUsage {
		return nil
	}
	cp := t.usage
	return &cp
}

func (t *hostedTask) metadataCopyLocked() map[string]string {
	if len(t.metadata) == 0 {
		return nil
	}
	cp := make(map[string]string, len(t.metadata))
	for k, v := range t.metadata {
		cp[k] = v
	}
	return cp
}

func (t *hostedTask) statusSnapshotLocked() TaskStatusResult {
	finishedAt := ""
	if !t.finishedAt.IsZero() {
		finishedAt = t.finishedAt.Format(time.RFC3339Nano)
	}
	return TaskStatusResult{
		Handle:        t.handle,
		Status:        t.status,
		Completed:     t.completed,
		PID:           t.pid,
		CWD:           t.cwd,
		ExitCode:      t.exitCode,
		Error:         t.errMsg,
		Model:         t.model,
		NextSeq:       t.nextSeq,
		EarliestSeq:   t.earliestSeq,
		DroppedBytes:  t.droppedBytes,
		BufferedBytes: t.bufferedBytes,
		TotalBytes:    t.totalBytes,
		StartedAt:     t.startedAt.Format(time.RFC3339Nano),
		FinishedAt:    finishedAt,
		DurationMS:    t.durationMSLocked(),
		Usage:         t.usageCopyLocked(),
		Metadata:      t.metadataCopyLocked(),
	}
}

func (t *hostedTask) collectAttachLocked(afterSeq int64, maxChunks int) (TaskAttachResult, bool) {
	truncated := afterSeq < t.earliestSeq-1 || (t.earliestHeadTrimmed && afterSeq < t.earliestSeq)
	collected := make([]TaskOutputChunk, 0, min(len(t.chunks), maxChunks))
	for _, c := range t.chunks {
		if c.Seq <= afterSeq {
			continue
		}
		collected = append(collected, c)
		if len(collected) >= maxChunks {
			break
		}
	}

	nextSeq := afterSeq
	if len(collected) > 0 {
		nextSeq = collected[len(collected)-1].Seq
	} else if truncated {
		nextSeq = t.earliestSeq - 1
	}

	finishedAt := ""
	if !t.finishedAt.IsZero() {
		finishedAt = t.finishedAt.Format(time.RFC3339Nano)
	}
	ready := len(collected) > 0 || t.completed || truncated
	return TaskAttachResult{
		Handle:        t.handle,
		Status:        t.status,
		Completed:     t.completed,
		ExitCode:      t.exitCode,
		Error:         t.errMsg,
		Model:         t.model,
		Chunks:        collected,
		NextSeq:       nextSeq,
		EarliestSeq:   t.earliestSeq,
		Truncated:     truncated,
		DroppedBytes:  t.droppedBytes,
		BufferedBytes: t.bufferedBytes,
		TotalBytes:    t.totalBytes,
		StartedAt:     t.startedAt.Format(time.RFC3339Nano),
		FinishedAt:    finishedAt,
		DurationMS:    t.durationMSLocked(),
		Usage:         t.usageCopyLocked(),
		Metadata:      t.metadataCopyLocked(),
	}, ready
}

type rawNodeUsageLine struct {
	Type    string          `json:"type"`
	Model   string          `json:"model,omitempty"`
	Usage   json.RawMessage `json:"usage,omitempty"`
	Message *struct {
		Role  string          `json:"role"`
		Model string          `json:"model,omitempty"`
		Usage json.RawMessage `json:"usage,omitempty"`
	} `json:"message,omitempty"`
	PromptTokens        int     `json:"prompt_tokens,omitempty"`
	CompletionTokens    int     `json:"completion_tokens,omitempty"`
	CacheReadTokens     int     `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int     `json:"cache_creation_tokens,omitempty"`
	TotalTokens         int     `json:"total_tokens,omitempty"`
	CostUSD             float64 `json:"cost_usd,omitempty"`
}

type rawNodeUsageBody struct {
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	CacheReadTokens     int     `json:"cache_read_tokens"`
	CacheCreationTokens int     `json:"cache_creation_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	CostUSD             float64 `json:"cost_usd"`

	Input       int `json:"input"`
	Output      int `json:"output"`
	CacheRead   int `json:"cacheRead"`
	CacheWrite  int `json:"cacheWrite"`
	TotalCamel  int `json:"totalTokens"`
	InputCamel  int `json:"inputTokens"`
	OutputCamel int `json:"outputTokens"`
	Cost        *struct {
		Total float64 `json:"total"`
	} `json:"cost,omitempty"`
}

func extractUsageFromJSONLine(line []byte) (string, sdk.UsageMetrics, bool) {
	var env rawNodeUsageLine
	if err := json.Unmarshal(line, &env); err != nil {
		return "", sdk.UsageMetrics{}, false
	}
	model := strings.TrimSpace(env.Model)
	if env.Message != nil {
		if m := strings.TrimSpace(env.Message.Model); m != "" {
			model = m
		}
		if len(env.Message.Usage) > 0 && strings.EqualFold(env.Message.Role, "assistant") {
			if u, ok := decodeUsageBody(env.Message.Usage); ok {
				return model, u, true
			}
		}
	}
	if len(env.Usage) > 0 {
		if u, ok := decodeUsageBody(env.Usage); ok {
			return model, u, true
		}
	}
	if env.PromptTokens > 0 || env.CompletionTokens > 0 || env.TotalTokens > 0 || env.CostUSD > 0 {
		tot := env.TotalTokens
		if tot == 0 {
			tot = env.PromptTokens + env.CompletionTokens
		}
		return model, sdk.UsageMetrics{
			PromptTokens:        env.PromptTokens,
			CompletionTokens:    env.CompletionTokens,
			CacheReadTokens:     env.CacheReadTokens,
			CacheCreationTokens: env.CacheCreationTokens,
			TotalTokens:         tot,
			CostUSD:             env.CostUSD,
		}, true
	}
	return model, sdk.UsageMetrics{}, false
}

func decodeUsageBody(raw json.RawMessage) (sdk.UsageMetrics, bool) {
	var b rawNodeUsageBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return sdk.UsageMetrics{}, false
	}
	if b.PromptTokens > 0 || b.CompletionTokens > 0 || b.TotalTokens > 0 || b.CostUSD > 0 {
		tot := b.TotalTokens
		if tot == 0 {
			tot = b.PromptTokens + b.CompletionTokens
		}
		return sdk.UsageMetrics{
			PromptTokens:        b.PromptTokens,
			CompletionTokens:    b.CompletionTokens,
			CacheReadTokens:     b.CacheReadTokens,
			CacheCreationTokens: b.CacheCreationTokens,
			TotalTokens:         tot,
			CostUSD:             b.CostUSD,
		}, true
	}
	if b.Input > 0 || b.Output > 0 || b.CacheRead > 0 || b.CacheWrite > 0 || b.TotalCamel > 0 || (b.Cost != nil && b.Cost.Total > 0) {
		prompt := b.Input + b.CacheRead + b.CacheWrite
		tot := b.TotalCamel
		if tot == 0 {
			tot = prompt + b.Output
		}
		var cost float64
		if b.Cost != nil {
			cost = b.Cost.Total
		}
		return sdk.UsageMetrics{
			PromptTokens:        prompt,
			CompletionTokens:    b.Output,
			CacheReadTokens:     b.CacheRead,
			CacheCreationTokens: b.CacheWrite,
			TotalTokens:         tot,
			CostUSD:             cost,
		}, true
	}
	if b.InputCamel > 0 || b.OutputCamel > 0 {
		tot := b.TotalCamel
		if tot == 0 {
			tot = b.InputCamel + b.OutputCamel
		}
		return sdk.UsageMetrics{
			PromptTokens:     b.InputCamel,
			CompletionTokens: b.OutputCamel,
			TotalTokens:      tot,
		}, true
	}
	return sdk.UsageMetrics{}, false
}
