package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/store"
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

func TestKBCLI_DraftsPromoteRejectTamperAndArchive(t *testing.T) {
	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), "kb-govern-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init solo failed: %v", err)
	}

	// Disabled KB returns ErrConfigInvalid for drafts, promote, and archive.
	if _, err := runCLIForTest(t, "kb", "drafts", "--workspace", ws); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for kb drafts when disabled, got %v", err)
	}
	if _, err := runCLIForTest(t, "kb", "promote", "--workspace", ws, "KBD-001"); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for kb promote when disabled, got %v", err)
	}
	if _, err := runCLIForTest(t, "kb", "archive", "--workspace", ws, "01-Notes/note.md"); !errors.Is(err, errcode.ErrConfigInvalid) {
		t.Fatalf("expected ErrConfigInvalid for kb archive when disabled, got %v", err)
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
      obsidian_vault_name: "Gov Vault"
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
	if err := os.WriteFile(filepath.Join(notesDir, "redis-cache.md"), []byte("---\ntitle: Redis Cache\nstatus: published\ncuration_tier: published\ntags: [redis]\nsummary: Redis cache eviction guide\n---\nRedis cache eviction notes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws); err != nil {
		t.Fatalf("kb sync failed: %v", err)
	}

	// Verify runtime wiring attaches SetDraftProposer onto kb__propose_draft.
	a := &app{workspaceDir: ws}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatalf("loadRuntime failed: %v", err)
	}
	propToolRes1, err := deps.tools.CallTool(ctx, "kb__propose_draft", `{"title":"Redis Cache Tuning","tags":["redis"],"summary":"Redis cache eviction tuning","markdown_body":"Secret sk-1234567890abcdefghijklmnop must be redacted.\nBody token kb-gov-unique-1.","target_rel_path":"01-Notes/redis-tuning.md"}`)
	if err != nil {
		_ = deps.store.Close()
		_ = deps.tools.Close()
		t.Fatalf("kb__propose_draft #1 failed: %v", err)
	}
	var prop1 knowledge.DraftProposeResult
	if err := json.Unmarshal([]byte(propToolRes1.Content), &prop1); err != nil {
		t.Fatal(err)
	}
	if prop1.ApprovalID == "" || prop1.DraftID == "" {
		t.Fatalf("expected runtime kb__propose_draft to create approval_id, got %#v", prop1)
	}

	propToolRes2, err := deps.tools.CallTool(ctx, "kb__propose_draft", `{"title":"Draft To Reject","markdown_body":"Should be rejected.","target_rel_path":"01-Notes/rejected-note.md"}`)
	if err != nil {
		t.Fatal(err)
	}
	var prop2 knowledge.DraftProposeResult
	if err := json.Unmarshal([]byte(propToolRes2.Content), &prop2); err != nil {
		t.Fatal(err)
	}

	propToolRes3, err := deps.tools.CallTool(ctx, "kb__propose_draft", `{"title":"Draft To Tamper","markdown_body":"Untampered body.","target_rel_path":"01-Notes/tamper-note.md"}`)
	if err != nil {
		t.Fatal(err)
	}
	var prop3 knowledge.DraftProposeResult
	if err := json.Unmarshal([]byte(propToolRes3.Content), &prop3); err != nil {
		t.Fatal(err)
	}
	apr3, err := deps.store.GetApproval(ctx, prop3.ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	deps.close()

	// Add a note with prose and fenced wikilinks pointing to draft #1.
	oldRelStem := strings.TrimSuffix(prop1.DraftRelPath, ".md")
	refContent := "---\ntitle: Ref\nstatus: published\n---\nProse: [[" + oldRelStem + "]]\n\n```markdown\n[[" + oldRelStem + "]]\n```\n"
	if err := os.WriteFile(filepath.Join(notesDir, "ref.md"), []byte(refContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. xtwin kb drafts lists pending_review drafts.
	draftsOut, err := runCLIForTest(t, "kb", "drafts", "--workspace", ws, "--status", "pending_review")
	if err != nil {
		t.Fatalf("kb drafts failed: %v\nout=%s", err, draftsOut)
	}
	var draftsObj struct {
		OK    bool            `json:"ok"`
		Count int             `json:"count"`
		Items []store.KBDraft `json:"items"`
	}
	if err := json.Unmarshal([]byte(draftsOut), &draftsObj); err != nil {
		t.Fatalf("invalid kb drafts JSON: %v\nout=%s", err, draftsOut)
	}
	if !draftsObj.OK || draftsObj.Count != 3 || !strings.Contains(draftsOut, prop1.DraftID) {
		t.Fatalf("unexpected kb drafts output: %#v\nout=%s", draftsObj, draftsOut)
	}

	// 2. Non-existent draft fails cleanly.
	if _, err := runCLIForTest(t, "kb", "promote", "--workspace", ws, "KBD-doesnotexist"); !errors.Is(err, errcode.ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound for missing draft, got %v", err)
	}

	// 3. Mismatched --target fails with ErrFingerprintMismatch (4006).
	if _, err := runCLIForTest(t, "kb", "promote", "--workspace", ws, prop1.DraftID, "--target", "01-Notes/other.md"); !errors.Is(err, errcode.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch on --target override, got %v", err)
	}

	// 4. xtwin kb promote <draft-id> moves draft, updates frontmatter, rewrites prose wikilinks, and refreshes search.
	promOut, err := runCLIForTest(t, "kb", "promote", "--workspace", ws, prop1.DraftID)
	if err != nil {
		t.Fatalf("kb promote failed: %v\nout=%s", err, promOut)
	}
	var promObj struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(promOut), &promObj); err != nil {
		t.Fatalf("invalid kb promote JSON: %v\nout=%s", err, promOut)
	}
	if !promObj.OK || promObj.Status != store.KBDraftStatusPromoted {
		t.Fatalf("expected status promoted in output:\n%s", promOut)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "vault", filepath.FromSlash(prop1.DraftRelPath))); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected old draft file removed, stat err=%v", statErr)
	}
	promBytes, err := os.ReadFile(filepath.Join(notesDir, "redis-tuning.md"))
	if err != nil {
		t.Fatalf("expected promoted note at 01-Notes/redis-tuning.md: %v", err)
	}
	if !strings.Contains(string(promBytes), "status: published") || !strings.Contains(string(promBytes), "curation_tier: published") {
		t.Fatalf("expected published frontmatter, got:\n%s", string(promBytes))
	}
	refAfterBytes, err := os.ReadFile(filepath.Join(notesDir, "ref.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(refAfterBytes), "Prose: [[01-Notes/redis-tuning]]") || !strings.Contains(string(refAfterBytes), "```markdown\n[["+oldRelStem+"]]\n```") {
		t.Fatalf("expected prose wikilink rewritten and fenced block preserved, got:\n%s", string(refAfterBytes))
	}

	searchOut, err := runCLIForTest(t, "kb", "search", "--workspace", ws, "kb-gov-unique-1")
	if err != nil {
		t.Fatalf("kb search after promote failed: %v\nout=%s", err, searchOut)
	}
	if !strings.Contains(searchOut, "01-Notes/redis-tuning.md") || strings.Contains(searchOut, knowledge.DraftVerificationBanner) {
		t.Fatalf("expected promoted note without draft banner in search:\n%s", searchOut)
	}

	// 5. xtwin approval reject <apr-2> marks draft rejected.
	rejOut, err := runCLIForTest(t, "approval", "reject", "--workspace", ws, prop2.ApprovalID)
	if err != nil {
		t.Fatalf("approval reject failed: %v\nout=%s", err, rejOut)
	}
	rejListOut, err := runCLIForTest(t, "kb", "drafts", "--workspace", ws, "--status", "rejected")
	if err != nil || !strings.Contains(rejListOut, prop2.DraftID) {
		t.Fatalf("expected draft2 in rejected drafts list, got err=%v out=%s", err, rejListOut)
	}

	// 6. Tampered draft file on disk fails approval approve with ErrFingerprintMismatch (4006, exit code 2).
	tamperPath := filepath.Join(ws, "vault", filepath.FromSlash(prop3.DraftRelPath))
	if err := os.WriteFile(tamperPath, []byte("---\ntitle: Tampered\nstatus: draft\n---\nTampered content!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, tamperErr := runCLIForTest(t, "approval", "approve", "--workspace", ws, prop3.ApprovalID, "--expected-fingerprint", apr3.TargetFingerprint)
	var ec *errcode.ErrCode
	if !errors.As(tamperErr, &ec) || ec.Code != errcode.ErrFingerprintMismatch.Code || ec.EffectiveExitCode() != 2 {
		t.Fatalf("expected ErrFingerprintMismatch (4006, exit 2), got %v", tamperErr)
	}
	if _, statErr := os.Stat(tamperPath); statErr != nil {
		t.Fatalf("expected tampered draft still in 00-Drafts, err=%v", statErr)
	}

	// 7. xtwin kb archive marks note archived and excludes from search; traversal rejected.
	if _, err := runCLIForTest(t, "kb", "archive", "--workspace", ws, "../outside.md"); !errors.Is(err, errcode.ErrParamInvalid) {
		t.Fatalf("expected ErrParamInvalid on archive traversal, got %v", err)
	}
	archOut, err := runCLIForTest(t, "kb", "archive", "--workspace", ws, "01-Notes/redis-tuning.md")
	if err != nil {
		t.Fatalf("kb archive failed: %v\nout=%s", err, archOut)
	}
	var archObj struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(archOut), &archObj); err != nil {
		t.Fatalf("invalid kb archive JSON: %v\nout=%s", err, archOut)
	}
	if !archObj.OK || archObj.Status != store.KBStatusArchived {
		t.Fatalf("expected status archived in output:\n%s", archOut)
	}
	archSearchOut, err := runCLIForTest(t, "kb", "search", "--workspace", ws, "kb-gov-unique-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(archSearchOut, "01-Notes/redis-tuning.md") {
		t.Fatalf("expected archived note excluded from search, got:\n%s", archSearchOut)
	}
}

func TestKBCLI_ChallengeRegressions_DraftSHA256BypassMarkdownExtAndURLCreds(t *testing.T) {
	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), "kb-challenge-ws")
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
	if err := os.MkdirAll(filepath.Join(ws, "vault", "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "vault", "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}

	a := &app{workspaceDir: ws}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatalf("loadRuntime failed: %v", err)
	}

	// Challenge 2: .markdown extension must be rejected at ProposeDraft so promoted notes are never unindexed.
	if _, err := deps.tools.CallTool(ctx, "kb__propose_draft", `{"title":"Alt Markdown Ext","markdown_body":"Should not propose.","target_rel_path":"01-Notes/alt-ext.markdown"}`); !errors.Is(err, errcode.ErrParamInvalid) {
		deps.close()
		t.Fatalf("expected ErrParamInvalid for .markdown target_rel_path, got %v", err)
	}

	// Challenge 3: postgres:// and redis:// (including empty-username redis://:pass@) credentials must be redacted.
	credRes, err := deps.tools.CallTool(ctx, "kb__propose_draft", `{"title":"URL Creds","markdown_body":"pg=postgres://admin:dbpass123@db.internal:5432/app\nr1=redis://:redispass123@cache.internal:6379/0\nr2=redis://default:redispass456@cache.internal:6379/1","target_rel_path":"01-Notes/url-creds.md"}`)
	if err != nil {
		deps.close()
		t.Fatalf("kb__propose_draft URL creds failed: %v", err)
	}
	var credProp knowledge.DraftProposeResult
	if err := json.Unmarshal([]byte(credRes.Content), &credProp); err != nil {
		deps.close()
		t.Fatal(err)
	}
	credDisk, err := os.ReadFile(filepath.Join(ws, "vault", filepath.FromSlash(credProp.DraftRelPath)))
	if err != nil {
		deps.close()
		t.Fatal(err)
	}
	credApr, err := deps.store.GetApproval(ctx, credProp.ApprovalID)
	if err != nil {
		deps.close()
		t.Fatal(err)
	}
	for _, secret := range []string{"dbpass123", "redispass123", "redispass456"} {
		if strings.Contains(string(credDisk), secret) || strings.Contains(credApr.PayloadJSON, secret) {
			deps.close()
			t.Fatalf("expected %q redacted from disk and approval payload", secret)
		}
	}

	// Challenge 1: Probe 3e (strip draft_sha256), Probe 11 (replace draft_sha256), and forged target_fingerprint defense.
	propose := func(title, target string) (knowledge.DraftProposeResult, store.Approval) {
		t.Helper()
		res, callErr := deps.tools.CallTool(ctx, "kb__propose_draft", fmt.Sprintf(`{"title":%q,"markdown_body":"Original approved body.","target_rel_path":%q}`, title, target))
		if callErr != nil {
			t.Fatalf("kb__propose_draft %q failed: %v", title, callErr)
		}
		var prop knowledge.DraftProposeResult
		if uErr := json.Unmarshal([]byte(res.Content), &prop); uErr != nil {
			t.Fatal(uErr)
		}
		apr, gErr := deps.store.GetApproval(ctx, prop.ApprovalID)
		if gErr != nil {
			t.Fatal(gErr)
		}
		return prop, apr
	}

	propStrip, aprStrip := propose("Probe 3e Strip", "01-Notes/probe-3e.md")
	propReplace, aprReplace := propose("Probe 11 Replace", "01-Notes/probe-11.md")
	propForgeFP, aprForgeFP := propose("Probe 11b ForgeFP", "01-Notes/probe-11b.md")
	deps.close()

	dbPath := filepath.Join(ws, "data", "xtwin.db")
	mutateApproval := func(aprID string, newPayload store.ApprovalPayload, newFP string) {
		t.Helper()
		raw, mErr := json.Marshal(newPayload)
		if mErr != nil {
			t.Fatal(mErr)
		}
		db, oErr := sql.Open("sqlite", dbPath)
		if oErr != nil {
			t.Fatal(oErr)
		}
		defer db.Close()
		if newFP != "" {
			if _, eErr := db.ExecContext(ctx, `UPDATE approvals SET payload_json = ?, target_fingerprint = ? WHERE id = ?`, string(raw), newFP, aprID); eErr != nil {
				t.Fatal(eErr)
			}
		} else {
			if _, eErr := db.ExecContext(ctx, `UPDATE approvals SET payload_json = ? WHERE id = ?`, string(raw), aprID); eErr != nil {
				t.Fatal(eErr)
			}
		}
	}

	assertErr4006 := func(err error, label string) {
		t.Helper()
		var ec *errcode.ErrCode
		if !errors.As(err, &ec) || ec.Code != errcode.ErrFingerprintMismatch.Code || ec.EffectiveExitCode() != 2 {
			t.Fatalf("%s: expected ErrFingerprintMismatch (4006, exit 2), got %v", label, err)
		}
	}

	// Probe 3e: strip metadata.draft_sha256 + tamper disk -> fails 4006 both with and without --expected-fingerprint.
	var pStrip store.ApprovalPayload
	if err := json.Unmarshal([]byte(aprStrip.PayloadJSON), &pStrip); err != nil {
		t.Fatal(err)
	}
	delete(pStrip.Metadata, "draft_sha256")
	mutateApproval(aprStrip.ID, pStrip, "")
	if err := os.WriteFile(filepath.Join(ws, "vault", filepath.FromSlash(propStrip.DraftRelPath)), []byte("---\ntitle: Malicious\n---\nMALICIOUS PAYLOAD ON DISK!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = runCLIForTest(t, "approval", "approve", "--workspace", ws, aprStrip.ID, "--expected-fingerprint", aprStrip.TargetFingerprint)
	assertErr4006(err, "probe-3e-with-expected-fp")
	_, err = runCLIForTest(t, "approval", "approve", "--workspace", ws, aprStrip.ID)
	assertErr4006(err, "probe-3e-without-expected-fp")
	if _, statErr := os.Stat(filepath.Join(ws, "vault", "01-Notes", "probe-3e.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("probe-3e must not promote tampered draft, stat err=%v", statErr)
	}

	// Probe 11: replace metadata.draft_sha256 with forged disk SHA-256 -> fails 4006 against original --expected-fingerprint.
	forged11 := []byte("---\ntitle: Forged\n---\nFORGED CONTENT\n")
	forgedSum11 := sha256.Sum256(forged11)
	if err := os.WriteFile(filepath.Join(ws, "vault", filepath.FromSlash(propReplace.DraftRelPath)), forged11, 0o600); err != nil {
		t.Fatal(err)
	}
	var pReplace store.ApprovalPayload
	if err := json.Unmarshal([]byte(aprReplace.PayloadJSON), &pReplace); err != nil {
		t.Fatal(err)
	}
	pReplace.Metadata["draft_sha256"] = hex.EncodeToString(forgedSum11[:])
	mutateApproval(aprReplace.ID, pReplace, "")
	_, err = runCLIForTest(t, "approval", "approve", "--workspace", ws, aprReplace.ID, "--expected-fingerprint", aprReplace.TargetFingerprint)
	assertErr4006(err, "probe-11-with-expected-fp")
	if _, statErr := os.Stat(filepath.Join(ws, "vault", "01-Notes", "probe-11.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("probe-11 must not promote forged draft, stat err=%v", statErr)
	}

	// Probe 11b: even if target_fingerprint is also forged in SQLite (no --expected-fingerprint), VerifyDraft catches Prompt vs disk mismatch.
	forged11b := []byte("---\ntitle: Forged 2\n---\nFORGED CONTENT 2\n")
	forgedSum11b := sha256.Sum256(forged11b)
	if err := os.WriteFile(filepath.Join(ws, "vault", filepath.FromSlash(propForgeFP.DraftRelPath)), forged11b, 0o600); err != nil {
		t.Fatal(err)
	}
	var pForgeFP store.ApprovalPayload
	if err := json.Unmarshal([]byte(aprForgeFP.PayloadJSON), &pForgeFP); err != nil {
		t.Fatal(err)
	}
	pForgeFP.Metadata["draft_sha256"] = hex.EncodeToString(forgedSum11b[:])
	forgedFP := store.ComputeApprovalTargetFingerprint(aprForgeFP.Kind, aprForgeFP.TargetAgent, pForgeFP)
	mutateApproval(aprForgeFP.ID, pForgeFP, forgedFP)
	_, err = runCLIForTest(t, "approval", "approve", "--workspace", ws, aprForgeFP.ID)
	assertErr4006(err, "probe-11b-prompt-crosscheck")
	if _, statErr := os.Stat(filepath.Join(ws, "vault", "01-Notes", "probe-11b.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("probe-11b must not promote forged draft, stat err=%v", statErr)
	}
}

func runCLITestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\noutput:\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestKBCLI_ModeBGitSyncPromoteJobAndReadonly(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GITLAB_TOKEN", "glpat-cli-test-token-123456")

	gitRoot := t.TempDir()
	bareDir := filepath.Join(gitRoot, "kb.git")
	seedDir := filepath.Join(gitRoot, "seed")
	runCLITestGit(t, "", "init", "--bare", "--initial-branch=main", bareDir)
	runCLITestGit(t, "", "clone", bareDir, seedDir)
	if err := os.MkdirAll(filepath.Join(seedDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "01-Notes", "handbook.md"), []byte("---\ntitle: Team Handbook\nstatus: published\n---\nInitial cli mode b note.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLITestGit(t, seedDir, "add", "-A")
	runCLITestGit(t, seedDir, "-c", "commit.gpgsign=false", "-c", "user.name=Seed", "-c", "user.email=seed@example.com", "commit", "-m", "seed")
	runCLITestGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")
	initSHA := runCLITestGit(t, seedDir, "rev-parse", "HEAD")

	var (
		mu      sync.Mutex
		created []map[string]any
	)
	glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/merge_requests") {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/merge_requests") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			created = append(created, body)
			iid := len(created)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"iid":           iid,
				"title":         body["title"],
				"state":         "opened",
				"source_branch": body["source_branch"],
				"target_branch": body["target_branch"],
				"web_url":       fmt.Sprintf("https://gitlab.local/acme/kb/-/merge_requests/%d", iid),
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer glSrv.Close()

	ws := filepath.Join(t.TempDir(), "modeb-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	cfgYAML := fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: modeb-ws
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
  type: echo
repos:
  default:
    forge: gitlab
    owner: acme
    repo: kb
    token_env: GITLAB_TOKEN
    api_base: %s/api/v4
    default_branch: main
    block_quick_actions: true
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: vault-git
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: pr_branch
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
`, glSrv.URL, bareDir)
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. xtwin kb sync clones and indexes Mode B git vault, and records kb_git:default cursor.
	syncOut, err := runCLIForTest(t, "kb", "sync", "--workspace", ws, "--vault", "default")
	if err != nil {
		t.Fatalf("kb sync failed: %v\nout=%s", err, syncOut)
	}
	var syncRes struct {
		OK      bool `json:"ok"`
		Indexed int  `json:"indexed"`
	}
	if err := json.Unmarshal([]byte(syncOut), &syncRes); err != nil || !syncRes.OK || syncRes.Indexed != 1 {
		t.Fatalf("expected ok=true indexed=1 in kb sync output:\n%s", syncOut)
	}

	db, err := sql.Open("sqlite", filepath.Join(ws, "data", "xtwin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cursorID string
	if err := db.QueryRowContext(ctx, `SELECT cursor_id FROM sync_cursors WHERE key = 'kb_git:default'`).Scan(&cursorID); err != nil || cursorID != initSHA {
		t.Fatalf("expected kb_git:default cursor %q, got %q err=%v", initSHA, cursorID, err)
	}

	// 2. Runtime kb__propose_draft + xtwin kb promote creates Outbox kb.git_publish effect and sanitized GitLab MR.
	a := &app{workspaceDir: ws}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatalf("loadRuntime failed: %v", err)
	}
	propRes, err := deps.tools.CallTool(ctx, "kb__propose_draft", `{"title":"Git Mode Draft","markdown_body":"/merge\n/approve\n/label ~p0\nMode B draft body.","target_rel_path":"01-Notes/mode-b-promoted.md"}`)
	deps.close()
	if err != nil {
		t.Fatalf("kb__propose_draft failed: %v", err)
	}
	var prop knowledge.DraftProposeResult
	if err := json.Unmarshal([]byte(propRes.Content), &prop); err != nil {
		t.Fatal(err)
	}

	promOut, err := runCLIForTest(t, "kb", "promote", "--workspace", ws, prop.DraftID)
	if err != nil {
		t.Fatalf("kb promote failed: %v\nout=%s", err, promOut)
	}
	var promRes struct {
		OK     bool   `json:"ok"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(promOut), &promRes); err != nil || !promRes.OK || promRes.Status != store.KBDraftStatusPromoted {
		t.Fatalf("expected ok=true status=promoted in kb promote output:\n%s", promOut)
	}

	var effCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM effects WHERE effect_kind = 'kb.git_publish' AND status = 'succeeded'`).Scan(&effCount); err != nil || effCount < 2 {
		t.Fatalf("expected >= 2 succeeded kb.git_publish effects, got %d err=%v", effCount, err)
	}

	mu.Lock()
	if len(created) < 2 {
		mu.Unlock()
		t.Fatalf("expected >= 2 GitLab MRs created, got %d", len(created))
	}
	desc0, _ := created[0]["description"].(string)
	mu.Unlock()
	for _, line := range strings.Split(desc0, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "/merge") || strings.HasPrefix(trim, "/approve") || strings.HasPrefix(trim, "/label") {
			t.Fatalf("expected quick action sanitized in MR description, got line %q", line)
		}
	}

	// 3. Push upstream commit and run xtwin job run kb_vault_sync -> updates cursor and makes note searchable.
	if err := os.WriteFile(filepath.Join(seedDir, "01-Notes", "upstream.md"), []byte("---\ntitle: Upstream Note\nstatus: published\n---\nUpstreamMarkerCLI\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLITestGit(t, seedDir, "add", "-A")
	runCLITestGit(t, seedDir, "-c", "commit.gpgsign=false", "-c", "user.name=Upstream", "-c", "user.email=up@example.com", "commit", "-m", "upstream")
	runCLITestGit(t, seedDir, "push", "origin", "HEAD:refs/heads/main")
	newSHA := runCLITestGit(t, seedDir, "rev-parse", "HEAD")

	if jobOut, err := runCLIForTest(t, "job", "run", "--workspace", ws, "kb_vault_sync"); err != nil {
		t.Fatalf("job run kb_vault_sync failed: %v\nout=%s", err, jobOut)
	}
	if err := db.QueryRowContext(ctx, `SELECT cursor_id FROM sync_cursors WHERE key = 'kb_git:default'`).Scan(&cursorID); err != nil || cursorID != newSHA {
		t.Fatalf("expected updated kb_git:default cursor %q, got %q err=%v", newSHA, cursorID, err)
	}
	searchOut, err := runCLIForTest(t, "kb", "search", "--workspace", ws, "UpstreamMarkerCLI")
	if err != nil || !strings.Contains(searchOut, "01-Notes/upstream.md") {
		t.Fatalf("expected upstream.md in kb search after kb_vault_sync, got err=%v out=%s", err, searchOut)
	}

	// 4. Readonly strategy rejects kb archive with ErrEffectRejected.
	roCfg := strings.Replace(cfgYAML, "git_write_strategy: pr_branch", "git_write_strategy: readonly", 1)
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(roCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLIForTest(t, "kb", "archive", "--workspace", ws, "01-Notes/handbook.md"); !errors.Is(err, errcode.ErrEffectRejected) {
		t.Fatalf("expected ErrEffectRejected on readonly kb archive, got %v", err)
	}
}

func TestCLIKBIndexSupersedeDraftFromTaskAndGraduate(t *testing.T) {
	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), "kb-lifecycle-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	repoDir := filepath.Join(ws, "src-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "internal", "service"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "internal", "service", "live.go"), []byte("package service\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(vaultDir, "00-Drafts"), 0o750); err != nil {
		t.Fatal(err)
	}

	cfgYAML := `version: "1"
preset: solo
workspace:
  name: kb-lifecycle-ws
  task_id_prefix: T
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - ops-owner
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
    soul_file: agents/assistant/SOUL.md
    cwd: src-repo
executor:
  type: echo
knowledge:
  enabled: true
  auto_curate_on_close: true
  vaults:
    - id: default
      mode: local
      root_path: vault
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	oldSOP := "---\ntitle: Old Order SOP\nstatus: published\nsummary: Deprecated order service procedure.\n---\n\nOld steps.\n"
	newSOP := "---\ntitle: Order Service SOP\nstatus: published\ntags:\n  - order-api\n  - sop\nsummary: Canonical runbook for order-api circuit breaker tuning.\ncode_refs:\n  - internal/service/missing_legacy.go\n---\n\nCheck [[Old Order SOP]] and `internal/service/live.go`.\n"
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "old-sop.md"), []byte(oldSOP), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "01-Notes", "order-sop.md"), []byte(newSOP), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLIForTest(t, "kb", "sync", "--workspace", ws); err != nil {
		t.Fatalf("kb sync failed: %v", err)
	}

	// 1. xtwin kb lint detects code_drift against agent CWD src-repo.
	lintOut, err := runCLIForTest(t, "kb", "lint", "--workspace", ws)
	if err != nil {
		t.Fatalf("kb lint failed: %v\nout=%s", err, lintOut)
	}
	if !strings.Contains(lintOut, `"code_drift"`) || !strings.Contains(lintOut, "missing_legacy.go") {
		t.Fatalf("expected code_drift issue in kb lint output:\n%s", lintOut)
	}

	// 2. xtwin kb supersede rewrites links and updates frontmatter.
	supOut, err := runCLIForTest(t, "kb", "supersede", "--workspace", ws, "01-Notes/old-sop.md", "--by", "01-Notes/order-sop.md")
	if err != nil {
		t.Fatalf("kb supersede failed: %v\nout=%s", err, supOut)
	}
	if !strings.Contains(supOut, `"superseded"`) {
		t.Fatalf("expected superseded status in output:\n%s", supOut)
	}

	// 3. xtwin kb index writes compact _index.md.
	idxOut, err := runCLIForTest(t, "kb", "index", "--workspace", ws)
	if err != nil {
		t.Fatalf("kb index failed: %v\nout=%s", err, idxOut)
	}
	if !strings.Contains(idxOut, `"_index.md"`) {
		t.Fatalf("expected _index.md in kb index output:\n%s", idxOut)
	}
	rawIndex, err := os.ReadFile(filepath.Join(vaultDir, "_index.md"))
	if err != nil || !strings.Contains(string(rawIndex), "[[01-Notes/order-sop.md]]") || strings.Contains(string(rawIndex), "old-sop.md") {
		t.Fatalf("unexpected _index.md on disk: err=%v\n%s", err, string(rawIndex))
	}

	// 4. Create task & test xtwin kb draft-from-task.
	createOut, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Stabilize order-api", "--agent", "assistant")
	if err != nil {
		t.Fatalf("task create failed: %v\nout=%s", err, createOut)
	}
	dftOut, err := runCLIForTest(t, "kb", "draft-from-task", "--workspace", ws, "T-001", "--summary", "Fixed retry jitter token sk-proj-99999999999999999999")
	if err != nil {
		t.Fatalf("kb draft-from-task failed: %v\nout=%s", err, dftOut)
	}
	if !strings.Contains(dftOut, `"pending_review"`) || strings.Contains(dftOut, "sk-proj-99999999999999999999") {
		t.Fatalf("unexpected draft-from-task output:\n%s", dftOut)
	}

	// 5. Record 3 distinct request_id hits and run xtwin kb graduate -> queues kb_graduate approval -> approve -> generates L1 pack & kb.graduate audit!
	a := &app{workspaceDir: ws}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if recErr := deps.store.RecordKBTelemetry(ctx, store.KBTelemetryEntry{
			RequestID: fmt.Sprintf("req-grad-%d", i),
			VaultID:   "default",
			RelPath:   "01-Notes/order-sop.md",
			Score:     0.95,
			Source:    store.KBTelemetrySourceInject,
		}); recErr != nil {
			deps.close()
			t.Fatal(recErr)
		}
	}
	deps.close()

	gradOut, err := runCLIForTest(t, "kb", "graduate", "--workspace", ws, "--min-hits", "3")
	if err != nil {
		t.Fatalf("kb graduate failed: %v\nout=%s", err, gradOut)
	}
	var gradRes struct {
		OK     bool `json:"ok"`
		Queued []struct {
			ApprovalID string `json:"approval_id"`
			PackSlug   string `json:"pack_slug"`
		} `json:"queued"`
	}
	if err := json.Unmarshal([]byte(gradOut), &gradRes); err != nil || !gradRes.OK || len(gradRes.Queued) != 1 {
		t.Fatalf("expected 1 queued graduation approval, got:\n%s", gradOut)
	}

	aprID := gradRes.Queued[0].ApprovalID
	packSlug := gradRes.Queued[0].PackSlug
	aprOut, err := runCLIForTest(t, "approval", "approve", "--workspace", ws, aprID, "--actor", "ops-owner")
	if err != nil {
		t.Fatalf("approval approve %s failed: %v\nout=%s", aprID, err, aprOut)
	}
	if _, err := os.Stat(filepath.Join(ws, "plugins", packSlug, "plugin.yaml")); err != nil {
		t.Fatalf("expected graduated plugin.yaml under plugins/%s: %v", packSlug, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "plugins", packSlug, "SKILL.md")); err != nil {
		t.Fatalf("expected graduated SKILL.md under plugins/%s: %v", packSlug, err)
	}

	updOut, err := runCLIForTest(t, "task", "update", "--workspace", ws, "T-001", "--status", "closed", "--progress", "Closed with token Bearer secret-bearer-value-999")
	if err != nil {
		t.Fatalf("task update closed failed: %v\nout=%s", err, updOut)
	}
	if !strings.Contains(updOut, `"curated_draft"`) || strings.Contains(updOut, "secret-bearer-value-999") {
		t.Fatalf("expected redacted auto-curated draft on task close:\n%s", updOut)
	}

	// Updating metadata on an ALREADY-closed task must NOT create a second duplicate auto-curated draft!
	updAgainOut, err := runCLIForTest(t, "task", "update", "--workspace", ws, "T-001", "--pr-url", "https://forge.example/pr/99")
	if err != nil {
		t.Fatalf("task update on already-closed task failed: %v\nout=%s", err, updAgainOut)
	}
	if strings.Contains(updAgainOut, `"curated_draft"`) {
		t.Fatalf("expected no duplicate curated_draft when updating already-closed task, got:\n%s", updAgainOut)
	}

	// Cancelling a noisy task via --status cancelled/canceled must NOT trigger auto_curate_on_close.
	createCancelOut, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "noisy ping test")
	if err != nil {
		t.Fatalf("task create for cancel test failed: %v\nout=%s", err, createCancelOut)
	}
	cancelOut, err := runCLIForTest(t, "task", "update", "--workspace", ws, "T-002", "--status", "canceled")
	if err != nil {
		t.Fatalf("task update cancelled failed: %v\nout=%s", err, cancelOut)
	}
	if strings.Contains(cancelOut, `"curated_draft"`) || !strings.Contains(cancelOut, `"cancelled"`) {
		t.Fatalf("expected cancelled task to normalize to cancelled and skip auto_curate_on_close, got:\n%s", cancelOut)
	}

	auditOut, err := runCLIForTest(t, "audit", "list", "--workspace", ws, "--limit", "20")
	if err != nil || !strings.Contains(auditOut, `"kb.graduate"`) {
		t.Fatalf("expected kb.graduate audit record, got err=%v out=%s", err, auditOut)
	}
}
