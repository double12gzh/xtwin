package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultRPCPoolSize       = 8
	defaultRPCIdleTTL        = 5 * time.Minute
	defaultRPCReapInterval   = 30 * time.Second
	defaultRPCAbortTimeout   = 2 * time.Second
	defaultRPCCommandTimeout = 5 * time.Second
	defaultRPCCloseGrace     = 1 * time.Second
	minRPCReapInterval       = 10 * time.Millisecond

	rpcEventTypeSession  = "session"
	rpcEventTypeResponse = "response"
	rpcEventTypeSettled  = "agent_settled"
	rpcCommandPrompt     = "prompt"
	rpcCommandSteer      = "steer"
	rpcCommandAbort      = "abort"
)

var (
	errRPCRunnerClosed  = errors.New("pi rpc runner is closed")
	errRPCAbortTimedOut = errors.New("pi rpc subprocess abort timed out")
)

// RPCRunnerOptions tunes bounded pooling, idle TTL eviction, and abort timeouts for rpcRunner.
type RPCRunnerOptions struct {
	MaxProcesses int
	IdleTTL      time.Duration
	ReapInterval time.Duration
	AbortTimeout time.Duration
	CloseGrace   time.Duration
}

func normalizeRPCRunnerOptions(opts RPCRunnerOptions) RPCRunnerOptions {
	if opts.MaxProcesses <= 0 {
		opts.MaxProcesses = defaultRPCPoolSize
	}
	if opts.IdleTTL <= 0 {
		opts.IdleTTL = defaultRPCIdleTTL
	}
	if opts.ReapInterval <= 0 {
		interval := opts.IdleTTL / 2
		if interval > defaultRPCReapInterval {
			interval = defaultRPCReapInterval
		}
		if interval < minRPCReapInterval {
			interval = minRPCReapInterval
		}
		opts.ReapInterval = interval
	}
	if opts.AbortTimeout <= 0 {
		opts.AbortTimeout = defaultRPCAbortTimeout
	}
	if opts.CloseGrace <= 0 {
		opts.CloseGrace = defaultRPCCloseGrace
	}
	return opts
}

type rpcController interface {
	Steer(ctx context.Context, sessionKey, text string) error
	Abort(ctx context.Context, sessionKey string) error
	Evict(sessionKey string)
}

type rpcCommand struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
}

type rpcEnvelope struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Command string `json:"command,omitempty"`
	Success bool   `json:"success,omitempty"`
	Error   string `json:"error,omitempty"`
}

type rpcResponse struct {
	ID      string
	Command string
	Success bool
	Error   string
}

type rpcStderrBuffer struct {
	mu  sync.Mutex
	buf limitedBuffer
}

func (b *rpcStderrBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	return n, err
}

func (b *rpcStderrBuffer) String() string {
	b.mu.Lock()
	s := b.buf.String()
	b.mu.Unlock()
	return s
}

type rpcTurn struct {
	id        string
	writeMu   sync.Mutex
	pipeW     *io.PipeWriter
	closed    atomic.Bool
	done      chan struct{}
	closeOnce sync.Once
	abortOnce sync.Once
	errMu     sync.Mutex
	err       error
}

func newRPCTurn(id string, pipeW *io.PipeWriter) *rpcTurn {
	return &rpcTurn{
		id:    id,
		pipeW: pipeW,
		done:  make(chan struct{}),
	}
}

func (t *rpcTurn) writeLine(line []byte) error {
	if t.closed.Load() {
		return io.ErrClosedPipe
	}
	buf := make([]byte, len(line)+1)
	copy(buf, line)
	buf[len(line)] = '\n'
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.closed.Load() {
		return io.ErrClosedPipe
	}
	_, err := t.pipeW.Write(buf)
	return err
}

func (t *rpcTurn) finish() {
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		close(t.done)
		_ = t.pipeW.Close()
	})
}

