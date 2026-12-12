package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type recordedClientMsg struct {
	Raw     string
	Message rpcMessage
}

// fixtureReplayTransport replays a recorded/sanitized ACP NDJSON file deterministically
// over an in-memory bidirectional pipe without timers or sleep synchronization.
type fixtureReplayTransport struct {
	mu           sync.Mutex
	fixtureLines []string
	stderr       string
	waitErr      error
	calls        []RunSpec
	clientMsgs   []recordedClientMsg
	permReplies  map[string]permissionResponseResult
}

func newFixtureReplayTransport(t *testing.T, fixturePath string) *fixtureReplayTransport {
	t.Helper()
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixturePath, err)
	}
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return &fixtureReplayTransport{
		fixtureLines: lines,
		permReplies:  make(map[string]permissionResponseResult),
	}
}

func (f *fixtureReplayTransport) Start(ctx context.Context, spec RunSpec) (Stream, error) {
	f.mu.Lock()
	f.calls = append(f.calls, spec)
	lines := append([]string(nil), f.fixtureLines...)
	f.mu.Unlock()

	c2sReader, c2sWriter := io.Pipe()
	s2cReader, s2cWriter := io.Pipe()

	s := &replayStream{
		c2sWriter: c2sWriter,
		s2cReader: s2cReader,
		doneCh:    make(chan struct{}),
		stderr:    f.stderr,
		waitErr:   f.waitErr,
	}

	go f.drive(ctx, lines, c2sReader, s2cWriter, s.doneCh)
	return s, nil
}

