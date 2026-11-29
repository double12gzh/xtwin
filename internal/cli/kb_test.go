package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestKBCLI_DisabledAndErrorPaths(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "solo-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init solo failed: %v", err)
	}

	// Disabled KB returns ErrConfigInvalid cleanly.
	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid when kb sync disabled, got %v", err)
	}
	if _, err := runCLIForTest(t, "kb", "search", "--workspace", ws, "redis"); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid when kb search disabled, got %v", err)
	}
	if _, err := runCLIForTest(t, "kb", "lint", "--workspace", ws); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid when kb lint disabled, got %v", err)
	}

	// Empty query returns ErrParamMissing (code 1001) even before config load.
	if _, err := runCLIForTest(t, "kb", "search", "--workspace", ws, ""); !errors.Is(err, errcode.ErrParamMissing) {
		t.Fatalf("expected ErrParamMissing (1001) for empty query, got %v", err)
	}

	// Invalid --stale-days returns ErrParamInvalid (code 1002).
	for _, badDays := range []string{"0", "-3", "200000", strconv.Itoa(knowledge.MaxLintStaleDays + 1)} {
		if _, err := runCLIForTest(t, "kb", "lint", "--workspace", ws, "--stale-days", badDays); !errors.Is(err, errcode.ErrParamInvalid) {
			t.Fatalf("expected ErrParamInvalid for --stale-days %s, got %v", badDays, err)
		}
	}
}