func (t *rpcTurn) fail(err error) {
	t.closeOnce.Do(func() {
		if err != nil {
			t.errMu.Lock()
			if t.err == nil {
				t.err = err
			}
			t.errMu.Unlock()
		}
		t.closed.Store(true)
		close(t.done)
		if err != nil {
			_ = t.pipeW.CloseWithError(err)
		} else {
			_ = t.pipeW.Close()
		}
	})
}

func (t *rpcTurn) getErr() error {
	t.errMu.Lock()
	defer t.errMu.Unlock()
	return t.err
}

type rpcProc struct {
	poolKey    string
	configHash string
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stderr     *rpcStderrBuffer
	waitDone   chan struct{}
	onExit     func(*rpcProc)

	cmdSeq atomic.Uint64

	writeMu     sync.Mutex
	stdinClosed bool

	mu              sync.Mutex
	busy            bool
	lastUsed        time.Time
	closed          bool
	exited          bool
	waitErr         error
	sessionID       string
	lastSessionLine []byte
	sessionReplayed bool
	activeTurn      *rpcTurn
	pendingResp     map[string]chan rpcResponse
}

func startRPCProc(poolKey string, spec RunSpec, onExit func(*rpcProc)) (*rpcProc, error) {
	cmd := exec.Command(spec.Bin, spec.Args...) // #nosec G204 -- user-configured pi/omp CLI
	configureProcAttrs(cmd)
	if spec.CWD != "" {
		cmd.Dir = spec.CWD
	}
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}
	stderrBuf := &rpcStderrBuffer{
		buf: limitedBuffer{limit: maxStderrBytes},
	}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, err
	}

	proc := &rpcProc{
		poolKey:     poolKey,
		configHash:  spec.ConfigHash,
		cmd:         cmd,
		stdin:       stdinPipe,
		stderr:      stderrBuf,
		waitDone:    make(chan struct{}),
		onExit:      onExit,
		lastUsed:    time.Now(),
		pendingResp: make(map[string]chan rpcResponse),
	}
	go proc.readLoop(stdoutPipe)
	return proc, nil
}

func (p *rpcProc) nextCommandID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, p.cmdSeq.Add(1))
}

func (p *rpcProc) writeCommand(cmd rpcCommand) error {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.stdinClosed {
		return io.ErrClosedPipe
	}
	_, err = p.stdin.Write(raw)
	return err
}

func (p *rpcProc) closeStdin() {
	p.writeMu.Lock()
	if !p.stdinClosed {
		p.stdinClosed = true
		_ = p.stdin.Close()
	}
	p.writeMu.Unlock()
}

func (p *rpcProc) isDead() bool {
	p.mu.Lock()
	dead := p.closed || p.exited
	p.mu.Unlock()
	return dead
}

func (p *rpcProc) isBusy() bool {
	p.mu.Lock()
	busy := p.busy
	p.mu.Unlock()
	return busy
}

func (p *rpcProc) lastUsedAt() time.Time {
	p.mu.Lock()
	ts := p.lastUsed
	p.mu.Unlock()
	return ts
}

func (p *rpcProc) setBusy(busy bool) {
	p.mu.Lock()
	p.busy = busy
	if !busy {
		p.lastUsed = time.Now()
	}
	p.mu.Unlock()
}

func (p *rpcProc) matches(spec RunSpec) bool {
	if p == nil || p.configHash != spec.ConfigHash {
		return false
	}
	p.mu.Lock()
	procSessID := p.sessionID
	dead := p.closed || p.exited
	p.mu.Unlock()
	if dead {
		return false
	}
	if spec.ResumeID != "" {
		return procSessID == "" || procSessID == spec.ResumeID
	}
	if spec.HasSessionStore && procSessID != "" {
		return false
	}
	return true
}

func (p *rpcProc) stderrString() string {
	if p == nil || p.stderr == nil {
		return ""
	}
	return p.stderr.String()
}

