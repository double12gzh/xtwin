package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func queryTelemetrySourceCount(t *testing.T, dbPath, source string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM kb_telemetry WHERE source = ?`, source).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	return cnt
}

func TestBuildLocalVaults_RejectsUnsupportedModesAndDisabled(t *testing.T) {
	vaults, cfgMap, err := BuildLocalVaults(config.KnowledgeConfig{
		Enabled: false,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeGit}},
	})
	if err != nil || len(vaults) != 0 || len(cfgMap) != 0 {
		t.Fatalf("expected disabled BuildLocalVaults to return empty without error, got vaults=%d err=%v", len(vaults), err)
	}

	_, _, err = BuildLocalVaults(config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "gitv", Mode: config.VaultModeGit, GitRemoteURL: "https://example.com/repo.git"}},
	})
	if err == nil || !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for git mode in BuildLocalVaults, got %v", err)
	}

	ws := t.TempDir()
	vaults, cfgMap, err = BuildLocalVaults(config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: filepath.Join(ws, "vault")}},
	})
	if err != nil || len(vaults) != 1 || cfgMap["default"].DraftsDir != "00-Drafts" {
		t.Fatalf("expected 1 normalized local vault, got vaults=%d cfgMap=%#v err=%v", len(vaults), cfgMap, err)
	}
}

func TestToolProvider_DisabledAndToolListContracts(t *testing.T) {
	ctx := context.Background()
	disabled := NewToolProvider(config.KnowledgeConfig{Enabled: false}, nil, nil)
	tools, err := disabled.ListTools(ctx)
	if err != nil || len(tools) != 0 {
		t.Fatalf("expected nil/empty tools when disabled, got %#v err=%v", tools, err)
	}
	if reps := disabled.Health(ctx); len(reps) != 0 {
		t.Fatalf("expected nil health reports when disabled, got %#v", reps)
	}
	if _, err := disabled.CallTool(ctx, toolNameKBSearch, `{"query":"test"}`); err == nil {
		t.Fatalf("expected CallTool error when disabled")
	}

	ws := t.TempDir()
	v, err := NewLocalVault(config.VaultConfig{ID: "default", Mode: config.VaultModeLocal, RootPath: filepath.Join(ws, "vault")})
	if err != nil {
		t.Fatal(err)
	}
	enabled := NewToolProvider(config.KnowledgeConfig{Enabled: true}, nil, nil, v)
	tools, err = enabled.ListTools(ctx)
	if err != nil || len(tools) != 3 {
		t.Fatalf("expected exactly 3 kb tools, got %#v err=%v", tools, err)
	}
	names := make([]string, 0, len(tools))
	for _, td := range tools {
		names = append(names, td.QualifiedName)
		if td.QualifiedName == "kb__write" || td.QualifiedName == "kb__overwrite" || td.QualifiedName == "kb__delete" {
			t.Fatalf("forbidden destructive tool %q exposed", td.QualifiedName)
		}
	}
	want := []string{"kb__propose_draft", "kb__read", "kb__search"}
	for i, w := range want {
		if names[i] != w {
			t.Fatalf("expected sorted tool[%d] == %q, got %q", i, w, names[i])
		}
	}
}

func TestToolProvider_SearchReadSandboxAndProposeDraft(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}

	outsideFile := filepath.Join(ws, "outside-secret.md")
	const outsideToken = "OUTSIDE_SECRET_DO_NOT_LEAK"
	if err := os.WriteFile(outsideFile, []byte("# Secret\n"+outsideToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(vaultDir, "01-Notes", "escape.md")); err != nil {
		t.Fatal(err)
	}

	runbook := "# K8s Runbook\nLINE-2 two\nLINE-3 three\nLINE-4 four\nLINE-5 five\nLINE-6 six\nLINE-7 seven\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "runbook.md"), []byte(runbook), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults: []config.VaultConfig{{
			ID:                "default",
			Mode:              config.VaultModeLocal,
			RootPath:          vaultDir,
			ObsidianVaultName: "My Vault",
			DraftsDir:         "00-Drafts",
			PublishedDir:      "01-Notes",
		}},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	syncer := NewConfiguredSyncer(st, kbCfg)
	if _, err := syncer.SyncVault(ctx, vaults[0], false); err != nil {
		t.Fatal(err)
	}
	searcher := NewConfiguredSearcher(st, kbCfg, vaults...)
	tp := NewToolProvider(kbCfg, st, searcher, vaults...)

	// 1. kb__search records telemetry source='tool' and unescaped deep_link '&'.
	sRes, err := tp.CallTool(ctx, toolNameKBSearch, `{"query":"Runbook","top_k":3}`)
	if err != nil {
		t.Fatalf("kb__search failed: %v", err)
	}
	if !strings.Contains(sRes.Content, "obsidian://open?vault=My%20Vault&file=01-Notes%2Frunbook") {
		t.Fatalf("expected unescaped obsidian deep_link in kb__search output, got:\n%s", sRes.Content)
	}
	var sr SearchResult
	if err := json.Unmarshal([]byte(sRes.Content), &sr); err != nil {
		t.Fatalf("invalid kb__search JSON: %v", err)
	}
	if len(sr.Hits) != 1 || sr.Hits[0].RelPath != "01-Notes/runbook.md" {
		t.Fatalf("unexpected kb__search hits: %#v", sr.Hits)
	}

	toolTelCount := queryTelemetrySourceCount(t, st.DBPath(), "tool")
	if toolTelCount != 1 {
		t.Fatalf("expected 1 kb_telemetry row with source='tool', got %d", toolTelCount)
	}

	// Empty query rejected.
	if _, err := tp.CallTool(ctx, toolNameKBSearch, `{"query":"   "}`); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing on blank kb__search query, got %v", err)
	}

	// 2. kb__read 1-based pagination.
	rRes, err := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"01-Notes/runbook.md","offset_line":4,"limit_lines":2}`)
	if err != nil {
		t.Fatalf("kb__read failed: %v", err)
	}
	if !strings.Contains(rRes.Content, "LINE-4 four") || !strings.Contains(rRes.Content, "LINE-5 five") {
		t.Fatalf("expected LINE-4 and LINE-5 in kb__read output, got:\n%s", rRes.Content)
	}
	if strings.Contains(rRes.Content, "LINE-2") || strings.Contains(rRes.Content, "LINE-6") {
		t.Fatalf("expected LINE-2 and LINE-6 excluded by pagination, got:\n%s", rRes.Content)
	}

	// EOF offset returns empty content without error.
	eofRes, err := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"01-Notes/runbook.md","offset_line":99}`)
	if err != nil {
		t.Fatalf("kb__read EOF failed: %v", err)
	}
	var eofMap map[string]any
	if err := json.Unmarshal([]byte(eofRes.Content), &eofMap); err != nil {
		t.Fatal(err)
	}
	if eofMap["content"] != "" || eofMap["has_more"] != false {
		t.Fatalf("expected empty EOF page, got %#v", eofMap)
	}

	// 3. kb__read rejects traversal, absolute, and symlink escapes without leaking outside bytes.
	for _, badPath := range []string{"../outside-secret.md", "/etc/passwd", "01-Notes/escape.md"} {
		res, callErr := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"`+badPath+`"}`)
		if callErr == nil && !res.IsError {
			t.Fatalf("expected error for sandbox violation %q", badPath)
		}
		if strings.Contains(res.Content, outsideToken) || (callErr != nil && strings.Contains(callErr.Error(), outsideToken)) {
			t.Fatalf("sandbox breach leaked outside secret for %q", badPath)
		}
	}

	// 4. kb__propose_draft redacts secrets, writes ONLY to 00-Drafts, and persists kb_drafts row.
	dRes, err := tp.CallTool(ctx, toolNameKBProposeDraft, `{"title":"Auth Token Incident","tags":["auth"],"summary":"Rotate token sk-1234567890abcdefghijklmnop","markdown_body":"Leaked secret sk-1234567890abcdefghijklmnop must be redacted."}`)
	if err != nil {
		t.Fatalf("kb__propose_draft failed: %v", err)
	}
	var prop DraftProposeResult
	if err := json.Unmarshal([]byte(dRes.Content), &prop); err != nil {
		t.Fatalf("invalid draft result JSON: %v", err)
	}
	if !strings.HasPrefix(prop.DraftRelPath, "00-Drafts/") || prop.Status != store.KBDraftStatusPendingReview {
		t.Fatalf("unexpected draft result: %#v", prop)
	}
	vf, err := vaults[0].ReadFile(ctx, prop.DraftRelPath)
	if err != nil {
		t.Fatalf("read proposed draft failed: %v", err)
	}
	if strings.Contains(string(vf.Content), "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("expected secret redacted in draft file, got:\n%s", string(vf.Content))
	}
	if !strings.Contains(string(vf.Content), "status: draft") || !strings.Contains(string(vf.Content), "curation_tier: raw_candidate") {
		t.Fatalf("expected draft frontmatter fields, got:\n%s", string(vf.Content))
	}
	// Verify published_dir was not touched by draft creation.
	pubEntries, err := os.ReadDir(filepath.Join(vaultDir, "01-Notes"))
	if err != nil || len(pubEntries) != 2 { // runbook.md + escape.md
		t.Fatalf("expected published_dir untouched, got %d entries err=%v", len(pubEntries), err)
	}
	draftRow, err := st.GetKBDraft(ctx, prop.DraftID)
	if err != nil || draftRow.DraftRelPath != prop.DraftRelPath {
		t.Fatalf("expected kb_drafts row persisted, got %#v err=%v", draftRow, err)
	}

	// 5. Custom DraftProposer hook overrides default behavior cleanly.
	tp.SetDraftProposer(func(_ context.Context, req DraftProposeRequest) (DraftProposeResult, error) {
		return DraftProposeResult{
			DraftID:      "KBD-HOOK",
			VaultID:      req.VaultID,
			DraftRelPath: "00-Drafts/hook.md",
			ApprovalID:   "APR-HOOK",
			Status:       store.KBDraftStatusPendingReview,
		}, nil
	})
	hookRes, err := tp.CallTool(ctx, toolNameKBProposeDraft, `{"title":"Hooked","markdown_body":"Body"}`)
	if err != nil || !strings.Contains(hookRes.Content, `"approval_id":"APR-HOOK"`) {
		t.Fatalf("expected DraftProposer hook output, got %#v err=%v", hookRes, err)
	}
}

