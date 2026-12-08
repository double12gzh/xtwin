package execrt

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
)

func TestAgentConcurrencyLimiterPerAgentMaxConcurrent(t *testing.T) {
	cfg := &config.Config{
		Agents: map[string]config.AgentConfig{
			"coder":    {MaxConcurrent: 2},
			"reviewer": {}, // falls back to DefaultAgentMaxConcurrent (4)
		},
	}
	lim := NewAgentConcurrencyLimiterFromConfig(cfg)
	if got := lim.LimitFor("coder"); got != 2 {
		t.Fatalf("expected coder limit 2, got %d", got)
	}
	if got := lim.LimitFor("reviewer"); got != config.DefaultAgentMaxConcurrent {
		t.Fatalf("expected reviewer default limit %d, got %d", config.DefaultAgentMaxConcurrent, got)
	}

	ctx := context.Background()
	r1, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatal(err)
	}
	defer r2()

	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, err := lim.Acquire(shortCtx, "coder"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected 3rd coder acquire to block and hit deadline, got %v", err)
	}

	// Unrelated agent "reviewer" must NOT be blocked by "coder" saturation.
	revCtx, revCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer revCancel()
	revRel, err := lim.Acquire(revCtx, "reviewer")
	if err != nil {
		t.Fatalf("expected reviewer acquire to succeed independently, got %v", err)
	}
	revRel()

	// Releasing one coder slot allows the next coder acquire to succeed.
	r1()
	r3, err := lim.Acquire(ctx, "coder")
	if err != nil {
		t.Fatalf("expected coder acquire after release to succeed, got %v", err)
	}
	r3()
}