func (p *rpcProc) readLoop(stdout io.ReadCloser) {
	defer func() {
		_ = stdout.Close()
		waitErr := p.cmd.Wait()
		p.mu.Lock()
		p.exited = true
		p.waitErr = waitErr
		turn := p.activeTurn
		p.activeTurn = nil
		for id, ch := range p.pendingResp {
			select {
			case ch <- rpcResponse{ID: id, Success: false, Error: "pi rpc subprocess exited"}:
			default:
			}
			delete(p.pendingResp, id)
		}
		p.mu.Unlock()
		if turn != nil {
			exitErr := waitErr
			if exitErr == nil {
				exitErr = io.ErrUnexpectedEOF
			}
			turn.fail(exitErr)
		}
		close(p.waitDone)
		if p.onExit != nil {
			p.onExit(p)
		}
	}()

	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			p.handleStdoutLine(line)
		}
		if err != nil {
			return
		}
	}
}

func (p *rpcProc) handleStdoutLine(line []byte) {
	trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r\n"))
	if len(trimmed) == 0 {
		return
	}
	var env rpcEnvelope
	isJSON := trimmed[0] == '{' && json.Unmarshal(trimmed, &env) == nil

	if isJSON && env.Type == rpcEventTypeSession && strings.TrimSpace(env.ID) != "" {
		p.mu.Lock()
		p.sessionID = strings.TrimSpace(env.ID)
		p.lastSessionLine = append([]byte(nil), trimmed...)
		turn := p.activeTurn
		if turn != nil {
			p.sessionReplayed = true
		}
		p.mu.Unlock()
		if turn != nil {
			if wErr := turn.writeLine(trimmed); wErr != nil {
				turn.fail(wErr)
			}
		}
		return
	}

	if isJSON && env.Type == rpcEventTypeResponse {
		p.mu.Lock()
		var ch chan rpcResponse
		if env.ID != "" {
			ch = p.pendingResp[env.ID]
			delete(p.pendingResp, env.ID)
		}
		turn := p.activeTurn
		p.mu.Unlock()
		resp := rpcResponse{
			ID:      env.ID,
			Command: env.Command,
			Success: env.Success,
			Error:   env.Error,
		}
		if ch != nil {
			select {
			case ch <- resp:
			default:
			}
		}
		if strings.EqualFold(env.Command, rpcCommandPrompt) && !env.Success && turn != nil {
			msg := strings.TrimSpace(env.Error)
			if msg == "" {
				msg = "rpc prompt command rejected"
			}
			turn.fail(errors.New(msg))
		}
		return
	}

	p.mu.Lock()
	turn := p.activeTurn
	p.mu.Unlock()
	if turn == nil {
		return
	}
	if wErr := turn.writeLine(trimmed); wErr != nil {
		turn.fail(wErr)
		return
	}
	if isJSON && env.Type == rpcEventTypeSettled {
		p.mu.Lock()
		if p.activeTurn == turn {
			p.activeTurn = nil
		}
		p.mu.Unlock()
		turn.finish()
	}
}

func (p *rpcProc) beginTurn(promptID string, pipeW *io.PipeWriter) (*rpcTurn, chan rpcResponse, []byte, error) {
	turn := newRPCTurn(promptID, pipeW)
	respCh := make(chan rpcResponse, 1)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.exited {
		return nil, nil, nil, errors.New("pi rpc subprocess is closed")
	}
	p.activeTurn = turn
	p.pendingResp[promptID] = respCh

	var replaySession []byte
	if len(p.lastSessionLine) > 0 && !p.sessionReplayed {
		replaySession = append([]byte(nil), p.lastSessionLine...)
		p.sessionReplayed = true
	}
	return turn, respCh, replaySession, nil
}

func (p *rpcProc) endTurnCleanup(promptID string, turn *rpcTurn) {
	p.mu.Lock()
	if p.activeTurn == turn {
		p.activeTurn = nil
	}
	delete(p.pendingResp, promptID)
	p.mu.Unlock()
}

