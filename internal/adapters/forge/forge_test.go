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
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]map[string]any{})
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		gotDesc, _ = payload["description"].(string)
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
		`\/assign @all`,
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

func TestSanitizeForgeMarkdownHardening(t *testing.T) {
	cases := []struct {
		name        string
		input       string
		wantOut     string
		wantBlocked []string
	}{
		{
			name:        "bare_cr_smuggling_ready",
			input:       "safe\r/ready",
			wantOut:     "safe\n" + `\/ready`,
			wantBlocked: []string{"/ready"},
		},
		{
			name:        "crlf_smuggling_approve",
			input:       "safe\r\n/approve",
			wantOut:     "safe\n" + `\/approve`,
			wantBlocked: []string{"/approve"},
		},
		{
			name:        "unicode_line_and_paragraph_separators",
			input:       "safe\u2028/ready\u2029/close",
			wantOut:     "safe\n" + `\/ready` + "\n" + `\/close`,
			wantBlocked: []string{"/ready", "/close"},
		},
		{
			name:        "blockquote_prefixed_quick_actions",
			input:       "> /merge\n>> /approve\n>/ready\n  > > /lgtm\n> /usr/local/bin",
			wantOut:     "> " + `\/merge` + "\n>> " + `\/approve` + "\n>" + `\/ready` + "\n  > > " + `\/lgtm` + "\n> /usr/local/bin",
			wantBlocked: []string{"/merge", "/approve", "/ready", "/lgtm"},
		},
		{
			name:        "clean_crlf_normalized",
			input:       "line1\r\nline2\rline3",
			wantOut:     "line1\nline2\nline3",
			wantBlocked: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, blocked := SanitizeForgeMarkdown(tc.input)
			if out != tc.wantOut {
				t.Fatalf("sanitized mismatch:\ngot:  %q\nwant: %q", out, tc.wantOut)
			}
			if !reflect.DeepEqual(blocked, tc.wantBlocked) {
				t.Fatalf("blocked mismatch: got %v, want %v", blocked, tc.wantBlocked)
			}
			if strings.ContainsRune(out, '\r') || strings.ContainsRune(out, '\u2028') || strings.ContainsRune(out, '\u2029') {
				t.Fatalf("expected CR/U+2028/U+2029 neutralized, got %q", out)
			}
			second, secondBlocked := SanitizeForgeMarkdown(out)
			if second != out || len(secondBlocked) != 0 {
				t.Fatalf("expected idempotent second pass, got (%q, %v)", second, secondBlocked)
			}
		})
	}
}

func TestResolveBaseBranchMultiBasePolicy(t *testing.T) {
	repoCfg := config.RepoConfig{
		DefaultBranch: "main",
		AllowedBases:  []string{"main", "test", "uat"},
		ContextRules: []config.RepoContextRule{
			{Context: "staging", Base: "uat"},
			{Context: "qa", Base: "test"},
		},
	}

	// Explicit allowed base succeeds.
	res, err := ResolveBaseBranch(repoCfg, "uat", "", nil)
	if err != nil || res.Base != "uat" || res.Reason != branchReasonExplicit {
		t.Fatalf("expected explicit uat resolution, got %+v err=%v", res, err)
	}

	// Explicit disallowed base fails.
	if _, err := ResolveBaseBranch(repoCfg, "release/99", "", nil); err == nil {
		t.Fatal("expected error for base branch outside allowed_bases")
	}

	// Thread context rule match resolves deterministically.
	res, err = ResolveBaseBranch(repoCfg, "", "[staging] deploy fix", nil)
	if err != nil || res.Base != "uat" || res.Reason != branchReasonContextRule {
		t.Fatalf("expected context rule uat, got %+v err=%v", res, err)
	}

	// Env-derived target base resolves deterministically.
	res, err = ResolveBaseBranch(repoCfg, "", "", map[string]string{"XTWIN_TARGET_BASE": "test"})
	if err != nil || res.Base != "test" || res.Reason != branchReasonEnv {
		t.Fatalf("expected env-derived test, got %+v err=%v", res, err)
	}

	// Thread-derived direct allowed_bases token match.
	res, err = ResolveBaseBranch(repoCfg, "", "please target uat", nil)
	if err != nil || res.Base != "uat" || res.Reason != branchReasonThread {
		t.Fatalf("expected thread-derived uat, got %+v err=%v", res, err)
	}

	// Conflicting context rules reject ambiguity.
	if _, err := ResolveBaseBranch(repoCfg, "", "staging qa", nil); err == nil {
		t.Fatal("expected error on conflicting context rules")
	}

	// Fallback to default_branch.
	res, err = ResolveBaseBranch(repoCfg, "", "ordinary bugfix", nil)
	if err != nil || res.Base != "main" || res.Reason != branchReasonDefault {
		t.Fatalf("expected default main, got %+v err=%v", res, err)
	}

	// Repo with allowed_bases and no default_branch requires explicit/context/env match.
	strictCfg := config.RepoConfig{AllowedBases: []string{"test", "uat"}}
	if _, err := ResolveBaseBranch(strictCfg, "", "", nil); err == nil {
		t.Fatal("expected error when allowed_bases has no default_branch and no context")
	}
}

