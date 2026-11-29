package multica

import (
	"context"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestMulticaExecutorAndTruncateTitle(t *testing.T) {
	var captured []string
	ex := New(config.MulticaExecutorConfig{
		CLIBin:        "multica",
		Profile:       "desktop-api.multica.ai",
		WorkspaceID:   "ws-123",
		WorkspaceSlug: "acme",
	})
	ex.execFn = func(_ context.Context, _ string, args []string) (string, string, error) {
		captured = args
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
	if !strings.Contains(joined, "--workspace-id ws-123") || !strings.Contains(joined, "--assignee worker") {
		t.Fatalf("unexpected CLI args: %s", joined)
	}

	tr := TruncateTitle("check /api/feed when limit=-5 or limit=999", 24)
	if strings.Contains(tr, "lim…") {
		t.Fatalf("expected word-aware truncation without splitting 'limit', got %q", tr)
	}
}