func (p *rpcProc) abortTurn(turn *rpcTurn, abortTimeout, closeGrace time.Duration) error {
	if turn == nil {
		return nil
	}
	turn.abortOnce.Do(func() {
		abortID := p.nextCommandID(rpcCommandAbort)
		_ = p.writeCommand(rpcCommand{
			ID:   abortID,
			Type: rpcCommandAbort,
		})
	})

	timer := time.NewTimer(abortTimeout)
	defer timer.Stop()

	select {
	case <-turn.done:
		return nil
	case <-p.waitDone:
		turn.fail(errors.New("pi rpc subprocess exited during abort"))
		return nil
	case <-timer.C:
		turn.fail(errRPCAbortTimedOut)
		p.close(closeGrace)
		return errRPCAbortTimedOut
	}
}

func (p *rpcProc) close(grace time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	alreadyClosed := p.closed
	p.closed = true
	turn := p.activeTurn
	p.activeTurn = nil
	exited := p.exited
	p.mu.Unlock()

	if turn != nil {
		turn.fail(errors.New("pi rpc subprocess closed"))
	}
	if alreadyClosed && exited {
		<-p.waitDone
		return
	}

	p.closeStdin()
	if !exited {
		terminateProcGroup(p.cmd)
		timer := time.NewTimer(grace)
		select {
		case <-p.waitDone:
			timer.Stop()
		case <-timer.C:
			killProcGroup(p.cmd)
			<-p.waitDone
		}
		return
	}
	<-p.waitDone
}

// rpcRunner manages a bounded, idle-TTL-evicted pool of long-lived `--mode rpc`
// subprocesses implementing Runner plus mid-run Steer and Abort controls.
type rpcRunner struct {
	opts RPCRunnerOptions

	mu            sync.Mutex
	procs         map[string]*rpcProc
	spawning      int
	ephemeralSeq  atomic.Uint64
	notify        chan struct{}
	closed        bool
	reaperRunning bool
	reaperStop    chan struct{}
	reaperDone    chan struct{}
}

func newRPCRunner(opts RPCRunnerOptions) *rpcRunner {
	norm := normalizeRPCRunnerOptions(opts)
	return &rpcRunner{
		opts:   norm,
		procs:  make(map[string]*rpcProc),
		notify: make(chan struct{}),
	}
}

var (
	_ Runner        = (*rpcRunner)(nil)
	_ rpcController = (*rpcRunner)(nil)
	_ io.Closer     = (*rpcRunner)(nil)
)

func (r *rpcRunner) broadcastLocked() {
	close(r.notify)
	r.notify = make(chan struct{})
}

func (r *rpcRunner) ensureReaperLocked() {
	if r.reaperRunning || r.closed {
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	r.reaperRunning = true
	r.reaperStop = stopCh
	r.reaperDone = doneCh
	go r.reapLoop(stopCh, doneCh)
}

func (r *rpcRunner) reapLoop(stopCh, doneCh chan struct{}) {
	defer close(doneCh)
	ticker := time.NewTicker(r.opts.ReapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			var toClose []*rpcProc
			shouldExit := false

			r.mu.Lock()
			if r.closed {
				r.reaperRunning = false
				r.mu.Unlock()
				return
			}
			toClose = r.reapExpiredLocked(time.Now())
			if len(r.procs) == 0 && r.spawning == 0 {
				r.reaperRunning = false
				shouldExit = true
			}
			if len(toClose) > 0 {
				r.broadcastLocked()
			}
			r.mu.Unlock()

			for _, proc := range toClose {
				proc.close(r.opts.CloseGrace)
			}
			if shouldExit {
				return
			}
		}
	}
}

func (r *rpcRunner) reapExpiredLocked(now time.Time) []*rpcProc {
	var evicted []*rpcProc
	for key, proc := range r.procs {
		if proc.isDead() {
			delete(r.procs, key)
			evicted = append(evicted, proc)
			continue
		}
		if !proc.isBusy() && now.Sub(proc.lastUsedAt()) >= r.opts.IdleTTL {
			delete(r.procs, key)
			evicted = append(evicted, proc)
		}
	}
	return evicted
}