func TestSameOriginTokenGuardAndPrefilledFallback(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "glpat-secret-origin" {
			t.Errorf("expected PRIVATE-TOKEN on same-origin request, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"iid":           77,
			"title":         "Same origin MR",
			"state":         "opened",
			"source_branch": "agent/feat/XT-77-origin",
			"target_branch": "main",
		})
	}))
	defer srv.Close()

	client := NewGitLab("glpat-secret-origin", "GITLAB_TOKEN", srv.URL+"/api/v4")

	// Cross-origin URLs (different host, scheme, port, or embedded creds) MUST fail without hitting server.
	crossOriginURLs := []string{
		"https://evil.example.com/org/repo/-/merge_requests/77",
		strings.Replace(srv.URL, "http://", "https://", 1) + "/org/repo/-/merge_requests/77",
		"http://127.0.0.1:65432/org/repo/-/merge_requests/77",
		"http://user:pass@127.0.0.1/org/repo/-/merge_requests/77",
	}
	for _, badURL := range crossOriginURLs {
		if _, err := client.GetPRByURL(context.Background(), badURL); err == nil {
			t.Fatalf("expected cross-origin guard to reject %q", badURL)
		}
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP requests for cross-origin URLs, got %d", hits)
	}

	// Same-origin URL succeeds and attaches token.
	pr, err := client.GetPRByURL(context.Background(), srv.URL+"/org/sub/service/-/merge_requests/77")
	if err != nil || pr.Number != 77 || hits != 1 {
		t.Fatalf("expected same-origin GetPRByURL to succeed, got pr=%+v hits=%d err=%v", pr, hits, err)
	}

	// Default HTTPS :443 vs omitted port equivalence check.
	if err := ValidateSameOrigin("https://gitlab.example.com:443/a/b/-/merge_requests/1", "https://gitlab.example.com/api/v4"); err != nil {
		t.Fatalf("expected implicit/explicit 443 same-origin to pass, got %v", err)
	}
	if err := ValidateSameOrigin("https://gitlab.example.com:8443/a/b/-/merge_requests/1", "https://gitlab.example.com/api/v4"); err == nil {
		t.Fatal("expected different port 8443 vs 443 to be rejected")
	}

	// No-token 1-Click prefilled create-MR URL fallback.
	noTok := NewGitLab("", "GITLAB_TOKEN", "https://gitlab.example.com/api/v4")
	res, err := noTok.CreateOrReusePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org/sub",
		Repo:  "service",
		Head:  "agent/feat/XT-99-ui",
		Base:  "uat",
		Title: "Add fallback URL",
		Draft: true,
	})
	if err != nil {
		t.Fatalf("expected nil error on no-token 1-click fallback, got %v", err)
	}
	if !res.CredentialsMissing || res.Status != prStatusCredentialsMissing {
		t.Fatalf("expected credentials_missing status, got %+v", res)
	}
	if !strings.HasPrefix(res.PrefilledURL, "https://gitlab.example.com/org/sub/service/-/merge_requests/new?") ||
		!strings.Contains(res.PrefilledURL, "merge_request%5Bsource_branch%5D=agent%2Ffeat%2FXT-99-ui") ||
		!strings.Contains(res.PrefilledURL, "merge_request%5Btarget_branch%5D=uat") ||
		!strings.Contains(res.PrefilledURL, "Draft%3A+Add+fallback+URL") {
		t.Fatalf("unexpected 1-click prefilled GitLab MR URL: %q", res.PrefilledURL)
	}
}

