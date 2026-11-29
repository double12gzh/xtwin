package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestGitHubAndGitCodeAdapters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"number":     7,
					"title":      "DEMO-7: add health check",
					"state":      "closed",
					"merged_at":  "2026-11-29T01:00:00Z",
					"head":       map[string]any{"ref": "bot/feat/DEMO-7-health"},
					"base":       map[string]any{"ref": "main"},
					"html_url":   "https://example.test/acme/demo/pull/7",
					"updated_at": "2026-11-29T01:00:00Z",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/pulls":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   8,
				"title":    "DEMO-8: new feature",
				"state":    "open",
				"html_url": "https://example.test/acme/demo/pull/8",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	for _, client := range []*Client{
		NewGitHub("tok", "GITHUB_TOKEN", srv.URL),
		NewGitCode("tok", "GITCODE_TOKEN", srv.URL),
	} {
		prs, err := client.ListPRs(context.Background(), "acme", "demo", "all", 10)
		if err != nil || len(prs) != 1 || !prs[0].Merged || prs[0].Number != 7 {
			t.Fatalf("%s ListPRs unexpected: %#v err=%v", client.Name(), prs, err)
		}
		created, err := client.CreatePR(context.Background(), sdk.CreatePRRequest{
			Owner: "acme", Repo: "demo", Head: "bot/feat/DEMO-8-feat", Base: "main", Title: "DEMO-8: new feature",
		})
		if err != nil || created.Number != 8 {
			t.Fatalf("%s CreatePR unexpected: %#v err=%v", client.Name(), created, err)
		}
	}
}

func TestValidateBranchName(t *testing.T) {
	if err := ValidateBranchName("bot/feat/PROJ-12-add-api", "bot", "PROJ"); err != nil {
		t.Fatalf("expected valid branch, got %v", err)
	}
	if err := ValidateBranchName("main", "bot", "PROJ"); err == nil {
		t.Fatal("expected invalid branch 'main' to fail")
	}
}