func (r *rpcRunner) evictLRULocked() *rpcProc {
	var (
		oldestKey  string
		oldestProc *rpcProc
		oldestTime time.Time
	)
	for key, proc := range r.procs {
		if proc.isBusy() {
			continue
		}
		ts := proc.lastUsedAt()
		if oldestProc == nil || ts.Before(oldestTime) {
			oldestKey = key
			oldestProc = proc
			oldestTime = ts
		}
	}
	if oldestProc != nil {
		delete(r.procs, oldestKey)
	}
	return oldestProc
}

func (r *rpcRunner) evictIfSame(poolKey string, target *rpcProc) {
	if r == nil || poolKey == "" || target == nil {
		return
	}
	r.mu.Lock()
	if cur, ok := r.procs[poolKey]; ok && cur == target {
		delete(r.procs, poolKey)
		r.broadcastLocked()
	}
	r.mu.Unlock()
}

// Evict removes and closes any idle or active subprocess pooled under sessionKey.
func (r *rpcRunner) Evict(sessionKey string) {
	if r == nil || strings.TrimSpace(sessionKey) == "" {
		return
	}
	r.mu.Lock()
	proc, ok := r.procs[sessionKey]
	if ok {
		delete(r.procs, sessionKey)
		r.broadcastLocked()
	}
	r.mu.Unlock()
	if ok && proc != nil {
		proc.close(r.opts.CloseGrace)
	}
}

func (r *rpcRunner) poolCount() int {
	r.mu.Lock()
	n := len(r.procs)
	r.mu.Unlock()
	return n
}

func (r *rpcRunner) acquireProc(ctx context.Context, spec RunSpec) (proc *rpcProc, poolKey string, ephemeral bool, err error) {
	sessionKey := strings.TrimSpace(spec.SessionKey)
	ephemeral = sessionKey == ""
	if ephemeral {
		poolKey = fmt.Sprintf("__ephemeral__:%d", r.ephemeralSeq.Add(1))
	} else {
		poolKey = sessionKey
	}

	for {
		var toClose []*rpcProc

		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, "", ephemeral, errRPCRunnerClosed
		}

		if !ephemeral {
			if existing, ok := r.procs[poolKey]; ok {
				switch {
				case existing.isDead():
					delete(r.procs, poolKey)
					toClose = append(toClose, existing)
					r.broadcastLocked()
				case existing.isBusy():
					waitCh := r.notify
					r.mu.Unlock()
					if err := waitWithContext(ctx, waitCh); err != nil {
						return nil, "", ephemeral, err
					}
					continue
				case !existing.matches(spec):
					delete(r.procs, poolKey)
					toClose = append(toClose, existing)
					r.broadcastLocked()
				default:
					existing.setBusy(true)
					r.mu.Unlock()
					return existing, poolKey, false, nil
				}
			}
		}

		if len(r.procs)+r.spawning >= r.opts.MaxProcesses {
			toClose = append(toClose, r.reapExpiredLocked(time.Now())...)
			if len(r.procs)+r.spawning >= r.opts.MaxProcesses {
				if lru := r.evictLRULocked(); lru != nil {
					toClose = append(toClose, lru)
				}
			}
			if len(toClose) > 0 {
				r.broadcastLocked()
			}
			if len(r.procs)+r.spawning >= r.opts.MaxProcesses {
				waitCh := r.notify
				r.mu.Unlock()
				for _, c := range toClose {
					c.close(r.opts.CloseGrace)
				}
				if err := waitWithContext(ctx, waitCh); err != nil {
					return nil, "", ephemeral, err
				}
				continue
			}
		}

		r.spawning++
		r.mu.Unlock()

		for _, c := range toClose {
			c.close(r.opts.CloseGrace)
		}

		started, startErr := startRPCProc(poolKey, spec, func(exited *rpcProc) {
			r.evictIfSame(poolKey, exited)
		})

		r.mu.Lock()
		r.spawning--
		if startErr != nil {
			r.broadcastLocked()
			r.mu.Unlock()
			return nil, "", ephemeral, startErr
		}
		if r.closed {
			r.broadcastLocked()
			r.mu.Unlock()
			started.close(r.opts.CloseGrace)
			return nil, "", ephemeral, errRPCRunnerClosed
		}
		started.setBusy(true)
		r.procs[poolKey] = started
		r.ensureReaperLocked()
		r.broadcastLocked()
		r.mu.Unlock()
		return started, poolKey, ephemeral, nil
	}
}

