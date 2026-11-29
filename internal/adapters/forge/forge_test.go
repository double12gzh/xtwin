package forge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/double12gzh/xtwin/internal/config"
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

func TestGitLabAdapterEndpointsAndNormalization(t *testing.T) {
	var (
		mu             sync.Mutex
		escapedPaths   []string
		listStates     []string
		createdPayload map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "glpat-test-token" {
			t.Errorf("expected PRIVATE-TOKEN header, got %q", got)
		}
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("did not expect Bearer Authorization header on GitLab request, got %q", auth)
		}

		mu.Lock()
		escapedPaths = append(escapedPaths, r.URL.EscapedPath())
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsub%2Fservice/merge_requests":
			mu.Lock()
			listStates = append(listStates, r.URL.Query().Get("state"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"iid":           17,
					"title":         "Add GitLab adapter",
					"state":         "opened",
					"source_branch": "agent/feat/XT-17-gl",
					"target_branch": "main",
					"web_url":       "https://gitlab.example.com/org/sub/service/-/merge_requests/17",
					"updated_at":    "2026-11-29T10:00:00Z",
				},
			})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsub%2Fservice/merge_requests/18":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":               18,
				"title":             "Squashed MR",
				"state":             "closed",
				"squash_commit_sha": "deadbeef1234",
				"source_branch":     "agent/feat/XT-18-squash",
				"target_branch":     "main",
			})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsub%2Fservice/merge_requests/19":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":              19,
				"title":            "Merged MR",
				"state":            "merged",
				"merge_commit_sha": "cafebabe5678",
				"source_branch":    "agent/feat/XT-19-merge",
				"target_branch":    "main",
			})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsub%2Fservice/merge_requests/20":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":              20,
				"title":            "Opened MR",
				"state":            "opened",
				"merge_commit_sha": "should-ignore-while-opened",
				"source_branch":    "agent/feat/XT-20-open",
				"target_branch":    "main",
			})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsub%2Fservice/merge_requests":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			createdPayload = payload
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":           21,
				"title":         payload["title"],
				"state":         "opened",
				"source_branch": payload["source_branch"],
				"target_branch": payload["target_branch"],
				"web_url":       "https://gitlab.example.com/org/sub/service/-/merge_requests/21",
			})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsub%2Fservice/merge_requests/17/notes":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":         101,
					"body":       "Looks good!",
					"created_at": "2026-11-29T10:05:00Z",
					"author": map[string]any{
						"username": "alice",
						"name":     "Alice",
					},
				},
				{
					"id":         102,
					"body":       "Second note",
					"created_at": "2026-11-29T10:06:00Z",
					"author": map[string]any{
						"name": "Bob Display",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewGitLab("glpat-test-token", "GITLAB_TOKEN", srv.URL+"/api/v4")
	if client.Name() != KindGitLab {
		t.Fatalf("expected Name()=%q, got %q", KindGitLab, client.Name())
	}
	if h := client.Health(context.Background()); h.State != sdk.HealthHealthy {
		t.Fatalf("expected healthy report, got %#v", h)
	}
	if h := NewGitLab("", "", "").Health(context.Background()); h.State != sdk.HealthWarning {
		t.Fatalf("expected warning report when token missing, got %#v", h)
	}

	prs, err := client.ListPRs(context.Background(), "org/sub", "service", "open", 10)
	if err != nil {
		t.Fatalf("ListPRs failed: %v", err)
	}
	if len(prs) != 1 || prs[0].Number != 17 || prs[0].Head != "agent/feat/XT-17-gl" || prs[0].Base != "main" || prs[0].State != "opened" {
		t.Fatalf("unexpected ListPRs result: %#v", prs)
	}
	if _, err := client.ListPRs(context.Background(), "org/sub", "service", "", 10); err != nil {
		t.Fatalf("ListPRs empty state failed: %v", err)
	}

	mu.Lock()
	gotStates := append([]string(nil), listStates...)
	mu.Unlock()
	if !reflect.DeepEqual(gotStates, []string{"opened", "opened"}) {
		t.Fatalf("expected state open/empty mapped to opened, got %v", gotStates)
	}

	squashed, err := client.GetPR(context.Background(), "org/sub", "service", 18)
	if err != nil || !squashed.Merged {
		t.Fatalf("expected squash_commit_sha MR to be merged, got %#v err=%v", squashed, err)
	}
	if wantURL := srv.URL + "/org/sub/service/-/merge_requests/18"; squashed.HTMLURL != wantURL {
		t.Fatalf("expected derived GitLab fallback URL %q, got %q", wantURL, squashed.HTMLURL)
	}

	mergedMR, err := client.GetPR(context.Background(), "org/sub", "service", 19)
	if err != nil || !mergedMR.Merged || mergedMR.State != "merged" {
		t.Fatalf("expected state=merged MR to be merged, got %#v err=%v", mergedMR, err)
	}

	openMR, err := client.GetPR(context.Background(), "org/sub", "service", 20)
	if err != nil || openMR.Merged {
		t.Fatalf("expected opened MR to remain unmerged, got %#v err=%v", openMR, err)
	}

	created, err := client.CreatePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org/sub",
		Repo:  "service",
		Head:  "agent/feat/XT-21-safe",
		Base:  "main",
		Title: "Draft: Safe MR",
		Body:  "Overview\n/merge\n  /approve\n/label ~bug",
		Draft: false,
	})
	if err != nil || created.Number != 21 {
		t.Fatalf("CreatePR failed: %#v err=%v", created, err)
	}

	mu.Lock()
	payload := createdPayload
	mu.Unlock()
	if draftVal, _ := payload["draft"].(bool); !draftVal {
		t.Fatalf("expected draft=true when title has Draft: prefix, got %#v", payload)
	}
	desc, _ := payload["description"].(string)
	if strings.Contains(desc, "\n/merge") || strings.Contains(desc, "\n  /approve") || strings.Contains(desc, "\n/label") {
		t.Fatalf("expected quick actions sanitized in description, got %q", desc)
	}
	if !strings.Contains(desc, `\/merge`) || !strings.Contains(desc, `\/approve`) || !strings.Contains(desc, `\/label`) {
		t.Fatalf("expected backslash-escaped quick actions in description, got %q", desc)
	}

	// Verify SetBlockQuickActions(false) preserves raw description.
	client.SetBlockQuickActions(false)
	rawBody := "Overview\n/merge\n/approve"
	if _, err := client.CreatePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org/sub",
		Repo:  "service",
		Head:  "agent/feat/XT-22-raw",
		Base:  "main",
		Title: "Raw MR",
		Body:  rawBody,
	}); err != nil {
		t.Fatalf("CreatePR with blockQuickActions=false failed: %v", err)
	}
	mu.Lock()
	rawPayload := createdPayload
	mu.Unlock()
	if gotDesc, _ := rawPayload["description"].(string); gotDesc != rawBody {
		t.Fatalf("expected raw description %q when disabled, got %q", rawBody, gotDesc)
	}

	notes, err := client.ListComments(context.Background(), "org/sub", "service", 17)
	if err != nil || len(notes) != 2 {
		t.Fatalf("ListComments failed: %#v err=%v", notes, err)
	}
	if notes[0].Author != "alice" || notes[0].Body != "Looks good!" || notes[1].Author != "Bob Display" {
		t.Fatalf("unexpected notes mapping: %#v", notes)
	}

	mu.Lock()
	pathsCopy := append([]string(nil), escapedPaths...)
	mu.Unlock()
	for _, p := range pathsCopy {
		if !strings.Contains(p, "/projects/org%2Fsub%2Fservice/") {
			t.Fatalf("expected URL-escaped nested project path %%2F on wire, got %q", p)
		}
	}
}