func TestCreateOrReusePROpenAndDraftReuse(t *testing.T) {
	var (
		mu        sync.Mutex
		postCalls int
		getCalls  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsvc/merge_requests":
			mu.Lock()
			getCalls++
			mu.Unlock()
			src := r.URL.Query().Get("source_branch")
			dst := r.URL.Query().Get("target_branch")
			if src == "agent/feat/XT-10-open" && dst == "uat" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"iid":           110,
						"title":         "Draft: Existing MR",
						"state":         "opened",
						"draft":         true,
						"source_branch": "agent/feat/XT-10-open",
						"target_branch": "uat",
						"web_url":       "https://gitlab.example.com/org/svc/-/merge_requests/110",
					},
				})
				return
			}
			if src == "agent/feat/XT-11-race" && dst == "main" && postCalls > 0 {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"iid":           111,
						"title":         "Raced MR",
						"state":         "opened",
						"source_branch": "agent/feat/XT-11-race",
						"target_branch": "main",
						"web_url":       "https://gitlab.example.com/org/svc/-/merge_requests/111",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v4/projects/org%2Fsvc/merge_requests":
			mu.Lock()
			postCalls++
			mu.Unlock()
			var payload map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &payload)
			if payload["source_branch"] == "agent/feat/XT-11-race" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":["Another open merge request already exists for this source branch"]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":           112,
				"title":         payload["title"],
				"state":         "opened",
				"source_branch": payload["source_branch"],
				"target_branch": payload["target_branch"],
				"web_url":       "https://gitlab.example.com/org/svc/-/merge_requests/112",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewGitLab("glpat-reuse", "GITLAB_TOKEN", srv.URL+"/api/v4")

	// 1. Existing open/draft MR for (head, base) is reused without POST.
	reusedRes, err := client.CreateOrReusePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org", Repo: "svc", Head: "agent/feat/XT-10-open", Base: "uat", Title: "New title", Draft: true,
	})
	if err != nil || !reusedRes.Reused || reusedRes.Status != prStatusReused || reusedRes.PR.Number != 110 {
		t.Fatalf("expected reuse of existing MR #110, got %+v err=%v", reusedRes, err)
	}
	if postCalls != 0 {
		t.Fatalf("expected 0 POST calls when open/draft MR already exists, got %d", postCalls)
	}

	// 2. Different base ("main" instead of "uat") creates a new MR.
	createdRes, err := client.CreateOrReusePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org", Repo: "svc", Head: "agent/feat/XT-10-open", Base: "main", Title: "Target main",
	})
	if err != nil || createdRes.Reused || createdRes.Status != prStatusCreated || createdRes.PR.Number != 112 {
		t.Fatalf("expected new MR #112 for different base, got %+v err=%v", createdRes, err)
	}
	if postCalls != 1 {
		t.Fatalf("expected 1 POST call for new (head, base), got %d", postCalls)
	}

	// 3. CreatePR recovers idempotently on 409 Conflict race.
	racedPR, err := client.CreatePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org", Repo: "svc", Head: "agent/feat/XT-11-race", Base: "main", Title: "Raced MR",
	})
	if err != nil || racedPR.Number != 111 {
		t.Fatalf("expected 409 conflict recovery to return MR #111, got %+v err=%v", racedPR, err)
	}
	if getCalls == 0 {
		t.Fatal("expected GET lookup calls during reuse/recovery")
	}
}