func waitWithContext(ctx context.Context, ch <-chan struct{}) error {
	if ctx == nil {
		<-ch
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *rpcRunner) releaseProc(poolKey string, proc *rpcProc, ephemeral, broken bool) {
	if proc == nil {
		return
	}
	remove := ephemeral || broken || proc.isDead()

	r.mu.Lock()
	if remove {
		if cur, ok := r.procs[poolKey]; ok && cur == proc {
			delete(r.procs, poolKey)
		}
	}
	proc.setBusy(false)
	r.broadcastLocked()
	r.mu.Unlock()

	if remove {
		proc.close(r.opts.CloseGrace)
	}
}

// Run executes one turn against a pooled `--mode rpc` subprocess and streams its
// turn-scoped JSONL records into consume until agent_settled or cancellation.
func (r *rpcRunner) Run(ctx context.Context, spec RunSpec, consume func(stdout io.Reader) error) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}

	proc, poolKey, ephemeral, err := r.acquireProc(ctx, spec)
	if err != nil {
		return "", err
	}
	broken := false
	defer func() {
		r.releaseProc(poolKey, proc, ephemeral, broken)
	}()

	pipeR, pipeW := io.Pipe()
	promptID := proc.nextCommandID(rpcCommandPrompt)
	turn, promptRespCh, replaySession, err := proc.beginTurn(promptID, pipeW)
	if err != nil {
		broken = true
		_ = pipeW.Close()
		_ = pipeR.Close()
		return proc.stderrString(), err
	}
	defer proc.endTurnCleanup(promptID, turn)

	consumeDone := make(chan struct{})
	var consumeErr error
	go func() {
		defer close(consumeDone)
		consumeErr = consume(pipeR)
	}()

	if len(replaySession) > 0 {
		if wErr := turn.writeLine(replaySession); wErr != nil {
			broken = true
			turn.fail(wErr)
			_ = pipeR.Close()
			<-consumeDone
			return proc.stderrString(), wErr
		}
	}

	if wErr := proc.writeCommand(rpcCommand{
		ID:      promptID,
		Type:    rpcCommandPrompt,
		Message: spec.Stdin,
	}); wErr != nil {
		broken = true
		turn.fail(wErr)
		_ = pipeR.Close()
		<-consumeDone
		return proc.stderrString(), wErr
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	for {
		select {
		case <-turn.done:
			<-consumeDone
			turnErr := turn.getErr()
			if turnErr != nil {
				if proc.isDead() {
					broken = true
				}
				return proc.stderrString(), turnErr
			}
			return proc.stderrString(), consumeErr

		case <-consumeDone:
			select {
			case <-turn.done:
				if turnErr := turn.getErr(); turnErr != nil {
					if proc.isDead() {
						broken = true
					}
					return proc.stderrString(), turnErr
				}
				return proc.stderrString(), consumeErr
			default:
				_ = pipeR.Close()
				broken = true
				errToRecord := consumeErr
				if errToRecord == nil {
					errToRecord = errors.New("pi rpc stream consumer exited before agent_settled")
				}
				turn.fail(errToRecord)
				<-turn.done
				return proc.stderrString(), errToRecord
			}

		case resp := <-promptRespCh:
			if !resp.Success {
				msg := strings.TrimSpace(resp.Error)
				if msg == "" {
					msg = "rpc prompt command rejected"
				}
				turn.fail(errors.New(msg))
			}
			promptRespCh = nil

		case <-ctxDone:
			if abortErr := proc.abortTurn(turn, r.opts.AbortTimeout, r.opts.CloseGrace); abortErr != nil {
				broken = true
			}
			<-consumeDone
			return proc.stderrString(), ctx.Err()
		}
	}
}

