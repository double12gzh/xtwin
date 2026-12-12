package pi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
)

const maxStderrBytes = 64 * 1024

type jsonRunner struct{}

func (r *jsonRunner) Run(ctx context.Context, spec RunSpec, consume func(stdout io.Reader) error) (string, error) {
	cmd := exec.CommandContext(ctx, spec.Bin, spec.Args...) // #nosec G204 -- user-configured pi/omp CLI
	if spec.CWD != "" {
		cmd.Dir = spec.CWD
	}
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}
	cmd.Stdin = strings.NewReader(spec.Stdin)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderrBuf limitedBuffer
	stderrBuf.limit = maxStderrBytes
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return "", err
	}
	consumeErr := consume(stdoutPipe)
	waitErr := cmd.Wait()
	if consumeErr != nil {
		return stderrBuf.String(), consumeErr
	}
	return stderrBuf.String(), waitErr
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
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

func (b *limitedBuffer) String() string { return b.buf.String() }

func isExitCode(err error, code int) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee != nil {
		return ee.ExitCode() == code
	}
	return false
}