func TestTrailersAndIssueForgeCrossRepoLinkAndClose(t *testing.T) {
	t.Setenv("TRAILER_GL_TOKEN", "glpat-trailer-test")

	var (
		mu          sync.Mutex
		createdDesc string
		issueClosed bool
		issueNotes  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/merge_requests":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			createdDesc, _ = payload["description"].(string)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"iid": 31, "state": "opened"})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Ftracker/issues/55":
			mu.Lock()
			state := "opened"
			if issueClosed {
				state = "closed"
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":   55,
				"title": "Cross-repo tracked issue",
				"state": state,
			})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v4/projects/org%2Ftracker/issues/55/notes":
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			mu.Lock()
			issueNotes = append(issueNotes, anyStr(payload["body"]))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": len(issueNotes)})
		case r.Method == http.MethodPatch && r.URL.EscapedPath() == "/api/v4/projects/org%2Ftracker/issues/55":
			mu.Lock()
			issueClosed = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":   55,
				"title": "Cross-repo tracked issue",
				"state": "closed",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	repoCfg := config.RepoConfig{
		Forge:        KindGitLab,
		APIBase:      srv.URL + "/api/v4",
		Owner:        "org",
		Repo:         "app",
		TokenEnv:     "TRAILER_GL_TOKEN",
		CoAuthoredBy: "XTwin Agent <agent@example.com>",
		CoWorkTreeIn: "/workspace/.worktrees/T-55",
	}

	fg, err := ForRepo(repoCfg)
	if err != nil {
		t.Fatalf("ForRepo failed: %v", err)
	}
	if _, err := fg.CreatePR(context.Background(), sdk.CreatePRRequest{
		Owner: "org", Repo: "app", Head: "agent/feat/T-55", Base: "main", Title: "Fix #55", Body: "safe\r/ready",
	}); err != nil {
		t.Fatalf("CreatePR failed: %v", err)
	}
	mu.Lock()
	gotDesc := createdDesc
	mu.Unlock()
	if !strings.Contains(gotDesc, `\/ready`) ||
		!strings.Contains(gotDesc, "Co-WorkTree-In: /workspace/.worktrees/T-55") ||
		!strings.Contains(gotDesc, "Co-Authored-By: XTwin Agent <agent@example.com>") {
		t.Fatalf("expected sanitized body + trailers, got %q", gotDesc)
	}

	commitMsg := EnsureCommitTrailers("feat(forge): add policy", repoCfg, "", "", nil)
	commitMsg2 := EnsureCommitTrailers(commitMsg, repoCfg, "", "", nil)
	if commitMsg != commitMsg2 ||
		!strings.Contains(commitMsg, "Co-WorkTree-In: /workspace/.worktrees/T-55") ||
		!strings.Contains(commitMsg, "Co-Authored-By: XTwin Agent <agent@example.com>") {
		t.Fatalf("unexpected commit trailer output: %q", commitMsg)
	}

	ref, err := FormatCrossRepoRef("org/tracker", 55)
	if err != nil || ref != "Refs org/tracker#55" {
		t.Fatalf("unexpected cross-repo ref: %q err=%v", ref, err)
	}
	if _, err := FormatCrossRepoRef("invalid", 55); err == nil {
		t.Fatal("expected FormatCrossRepoRef to reject project without slash")
	}

	ifg, ok := fg.(sdk.IssueForge)
	if !ok {
		t.Fatal("expected forge.Client to implement optional sdk.IssueForge")
	}
	if err := ifg.LinkIssue(context.Background(), sdk.LinkIssueRequest{
		Owner:      "org",
		Repo:       "tracker",
		Number:     55,
		RefProject: "org/app",
		RefNumber:  31,
		Note:       "Linked MR\n/close",
	}); err != nil {
		t.Fatalf("LinkIssue failed: %v", err)
	}
	closedSummary, err := ifg.CloseIssue(context.Background(), sdk.CloseIssueRequest{
		Owner: "org", Repo: "tracker", Number: 55, Note: "Merged and verified",
	})
	if err != nil || closedSummary.State != "closed" {
		t.Fatalf("CloseIssue failed: %+v err=%v", closedSummary, err)
	}
	// Second CloseIssue call must be idempotent and not post duplicate note.
	closedAgain, err := ifg.CloseIssue(context.Background(), sdk.CloseIssueRequest{
		Owner: "org", Repo: "tracker", Number: 55, Note: "Duplicate note",
	})
	if err != nil || closedAgain.State != "closed" {
		t.Fatalf("idempotent CloseIssue failed: %+v err=%v", closedAgain, err)
	}
	mu.Lock()
	notesCopy := append([]string(nil), issueNotes...)
	mu.Unlock()
	if len(notesCopy) != 2 || !strings.Contains(notesCopy[0], "Refs org/app#31") || !strings.Contains(notesCopy[0], `\/close`) {
		t.Fatalf("unexpected issue notes: %#v", notesCopy)
	}
}

func TestNewGitLabNormalizesAPIBaseWithoutV4Suffix(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"iid": 7, "title": "Fix bug", "state": "opened", "source_branch": "agent/fix/1", "target_branch": "main"},
		})
	}))
	defer srv.Close()

	gl := NewGitLab("glpat-norm", "GITLAB_TOKEN", srv.URL+"/")
	prs, err := gl.ListPRs(context.Background(), "example-org", "sample-repo", "open", 5)
	if err != nil {
		t.Fatalf("ListPRs failed: %v", err)
	}
	if gotPath != "/api/v4/projects/example-org%2Fsample-repo/merge_requests" {
		t.Fatalf("expected normalized /api/v4 path, got %q", gotPath)
	}
	if len(prs) != 1 || prs[0].HTMLURL != srv.URL+"/example-org/sample-repo/-/merge_requests/7" {
		t.Fatalf("unexpected PR summary: %+v", prs)
	}
}