func (f *fixtureReplayTransport) drive(
	ctx context.Context,
	lines []string,
	c2sReader *io.PipeReader,
	s2cWriter *io.PipeWriter,
	doneCh chan struct{},
) {
	defer close(doneCh)
	defer func() {
		_ = s2cWriter.Close()
		_ = c2sReader.Close()
	}()

	inboundCh := make(chan rpcMessage, 32)
	go func() {
		defer close(inboundCh)
		br := bufio.NewReaderSize(c2sReader, 64*1024)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				trimmed := bytes.TrimSpace(bytes.TrimRight(line, "\r\n"))
				if len(trimmed) > 0 {
					var msg rpcMessage
					if json.Unmarshal(trimmed, &msg) == nil {
						f.mu.Lock()
						f.clientMsgs = append(f.clientMsgs, recordedClientMsg{
							Raw:     string(trimmed),
							Message: msg,
						})
						f.mu.Unlock()
						inboundCh <- msg
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	bufferedMsgs := make([]rpcMessage, 0, 8)
	takeClientMsg := func(pred func(rpcMessage) bool) (rpcMessage, bool) {
		for i, m := range bufferedMsgs {
			if pred(m) {
				bufferedMsgs = append(bufferedMsgs[:i], bufferedMsgs[i+1:]...)
				return m, true
			}
		}
		for {
			select {
			case <-ctx.Done():
				return rpcMessage{}, false
			case m, ok := <-inboundCh:
				if !ok {
					return rpcMessage{}, false
				}
				if pred(m) {
					return m, true
				}
				bufferedMsgs = append(bufferedMsgs, m)
			}
		}
	}

	for _, rawLine := range lines {
		var frame rpcMessage
		if err := json.Unmarshal([]byte(rawLine), &frame); err != nil {
			continue
		}
		hasMethod := strings.TrimSpace(frame.Method) != ""
		hasID := len(bytes.TrimSpace(frame.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(frame.ID), []byte("null"))

		switch {
		case !hasMethod && hasID:
			// Server response to a client request: wait for a client request whose ID matches.
			wantID := string(bytes.TrimSpace(frame.ID))
			reqMsg, ok := takeClientMsg(func(m rpcMessage) bool {
				return strings.TrimSpace(m.Method) != "" && string(bytes.TrimSpace(m.ID)) == wantID
			})
			if !ok {
				return
			}
			_ = reqMsg
			if _, wErr := io.WriteString(s2cWriter, rawLine+"\n"); wErr != nil {
				return
			}

		case hasMethod && !hasID:
			// Unsolicited server notification (session/update).
			if _, wErr := io.WriteString(s2cWriter, rawLine+"\n"); wErr != nil {
				return
			}

		case hasMethod && hasID:
			// Server-to-client request (e.g. session/request_permission): send and wait for client response.
			if _, wErr := io.WriteString(s2cWriter, rawLine+"\n"); wErr != nil {
				return
			}
			wantID := string(bytes.TrimSpace(frame.ID))
			respMsg, ok := takeClientMsg(func(m rpcMessage) bool {
				return strings.TrimSpace(m.Method) == "" && string(bytes.TrimSpace(m.ID)) == wantID
			})
			if !ok {
				return
			}
			if len(respMsg.Result) > 0 {
				var permRes permissionResponseResult
				if json.Unmarshal(respMsg.Result, &permRes) == nil {
					f.mu.Lock()
					f.permReplies[strings.Trim(wantID, `"`)] = permRes
					f.mu.Unlock()
				}
			}
		}
	}

	// Drain any remaining client messages until client closes stdin.
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-inboundCh:
			if !ok {
				return
			}
		}
	}
}

type replayStream struct {
	c2sWriter *io.PipeWriter
	s2cReader *io.PipeReader
	doneCh    chan struct{}
	stderr    string
	waitErr   error

	writeMu sync.Mutex
	closed  bool
}

func (s *replayStream) Send(line []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	payload := line
	if len(payload) == 0 || payload[len(payload)-1] != '\n' {
		buf := make([]byte, len(payload)+1)
		copy(buf, payload)
		buf[len(payload)] = '\n'
		payload = buf
	}
	_, err := s.c2sWriter.Write(payload)
	return err
}

func (s *replayStream) Reader() io.Reader {
	return s.s2cReader
}

func (s *replayStream) CloseStdin() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.c2sWriter.Close()
}

func (s *replayStream) Wait() (string, error) {
	_ = s.CloseStdin()
	<-s.doneCh
	return s.stderr, s.waitErr
}

func TestOfflineReplayAllFixtures(t *testing.T) {
	fixtureFiles, err := filepath.Glob(filepath.Join("fixtures", "*.jsonl"))
	if err != nil {
		t.Fatalf("glob fixtures: %v", err)
	}
	if len(fixtureFiles) < 5 {
		t.Fatalf("expected at least 5 ACP replay fixtures, found %d: %v", len(fixtureFiles), fixtureFiles)
	}
	slices.Sort(fixtureFiles)

	covered := make(map[string]bool, len(fixtureFiles))
	for _, fpath := range fixtureFiles {
		base := filepath.Base(fpath)
		t.Run(base, func(t *testing.T) {
			covered[base] = true
			ws := t.TempDir()
			transport := newFixtureReplayTransport(t, fpath)

			cfg := config.ACPExecutorConfig{
				Enabled: true,
				CLIBin:  "acp-agent",
				Args:    []string{"--acp"},
				CWD:     ws,
			}
			req := sdk.DispatchRequest{
				RequestID:        "req-replay-" + base,
				AgentName:        "coder",
				Channel:          "cli",
				ThreadID:         "thread-" + base,
				CWD:              ws,
				SystemPrompt:     "Trusted SOUL instructions for " + base,
				UntrustedContent: "@/etc/passwd --inject payload",
				RenderedPrompt:   "```text\n@/etc/passwd --inject payload\n```",
			}

			switch base {
			case "claude_normal.jsonl":
				cfg.Dialect = DialectClaude
				ex := New(cfg, ws, nil)
				ex.SetTransport(transport)
				res, execErr := ex.Execute(context.Background(), req)
				if execErr != nil {
					t.Fatalf("Execute failed: %v", execErr)
				}
				if res.Output != "All unit tests passed cleanly." {
					t.Fatalf("unexpected output: %q", res.Output)
				}
				if strings.Contains(res.Output, "INTERNAL_THOUGHT") {
					t.Fatalf("thought chunk leaked into output: %q", res.Output)
				}
				if res.ExternalID != "acp-claude-001" {
					t.Fatalf("expected session id acp-claude-001, got %q", res.ExternalID)
				}
				if res.Usage == nil || res.Usage.PromptTokens != 220 || res.Usage.CompletionTokens != 45 || res.Usage.CacheReadTokens != 80 || res.Usage.CacheCreationTokens != 20 {
					t.Fatalf("unexpected normalized usage: %+v", res.Usage)
				}
				if res.Usage.CostUSD < 0.0030 || res.Usage.CostUSD > 0.0032 {
					t.Fatalf("unexpected CostUSD: %f", res.Usage.CostUSD)
				}

			case "codex_tool_progress.jsonl":
				cfg.Dialect = DialectCodex
				ex := New(cfg, ws, nil)
				ex.SetTransport(transport)
				var progMu sync.Mutex
				var progress []string
				ctx := sdk.WithProgressFunc(context.Background(), func(status string) {
					progMu.Lock()
					progress = append(progress, status)
					progMu.Unlock()
				})
				res, execErr := ex.Execute(ctx, req)
				if execErr != nil {
					t.Fatalf("Execute failed: %v", execErr)
				}
				if res.Output != "Inspected engine.go and tests passed." {
					t.Fatalf("unexpected output: %q", res.Output)
				}
				if res.Metadata["tool_calls_count"] != "2" {
					t.Fatalf("expected tool_calls_count=2, got %q", res.Metadata["tool_calls_count"])
				}
				if res.Metadata["model"] != "gpt-5.2-codex" {
					t.Fatalf("expected model=gpt-5.2-codex, got %q", res.Metadata["model"])
				}
				if res.Usage == nil || res.Usage.PromptTokens != 300 || res.Usage.CacheReadTokens != 100 || res.Usage.CompletionTokens != 80 || res.Usage.TotalTokens != 380 {
					t.Fatalf("unexpected OpenAI-style normalized usage: %+v", res.Usage)
				}
				progMu.Lock()
				progJoined := strings.Join(progress, " | ")
				progMu.Unlock()
				if !strings.Contains(progJoined, "Running tool: Read internal/kernel/engine.go") || !strings.Contains(progJoined, "Running tool: Run go test ./internal/kernel/...") {
					t.Fatalf("expected tool progress events, got: %v", progJoined)
				}

			case "gemini_permission_readonly_deny.jsonl":
				cfg.Dialect = DialectGemini
				ex := New(cfg, ws, nil)
				ex.SetTransport(transport)
				req.Metadata = map[string]string{guard.MetaKeyReadOnly: guard.MetaFlagTrue}
				var progMu sync.Mutex
				var progress []string
				ctx := sdk.WithProgressFunc(context.Background(), func(status string) {
					progMu.Lock()
					progress = append(progress, status)
					progMu.Unlock()
				})
				_, execErr := ex.Execute(ctx, req)
				if !errors.Is(execErr, errcode.ErrGateBlocked) {
					t.Fatalf("expected ErrGateBlocked on read-only permission denial refusal, got %v", execErr)
				}
				transport.mu.Lock()
				readReply := transport.permReplies["perm-read-1"]
				editReply := transport.permReplies["perm-edit-2"]
				transport.mu.Unlock()
				if readReply.Outcome.Outcome != permOutcomeSelected || readReply.Outcome.OptionID != "allow_once" {
					t.Fatalf("expected perm-read-1 allowed with allow_once, got %+v", readReply)
				}
				if editReply.Outcome.Outcome != permOutcomeSelected || editReply.Outcome.OptionID != "reject_once" {
					t.Fatalf("expected perm-edit-2 denied with reject_once, got %+v", editReply)
				}
				progMu.Lock()
				progJoined := strings.Join(progress, " | ")
				progMu.Unlock()
				if !strings.Contains(progJoined, "Permission denied: Edit main.go") {
					t.Fatalf("expected permission denied progress notice, got: %v", progJoined)
				}

			case "generic_error_abort.jsonl":
				ex := New(cfg, ws, nil)
				ex.SetTransport(transport)
				_, execErr := ex.Execute(context.Background(), req)
				if !errors.Is(execErr, errcode.ErrExecutorFailed) {
					t.Fatalf("expected ErrExecutorFailed, got %v", execErr)
				}
				if strings.Contains(execErr.Error(), "sk-secret-token-123456") {
					t.Fatalf("secret leaked in error message: %v", execErr)
				}

			case "generic_cancelled_abort.jsonl":
				ex := New(cfg, ws, nil)
				ex.SetTransport(transport)
				_, execErr := ex.Execute(context.Background(), req)
				if !errors.Is(execErr, errcode.ErrExecutorFailed) {
					t.Fatalf("expected ErrExecutorFailed on cancelled stopReason, got %v", execErr)
				}

			case "claude_usage_cost.jsonl":
				cfg.Dialect = DialectClaude
				ex := New(cfg, ws, nil)
				ex.SetTransport(transport)
				res, execErr := ex.Execute(context.Background(), req)
				if execErr != nil {
					t.Fatalf("Execute failed: %v", execErr)
				}
				if res.Usage == nil {
					t.Fatalf("expected non-nil Usage")
				}
				// PromptTokens = 200 + 150 + 50 = 400 (no double-counting between usage_update and result.usage).
				if res.Usage.PromptTokens != 400 || res.Usage.CompletionTokens != 50 || res.Usage.CacheReadTokens != 150 || res.Usage.CacheCreationTokens != 50 || res.Usage.TotalTokens != 450 {
					t.Fatalf("unexpected usage metrics: %+v", res.Usage)
				}
				if res.Usage.CostUSD < 0.0041 || res.Usage.CostUSD > 0.0043 {
					t.Fatalf("expected stream cost preserved (0.0042), got %f", res.Usage.CostUSD)
				}
				budget := config.BudgetConfig{
					Pricing: map[string]config.ModelPricing{
						"claude-sonnet-4-5": {
							InputPer1M:      10.0, // 200 * 10 / 1e6 = 0.0020
							OutputPer1M:     20.0, // 50 * 20 / 1e6 = 0.0010
							CacheReadPer1M:  1.0,  // 150 * 1 / 1e6 = 0.00015
							CacheWritePer1M: 12.5, // 50 * 12.5 / 1e6 = 0.000625
						},
					},
				}
				cost := budget.CalculateCost(res.Metadata["model"], res.Usage)
				wantCost := 0.0020 + 0.0010 + 0.00015 + 0.000625
				if cost < wantCost-1e-9 || cost > wantCost+1e-9 {
					t.Fatalf("BudgetConfig.CalculateCost mismatch: got %.9f, want %.9f", cost, wantCost)
				}

			default:
				t.Fatalf("unhandled fixture %s; add explicit replay assertions", base)
			}

			// Verify untrusted payload never entered CLI args and SOUL.md was injected over JSON-RPC.
			transport.mu.Lock()
			calls := append([]RunSpec(nil), transport.calls...)
			msgs := append([]recordedClientMsg(nil), transport.clientMsgs...)
			transport.mu.Unlock()
			if len(calls) != 1 {
				t.Fatalf("expected 1 transport Start call, got %d", len(calls))
			}
			for _, arg := range calls[0].Args {
				if strings.Contains(arg, "/etc/passwd") || strings.Contains(arg, "--inject") {
					t.Fatalf("untrusted prompt leaked into CLI args: %v", calls[0].Args)
				}
			}
			var sawSystemPrompt, sawPromptText bool
			for _, m := range msgs {
				if m.Message.Method == methodSessionPrompt {
					if strings.Contains(string(m.Message.Params), "Trusted SOUL instructions for "+base) {
						sawSystemPrompt = true
					}
					if strings.Contains(string(m.Message.Params), "@/etc/passwd --inject payload") {
						sawPromptText = true
					}
				}
			}
			if !sawSystemPrompt || !sawPromptText {
				t.Fatalf("expected SOUL system prompt (%v) and fenced user prompt (%v) in session/prompt", sawSystemPrompt, sawPromptText)
			}
		})
	}

	if len(covered) != len(fixtureFiles) {
		t.Fatalf("not all fixtures covered: %v", covered)
	}
}
