package orca

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestOrcaExecutor(t *testing.T) {
	var captured []string
	ex := New(config.OrcaExecutorConfig{CLIBin: "orca", Sender: "xtwin-test"})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		captured = args
		return `{"ok":true,"message_id":"orca-msg-99"}`, "", nil
	}

	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		RequestID:      "req-orca-1",
		AgentName:      "worker",
		RenderedPrompt: "compact prompt body",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.Executor != "orca" || !res.AsyncPending || res.ExternalID != "orca-msg-99" {
		t.Fatalf("expected AsyncPending=true and ExternalID=orca-msg-99, got %#v", res)
	}
	if !strings.Contains(res.Output, `"orca-msg-99"`) {
		t.Fatalf("unexpected orca output: %#v", res)
	}
	joined := strings.Join(captured, " ")
	if !strings.Contains(joined, "--to bot:worker") || !strings.Contains(joined, "--from xtwin-test") {
		t.Fatalf("unexpected orca args: %s", joined)
	}

	// Receipt without external ID still marks AsyncPending: true.
	ex.execFn = func(_ context.Context, _ string, _ []string) (string, string, error) {
		return `{"ok":true}`, "", nil
	}
	var acquires, releases int
	limCtx := sdk.WithSubprocessLimiter(context.Background(), func(_ context.Context, _ bool) (func(), error) {
		acquires++
		return func() { releases++ }, nil
	})
	resNoID, err := ex.Execute(limCtx, sdk.DispatchRequest{RequestID: "req-orca-2", AgentName: "worker", RenderedPrompt: "body"})
	if err != nil {
		t.Fatalf("Execute with limiter failed: %v", err)
	}
	if !resNoID.AsyncPending || resNoID.ExternalID != "" {
		t.Fatalf("expected AsyncPending=true and empty ExternalID when CLI omits ID, got %#v", resNoID)
	}
	if acquires != 1 || releases != 1 {
		t.Fatalf("expected 1 subprocess acquire/release in OrcaExecutor, got acquires=%d releases=%d", acquires, releases)
	}
}

func TestOrcaExecutorCapabilitiesContract(t *testing.T) {
	ex := New(config.OrcaExecutorConfig{CLIBin: "orca"})
	caps := sdk.ResolveExecutorCapabilities(ex)
	want := sdk.ExecutorCapabilities{
		RequiresSubprocess: true,
		AsyncDispatch:      true,
	}
	if caps != want {
		t.Fatalf("OrcaExecutor capabilities mismatch: got %+v want %+v", caps, want)
	}
	if caps.SupportsTaskBinding() {
		t.Fatalf("expected async OrcaExecutor SupportsTaskBinding=false")
	}
}