func TestGitLabAndGitHubIssueTrackerLifecycleAndIdempotency(t *testing.T) {
	ctx := context.Background()
	var (
		mu          sync.Mutex
		glIssues    = []map[string]any{}
		glNotes     []string
		ghCreated   int
		ghLastTitle string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bodyBytes, _ := io.ReadAll(r.Body)
		switch {
		// GitLab endpoints
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/issues":
			mu.Lock()
			_ = json.NewEncoder(w).Encode(glIssues)
			mu.Unlock()
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/issues":
			var req map[string]any
			_ = json.Unmarshal(bodyBytes, &req)
			mu.Lock()
			num := len(glIssues) + 10
			item := map[string]any{
				"iid":         num,
				"title":       req["title"],
				"description": req["description"],
				"state":       "opened",
				"labels":      []string{"triage"},
				"web_url":     "https://gitlab.example.com/org/app/-/issues/10",
			}
			glIssues = append(glIssues, item)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(item)
		case r.Method == http.MethodPatch && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/issues/10":
			var req map[string]any
			_ = json.Unmarshal(bodyBytes, &req)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":   10,
				"title": req["title"],
				"state": "opened",
			})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/api/v4/projects/org%2Fapp/issues/10/notes":
			var req map[string]any
			_ = json.Unmarshal(bodyBytes, &req)
			mu.Lock()
			glNotes = append(glNotes, anyStr(req["body"]))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})

		// GitHub endpoints (verify PRs filtered from /issues)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/issues":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 1, "title": "PR disguised as issue", "state": "open", "pull_request": map[string]any{"url": "x"}},
				{"number": 2, "title": "Real issue", "state": "open", "body": "ok"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/issues":
			var req map[string]any
			_ = json.Unmarshal(bodyBytes, &req)
			mu.Lock()
			ghCreated++
			ghLastTitle = anyStr(req["title"])
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 3, "title": req["title"], "state": "open"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gl := NewGitLab("glpat-test", "GITLAB_TOKEN", srv.URL+"/api/v4")
	var _ sdk.IssueTrackerForge = gl

	// 1. CreateOrReuseIssue creates issue #10 on first call with sanitized quick action and idempotency marker.
	first, err := gl.CreateOrReuseIssue(ctx, sdk.CreateIssueRequest{
		Owner:          "org",
		Repo:           "app",
		Title:          "Fix timeout retry",
		Description:    "Investigate HSF timeout\n/close",
		Labels:         []string{"triage"},
		IdempotencyKey: "key-10",
	})
	if err != nil || first.Reused || first.Issue.Number != 10 {
		t.Fatalf("expected new issue #10, got %+v err=%v", first, err)
	}
	if strings.Contains(first.Issue.Description, "\n/close") || !strings.Contains(first.Issue.Description, "xtwin-idempotency:key-10") {
		t.Fatalf("expected sanitized quick action and idempotency marker, got %q", first.Issue.Description)
	}

	// 2. Second CreateOrReuseIssue reuses existing issue #10 instead of duplicating.
	second, err := gl.CreateOrReuseIssue(ctx, sdk.CreateIssueRequest{
		Owner:          "org",
		Repo:           "app",
		Title:          "Different title same key",
		IdempotencyKey: "key-10",
	})
	if err != nil || !second.Reused || second.Issue.Number != 10 {
		t.Fatalf("expected idempotent reuse of issue #10, got %+v err=%v", second, err)
	}

	// 3. UpdateIssue & AddIssueComment.
	upd, err := gl.UpdateIssue(ctx, sdk.UpdateIssueRequest{Owner: "org", Repo: "app", Number: 10, Title: "Updated timeout retry"})
	if err != nil || upd.Title != "Updated timeout retry" {
		t.Fatalf("UpdateIssue failed: upd=%+v err=%v", upd, err)
	}
	if err := gl.AddIssueComment(ctx, "org", "app", 10, "Note\n/approve"); err != nil {
		t.Fatalf("AddIssueComment failed: %v", err)
	}
	if len(glNotes) != 1 || strings.Contains(glNotes[0], "\n/approve") {
		t.Fatalf("expected sanitized issue note, got %#v", glNotes)
	}

	// 4. GitHub ListIssues filters out PR entries and creates issues cleanly.
	gh := NewGitHub("ghp_tok", "GITHUB_TOKEN", srv.URL)
	listed, err := gh.ListIssues(ctx, "acme", "demo", "open", 10)
	if err != nil || len(listed) != 1 || listed[0].Number != 2 {
		t.Fatalf("expected GitHub ListIssues to exclude PRs, got %+v err=%v", listed, err)
	}
	_, err = gh.CreateIssue(ctx, sdk.CreateIssueRequest{Owner: "acme", Repo: "demo", Title: "Bug report"})
	if err != nil || ghCreated != 1 || ghLastTitle != "Bug report" {
		t.Fatalf("GitHub CreateIssue failed: created=%d title=%q err=%v", ghCreated, ghLastTitle, err)
	}
}
