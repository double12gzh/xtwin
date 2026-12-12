package acp

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"sync"
)

const maxStderrBytes = 64 * 1024

// RunSpec captures a fully resolved ACP subprocess invocation after lockdown validation.
type RunSpec struct {
	Bin  string
	Args []string
	CWD  string
	Env  []string
}

// Stream represents a live bidirectional NDJSON connection to an ACP agent process
// or an offline replay harness.
type Stream interface {
	Send(line []byte) error
	Reader() io.Reader
	CloseStdin() error
	Wait() (stderr string, err error)
}

// Transport launches or attaches to an ACP NDJSON stream for a single Execute dispatch.
type Transport interface {
	Start(ctx context.Context, spec RunSpec) (Stream, error)
}

type stdioTransport struct{}

func (t *stdioTransport) Start(ctx context.Context, spec RunSpec) (Stream, error) {
	cmd := exec.CommandContext(ctx, spec.Bin, spec.Args...) // #nosec G204 -- user-configured ACP CLI binary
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
	var stderrBuf limitedBuffer
	stderrBuf.limit = maxStderrBytes
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}
	return &stdioStream{
		cmd:       cmd,
		stdin:     stdinPipe,
		stdout:    stdoutPipe,
		stderrBuf: &stderrBuf,
	}, nil
}

type stdioStream struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderrBuf *limitedBuffer

	writeMu sync.Mutex
	closed  bool
}

func (s *stdioStream) Send(line []byte) error {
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
	_, err := s.stdin.Write(payload)
	return err
}

func (s *stdioStream) Reader() io.Reader {
	return s.stdout
}

func (s *stdioStream) CloseStdin() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.stdin.Close()
}

func (s *stdioStream) Wait() (string, error) {
	_ = s.CloseStdin()
	err := s.cmd.Wait()
	return s.stderrBuf.String(), err
}

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.limit > 0 && b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