func TestKBCLI_SyncSearchRebuildAndJobFlow(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "kb-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init solo failed: %v", err)
	}

	cfgPath := filepath.Join(ws, "config.yaml")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	kbYAML := `
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: vault
      obsidian_vault_name: "Team Vault"
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
`
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte(kbYAML)...), 0o600); err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(ws, "vault", "01-Notes")
	draftsDir := filepath.Join(ws, "vault", "00-Drafts")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(draftsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "redis-failover.md"), []byte("---\ntitle: Redis Failover\nstatus: published\ncuration_tier: published\ntags: [redis, ops]\nsummary: Sentinel quorum guide\n---\nCheck sentinel quorum and failover timeout.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(draftsDir, "redis-draft.md"), []byte("---\ntitle: Redis Draft\nstatus: draft\ncuration_tier: curated\ntags: [redis]\nsummary: Draft sentinel tuning\n---\nUnverified draft redis failover notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unknown vault fails.
	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws, "--vault", "missing"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown vault, got %v", err)
	}

	// 1. Initial sync indexes 2 notes.
	syncOut, err := runCLIForTest(t, "kb", "sync", "--workspace", ws, "--vault", "default")
	if err != nil {
		t.Fatalf("kb sync failed: %v\nout=%s", err, syncOut)
	}
	var syncObj map[string]any
	if err := json.Unmarshal([]byte(syncOut), &syncObj); err != nil {
		t.Fatalf("invalid sync JSON: %v\nout=%s", err, syncOut)
	}
	if syncObj["ok"] != true || syncObj["indexed"] != float64(2) {
		t.Fatalf("unexpected sync output: %#v", syncObj)
	}

	// 2. Second sync skips unchanged notes; --rebuild re-indexes them.
	skipOut, err := runCLIForTest(t, "kb", "sync", "--workspace", ws)
	if err != nil {
		t.Fatal(err)
	}
	var skipObj map[string]any
	if err := json.Unmarshal([]byte(skipOut), &skipObj); err != nil {
		t.Fatal(err)
	}
	if skipObj["skipped"] != float64(2) || skipObj["indexed"] != float64(0) {
		t.Fatalf("expected 2 skipped, got %#v", skipObj)
	}

	rebOut, err := runCLIForTest(t, "kb", "sync", "--workspace", ws, "--rebuild")
	if err != nil {
		t.Fatal(err)
	}
	var rebObj map[string]any
	if err := json.Unmarshal([]byte(rebOut), &rebObj); err != nil {
		t.Fatal(err)
	}
	if rebObj["indexed"] != float64(2) || rebObj["rebuild"] != true {
		t.Fatalf("expected 2 indexed on --rebuild, got %#v", rebObj)
	}

	// 3. Search returns published hit with unescaped '&' in obsidian:// deep_link.
	searchOut, err := runCLIForTest(t, "kb", "search", "--workspace", ws, "--tags", "ops", "sentinel")
	if err != nil {
		t.Fatalf("kb search failed: %v\nout=%s", err, searchOut)
	}
	if !strings.Contains(searchOut, "obsidian://open?vault=Team%20Vault&file=01-Notes%2Fredis-failover") {
		t.Fatalf("expected unescaped obsidian deep link, got:\n%s", searchOut)
	}
	var sr struct {
		OK   bool                  `json:"ok"`
		Hits []knowledge.SearchHit `json:"hits"`
	}
	if err := json.Unmarshal([]byte(searchOut), &sr); err != nil {
		t.Fatal(err)
	}
	if !sr.OK || len(sr.Hits) != 1 || sr.Hits[0].RelPath != "01-Notes/redis-failover.md" {
		t.Fatalf("unexpected search response: %#v", sr)
	}

	// 4. Search --include-drafts includes draft with verification banner.
	draftOut, err := runCLIForTest(t, "kb", "search", "--workspace", ws, "--include-drafts", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(draftOut, knowledge.DraftVerificationBanner) || !strings.Contains(draftOut, "00-Drafts/redis-draft.md") {
		t.Fatalf("expected draft banner and draft note with --include-drafts, got:\n%s", draftOut)
	}

	// 5. Job list and kb_vault_sync execution.
	jobListOut, err := runCLIForTest(t, "job", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("job list failed: %v", err)
	}
	if !strings.Contains(jobListOut, "kb_vault_sync") {
		t.Fatalf("expected kb_vault_sync in job list, got:\n%s", jobListOut)
	}

	if err := os.WriteFile(filepath.Join(notesDir, "new-note.md"), []byte("---\ntitle: New Job Note\nstatus: published\n---\njob synced content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobRunOut, err := runCLIForTest(t, "job", "run", "--workspace", ws, "kb_vault_sync")
	if err != nil {
		t.Fatalf("job run kb_vault_sync failed: %v\nout=%s", err, jobRunOut)
	}
	var jobRunObj struct {
		OK     bool `json:"ok"`
		Result struct {
			Changed int `json:"changed"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(jobRunOut), &jobRunObj); err != nil {
		t.Fatal(err)
	}
	if !jobRunObj.OK || jobRunObj.Result.Changed != 1 {
		t.Fatalf("expected kb_vault_sync changed=1, got %#v out=%s", jobRunObj, jobRunOut)
	}
}

func TestKBCLI_ChatPreDispatchAndComposedMCPTools(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "chat-kb-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	const soulSentinel = "CHAT_SOUL_SENTINEL_123"
	if err := os.WriteFile(filepath.Join(ws, "agents", "assistant", "SOUL.md"), []byte("# Assistant\n"+soulSentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		var res any
		switch req.Method {
		case "initialize":
			res = map[string]any{"protocolVersion": "2024-11-05"}
		case "tools/list":
			res = map[string]any{
				"tools": []map[string]any{{
					"name":        "ping",
					"description": "Ping notes MCP server",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"topic": map[string]any{"type": "string"}}},
				}},
			}
		case "tools/call":
			args, _ := req.Params["arguments"].(map[string]any)
			topic, _ := args["topic"].(string)
			res = map[string]any{"content": []map[string]any{{"type": "text", "text": "mcp-pong:" + topic}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
	}))
	defer mcpSrv.Close()

	var (
		mu   sync.Mutex
		reqs []map[string]any
	)
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		reqs = append(reqs, payload)
		turn := len(reqs)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if turn == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-1",
				"choices": []map[string]any{{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{
							{
								"id":   "tc-1",
								"type": "function",
								"function": map[string]any{
									"name":      "kb__read",
									"arguments": `{"rel_path":"01-Notes/runbook.md","offset_line":2,"limit_lines":2}`,
								},
							},
							{
								"id":   "tc-2",
								"type": "function",
								"function": map[string]any{
									"name":      "notes__ping",
									"arguments": `{"topic":"k8s"}`,
								},
							},
						},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-2",
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "final-composed-ok",
				},
			}},
		})
	}))
	defer aiSrv.Close()

	cfgYAML := fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: chat-kb-ws
  task_id_prefix: KB
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
    soul_file: agents/assistant/SOUL.md
executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 5s
mcp_servers:
  - name: notes
    transport: http
    url: %s
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: vault
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
  inject:
    enabled: true
    top_k: 2
    max_chars: 2400
`, aiSrv.URL, mcpSrv.URL)
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	notesDir := filepath.Join(ws, "vault", "01-Notes")
	if err := os.MkdirAll(notesDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "runbook.md"), []byte("LINE-1 k8s-oom-guide\nLINE-2 check-limits\nLINE-3 restart-pod\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws); err != nil {
		t.Fatalf("kb sync failed: %v", err)
	}

	chatOut, err := runCLIForTest(t, "chat", "--workspace", ws, "k8s-oom-guide")
	if err != nil {
		t.Fatalf("chat failed: %v\nout=%s", err, chatOut)
	}
	if !strings.Contains(chatOut, "final-composed-ok") {
		t.Fatalf("unexpected chat output: %s", chatOut)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 OpenAI requests, got %d", len(reqs))
	}
	rawFirst, _ := json.Marshal(reqs[0])
	firstStr := string(rawFirst)
	for _, wantTool := range []string{"kb__search", "kb__read", "kb__propose_draft", "notes__ping"} {
		if !strings.Contains(firstStr, wantTool) {
			t.Fatalf("expected tool %q in first OpenAI request, got:\n%s", wantTool, firstStr)
		}
	}
	if !strings.Contains(firstStr, soulSentinel) || !strings.Contains(firstStr, "01-Notes/runbook.md") {
		t.Fatalf("expected SOUL sentinel and pre-dispatch KB injection in request 1:\n%s", firstStr)
	}
	rawSecond, _ := json.Marshal(reqs[1])
	secondStr := string(rawSecond)
	if !strings.Contains(secondStr, "LINE-2 check-limits") || !strings.Contains(secondStr, "mcp-pong:k8s") {
		t.Fatalf("expected paginated kb__read and MCP tool outputs in turn 2:\n%s", secondStr)
	}
}

func TestKBCLI_LintFlow(t *testing.T) {
	const defaultVaultID = "default"

	ws := filepath.Join(t.TempDir(), "kb-lint-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init solo failed: %v", err)
	}

	cfgPath := filepath.Join(ws, "config.yaml")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	kbYAML := `
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: vault
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
`
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte(kbYAML)...), 0o600); err != nil {
		t.Fatal(err)
	}

	vaultNotes := filepath.Join(ws, "vault", "01-Notes")
	if err := os.MkdirAll(vaultNotes, 0o750); err != nil {
		t.Fatal(err)
	}

	// 1. Unknown vault returns ErrParamInvalid.
	if _, err := runCLIForTest(t, "kb", "lint", "--workspace", ws, "--vault", "missing"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid for unknown vault, got %v", err)
	}

	// 2. Empty vault emits ok: true with non-nil empty "issues": [] slice.
	emptyOut, err := runCLIForTest(t, "kb", "lint", "--workspace", ws, "--vault", defaultVaultID)
	if err != nil {
		t.Fatalf("kb lint empty vault failed: %v\nout=%s", err, emptyOut)
	}
	var emptyPayload struct {
		OK         bool                  `json:"ok"`
		Code       int                   `json:"code"`
		IssueCount int                   `json:"issue_count"`
		Issues     []knowledge.LintIssue `json:"issues"`
	}
	if err := json.Unmarshal([]byte(emptyOut), &emptyPayload); err != nil {
		t.Fatalf("invalid lint JSON: %v\nout=%s", err, emptyOut)
	}
	if !emptyPayload.OK || emptyPayload.Code != 0 || emptyPayload.IssueCount != 0 || emptyPayload.Issues == nil || len(emptyPayload.Issues) != 0 {
		t.Fatalf("expected non-nil empty issues array, got %#v\nout=%s", emptyPayload, emptyOut)
	}

	// 3. Populate vault with broken wikilink, bad frontmatter, expired note, and old zombie note.
	if err := os.WriteFile(filepath.Join(vaultNotes, "real-target.md"), []byte("---\ntitle: Real Target\nstatus: published\n---\nTarget.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultNotes, "broken.md"), []byte("---\ntitle: Broken\nstatus: published\n---\nLinks [[real-target]] and [[missing-doc]].\n\n```markdown\n[[fake-fenced]]\n```\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultNotes, "bad-fm.md"), []byte("---\ntitle: [unclosed\n---\nBody.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultNotes, "expired.md"), []byte("---\ntitle: Expired\nstatus: published\nvalid_until: \"2020-01-01\"\n---\nExpired.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	zombiePath := filepath.Join(vaultNotes, "zombie.md")
	if err := os.WriteFile(zombiePath, []byte("---\ntitle: Zombie\nstatus: published\n---\nStale zero-hit note.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-120 * 24 * time.Hour)
	if err := os.Chtimes(zombiePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws, "--vault", defaultVaultID); err != nil {
		t.Fatalf("kb sync failed: %v", err)
	}

	lintOut, err := runCLIForTest(t, "kb", "lint", "--workspace", ws, "--vault", defaultVaultID)
	if err != nil {
		t.Fatalf("kb lint failed (should return nil even with issues): %v\nout=%s", err, lintOut)
	}
	var lintPayload struct {
		OK         bool                  `json:"ok"`
		Code       int                   `json:"code"`
		VaultID    string                `json:"vault_id"`
		Scanned    int                   `json:"scanned"`
		IssueCount int                   `json:"issue_count"`
		Issues     []knowledge.LintIssue `json:"issues"`
		Summary    knowledge.LintSummary `json:"summary"`
	}
	if err := json.Unmarshal([]byte(lintOut), &lintPayload); err != nil {
		t.Fatalf("invalid lint JSON: %v\nout=%s", err, lintOut)
	}
	if !lintPayload.OK || lintPayload.Code != 0 || lintPayload.VaultID != defaultVaultID {
		t.Fatalf("unexpected lint status envelope: %#v", lintPayload)
	}
	if lintPayload.Scanned != 5 || lintPayload.IssueCount != 4 || len(lintPayload.Issues) != 4 {
		t.Fatalf("expected 5 scanned and 4 issues, got %#v\nout=%s", lintPayload, lintOut)
	}
	if strings.Contains(lintOut, "fake-fenced") {
		t.Fatalf("expected fenced wikilink to be ignored, got:\n%s", lintOut)
	}
	for _, want := range []string{"missing-doc", "bad-fm.md", "expired.md", "zombie.md", `"hint":`} {
		if !strings.Contains(lintOut, want) {
			t.Fatalf("expected %q in lint output:\n%s", want, lintOut)
		}
	}
}

func TestKBCLI_LintEdgeCases(t *testing.T) {
	const defaultVaultID = "default"

	ws := filepath.Join(t.TempDir(), "kb-lint-edge-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init solo failed: %v", err)
	}

	cfgPath := filepath.Join(ws, "config.yaml")
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	kbYAML := `
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: vault
`
	if err := os.WriteFile(cfgPath, append(rawCfg, []byte(kbYAML)...), 0o600); err != nil {
		t.Fatal(err)
	}

	subDir := filepath.Join(ws, "vault", "sub")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "doc.md"), []byte("# Doc\nTarget.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "vault", "root-links.md"), []byte("Links: [[sub/./doc]], [[other/../sub/doc]], [[missing.v2]], ![[diagram.png]].\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "vault", "bad-hr.md"), []byte("---\ntitle: [unclosed\n---\n---\n[[missing-between-hr]]\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws, "--vault", defaultVaultID); err != nil {
		t.Fatalf("kb sync failed: %v", err)
	}

	lintOut, err := runCLIForTest(t, "kb", "lint", "--workspace", ws, "--vault", defaultVaultID, "--stale-days", strconv.Itoa(knowledge.MaxLintStaleDays))
	if err != nil {
		t.Fatalf("kb lint failed: %v\nout=%s", err, lintOut)
	}

	var payload struct {
		OK         bool                  `json:"ok"`
		IssueCount int                   `json:"issue_count"`
		Issues     []knowledge.LintIssue `json:"issues"`
		Summary    knowledge.LintSummary `json:"summary"`
	}
	if err := json.Unmarshal([]byte(lintOut), &payload); err != nil {
		t.Fatalf("invalid lint JSON: %v\nout=%s", err, lintOut)
	}
	if !payload.OK || payload.Summary.ZombieNotes != 0 || payload.Summary.InvalidFrontmatter != 1 || payload.Summary.BrokenWikiLinks != 2 || payload.IssueCount != 3 {
		t.Fatalf("unexpected lint summary/issues: %#v\nout=%s", payload, lintOut)
	}
	if !strings.Contains(lintOut, "missing-between-hr") || !strings.Contains(lintOut, "missing.v2") {
		t.Fatalf("expected missing-between-hr and missing.v2 in output:\n%s", lintOut)
	}
}