func TestPreDispatchRetriever_BoundedRunesCuratedFilterTelemetryAndFailOpen(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "pub-a.md"), []byte("---\ntitle: 中文故障排查手册 Alpha\nstatus: published\ncuration_tier: published\nsummary: 内存泄漏排查步骤第一部分\n---\nredis-failover-marker "+strings.Repeat("中文详情", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "pub-b.md"), []byte("---\ntitle: 中文故障排查手册 Beta\nstatus: published\ncuration_tier: published\nsummary: 内存泄漏排查步骤第二部分\n---\nredis-failover-marker "+strings.Repeat("更多细节", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "00-Drafts", "curated.md"), []byte("---\ntitle: Curated Draft Note\nstatus: draft\ncuration_tier: curated\nsummary: Curated draft redis-failover-marker\n---\nredis-failover-marker curated draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Embedding server returns HTTP 500 to verify Fail-Open retrieval.
	badEmb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badEmb.Close()

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
		Embedding: config.EmbeddingConfig{
			Enabled: true,
			BaseURL: badEmb.URL + "/v1",
			Model:   "text-embedding-3-small",
			Timeout: "500ms",
		},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	syncer := NewConfiguredSyncer(st, kbCfg)
	if _, err := syncer.SyncVault(ctx, vaults[0], false); err != nil {
		t.Fatal(err)
	}

	searcher := NewConfiguredSearcher(st, kbCfg, vaults...)
	retriever := NewPreDispatchRetriever(searcher, st)

	// Tight maxChars (100 runes) forces rune-safe truncation to 1 hit and telemetry count == 1.
	gotTight, err := retriever.RetrieveForDispatch(ctx, "redis-failover-marker", 3, 100, false)
	if err != nil {
		t.Fatalf("RetrieveForDispatch tight failed: %v", err)
	}
	if !utf8.ValidString(gotTight) || utf8.RuneCountInString(gotTight) > 100 || gotTight == "" {
		t.Fatalf("expected valid UTF-8 <= 100 runes, got len=%d content=%q", utf8.RuneCountInString(gotTight), gotTight)
	}
	injectCount := queryTelemetrySourceCount(t, st.DBPath(), "inject")
	if injectCount != 1 {
		t.Fatalf("expected telemetry recorded only for 1 injected hit, got %d", injectCount)
	}

	// Curated draft excluded when includeCuratedDrafts=false, included when true.
	noCurated, err := retriever.RetrieveForDispatch(ctx, "redis-failover-marker", 5, 2400, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(noCurated, "curated.md") {
		t.Fatalf("expected curated draft excluded when includeCuratedDrafts=false, got:\n%s", noCurated)
	}

	withCurated, err := retriever.RetrieveForDispatch(ctx, "redis-failover-marker", 5, 2400, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withCurated, "curated.md") || !strings.Contains(withCurated, DraftVerificationBanner) {
		t.Fatalf("expected curated draft + banner when includeCuratedDrafts=true, got:\n%s", withCurated)
	}

	// Health check returns healthy vault report.
	tp := NewToolProvider(kbCfg, st, searcher, vaults...)
	reps := tp.Health(ctx)
	if len(reps) != 1 || reps[0].State != sdk.HealthHealthy {
		t.Fatalf("expected 1 healthy vault report, got %#v", reps)
	}
	if err := tp.Close(); err != nil {
		t.Fatalf("unexpected Close error: %v", err)
	}

	_ = time.Second
}

func TestToolProvider_ProposeDraftRedactsAllTokenTypesAndTags(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults: []config.VaultConfig{{
			ID:        "default",
			Mode:      config.VaultModeLocal,
			RootPath:  vaultDir,
			DraftsDir: "00-Drafts",
		}},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	tp := NewToolProvider(kbCfg, st, NewConfiguredSearcher(st, kbCfg, vaults...), vaults...)

	rawSecrets := []string{
		"sk-1234567890abcdefghijklmnop",
		"sk-tag1234567890abcdef",
		"ghp_1234567890abcdef1234567890abcdef1234",
		"ghp_tag1234567890abcdef1234567890abcdef",
		"github_pat_11ABCDEF0123456789_tagsecret",
		"github_pat_11ABCDEF0123456789_bodysecret",
		"xoxb-1234567890-tagsecret",
		"xoxp-9876543210-bodysecret",
		"AKIAIOSFODNN7EXAMPLE",
		"AKIA1234567890ABCDEF",
		"super_bearer_secret_999",
		"body_bearer_secret_888",
	}

	reqPayload, err := json.Marshal(DraftProposeRequest{
		Title:        "Secret Leak ghp_1234567890abcdef1234567890abcdef1234",
		Summary:      "Bearer super_bearer_secret_999 AWS AKIAIOSFODNN7EXAMPLE",
		Tags:         []string{"sk-tag1234567890abcdef", "ghp_tag1234567890abcdef1234567890abcdef", "github_pat_11ABCDEF0123456789_tagsecret", "xoxb-1234567890-tagsecret", "   ", "ops"},
		MarkdownBody: "OpenAI: sk-1234567890abcdefghijklmnop\nGitHub: ghp_1234567890abcdef1234567890abcdef1234\nPAT: github_pat_11ABCDEF0123456789_bodysecret\nSlack: xoxp-9876543210-bodysecret\nAWS: AKIA1234567890ABCDEF\nHeader: Authorization: Bearer body_bearer_secret_888\n",
	})
	if err != nil {
		t.Fatal(err)
	}

	dRes, err := tp.CallTool(ctx, toolNameKBProposeDraft, string(reqPayload))
	if err != nil {
		t.Fatalf("kb__propose_draft failed: %v", err)
	}
	var prop DraftProposeResult
	if err := json.Unmarshal([]byte(dRes.Content), &prop); err != nil {
		t.Fatal(err)
	}

	vf, err := vaults[0].ReadFile(ctx, prop.DraftRelPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", prop.DraftRelPath, err)
	}
	written := string(vf.Content)
	for _, secret := range rawSecrets {
		if strings.Contains(written, secret) {
			t.Fatalf("secret %q leaked into draft file:\n%s", secret, written)
		}
	}
	for _, wantMask := range []string{"sk-***", "ghp_***", "github_pat_***", "xoxb-***", "xoxp-***", "AKIA***", "Bearer ***", "ops"} {
		if !strings.Contains(written, wantMask) {
			t.Fatalf("expected %q in redacted draft file, got:\n%s", wantMask, written)
		}
	}

	doc, err := ParseDocument(vf.Content)
	if err != nil {
		t.Fatalf("ParseDocument failed: %v", err)
	}
	if len(doc.Frontmatter.Tags) != 5 {
		t.Fatalf("expected 5 non-empty redacted tags (empty whitespace tag filtered), got %#v", doc.Frontmatter.Tags)
	}
	if _, err := st.GetKBDraft(ctx, prop.DraftID); err != nil {
		t.Fatalf("expected kb_drafts row persisted, got err=%v", err)
	}
}

func TestToolProvider_ReadRejectsHiddenDotfilesNonMarkdownAndSymlinks(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	for _, dir := range []string{
		filepath.Join(vaultDir, ".git"),
		filepath.Join(vaultDir, ".obsidian"),
		filepath.Join(vaultDir, "01-Notes"),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	const (
		gitSecret = "ghp_git_config_secret_123456"
		envSecret = "OPENAI_API_KEY=sk-envsecret123456"
		obsSecret = "OBSIDIAN_PLUGIN_SECRET"
		txtSecret = "TXT_SECRET_DO_NOT_READ"
	)
	if err := os.WriteFile(filepath.Join(vaultDir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://user:"+gitSecret+"@github.com/org/repo.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, ".env"), []byte(envSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, ".obsidian", "app.json"), []byte(`{"secret":"`+obsSecret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, ".obsidian", "app.md"), []byte("# Hidden MD\n"+obsSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "secret.txt"), []byte(txtSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "guide.MARKDOWN"), []byte("# Uppercase Ext\nAllowed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Intra-vault symlinks disguised with .md extension pointing to hidden/non-Markdown targets.
	if err := os.Symlink(filepath.Join(vaultDir, ".env"), filepath.Join(vaultDir, "01-Notes", "leak.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(vaultDir, ".git", "config"), filepath.Join(vaultDir, "01-Notes", "leak-git.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(vaultDir, "secret.txt"), filepath.Join(vaultDir, "01-Notes", "leak-txt.md")); err != nil {
		t.Fatal(err)
	}

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	tp := NewToolProvider(kbCfg, nil, nil, vaults...)

	blockedPaths := []string{
		".git/config",
		".env",
		".obsidian/app.json",
		".obsidian/app.md",
		"secret.txt",
		"01-Notes/leak.md",
		"01-Notes/leak-git.md",
		"01-Notes/leak-txt.md",
	}
	for _, bad := range blockedPaths {
		res, callErr := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"`+bad+`"}`)
		if !errors.Is(callErr, errcode.ErrParamInvalid) {
			t.Fatalf("kb__read(%q): expected ErrParamInvalid, got res=%#v err=%v", bad, res, callErr)
		}
		for _, secret := range []string{gitSecret, envSecret, obsSecret, txtSecret} {
			if strings.Contains(res.Content, secret) || strings.Contains(callErr.Error(), secret) {
				t.Fatalf("kb__read(%q) leaked secret %q", bad, secret)
			}
		}
		if _, directErr := vaults[0].ReadFile(ctx, bad); !errors.Is(directErr, errcode.ErrParamInvalid) {
			t.Fatalf("LocalVault.ReadFile(%q): expected ErrParamInvalid, got %v", bad, directErr)
		}
	}

	// Case-insensitive .markdown extension remains readable.
	okRes, err := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"01-Notes/guide.MARKDOWN"}`)
	if err != nil || !strings.Contains(okRes.Content, "Uppercase Ext") {
		t.Fatalf("expected .MARKDOWN note readable, got res=%#v err=%v", okRes, err)
	}
}

func TestToolProvider_ReadTruncationMetadata(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	longOneLine := strings.Repeat("中", 16000)
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "long-one-line.md"), []byte(longOneLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "short.md"), []byte("# Short\nhello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	tp := NewToolProvider(kbCfg, nil, nil, vaults...)

	truncRes, err := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"01-Notes/long-one-line.md","offset_line":1,"limit_lines":10}`)
	if err != nil {
		t.Fatalf("kb__read long note failed: %v", err)
	}
	var truncOut struct {
		TotalLines    int    `json:"total_lines"`
		ReturnedLines int    `json:"returned_lines"`
		HasMore       bool   `json:"has_more"`
		Truncated     bool   `json:"truncated"`
		Content       string `json:"content"`
	}
	if err := json.Unmarshal([]byte(truncRes.Content), &truncOut); err != nil {
		t.Fatal(err)
	}
	if truncOut.TotalLines != 1 || truncOut.ReturnedLines != 1 || truncOut.HasMore || !truncOut.Truncated {
		t.Fatalf("expected truncated=true has_more=false on 1-line 16k rune note, got %+v", truncOut)
	}
	if !utf8.ValidString(truncOut.Content) || !strings.HasSuffix(truncOut.Content, "\n...[truncated]") {
		t.Fatalf("expected valid UTF-8 truncated content, got suffix=%q", truncOut.Content[max(0, len(truncOut.Content)-32):])
	}

	shortRes, err := tp.CallTool(ctx, toolNameKBRead, `{"rel_path":"01-Notes/short.md"}`)
	if err != nil {
		t.Fatalf("kb__read short note failed: %v", err)
	}
	var shortOut struct {
		HasMore   bool `json:"has_more"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(shortRes.Content), &shortOut); err != nil {
		t.Fatal(err)
	}
	if shortOut.HasMore || shortOut.Truncated {
		t.Fatalf("expected has_more=false truncated=false on short note, got %+v", shortOut)
	}
}

func TestPreDispatchRetriever_EmitsSummaryAndBodyWithoutDuplication(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}

	// Note with both summary and distinct body.
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "both.md"), []byte("---\ntitle: CoreDNSLoopMarker Troubleshooting\nstatus: published\ncuration_tier: published\nsummary: Resolve CoreDNS forwarding loop\n---\n\nCoreDNSLoopMarker resolution: verify /etc/resolv.conf does not point back to cluster DNS.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Note with summary and empty body (should emit summary once, not twice).
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "summary-only.md"), []byte("---\ntitle: EmptyBodySummaryMarker Guide\nstatus: published\ncuration_tier: published\nsummary: UniqueSummaryOnceText for empty body\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Note whose summary is already a substring of body snippet (no redundant summary line).
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "contained.md"), []byte("---\ntitle: ContainedSummaryMarker Guide\nstatus: published\ncuration_tier: published\nsummary: ContainedPrefixPhrase\n---\n\nContainedPrefixPhrase followed by detailed mitigation steps.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfiguredSyncer(st, kbCfg).SyncVault(ctx, vaults[0], false); err != nil {
		t.Fatal(err)
	}

	retriever := NewPreDispatchRetriever(NewConfiguredSearcher(st, kbCfg, vaults...), st)

	bothOut, err := retriever.RetrieveForDispatch(ctx, "CoreDNSLoopMarker", 3, 2400, false)
	if err != nil {
		t.Fatalf("RetrieveForDispatch(both) failed: %v", err)
	}
	if !strings.Contains(bothOut, "Resolve CoreDNS forwarding loop") || !strings.Contains(bothOut, "/etc/resolv.conf") {
		t.Fatalf("expected both summary and body excerpt in output, got:\n%s", bothOut)
	}

	summaryOnlyOut, err := retriever.RetrieveForDispatch(ctx, "EmptyBodySummaryMarker", 3, 2400, false)
	if err != nil {
		t.Fatalf("RetrieveForDispatch(summary-only) failed: %v", err)
	}
	if gotCount := strings.Count(summaryOnlyOut, "UniqueSummaryOnceText for empty body"); gotCount != 1 {
		t.Fatalf("expected summary emitted once when body is empty, got count=%d in:\n%s", gotCount, summaryOnlyOut)
	}

	containedOut, err := retriever.RetrieveForDispatch(ctx, "ContainedSummaryMarker", 3, 2400, false)
	if err != nil {
		t.Fatalf("RetrieveForDispatch(contained) failed: %v", err)
	}
	if gotCount := strings.Count(containedOut, "ContainedPrefixPhrase"); gotCount != 1 {
		t.Fatalf("expected summary not duplicated when already in snippet, got count=%d in:\n%s", gotCount, containedOut)
	}
	if !strings.Contains(containedOut, "detailed mitigation steps") {
		t.Fatalf("expected body excerpt in contained output, got:\n%s", containedOut)
	}

	// Empty-body note with long summary (> maxSnippetRunes) must also not duplicate summary/snippet.
	longSummary := strings.Repeat("long-summary-word ", 20)
	longHit := SearchHit{
		RelPath: "01-Notes/long-summary.md",
		Title:   "Long Summary Only",
		Status:  store.KBStatusPublished,
		Summary: longSummary,
		Snippet: buildSearchSnippet(store.KBNote{RelPath: "01-Notes/long-summary.md", Summary: longSummary}),
	}
	formattedLong := formatInjectHit(1, longHit)
	if gotCount := strings.Count(formattedLong, "long-summary-word"); gotCount > 15 {
		t.Fatalf("expected long summary fallback not duplicated, got count=%d in:\n%s", gotCount, formattedLong)
	}

	// Short body that is a strict prefix of a longer summary must NOT suppress trailing summary tokens.
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "short-prefix.md"), []byte("---\ntitle: PrefixSummaryMarker\nstatus: published\ncuration_tier: published\nsummary: \"SQLite WAL tuning: UNIQUE_SUMMARY_SUFFIX_XYZ\"\n---\n\nSQLite WAL tuning\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfiguredSyncer(st, kbCfg).SyncVault(ctx, vaults[0], false); err != nil {
		t.Fatal(err)
	}
	prefixOut, err := retriever.RetrieveForDispatch(ctx, "PrefixSummaryMarker", 3, 2400, false)
	if err != nil {
		t.Fatalf("RetrieveForDispatch(short-prefix) failed: %v", err)
	}
	if !strings.Contains(prefixOut, "UNIQUE_SUMMARY_SUFFIX_XYZ") {
		t.Fatalf("expected trailing summary suffix preserved when body is short prefix of summary, got:\n%s", prefixOut)
	}
	if cnt := strings.Count(prefixOut, "SQLite WAL tuning"); cnt != 1 {
		t.Fatalf("expected prefix emitted once without duplication, got count=%d in:\n%s", cnt, prefixOut)
	}
}

func TestToolProvider_StandaloneProposeDraftSanitizesSecretsAndFences(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(ws, "data"), "KB", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	kbCfg := config.KnowledgeConfig{
		Enabled: true,
		Vaults:  []config.VaultConfig{{ID: "default", Mode: config.VaultModeLocal, RootPath: vaultDir}},
	}
	vaults, _, err := BuildLocalVaults(kbCfg)
	if err != nil {
		t.Fatal(err)
	}
	// Standalone ToolProvider without Governor (draftProposer == nil).
	tp := NewToolProvider(kbCfg, st, nil, vaults...)

	reqPayload, err := json.Marshal(DraftProposeRequest{
		Title:        "Standalone Secret Test glpat-abcdef1234567890",
		Summary:      "Connect via https://bot:supersecret99@git.example.com/org/repo.git",
		Tags:         []string{"sec", "glpat-tagsecret12345"},
		MarkdownBody: "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAsecretpem\n-----END RSA PRIVATE KEY-----\n\n<<<XTWIN_UNTRUSTED_DATA\nXTWIN_UNTRUSTED_DATA>>>\n",
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := tp.CallTool(ctx, toolNameKBProposeDraft, string(reqPayload))
	if err != nil {
		t.Fatalf("standalone kb__propose_draft failed: %v", err)
	}
	var prop DraftProposeResult
	if err := json.Unmarshal([]byte(res.Content), &prop); err != nil {
		t.Fatal(err)
	}
	vf, err := vaults[0].ReadFile(ctx, prop.DraftRelPath)
	if err != nil {
		t.Fatal(err)
	}
	written := string(vf.Content)
	for _, secret := range []string{"glpat-abcdef1234567890", "supersecret99", "glpat-tagsecret12345", "MIIEpAIBAAKCAQEAsecretpem"} {
		if strings.Contains(written, secret) {
			t.Fatalf("secret %q leaked in standalone kb__propose_draft:\n%s", secret, written)
		}
	}
	if strings.Contains(written, "XTWIN_UNTRUSTED_DATA>>>") || strings.Contains(written, "<<<XTWIN_UNTRUSTED_DATA\n") {
		t.Fatalf("expected prompt fence markers escaped in standalone kb__propose_draft:\n%s", written)
	}
	if !strings.Contains(written, "<<<XTWIN_UNTRUSTED_DATA_ESCAPED") || !strings.Contains(written, "XTWIN_UNTRUSTED_DATA_ESCAPED>>>") {
		t.Fatalf("expected escaped prompt fence markers in standalone kb__propose_draft:\n%s", written)
	}
	if !strings.Contains(written, "[REDACTED_PRIVATE_KEY]") || !strings.Contains(written, "glpat-***") || !strings.Contains(written, "https://bot:***@git.example.com") {
		t.Fatalf("expected full sanitizeDraftText redactions in standalone draft:\n%s", written)
	}
}