func TestForRepoGitLabAndQuickActionsConfig(t *testing.T) {
	t.Setenv("MY_GL_TOKEN", "glpat-from-env")

	var gotDesc string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		gotDesc, _ = payload["description"].(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"iid": 1, "state": "opened"})
	}))
	defer srv.Close()

	// Default BlockQuickActions (nil -> true)
	fgDefault, err := ForRepo(config.RepoConfig{
		Forge:    KindGitLab,
		APIBase:  srv.URL + "/api/v4",
		Owner:    "acme",
		Repo:     "demo",
		TokenEnv: "MY_GL_TOKEN",
	})
	if err != nil {
		t.Fatalf("ForRepo gitlab failed: %v", err)
	}
	if fgDefault.Name() != KindGitLab {
		t.Fatalf("expected forge name gitlab, got %q", fgDefault.Name())
	}
	if _, err := fgDefault.CreatePR(context.Background(), sdk.CreatePRRequest{
		Owner: "acme", Repo: "demo", Head: "feat", Base: "main", Title: "T", Body: "/merge",
	}); err != nil {
		t.Fatalf("CreatePR default failed: %v", err)
	}
	if gotDesc != `\/merge` {
		t.Fatalf("expected default block_quick_actions=true to sanitize /merge, got %q", gotDesc)
	}

	// Explicit BlockQuickActions = false
	bqaFalse := false
	fgRaw, err := ForRepo(config.RepoConfig{
		Forge:             KindGitLab,
		APIBase:           srv.URL + "/api/v4",
		Owner:             "acme",
		Repo:              "demo",
		TokenEnv:          "MY_GL_TOKEN",
		BlockQuickActions: &bqaFalse,
	})
	if err != nil {
		t.Fatalf("ForRepo gitlab raw failed: %v", err)
	}
	if _, err := fgRaw.CreatePR(context.Background(), sdk.CreatePRRequest{
		Owner: "acme", Repo: "demo", Head: "feat", Base: "main", Title: "T", Body: "/merge",
	}); err != nil {
		t.Fatalf("CreatePR explicit false failed: %v", err)
	}
	if gotDesc != "/merge" {
		t.Fatalf("expected block_quick_actions=false to preserve /merge, got %q", gotDesc)
	}

	if _, err := ForRepo(config.RepoConfig{Forge: "bitbucket"}); err == nil {
		t.Fatal("expected unsupported forge error")
	}
}

