package render

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestShouldShowProgress(t *testing.T) {
	cases := []struct {
		name        string
		format      string
		stderrIsTTY bool
		termEnv     string
		want        bool
	}{
		{name: "pretty_tty", format: FormatPretty, stderrIsTTY: true, termEnv: "xterm-256color", want: true},
		{name: "json_tty", format: FormatJSON, stderrIsTTY: true, termEnv: "xterm-256color", want: false},
		{name: "pretty_non_tty", format: FormatPretty, stderrIsTTY: false, termEnv: "xterm-256color", want: false},
		{name: "dumb_term", format: FormatPretty, stderrIsTTY: true, termEnv: "dumb", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM", tc.termEnv)
			got := ShouldShowProgress(tc.format, tc.stderrIsTTY)
			if got != tc.want {
				t.Fatalf("ShouldShowProgress(%q, %v) = %v, want %v", tc.format, tc.stderrIsTTY, got, tc.want)
			}
		})
	}
}

func TestProgressDisabledWritesNothing(t *testing.T) {
	var buf syncBuffer
	p := NewProgress("Running doctor", ProgressOptions{
		Writer:  &buf,
		Enabled: false,
		Delay:   -1,
	})
	p.Start()
	p.Update(1, 4, "probing")
	time.Sleep(30 * time.Millisecond)
	p.Stop()

	if got := buf.String(); got != "" {
		t.Fatalf("expected empty output when disabled, got %q", got)
	}
}

func TestProgressFastStopBeforeDelayWritesNothing(t *testing.T) {
	var buf syncBuffer
	p := NewProgress("Running doctor", ProgressOptions{
		Writer:  &buf,
		Enabled: true,
		Delay:   250 * time.Millisecond,
	})
	p.Start()
	p.Update(1, 3, "fast step")
	p.Stop()

	if got := buf.String(); got != "" {
		t.Fatalf("expected zero bytes when stopped before delay, got %q", got)
	}
}

func TestProgressDrawsStagesAndClearsOnStop(t *testing.T) {
	var buf syncBuffer
	p := NewProgress("Running doctor", ProgressOptions{
		Writer:   &buf,
		Enabled:  true,
		Color:    true,
		Delay:    -1,
		Interval: 10 * time.Millisecond,
	})
	p.Start()
	p.Update(2, 8, "probing remote nodes")

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), "probing remote nodes") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.Stop()
	// Verify Stop is idempotent.
	p.Stop()

	out := buf.String()
	plain := stripANSI(out)
	for _, want := range []string{"Running doctor", "[2/8]", "probing remote nodes"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected rendered progress to contain %q, got %q", want, plain)
		}
	}
	if !strings.HasSuffix(out, clearLineANSI) {
		t.Fatalf("expected progress output to clear final line with %q, got suffix %q", clearLineANSI, out)
	}
}

func TestProgressNoColorOmitsSGRCodes(t *testing.T) {
	var buf syncBuffer
	p := NewProgress("Checking plugins", ProgressOptions{
		Writer:   &buf,
		Enabled:  true,
		Color:    false,
		Delay:    -1,
		Interval: 10 * time.Millisecond,
	})
	p.Start()
	p.SetStage("probing hooks")

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), "probing hooks") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.Stop()

	out := buf.String()
	if !strings.Contains(out, clearLineANSI) {
		t.Fatalf("expected line clear sequence even when color=false, got %q", out)
	}
	if strings.Contains(out, "\x1b[33m") || strings.Contains(out, "\x1b[1m") || strings.Contains(out, "\x1b[2m") {
		t.Fatalf("expected no SGR color codes when color=false, got %q", out)
	}
}

func TestProgressConcurrentUpdatesRaceClean(t *testing.T) {
	var buf syncBuffer
	p := NewProgress("Running doctor", ProgressOptions{
		Writer:   &buf,
		Enabled:  true,
		Color:    false,
		Delay:    -1,
		Interval: 5 * time.Millisecond,
	})
	p.Start()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				p.Update(j, 20, fmt.Sprintf("worker-%d-step-%d", idx, j))
				p.SetStage(fmt.Sprintf("stage-%d-%d", idx, j))
			}
		}(i)
	}
	wg.Wait()
	p.Stop()

	if !strings.HasSuffix(buf.String(), clearLineANSI) {
		t.Fatalf("expected final clear sequence after concurrent updates")
	}
}

func TestProgressNilSafe(t *testing.T) {
	var p *Progress
	p.Start()
	p.Update(1, 2, "stage")
	p.SetStage("stage")
	p.Stop()
}