// Steer injects a mid-run steering follow-up into an active RPC turn for sessionKey.
func (r *rpcRunner) Steer(ctx context.Context, sessionKey, text string) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return fmt.Errorf("%w: empty session key", sdk.ErrNoActiveRun)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("steer text must not be empty")
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errRPCRunnerClosed
	}
	proc := r.procs[key]
	r.mu.Unlock()
	if proc == nil {
		return fmt.Errorf("%w: %s", sdk.ErrNoActiveRun, key)
	}

	steerID := proc.nextCommandID(rpcCommandSteer)
	respCh := make(chan rpcResponse, 1)

	proc.mu.Lock()
	if proc.closed || proc.exited || !proc.busy || proc.activeTurn == nil {
		proc.mu.Unlock()
		return fmt.Errorf("%w: %s", sdk.ErrNoActiveRun, key)
	}
	turnDone := proc.activeTurn.done
	proc.pendingResp[steerID] = respCh
	proc.mu.Unlock()

	defer func() {
		proc.mu.Lock()
		delete(proc.pendingResp, steerID)
		proc.mu.Unlock()
	}()

	if err := proc.writeCommand(rpcCommand{
		ID:      steerID,
		Type:    rpcCommandSteer,
		Message: text,
	}); err != nil {
		r.evictIfSame(key, proc)
		return err
	}

	waitCtx := ctx
	if _, hasDeadline := waitCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(waitCtx, defaultRPCCommandTimeout)
		defer cancel()
	}

	select {
	case resp := <-respCh:
		if !resp.Success {
			msg := strings.TrimSpace(resp.Error)
			if msg == "" {
				msg = "rpc steer command rejected"
			}
			return errors.New(msg)
		}
		return nil
	case <-turnDone:
		return fmt.Errorf("%w: active turn settled before steer completed", sdk.ErrNoActiveRun)
	case <-proc.waitDone:
		r.evictIfSame(key, proc)
		return errors.New("pi rpc subprocess exited during steer")
	case <-waitCtx.Done():
		return waitCtx.Err()
	}
}

// Abort sends an abort command to the active RPC turn for sessionKey, force-killing
// and evicting the subprocess if it does not settle within AbortTimeout.
func (r *rpcRunner) Abort(_ context.Context, sessionKey string) error {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return fmt.Errorf("%w: empty session key", sdk.ErrNoActiveRun)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errRPCRunnerClosed
	}
	proc := r.procs[key]
	r.mu.Unlock()
	if proc == nil {
		return fmt.Errorf("%w: %s", sdk.ErrNoActiveRun, key)
	}

	proc.mu.Lock()
	turn := proc.activeTurn
	inactive := proc.closed || proc.exited || !proc.busy || turn == nil
	proc.mu.Unlock()
	if inactive {
		return fmt.Errorf("%w: %s", sdk.ErrNoActiveRun, key)
	}

	abortErr := proc.abortTurn(turn, r.opts.AbortTimeout, r.opts.CloseGrace)
	if abortErr != nil || proc.isDead() {
		r.evictIfSame(key, proc)
		proc.close(r.opts.CloseGrace)
	}
	return abortErr
}

// Close shuts down all pooled RPC subprocesses and stops the idle reaper goroutine.
func (r *rpcRunner) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		doneCh := r.reaperDone
		r.mu.Unlock()
		if doneCh != nil {
			<-doneCh
		}
		return nil
	}
	r.closed = true
	toClose := make([]*rpcProc, 0, len(r.procs))
	for k, proc := range r.procs {
		toClose = append(toClose, proc)
		delete(r.procs, k)
	}
	stopCh := r.reaperStop
	doneCh := r.reaperDone
	r.reaperStop = nil
	r.reaperDone = nil
	r.reaperRunning = false
	r.broadcastLocked()
	r.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	for _, proc := range toClose {
		proc.close(r.opts.CloseGrace)
	}
	if doneCh != nil {
		<-doneCh
	}
	return nil
}