func TestForgeErrorSecretRedaction(t *testing.T) {
	const glToken = "glpat-super-secret-xyz"
	const ghToken = "ghp_superSecretGitHubToken123456"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("case") {
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid token ` + glToken + `"}`))
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom ` + glToken + ` and ` + ghToken + `"}`))
		default:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream failed with custom-secret-token-999"))
		}
	}))
	defer srv.Close()

	gl := NewGitLab(glToken, "GITLAB_TOKEN", srv.URL+"/api/v4")
	for _, tc := range []string{"401", "500"} {
		err := gl.doJSON(context.Background(), http.MethodGet, srv.URL+"/api/v4/projects/a%2Fb/merge_requests", map[string]string{"case": tc}, nil, nil)
		if err == nil {
			t.Fatalf("expected error for HTTP %s", tc)
		}
		if strings.Contains(err.Error(), glToken) || strings.Contains(err.Error(), ghToken) {
			t.Fatalf("secret token leaked in error for case %s: %s", tc, err.Error())
		}
		if !strings.Contains(err.Error(), redactedMask) {
			t.Fatalf("expected redacted mask in error for case %s: %s", tc, err.Error())
		}
	}

	custom := NewGitLab("custom-secret-token-999", "GITLAB_TOKEN", srv.URL+"/api/v4")
	err := custom.doJSON(context.Background(), http.MethodGet, srv.URL+"/api/v4/projects/a%2Fb/merge_requests", nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for HTTP 502")
	}
	if strings.Contains(err.Error(), "custom-secret-token-999") {
		t.Fatalf("client token leaked in error: %s", err.Error())
	}
}

func TestSanitizeForgeMarkdown(t *testing.T) {
	if out, blocked := SanitizeForgeMarkdown(""); out != "" || len(blocked) != 0 {
		t.Fatalf("expected empty output for empty input, got (%q, %v)", out, blocked)
	}

	clean := "Normal text with /merge in the middle\nPath /usr/local/bin/xtwin\n/merged is not a quick action"
	if out, blocked := SanitizeForgeMarkdown(clean); out != clean || len(blocked) != 0 {
		t.Fatalf("expected clean text untouched, got (%q, %v)", out, blocked)
	}

	input := strings.Join([]string{
		"Summary line with /merge mid-line",
		"/merge",
		"  /APPROVE",
		"\t/label ~bug ~p0",
		"/assign @all\r",
		"/usr/local/bin",
		"/close",
		"/merge",
		"/lgtm",
		"/hold",
	}, "\n")

	sanitized, blocked := SanitizeForgeMarkdown(input)
	wantLines := []string{
		"Summary line with /merge mid-line",
		`\/merge`,
		`  \/APPROVE`,
		"\t" + `\/label ~bug ~p0`,
		`\/assign @all` + "\r",
		"/usr/local/bin",
		`\/close`,
		`\/merge`,
		`\/lgtm`,
		`\/hold`,
	}
	want := strings.Join(wantLines, "\n")
	if sanitized != want {
		t.Fatalf("sanitized mismatch:\ngot:\n%q\nwant:\n%q", sanitized, want)
	}

	wantBlocked := []string{"/merge", "/approve", "/label", "/assign", "/close", "/lgtm", "/hold"}
	if !reflect.DeepEqual(blocked, wantBlocked) {
		t.Fatalf("blocked commands mismatch: got %v, want %v", blocked, wantBlocked)
	}

	// Idempotency check.
	second, secondBlocked := SanitizeForgeMarkdown(sanitized)
	if second != sanitized || len(secondBlocked) != 0 {
		t.Fatalf("expected idempotent second pass, got (%q, %v)", second, secondBlocked)
	}
}

func TestForgeHTTPErrorSnippetUTF8SafeTruncation(t *testing.T) {
	// Place a 3-byte UTF-8 rune ("中") straddling the 240-byte boundary.
	body := strings.Repeat("a", 239) + strings.Repeat("中", 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	client := NewGitHub("tok", "GITHUB_TOKEN", srv.URL)
	_, err := client.ListPRs(context.Background(), "acme", "demo", "open", 10)
	if err == nil {
		t.Fatal("expected HTTP 400 error")
	}
	if !utf8.ValidString(err.Error()) {
		t.Fatalf("expected valid UTF-8 error message, got %q", err.Error())
	}
	if !strings.HasSuffix(err.Error(), "...") {
		t.Fatalf("expected truncated error snippet ending with ..., got %q", err.Error())
	}
}
