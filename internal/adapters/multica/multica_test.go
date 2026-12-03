package multica

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestMulticaExecutorAndTruncateTitle(t *testing.T) {
	var (
		captured     []string
		descFilePath string
		descContent  string
	)
	ex := New(config.MulticaExecutorConfig{
		CLIBin:        "multica",
		Profile:       "desktop-api.multica.ai",
		WorkspaceID:   "ws-123",
		WorkspaceSlug: "acme",
	})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		captured = args
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "--description-file" {
				descFilePath = args[i+1]
				if b, rErr := os.ReadFile(descFilePath); rErr == nil {
					descContent = string(b)
				}
			}
		}
		return `{"id":"uuid-1","identifier":"ACME-9"}`, "", nil
	}

	res, err := ex.Execute(context.Background(), sdk.DispatchRequest{
		AgentName:        "worker",
		UntrustedContent: "Investigate timeout in /api/feed when limit=-5",
		RenderedPrompt:   "## Untrusted Input\nhello",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.ExternalID != "ACME-9" || res.Metadata["issue_url"] != "https://multica.ai/acme/issues/uuid-1" {
		t.Fatalf("unexpected multica result: %#v", res)
	}
	joined := strings.Join(captured, " ")
	if !strings.Contains(joined, "--workspace-id ws-123") ||
		!strings.Contains(joined, "--assignee worker") ||
		!strings.Contains(joined, "--description-file ") ||
		!strings.Contains(joined, "--allow-external-file") {
		t.Fatalf("unexpected CLI args: %s", joined)
	}
	if descContent != "## Untrusted Input\nhello" {
		t.Fatalf("expected temp description file to contain rendered prompt, got %q", descContent)
	}
	if descFilePath == "" {
		t.Fatalf("expected non-empty description file path")
	}
	if _, statErr := os.Stat(descFilePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp description file %q to be cleaned up, statErr=%v", descFilePath, statErr)
	}

	tr := TruncateTitle("check /api/feed when limit=-5 or limit=999", 24)
	if strings.Contains(tr, "lim…") {
		t.Fatalf("expected word-aware truncation without splitting 'limit', got %q", tr)
	}

	var acquires, releases int
	limCtx := sdk.WithSubprocessLimiter(context.Background(), func(_ context.Context, _ bool) (func(), error) {
		acquires++
		return func() { releases++ }, nil
	})
	if _, err := ex.Execute(limCtx, sdk.DispatchRequest{AgentName: "worker", RenderedPrompt: "body"}); err != nil {
		t.Fatalf("Execute with limiter failed: %v", err)
	}
	if acquires != 1 || releases != 1 {
		t.Fatalf("expected 1 subprocess acquire/release in MulticaExecutor, got acquires=%d releases=%d", acquires, releases)
	}
}
