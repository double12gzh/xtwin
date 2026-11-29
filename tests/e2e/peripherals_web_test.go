//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupGitLabRepoConfig(t *testing.T, env *xtwinEnv, glURL, owner, repo string, blockQuickActions *bool) {
	t.Helper()
	bqaLine := ""
	if blockQuickActions != nil {
		bqaLine = fmt.Sprintf("    block_quick_actions: %t\n", *blockQuickActions)
	}
	env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-gitlab
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
executor:
  type: echo
repos:
  my-gl:
    forge: gitlab
    api_base: %s/api/v4
    owner: %s
    repo: %s
    token_env: GITLAB_TOKEN
    default_branch: main
    branch_prefix: agent
    issue_prefix: XT
%s`, glURL, owner, repo, bqaLine))
}

func assertNoLineStartsWithQuickAction(t *testing.T, desc string, cmds ...string) {
	t.Helper()
	for _, line := range strings.Split(strings.ReplaceAll(desc, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		for _, cmd := range cmds {
			if trimmed == cmd || strings.HasPrefix(trimmed, cmd+" ") || strings.HasPrefix(trimmed, cmd+"\t") {
				t.Fatalf("expected quick action %q to be neutralized at line start, found raw line %q in:\n%s", cmd, line, desc)
			}
		}
	}
}

func TestTier1_F7_GitLabForge(t *testing.T) {
	t.Parallel()

	t.Run("GitLabPRListSendsTokenEncodesPathAndNormalizes", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-list"
		gl.mrs = append(gl.mrs, gitLabMRRecord{
			IID:          7,
			Title:        "Add GitLab support",
			Description:  "Normalized MR",
			SourceBranch: "agent/feat/XT-7-gl",
			TargetBranch: "main",
			State:        "opened",
			WebURL:       gl.URL + "/acme/demo/-/merge_requests/7",
			UpdatedAt:    time.Now().UTC().Format(time.RFC3339),
			ProjectPath:  "acme/demo",
		})
		gl.mu.Unlock()

		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)
		res := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-list"},
			"forge", "pr", "list", "--repo", "my-gl", "--state", "open")
		assertJSONOK(t, res)

		if fg, _ := res.RawJSON["forge"].(string); fg != "gitlab" {
			t.Fatalf("expected forge=gitlab, got %q", fg)
		}
		prs := extractJSONSlice(t, res.RawJSON, "prs")
		if len(prs) != 1 {
			t.Fatalf("expected 1 normalized PR, got %d", len(prs))
		}
		pr, _ := prs[0].(map[string]any)
		if num, ok := jsonAsInt(pr["number"]); !ok || num != 7 {
			t.Fatalf("expected number=7 (mapped from iid), got %v", pr["number"])
		}
		if pr["head"] != "agent/feat/XT-7-gl" || pr["base"] != "main" || pr["state"] != "opened" {
			t.Fatalf("unexpected normalized PR fields: %#v", pr)
		}
		if urlStr, _ := pr["html_url"].(string); !strings.Contains(urlStr, "/acme/demo/-/merge_requests/7") {
			t.Fatalf("expected html_url mapped from web_url, got %q", urlStr)
		}
	})

	t.Run("GitLabPRCreateSanitizesQuickActions", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-create"
		gl.mu.Unlock()

		bqa := true
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", &bqa)

		body := "Summary\n/merge\n/approve\n/close\n/label ~bug"
		res := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-create"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-8-safe", "--base", "main", "--title", "Safe MR", "--body", body)
		assertJSONOK(t, res)

		mrs := gl.CreatedMRs()
		if len(mrs) != 1 {
			t.Fatalf("expected 1 created MR, got %d", len(mrs))
		}
		assertNoLineStartsWithQuickAction(t, mrs[0].Description, "/merge", "/approve", "/close", "/label")
	})

	t.Run("GitLabDraftAndMergedCommitSHADetection", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-draft"
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)

		draftRes := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-draft"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-9-wip", "--base", "main", "--title", "Draft: WIP feature", "--draft")
		assertJSONOK(t, draftRes)
		mrs := gl.CreatedMRs()
		if len(mrs) != 1 || (!mrs[0].Draft && !strings.HasPrefix(mrs[0].Title, "Draft:")) {
			t.Fatalf("expected draft MR recorded, got %#v", mrs)
		}

		// Seed a merged MR with merge_commit_sha/squash_commit_sha and a pr_open task for reconciler.
		gl.mu.Lock()
		gl.mrs = append(gl.mrs, gitLabMRRecord{
			IID:             12,
			Title:           "Merged feature",
			SourceBranch:    "agent/feat/XT-12-done",
			TargetBranch:    "main",
			State:           "merged",
			WebURL:          gl.URL + "/acme/demo/-/merge_requests/12",
			MergedAt:        time.Now().UTC().Format(time.RFC3339),
			MergeCommitSHA:  "deadbeef1234",
			SquashCommitSHA: "cafebabe5678",
			UpdatedAt:       time.Now().UTC().Format(time.RFC3339),
			ProjectPath:     "acme/demo",
		})
		gl.mu.Unlock()

		assertJSONOK(t, env.runCLI(t, "doctor"))
		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at)
			VALUES ('T-12', 'Merged feature', 'assistant', 'pr_open', 'cli', '', 'r-12', 'my-gl', 12, ?, '', '', ?, ?)`,
			gl.URL+"/acme/demo/-/merge_requests/12", now, now,
		)

		recRes := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-draft"}, "job", "run", "forge_pr_reconciler")
		assertJSONOK(t, recRes)
		taskStatus := env.queryScalarString(t, `SELECT status FROM tasks WHERE id = 'T-12'`)
		if taskStatus != "merged" {
			t.Fatalf("expected task T-12 reconciled to merged, got %q", taskStatus)
		}
	})

	t.Run("GitLabCheckBranchAndPRReconciler", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-chk"
		gl.mrs = append(gl.mrs, gitLabMRRecord{
			IID:          1,
			Title:        "Open MR",
			SourceBranch: "agent/feat/XT-1-open",
			TargetBranch: "main",
			State:        "opened",
			WebURL:       gl.URL + "/acme/demo/-/merge_requests/1",
			UpdatedAt:    time.Now().UTC().Format(time.RFC3339),
			ProjectPath:  "acme/demo",
		})
		// Seed a note record on MR !1 for mock completeness; forge check-branch and forge_pr_reconciler inspect branch naming and MR state.
		gl.notes[1] = []gitLabNoteRecord{
			{ID: 101, Body: "LGTM", Author: "reviewer", CreatedAt: time.Now().UTC().Format(time.RFC3339)},
		}
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)

		okBranch := env.runCLI(t, "forge", "check-branch", "--repo", "my-gl", "--branch", "agent/feat/XT-1-open")
		assertJSONOK(t, okBranch)

		badBranch := env.runCLI(t, "forge", "check-branch", "--repo", "my-gl", "--branch", "invalid-branch")
		assertJSONError(t, badBranch, 1002, 1)

		assertJSONOK(t, env.runCLI(t, "doctor"))
		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO tasks (id, title, agent_name, status, channel, external_id, request_id, repo, pr_number, pr_url, worktree, source_ref, created_at, updated_at)
			VALUES ('T-1', 'Open MR', 'assistant', 'pr_open', 'cli', '', 'r-1', 'my-gl', 1, ?, '', '', ?, ?)`,
			gl.URL+"/acme/demo/-/merge_requests/1", now, now,
		)

		recRes := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-chk"}, "job", "run", "forge_pr_reconciler")
		assertJSONOK(t, recRes)
		if st := env.queryScalarString(t, `SELECT status FROM tasks WHERE id = 'T-1'`); st != "pr_open" {
			t.Fatalf("expected opened MR task to stay pr_open, got %q", st)
		}
	})

	t.Run("GitLabBlockQuickActionsFalseAllowsRawDescription", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-raw"
		gl.mu.Unlock()

		bqa := false
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", &bqa)

		rawBody := "Body\n/merge\n/approve"
		res := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-raw"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-10-raw", "--base", "main", "--title", "Raw MR", "--body", rawBody)
		assertJSONOK(t, res)

		mrs := gl.CreatedMRs()
		if len(mrs) != 1 || mrs[0].Description != rawBody {
			t.Fatalf("expected raw description preserved when block_quick_actions=false, got %#v", mrs)
		}
	})
}

func TestTier2_F7_GitLabForge_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("MidLineSlashPreservedWhileLineLeadingNeutralized", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-mid"
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)

		body := "see /merge docs for details\n/merge\r\n/approve"
		res := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-mid"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-11-mid", "--base", "main", "--title", "Mid-line", "--body", body)
		assertJSONOK(t, res)

		desc := gl.CreatedMRs()[0].Description
		if !strings.Contains(desc, "see /merge docs for details") {
			t.Fatalf("expected mid-line /merge preserved, got %q", desc)
		}
		assertNoLineStartsWithQuickAction(t, desc, "/merge", "/approve")
	})

	t.Run("NestedMultiGroupGitLabPathURLEscaped", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-nested"
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "org/sub", "service", nil)

		createRes := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-nested"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-20-nest", "--base", "main", "--title", "Nested group MR")
		assertJSONOK(t, createRes)

		mrs := gl.CreatedMRs()
		if len(mrs) != 1 || mrs[0].ProjectPath != "org/sub/service" {
			t.Fatalf("expected unescaped project path org/sub/service from URL-escaped route, got %#v", mrs)
		}

		listRes := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-nested"},
			"forge", "pr", "list", "--repo", "my-gl", "--state", "open")
		assertJSONOK(t, listRes)
		if len(extractJSONSlice(t, listRes.RawJSON, "prs")) != 1 {
			t.Fatalf("expected 1 PR listed for nested group path")
		}
	})

	t.Run("GitLab401And500ErrorsRedacted", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "expected-token-abc"
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)

		const leakedToken = "glpat-super-secret-xyz"
		res401 := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": leakedToken},
			"forge", "pr", "list", "--repo", "my-gl")
		if res401.ExitCode == 0 || res401.RawJSON["ok"] != false {
			t.Fatalf("expected non-zero error on 401, got %#v", res401)
		}
		if strings.Contains(res401.Stdout, leakedToken) || strings.Contains(res401.Stderr, leakedToken) {
			t.Fatalf("token leaked in 401 error output")
		}

		srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom ` + leakedToken + `"}`))
		}))
		defer srv500.Close()
		setupGitLabRepoConfig(t, env, srv500.URL, "acme", "demo", nil)

		res500 := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": leakedToken},
			"forge", "pr", "list", "--repo", "my-gl")
		if res500.ExitCode == 0 || res500.RawJSON["ok"] != false {
			t.Fatalf("expected non-zero error on 500, got %#v", res500)
		}
		if strings.Contains(res500.Stdout, leakedToken) || strings.Contains(res500.Stderr, leakedToken) {
			t.Fatalf("token leaked in 500 error output")
		}
	})

	t.Run("EmptyBodyTitleOnlyMRCreation", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-empty"
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)

		res := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-empty"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-21-empty", "--base", "main", "--title", "Title only")
		assertJSONOK(t, res)

		mrs := gl.CreatedMRs()
		if len(mrs) != 1 || mrs[0].Title != "Title only" || mrs[0].Description != "" {
			t.Fatalf("expected title-only MR with empty description, got %#v", mrs)
		}
	})

	t.Run("MultipleConsecutiveQuickActionsAllNeutralized", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-multi"
		gl.mu.Unlock()
		setupGitLabRepoConfig(t, env, gl.URL, "acme", "demo", nil)

		body := "/assign @all\n/merge\n/approve\n/close\n/reopen\n/unassign\n/target_branch main\n/wip\n/draft\n/label ~p0"
		res := env.runCLIWithEnv(t, map[string]string{"GITLAB_TOKEN": "glpat-e2e-multi"},
			"forge", "pr", "create", "--repo", "my-gl", "--head", "agent/feat/XT-22-multi", "--base", "main", "--title", "Multi QA", "--body", body)
		assertJSONOK(t, res)

		desc := gl.CreatedMRs()[0].Description
		assertNoLineStartsWithQuickAction(t, desc,
			"/assign", "/merge", "/approve", "/close", "/reopen",
			"/unassign", "/target_branch", "/wip", "/draft", "/label",
		)
	})
}

func runThinkCase(t *testing.T, stripFlag *bool, mockContent string) string {
	t.Helper()
	env := newInitializedSoloEnv(t)
	ai := newMockOpenAIServer(t, func(_ openAIChatRequest) openAIChatResponse {
		return openAIChatResponse{
			ID: "chatcmpl-think",
			Choices: []openAIChatChoice{
				{Message: openAIChatMessage{Role: "assistant", Content: mockContent}},
			},
		}
	})
	extra := ""
	if stripFlag != nil {
		extra = fmt.Sprintf("  strip_think_tags: %t\n", *stripFlag)
	}
	env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-think
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
executor:
  type: openai
  model: deepseek-reasoner
  base_url: %s/v1
  timeout: 5s
%s`, ai.URL, extra))

	res := env.runCLI(t, "chat", "think test")
	assertJSONOK(t, res)
	reply, _ := res.RawJSON["reply"].(string)
	return reply
}

func TestTier1_F8_ThinkTagStripping(t *testing.T) {
	t.Parallel()

	t.Run("PairedThinkBlockStrippedByDefault", func(t *testing.T) {
		t.Parallel()
		got := runThinkCase(t, nil, "<think>reasoning</think>Final answer")
		if got != "Final answer" {
			t.Fatalf("expected 'Final answer', got %q", got)
		}
	})

	t.Run("MultilineCaseInsensitiveThinkBlockStripped", func(t *testing.T) {
		t.Parallel()
		got := runThinkCase(t, nil, "<THINK>\nstep 1\nstep 2\n</THINK>\nHello")
		if got != "Hello" {
			t.Fatalf("expected 'Hello', got %q", got)
		}
	})

	t.Run("MultipleThinkBlocksAllStripped", func(t *testing.T) {
		t.Parallel()
		got := runThinkCase(t, nil, "<think>a</think>Part 1 <think>b</think>Part 2")
		if strings.Contains(got, "<think>") || strings.Contains(got, "</think>") {
			t.Fatalf("expected all <think> blocks stripped, got %q", got)
		}
		if !strings.Contains(got, "Part 1") || !strings.Contains(got, "Part 2") {
			t.Fatalf("expected Part 1 and Part 2 preserved, got %q", got)
		}
	})

	t.Run("ResponseWithoutThinkTagsPassesVerbatim", func(t *testing.T) {
		t.Parallel()
		want := "Plain response with <angle> brackets"
		got := runThinkCase(t, nil, want)
		if got != want {
			t.Fatalf("expected %q verbatim, got %q", want, got)
		}
	})

	t.Run("StripThinkTagsFalsePreservesThinkBlock", func(t *testing.T) {
		t.Parallel()
		disabled := false
		want := "<think>reasoning</think>Final answer"
		got := runThinkCase(t, &disabled, want)
		if got != want {
			t.Fatalf("expected %q preserved when strip_think_tags=false, got %q", want, got)
		}
	})
}

func TestTier2_F8_ThinkTagStripping_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("UnclosedTrailingThinkTailStripped", func(t *testing.T) {
		t.Parallel()
		got := runThinkCase(t, nil, "Answer<think>incomplete thought...")
		if got != "Answer" {
			t.Fatalf("expected 'Answer', got %q", got)
		}
	})

	t.Run("ThinkOnlyContentStripsToEmpty", func(t *testing.T) {
		t.Parallel()
		got := runThinkCase(t, nil, "<think>only internal</think>")
		if got != "" {
			t.Fatalf("expected empty string for think-only content, got %q", got)
		}
	})

	t.Run("NestedWhitespaceAndNewlinesAroundThinkTrimmed", func(t *testing.T) {
		t.Parallel()
		got := runThinkCase(t, nil, "  \n<think>\n  deep thought \n</think>\n\n  Clean Answer  \n")
		if got != "Clean Answer" {
			t.Fatalf("expected 'Clean Answer', got %q", got)
		}
	})

	t.Run("UnrelatedTagsNotFalselyStripped", func(t *testing.T) {
		t.Parallel()
		want := "<thinking>keep me</thinking> and <code>x</code>"
		got := runThinkCase(t, nil, want)
		if got != want {
			t.Fatalf("expected unrelated tags %q preserved, got %q", want, got)
		}
	})

	t.Run("MultiTurnToolCallResponseStripsThinkTags", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)

		mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var rpc struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&rpc)
			_ = r.Body.Close()
			w.Header().Set("Mcp-Session-Id", "sess-think")
			w.Header().Set("Content-Type", "application/json")
			switch rpc.Method {
			case "initialize":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result":  map[string]any{"protocolVersion": "2024-11-05"},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "ping", "description": "Ping remote"},
						},
					},
				})
			case "tools/call":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "pong-ok"}},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]any{}})
			}
		}))
		defer mcpSrv.Close()

		ai := newMockOpenAIServer(t, func(req openAIChatRequest) openAIChatResponse {
			hasToolMsg := false
			for _, m := range req.Messages {
				if m.Role == "tool" {
					hasToolMsg = true
					break
				}
			}
			if !hasToolMsg {
				return openAIChatResponse{
					ID: "chatcmpl-turn1",
					Choices: []openAIChatChoice{{
						Message: openAIChatMessage{
							Role:    "assistant",
							Content: "<think>need to call ping</think>",
							ToolCalls: []openAIToolCall{{
								ID:   "tc-1",
								Type: "function",
								Function: openAIToolCallFn{
									Name:      "remote__ping",
									Arguments: "{}",
								},
							}},
						},
					}},
				}
			}
			return openAIChatResponse{
				ID: "chatcmpl-turn2",
				Choices: []openAIChatChoice{{
					Message: openAIChatMessage{
						Role:    "assistant",
						Content: "<think>summarizing tool output</think>Tool Result Answer",
					},
				}},
			}
		})

		env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-think-tool
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
executor:
  type: openai
  model: deepseek-reasoner
  base_url: %s/v1
  timeout: 5s
mcp_servers:
  - name: remote
    transport: http
    url: %s
`, ai.URL, mcpSrv.URL))

		res := env.runCLI(t, "chat", "please ping remote")
		assertJSONOK(t, res)
		if reply, _ := res.RawJSON["reply"].(string); reply != "Tool Result Answer" {
			t.Fatalf("expected 'Tool Result Answer' after tool call <think> strip, got %q", reply)
		}
		if got := len(ai.Requests()); got != 2 {
			t.Fatalf("expected 2 OpenAI turns for tool call loop, got %d", got)
		}
	})
}

func extractLoginTicketPath(t *testing.T, raw map[string]any, secretToken string) (loginPath, ticket string) {
	t.Helper()
	var candidate string
	for _, k := range []string{"login_url", "url", "path"} {
		if s, ok := raw[k].(string); ok && strings.TrimSpace(s) != "" {
			candidate = strings.TrimSpace(s)
			break
		}
	}
	if candidate == "" {
		if tk, ok := raw["ticket"].(string); ok && strings.TrimSpace(tk) != "" {
			candidate = "/console/login?ticket=" + url.QueryEscape(strings.TrimSpace(tk))
		}
	}
	if candidate == "" {
		t.Fatalf("expected login URL/path/ticket in response, got %#v", raw)
	}
	if strings.Contains(candidate, secretToken) {
		t.Fatalf("raw web token leaked in login URL %q", candidate)
	}
	u, err := url.Parse(candidate)
	if err != nil {
		t.Fatalf("parse login URL %q: %v", candidate, err)
	}
	tk := u.Query().Get("ticket")
	if tk == "" {
		t.Fatalf("expected non-empty ticket query param in %q", candidate)
	}
	path := u.Path
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return path, tk
}

func doHTTPRequest(t *testing.T, client *http.Client, method, fullURL string, body []byte, headers map[string]string) (*http.Response, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var bodyReader io.Reader = http.NoBody
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		t.Fatalf("build request %s %s: %v", method, fullURL, err)
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, fullURL, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(raw)
}

func TestTier1_F9_WebHardening(t *testing.T) {
	t.Parallel()

	t.Run("SecurityHeadersPresentOnAllResponses", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-web-headers-tok"
		env.env["XTWIN_WEB_TOKEN"] = token
		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		for _, tc := range []struct {
			path string
			auth bool
		}{
			{"/", false},
			{"/healthz", false},
			{"/api/overview", true},
		} {
			hdrs := map[string]string{}
			if tc.auth {
				hdrs["Authorization"] = "Bearer " + token
			}
			resp, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+tc.path, nil, hdrs)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s expected 200, got %d", tc.path, resp.StatusCode)
			}
			csp := resp.Header.Get("Content-Security-Policy")
			if !strings.Contains(csp, "frame-ancestors 'none'") {
				t.Fatalf("GET %s expected CSP with frame-ancestors 'none', got %q", tc.path, csp)
			}
			if xfo := resp.Header.Get("X-Frame-Options"); xfo != "DENY" {
				t.Fatalf("GET %s expected X-Frame-Options=DENY, got %q", tc.path, xfo)
			}
			if xcto := resp.Header.Get("X-Content-Type-Options"); xcto != "nosniff" {
				t.Fatalf("GET %s expected X-Content-Type-Options=nosniff, got %q", tc.path, xcto)
			}
			if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Fatalf("GET %s expected Cache-Control containing no-store, got %q", tc.path, cc)
			}
		}
	})

	t.Run("WebLoginURLIssuesTicketAndConsoleLoginSetsCookie", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-web-ticket-secret"
		env.env["XTWIN_WEB_TOKEN"] = token
		baseURL, stop := env.startServe(t)
		defer stop()

		urlRes := env.runCLI(t, "web", "login-url")
		assertJSONOK(t, urlRes)
		if strings.Contains(urlRes.Stdout, token) {
			t.Fatalf("raw XTWIN_WEB_TOKEN leaked in login-url output")
		}
		loginPath, _ := extractLoginTicketPath(t, urlRes.RawJSON, token)

		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookiejar: %v", err)
		}
		noRedirectClient := &http.Client{
			Timeout: 5 * time.Second,
			Jar:     jar,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}

		loginResp, _ := doHTTPRequest(t, noRedirectClient, http.MethodGet, baseURL+loginPath, nil, nil)
		if loginResp.StatusCode != http.StatusFound {
			t.Fatalf("expected 302 from /console/login, got %d", loginResp.StatusCode)
		}
		if loc := loginResp.Header.Get("Location"); loc != "/" {
			t.Fatalf("expected redirect Location='/', got %q", loc)
		}
		var sawHTTPOnlyStrict bool
		for _, ck := range loginResp.Cookies() {
			if ck.HttpOnly && ck.SameSite == http.SameSiteStrictMode {
				sawHTTPOnlyStrict = true
			}
		}
		if !sawHTTPOnlyStrict {
			t.Fatalf("expected HttpOnly; SameSite=Strict session cookie, got %#v", loginResp.Cookies())
		}

		// Cookie-authenticated GET /api/overview must succeed.
		ovResp, _ := doHTTPRequest(t, noRedirectClient, http.MethodGet, baseURL+"/api/overview", nil, nil)
		if ovResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on /api/overview with session cookie, got %d", ovResp.StatusCode)
		}
	})

	t.Run("CookiePostWithOriginAndCSRFHeaderSucceedsAndBearerExempt", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-web-csrf-secret"
		env.env["XTWIN_WEB_TOKEN"] = token
		baseURL, stop := env.startServe(t)
		defer stop()

		urlRes := env.runCLI(t, "web", "login-url")
		assertJSONOK(t, urlRes)
		loginPath, _ := extractLoginTicketPath(t, urlRes.RawJSON, token)

		jar, _ := cookiejar.New(nil)
		client := &http.Client{
			Timeout: 5 * time.Second,
			Jar:     jar,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		loginResp, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+loginPath, nil, nil)
		if loginResp.StatusCode != http.StatusFound {
			t.Fatalf("expected 302 from login, got %d", loginResp.StatusCode)
		}

		csrfToken := ""
		for _, ck := range loginResp.Cookies() {
			if strings.Contains(strings.ToLower(ck.Name), "csrf") && ck.Value != "" {
				csrfToken = ck.Value
				break
			}
		}
		if csrfToken == "" {
			t.Fatalf("expected CSRF cookie from /console/login, got %#v", loginResp.Cookies())
		}

		// Cookie POST with same-origin Origin + X-XTwin-CSRF succeeds.
		postResp, postBody := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/gate",
			[]byte(`{"mode":"AUTO"}`),
			map[string]string{
				"Content-Type": "application/json",
				"Origin":       baseURL,
				"X-XTwin-CSRF": csrfToken,
			},
		)
		if postResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for cookie POST with CSRF + Origin, got %d: %s", postResp.StatusCode, postBody)
		}

		// Bearer POST without CSRF header or cookies remains exempt.
		plainClient := &http.Client{Timeout: 5 * time.Second}
		bearerResp, bearerBody := doHTTPRequest(t, plainClient, http.MethodPost, baseURL+"/api/gate",
			[]byte(`{"mode":"AUTO"}`),
			map[string]string{
				"Content-Type":  "application/json",
				"Authorization": "Bearer " + token,
			},
		)
		if bearerResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for Bearer POST without CSRF, got %d: %s", bearerResp.StatusCode, bearerBody)
		}
	})

	t.Run("MetricsReturnsPrometheusTextWithZeroPII", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-web-metrics-tok"
		env.env["XTWIN_WEB_TOKEN"] = token

		const sensitiveText = "SECRET_CHAT_PAYLOAD_XYZ"
		const sensitiveActor = "sensitive-actor-999"
		assertJSONOK(t, env.runCLI(t, "chat", "--actor", sensitiveActor, sensitiveText))

		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		resp, body := doHTTPRequest(t, client, http.MethodGet, baseURL+"/metrics", nil, map[string]string{
			"Authorization": "Bearer " + token,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 from /metrics, got %d (%s)", resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/plain") {
			t.Fatalf("expected text/plain Content-Type from /metrics, got %q", ct)
		}
		if !strings.Contains(body, "# TYPE") && !strings.Contains(body, "xtwin_") {
			t.Fatalf("expected Prometheus metrics text, got:\n%s", body)
		}
		for _, forbidden := range []string{sensitiveText, sensitiveActor, token} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("PII/secret %q leaked into /metrics output", forbidden)
			}
		}
	})

	t.Run("V1EffectsAndDeferredEndpointsEndToEnd", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-web-v1-tok"
		env.env["XTWIN_WEB_TOKEN"] = token
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		futureExp := time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)
		evJSON, _ := json.Marshal(map[string]any{
			"id": "def-v1-ev", "channel": "cli", "actor_id": "cli-user", "kind": "message", "text": "web replay",
		})
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-web-1', 'channel.send', 'kw1', 'unknown', 1, 1, '{}', '', '[]', '', '', 'rw1', ?, ?)`, now, now)
		env.execSQL(t, `INSERT INTO deferred_events (id, source, external_event_id, event_json, defer_reason, attempts, expires_at, replayed_at, created_at)
			VALUES ('DEF-web-1', 'cli', 'ew1', ?, 'outage', 0, ?, '', ?)`, string(evJSON), futureExp, now)

		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		authHdr := map[string]string{
			"Authorization": "Bearer " + token,
			"Content-Type":  "application/json",
		}

		effResp, effBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/api/v1/effects", nil, authHdr)
		if effResp.StatusCode != http.StatusOK || !strings.Contains(effBody, "EFF-web-1") {
			t.Fatalf("GET /api/v1/effects failed (%d): %s", effResp.StatusCode, effBody)
		}

		recResp, recBody := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/v1/effects/EFF-web-1/reconcile",
			[]byte(`{"to":"succeeded","evidence":"verified in web test"}`), authHdr)
		if recResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/effects/EFF-web-1/reconcile failed (%d): %s", recResp.StatusCode, recBody)
		}
		if st := env.queryScalarString(t, `SELECT status FROM effects WHERE id = 'EFF-web-1'`); st != "succeeded" {
			t.Fatalf("expected EFF-web-1 status=succeeded in DB, got %q", st)
		}

		defResp, defBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/api/v1/deferred", nil, authHdr)
		if defResp.StatusCode != http.StatusOK || !strings.Contains(defBody, "DEF-web-1") {
			t.Fatalf("GET /api/v1/deferred failed (%d): %s", defResp.StatusCode, defBody)
		}

		repResp, repBody := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/v1/deferred/replay", []byte(`{}`), authHdr)
		if repResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/v1/deferred/replay failed (%d): %s", repResp.StatusCode, repBody)
		}
		if replayedAt := env.queryScalarString(t, `SELECT replayed_at FROM deferred_events WHERE id = 'DEF-web-1'`); replayedAt == "" {
			t.Fatalf("expected DEF-web-1 replayed_at populated in DB")
		}
	})
}

func TestTier2_F9_WebHardening_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("DNSRebindingHostHeaderGuard", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		env.env["XTWIN_WEB_TOKEN"] = "e2e-host-guard"
		baseURL, stop := env.startServe(t)

		client := &http.Client{Timeout: 5 * time.Second}
		u, _ := url.Parse(baseURL)

		evilResp, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+"/healthz", nil, map[string]string{"Host": "evil.example.com"})
		if evilResp.StatusCode != http.StatusForbidden && evilResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 403/400 for evil Host header on loopback, got %d", evilResp.StatusCode)
		}
		okLocal, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+"/healthz", nil, map[string]string{"Host": "localhost:" + u.Port()})
		if okLocal.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for localhost Host header, got %d", okLocal.StatusCode)
		}
		stop()

		// Configure web.expected_hosts and verify custom host is allowed while evil remains blocked.
		env.writeConfig(t, `version: "1"
preset: solo
workspace:
  name: e2e-expected-hosts
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
executor:
  type: echo
web:
  enabled: true
  expected_hosts:
    - console.internal.test
`)
		baseURL2, stop2 := env.startServe(t)
		defer stop2()

		okCustom, _ := doHTTPRequest(t, client, http.MethodGet, baseURL2+"/healthz", nil, map[string]string{"Host": "console.internal.test"})
		if okCustom.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for configured expected_hosts entry, got %d", okCustom.StatusCode)
		}
		stillEvil, _ := doHTTPRequest(t, client, http.MethodGet, baseURL2+"/healthz", nil, map[string]string{"Host": "evil.example.com"})
		if stillEvil.StatusCode != http.StatusForbidden && stillEvil.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 403/400 for unlisted Host even with expected_hosts, got %d", stillEvil.StatusCode)
		}
	})

	t.Run("SingleUseTicketReplayAndExpiryRejected", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-ticket-replay"
		env.env["XTWIN_WEB_TOKEN"] = token
		baseURL, stop := env.startServe(t)
		defer stop()

		noRedirect := &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}

		// 1. Replay of consumed ticket fails.
		res1 := env.runCLI(t, "web", "login-url")
		assertJSONOK(t, res1)
		loginPath1, _ := extractLoginTicketPath(t, res1.RawJSON, token)

		firstUse, _ := doHTTPRequest(t, noRedirect, http.MethodGet, baseURL+loginPath1, nil, nil)
		if firstUse.StatusCode != http.StatusFound {
			t.Fatalf("expected 302 on first ticket consumption, got %d", firstUse.StatusCode)
		}
		secondUse, _ := doHTTPRequest(t, noRedirect, http.MethodGet, baseURL+loginPath1, nil, nil)
		if secondUse.StatusCode != http.StatusUnauthorized && secondUse.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 401/403 on replayed ticket, got %d", secondUse.StatusCode)
		}

		// 2. Expired ticket (>30s) fails.
		res2 := env.runCLI(t, "web", "login-url")
		assertJSONOK(t, res2)
		loginPath2, _ := extractLoginTicketPath(t, res2.RawJSON, token)
		env.execSQL(t, `UPDATE web_login_tickets SET expires_at = '2020-01-01T00:00:00Z'`)

		expiredUse, _ := doHTTPRequest(t, noRedirect, http.MethodGet, baseURL+loginPath2, nil, nil)
		if expiredUse.StatusCode != http.StatusUnauthorized && expiredUse.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 401/403 on expired ticket, got %d", expiredUse.StatusCode)
		}
	})

	t.Run("CookiePostWithoutCSRForBadOriginRejected403", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-csrf-reject"
		env.env["XTWIN_WEB_TOKEN"] = token
		baseURL, stop := env.startServe(t)
		defer stop()

		res := env.runCLI(t, "web", "login-url")
		assertJSONOK(t, res)
		loginPath, _ := extractLoginTicketPath(t, res.RawJSON, token)

		jar, _ := cookiejar.New(nil)
		client := &http.Client{
			Timeout: 5 * time.Second,
			Jar:     jar,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		loginResp, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+loginPath, nil, nil)
		if loginResp.StatusCode != http.StatusFound {
			t.Fatalf("expected 302 from login, got %d", loginResp.StatusCode)
		}
		csrfToken := ""
		for _, ck := range loginResp.Cookies() {
			if strings.Contains(strings.ToLower(ck.Name), "csrf") && ck.Value != "" {
				csrfToken = ck.Value
				break
			}
		}

		// Missing X-XTwin-CSRF -> 403.
		noCSRF, _ := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/gate", []byte(`{"mode":"AUTO"}`), map[string]string{
			"Content-Type": "application/json",
			"Origin":       baseURL,
		})
		if noCSRF.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 without X-XTwin-CSRF, got %d", noCSRF.StatusCode)
		}

		// Mismatched Origin -> 403.
		badOrigin, _ := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/gate", []byte(`{"mode":"AUTO"}`), map[string]string{
			"Content-Type": "application/json",
			"Origin":       "https://evil.example.com",
			"X-XTwin-CSRF": csrfToken,
		})
		if badOrigin.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 on mismatched Origin, got %d", badOrigin.StatusCode)
		}
	})

	t.Run("V1ReconcileValidationErrors400", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-v1-val"
		env.env["XTWIN_WEB_TOKEN"] = token
		assertJSONOK(t, env.runCLI(t, "doctor"))

		now := time.Now().UTC().Format(time.RFC3339)
		env.execSQL(t, `INSERT INTO effects (id, effect_kind, idempotency_key, status, max_attempts, attempt_count, payload_json, result_json, prior_dropped_audit, reconcile_evidence, reconciled_by, request_id, created_at, updated_at)
			VALUES ('EFF-web-2', 'channel.send', 'kw2', 'unknown', 1, 1, '{}', '', '[]', '', '', 'rw2', ?, ?)`, now, now)

		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		hdrs := map[string]string{
			"Authorization": "Bearer " + token,
			"Content-Type":  "application/json",
		}

		emptyEv, _ := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/v1/effects/EFF-web-2/reconcile",
			[]byte(`{"to":"succeeded","evidence":""}`), hdrs)
		if emptyEv.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for empty evidence, got %d", emptyEv.StatusCode)
		}

		badTo, _ := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/v1/effects/EFF-web-2/reconcile",
			[]byte(`{"to":"bogus","evidence":"checked"}`), hdrs)
		if badTo.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid 'to' status, got %d", badTo.StatusCode)
		}
	})

	t.Run("UnauthenticatedV1EffectsAndDeferredReturn401", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		env.env["XTWIN_WEB_TOKEN"] = "e2e-v1-auth"
		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		for _, ep := range []string{"/api/v1/effects", "/api/v1/deferred"} {
			resp, _ := doHTTPRequest(t, client, http.MethodGet, baseURL+ep, nil, nil)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("expected 401 for unauthenticated GET %s, got %d", ep, resp.StatusCode)
			}
		}
	})
}

func writeFakeDWSFromFile(t *testing.T, captureFile string, events []string, eventDelay ...string) string {
	t.Helper()
	eventsFile := filepath.Join(t.TempDir(), "dws-events.ndjson")
	var content strings.Builder
	for _, ev := range events {
		content.WriteString(ev)
		content.WriteByte('\n')
	}
	if err := os.WriteFile(eventsFile, []byte(content.String()), 0o600); err != nil {
		t.Fatalf("write fake dws events file: %v", err)
	}

	delay := ""
	if len(eventDelay) > 0 {
		delay = strings.TrimSpace(eventDelay[0])
	}
	emitBlock := `    cat "$EVENTS_FILE"`
	if delay != "" {
		emitBlock = fmt.Sprintf(`    FIRST=1
    while IFS= read -r EV_LINE || [ -n "$EV_LINE" ]; do
      if [ "$FIRST" -eq 0 ]; then
        sleep %s
      fi
      FIRST=0
      printf '%%s\n' "$EV_LINE"
    done < "$EVENTS_FILE"`, shellQuote(delay))
	}

	script := fmt.Sprintf(`#!/bin/sh
set -eu
CAPTURE=%s
EVENTS_FILE=%s
STDIN_IS_PIPE=false
if [ -p /dev/fd/0 ]; then
  STDIN_IS_PIPE=true
fi
printf 'CMD=%%s|DWS_DISABLE_KEYCHAIN=%%s|STDIN_IS_PIPE=%%s\n' "$*" "${DWS_DISABLE_KEYCHAIN:-}" "$STDIN_IS_PIPE" >> "$CAPTURE"

case "${1:-}" in
  auth)
    printf '{"success":true,"authenticated":true}\n'
    exit 0
    ;;
  event)
    SLEEP_PID=""
    trap 'if [ -n "$SLEEP_PID" ]; then kill "$SLEEP_PID" 2>/dev/null || true; fi; exit 0' TERM INT
    printf '[event] ready fake-dws\n' >&2
%s
    while true; do
      sleep 1 >/dev/null 2>&1 &
      SLEEP_PID=$!
      wait "$SLEEP_PID" || true
      SLEEP_PID=""
    done
    ;;
  chat)
    printf '{"success":true,"messageId":"fake-msg-1"}\n'
    exit 0
    ;;
  *)
    printf '{"success":false,"error":"unexpected command"}\n'
    exit 1
    ;;
esac
`, shellQuote(captureFile), shellQuote(eventsFile), emitBlock)

	binPath := filepath.Join(t.TempDir(), "dws-file")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake dws script: %v", err)
	}
	if err := os.Chmod(binPath, 0o755); err != nil {
		t.Fatalf("chmod fake dws script: %v", err)
	}
	return binPath
}

func setupDingTalkConfig(t *testing.T, env *xtwinEnv, dwsBin, extraDingTalkYAML, extraRootYAML string) {
	t.Helper()
	setupDingTalkWithExecutorConfig(t, env, dwsBin, "  type: echo\n", extraDingTalkYAML, extraRootYAML)
}

func setupDingTalkOpenAIConfig(t *testing.T, env *xtwinEnv, dwsBin, openAIURL, extraDingTalkYAML, extraRootYAML string) {
	t.Helper()
	execYAML := fmt.Sprintf("  type: openai\n  model: gpt-4o-mini\n  base_url: %s/v1\n  timeout: 10s\n", openAIURL)
	setupDingTalkWithExecutorConfig(t, env, dwsBin, execYAML, extraDingTalkYAML, extraRootYAML)
}

func setupDingTalkWithExecutorConfig(t *testing.T, env *xtwinEnv, dwsBin, executorYAML, extraDingTalkYAML, extraRootYAML string) {
	t.Helper()
	env.writeConfig(t, fmt.Sprintf(`version: "1"
preset: solo
workspace:
  name: e2e-dingtalk
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
%sroles:
  default: assistant
agents:
  assistant:
    soul_file: ./agents/assistant/SOUL.md
executor:
%schannels:
  dingtalk:
    enabled: true
    cli_bin: %s
    listen_kind: at-me
    send_as: user
    reply_mode: quote
%s`, extraRootYAML, executorYAML, dwsBin, extraDingTalkYAML))
}

func waitForCaptureContains(t *testing.T, captureFile, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(captureFile); err == nil {
			s := string(raw)
			if strings.Contains(s, substr) {
				return s
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	raw, _ := os.ReadFile(captureFile)
	t.Fatalf("timed out waiting for %q in %s; got:\n%s", substr, captureFile, string(raw))
	return ""
}

func waitForLogsContains(t *testing.T, logs func() string, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s := logs()
		if strings.Contains(s, substr) {
			return s
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in daemon logs; got:\n%s", substr, logs())
	return ""
}

func waitForSQLCount(t *testing.T, env *xtwinEnv, query string, minCount int, timeout time.Duration, args ...any) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if env.queryScalarInt(t, query, args...) >= minCount {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q >= %d", query, minCount)
}

func TestTier1_F10_DingTalkHardening(t *testing.T) {
	t.Parallel()

	t.Run("DWSPassesDisableKeychainOnAuthAndEvent", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-keychain.log")
		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture})
		setupDingTalkConfig(t, env, dwsBin, "", "")

		assertJSONOK(t, env.runCLI(t, "doctor"))
		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "CMD=event ", 8*time.Second)
		stop()

		lines := strings.Split(strings.TrimSpace(content), "\n")
		var sawAuth, sawEvent bool
		for _, line := range lines {
			if strings.Contains(line, "CMD=auth ") {
				sawAuth = true
				if !strings.Contains(line, "DWS_DISABLE_KEYCHAIN=1") {
					t.Fatalf("expected DWS_DISABLE_KEYCHAIN=1 on auth, got %q", line)
				}
			}
			if strings.Contains(line, "CMD=event ") {
				sawEvent = true
				if !strings.Contains(line, "DWS_DISABLE_KEYCHAIN=1") {
					t.Fatalf("expected DWS_DISABLE_KEYCHAIN=1 on event, got %q", line)
				}
			}
		}
		if !sawAuth || !sawEvent {
			t.Fatalf("expected both auth and event invocations, got:\n%s", content)
		}
	})

	t.Run("DWSSubprocessesHaveClosedStdinNotPipe", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-stdin.log")
		freshTS := time.Now().UTC().Format(time.RFC3339)
		ev := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-stdin-1","message_id":"m-stdin-1","conversation_id":"cid-1","sender":"Alice","sender_open_dingtalk_id":"odt-1","content":"hello stdin","timestamp":%q}`, freshTS)
		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{ev}})
		setupDingTalkConfig(t, env, dwsBin, "", "")

		assertJSONOK(t, env.runCLI(t, "doctor"))
		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "CMD=chat ", 8*time.Second)
		stop()

		for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
			if !strings.Contains(line, "STDIN_IS_PIPE=false") {
				t.Fatalf("expected STDIN_IS_PIPE=false (closed stdin) on dws subprocess, got %q", line)
			}
		}
	})

	t.Run("FreshInboundIMCommandAcceptedAndReplied", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-fresh.log")
		freshTS := time.Now().UTC().Format(time.RFC3339)
		ev := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-fresh-1","message_id":"m-fresh-1","conversation_id":"cid-fresh","sender":"Bob","sender_open_dingtalk_id":"odt-bob","content":"ping fresh","timestamp":%q}`, freshTS)
		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{ev}})
		setupDingTalkConfig(t, env, dwsBin, "", "")

		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "chat +messages-reply", 8*time.Second)
		stop()

		if !strings.Contains(content, "--message-id m-fresh-1") {
			t.Fatalf("expected quoted reply to m-fresh-1, got:\n%s", content)
		}
	})

	t.Run("LargeNDJSONEventFrameNear2MiBParsed", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-large.log")
		ai := newMockOpenAIServer(t, func(_ openAIChatRequest) openAIChatResponse {
			return openAIChatResponse{
				ID: "chatcmpl-large-frame",
				Choices: []openAIChatChoice{
					{Message: openAIChatMessage{Role: "assistant", Content: "large-frame-ok"}},
				},
			}
		})
		freshTS := time.Now().UTC().Format(time.RFC3339)
		largeBody := strings.Repeat("A", 1500*1024)
		evBytes, _ := json.Marshal(map[string]any{
			"type":                    "user_im_message_receive_at_me",
			"event_id":                "dt-large-1",
			"message_id":              "m-large-1",
			"conversation_id":         "cid-large",
			"sender":                  "Alice",
			"sender_open_dingtalk_id": "odt-alice",
			"content":                 largeBody,
			"timestamp":               freshTS,
		})
		dwsBin := writeFakeDWSFromFile(t, capture, []string{string(evBytes)})
		setupDingTalkOpenAIConfig(t, env, dwsBin, ai.URL, "", "")

		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "chat +messages-reply", 10*time.Second)
		stop()

		if !strings.Contains(content, "large-frame-ok") {
			t.Fatalf("expected short OpenAI reply 'large-frame-ok' in dws reply capture, got:\n%s", content)
		}
		if reqs := ai.Requests(); len(reqs) != 1 {
			t.Fatalf("expected exactly 1 OpenAI request for 1.5 MiB NDJSON frame, got %d", len(reqs))
		}
	})

	t.Run("DefaultMaxCommandAge90sRejectsStaleControlCommand", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-stale.log")
		staleTS := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)
		freshTS := time.Now().UTC().Format(time.RFC3339)

		staleEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-stale-1","message_id":"m-stale-1","conversation_id":"cid-1","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"/pause","timestamp":%q}`, staleTS)
		freshEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-marker-1","message_id":"m-marker-1","conversation_id":"cid-1","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"marker alive","timestamp":%q}`, freshTS)

		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{staleEv, freshEv}, EventDelay: "0.35"})
		setupDingTalkConfig(t, env, dwsBin, "", "  owner_ids:\n    - odt-owner\n")

		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "--message-id m-marker-1", 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE status IN ('rejected', 'denied') OR action LIKE '%stale%' OR summary LIKE '%stale%' OR summary LIKE '%age%'`, 1, 8*time.Second)
		stop()

		if strings.Contains(content, "--message-id m-stale-1") {
			t.Fatalf("expected stale /pause command not to be replied/executed, got:\n%s", content)
		}
		if paused := env.queryScalarInt(t, `SELECT paused FROM gate_state WHERE id = 1`); paused != 0 {
			t.Fatalf("expected gate_state.paused=0 because stale /pause was rejected, got %d", paused)
		}
	})
}

func TestTier2_F10_DingTalkHardening_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("FutureClockSkewCommandRejectedSafely", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-skew.log")
		futureTS := time.Now().UTC().Add(1 * time.Hour).Format(time.RFC3339)
		freshTS := time.Now().UTC().Format(time.RFC3339)

		skewEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-skew-1","message_id":"m-skew-1","conversation_id":"cid-1","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"/pause","timestamp":%q}`, futureTS)
		freshEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-skew-marker","message_id":"m-skew-marker","conversation_id":"cid-1","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"after skew","timestamp":%q}`, freshTS)

		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{skewEv, freshEv}, EventDelay: "0.35"})
		setupDingTalkConfig(t, env, dwsBin, "", "  owner_ids:\n    - odt-owner\n")

		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "--message-id m-skew-marker", 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE status IN ('rejected', 'denied') OR action LIKE '%stale%' OR action LIKE '%skew%' OR summary LIKE '%stale%' OR summary LIKE '%age%' OR summary LIKE '%future%' OR summary LIKE '%skew%'`, 1, 8*time.Second)
		stop()

		if strings.Contains(content, "--message-id m-skew-1") {
			t.Fatalf("expected +1h future-skewed command rejected, got:\n%s", content)
		}
		if paused := env.queryScalarInt(t, `SELECT paused FROM gate_state WHERE id = 1`); paused != 0 {
			t.Fatalf("expected paused=0 when +1h skewed /pause rejected")
		}
	})

	t.Run("SelfEchoAndReplyPrefixFilteredNoLoop", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-echo.log")
		ai := newMockOpenAIServer(t, func(_ openAIChatRequest) openAIChatResponse {
			return openAIChatResponse{
				ID: "chatcmpl-echo-filter",
				Choices: []openAIChatChoice{
					{Message: openAIChatMessage{Role: "assistant", Content: "normal-ping-ok"}},
				},
			}
		})
		freshTS := time.Now().UTC().Format(time.RFC3339)

		selfEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-self-1","message_id":"m-self-1","conversation_id":"cid-1","sender":"XTwin","sender_open_dingtalk_id":"odt-bot","content":"[XTwin] already replied earlier","timestamp":%q}`, freshTS)
		normalEv := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-norm-1","message_id":"m-norm-1","conversation_id":"cid-1","sender":"Alice","sender_open_dingtalk_id":"odt-alice","content":"normal ping","timestamp":%q}`, freshTS)

		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{selfEv, normalEv}, EventDelay: "0.35"})
		setupDingTalkOpenAIConfig(t, env, dwsBin, ai.URL, "", "")

		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "--message-id m-norm-1", 8*time.Second)
		stop()

		if strings.Contains(content, "--message-id m-self-1") {
			t.Fatalf("expected [XTwin] self-echo message filtered without reply, got:\n%s", content)
		}
		if !strings.Contains(content, "normal-ping-ok") {
			t.Fatalf("expected normal ping reply 'normal-ping-ok' in capture, got:\n%s", content)
		}
		if reqs := ai.Requests(); len(reqs) != 1 {
			t.Fatalf("expected exactly 1 OpenAI request (for normalEv only, not selfEv), got %d", len(reqs))
		}
	})

	t.Run("OversizedFrameOver2MiBHandledWithoutDaemonCrash", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-over2m.log")
		ai := newMockOpenAIServer(t, func(_ openAIChatRequest) openAIChatResponse {
			return openAIChatResponse{
				ID: "chatcmpl-over2m",
				Choices: []openAIChatChoice{
					{Message: openAIChatMessage{Role: "assistant", Content: "normal-ok"}},
				},
			}
		})
		freshTS := time.Now().UTC().Format(time.RFC3339)
		hugeBody := strings.Repeat("B", 2200*1024)
		hugeEv, _ := json.Marshal(map[string]any{
			"type":                    "user_im_message_receive_at_me",
			"event_id":                "dt-huge-1",
			"message_id":              "m-huge-1",
			"conversation_id":         "cid-huge",
			"sender":                  "Alice",
			"sender_open_dingtalk_id": "odt-alice",
			"content":                 hugeBody,
			"timestamp":               freshTS,
		})
		dwsBin := writeFakeDWSFromFile(t, capture, []string{string(hugeEv)})
		setupDingTalkOpenAIConfig(t, env, dwsBin, ai.URL, "", "")

		baseURL, logs, stop := env.startServeWithLogs(t)
		defer stop()

		waitForCaptureContains(t, capture, "CMD=event ", 8*time.Second)
		waitForLogsContains(t, logs, "ready fake-dws", 8*time.Second)
		time.Sleep(400 * time.Millisecond)

		client := &http.Client{Timeout: 5 * time.Second}
		resp, body := doHTTPRequest(t, client, http.MethodGet, baseURL+"/healthz", nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected daemon healthy after >2 MiB frame, got %d: %s", resp.StatusCode, body)
		}
		daemonLogs := logs()
		if strings.Contains(daemonLogs, "panic:") || strings.Contains(daemonLogs, "fatal error:") {
			t.Fatalf("expected no daemon panic/crash after >2 MiB frame, got logs:\n%s", daemonLogs)
		}
		stop()

		if reqs := ai.Requests(); len(reqs) != 0 {
			t.Fatalf("expected oversized >2 MiB frame NOT forwarded to executor, got %d OpenAI requests", len(reqs))
		}
		if rawCap, err := os.ReadFile(capture); err == nil && strings.Contains(string(rawCap), "chat +messages-reply") {
			t.Fatalf("expected no chat +messages-reply for oversized >2 MiB frame, got:\n%s", string(rawCap))
		}
	})

	t.Run("CardActionEventExercisesApprovalFlow", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-card.log")
		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture})
		setupDingTalkConfig(t, env, dwsBin, "", "  owner_ids:\n    - dt-owner-1\n")

		aprOK, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Card approve", "--prompt", "run card")
		aprDeny, _ := createApprovalViaCLI(t, env, "--kind", "task_dispatch", "--subject", "Card intruder", "--prompt", "intruder")

		cardOK := fmt.Sprintf(`{"type":"user_card_action_triggered","event_id":"dt-card-ok","subscribe_id":"sub1","payload":{"body":{"actionData":{"context":{"action":"approve","approval_id":%q}},"bizInfoDTO":{"bizId":"biz1"},"conversationContextDTO":{"cid":"cid-1"},"operatorDTO":{"uid":"dt-owner-1"}}}}`, aprOK)
		cardBad := fmt.Sprintf(`{"type":"user_card_action_triggered","event_id":"dt-card-bad","subscribe_id":"sub1","payload":{"body":{"actionData":{"context":{"action":"approve","approval_id":%q}},"bizInfoDTO":{"bizId":"biz2"},"conversationContextDTO":{"cid":"cid-1"},"operatorDTO":{"uid":"intruder"}}}}`, aprDeny)

		dwsBinWithEvents := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{cardOK, cardBad}})
		setupDingTalkConfig(t, env, dwsBinWithEvents, "", "  owner_ids:\n    - dt-owner-1\n")

		_, stop := env.startServe(t)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM approvals WHERE id = ? AND status = 'approved'`, 1, 8*time.Second, aprOK)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE target = ? AND status = 'denied'`, 1, 8*time.Second, aprDeny)
		stop()

		if st := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprDeny); st != "pending" {
			t.Fatalf("expected intruder card action to leave %s pending, got %q", aprDeny, st)
		}
	})

	t.Run("CustomMaxCommandAge5sBoundary", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		capture := filepath.Join(t.TempDir(), "dws-custom-age.log")
		stale10s := time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339)
		fresh1s := time.Now().UTC().Add(-1 * time.Second).Format(time.RFC3339)

		evStale := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-age-10s","message_id":"m-age-10s","conversation_id":"cid-1","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"/pause","timestamp":%q}`, stale10s)
		evFresh := fmt.Sprintf(`{"type":"user_im_message_receive_at_me","event_id":"dt-age-1s","message_id":"m-age-1s","conversation_id":"cid-1","sender":"Owner","sender_open_dingtalk_id":"odt-owner","content":"within 5s","timestamp":%q}`, fresh1s)

		dwsBin := writeFakeDWSScript(t, fakeDWSOpts{CaptureFile: capture, Events: []string{evStale, evFresh}, EventDelay: "0.35"})
		setupDingTalkConfig(t, env, dwsBin, "    max_command_age: \"5s\"\n", "  owner_ids:\n    - odt-owner\n")

		_, stop := env.startServe(t)
		content := waitForCaptureContains(t, capture, "--message-id m-age-1s", 8*time.Second)
		waitForSQLCount(t, env, `SELECT COUNT(*) FROM audit_logs WHERE status IN ('rejected', 'denied') OR action LIKE '%stale%' OR summary LIKE '%stale%' OR summary LIKE '%age%'`, 1, 8*time.Second)
		stop()

		if strings.Contains(content, "--message-id m-age-10s") {
			t.Fatalf("expected 10s-old command rejected under max_command_age=5s, got:\n%s", content)
		}
		if paused := env.queryScalarInt(t, `SELECT paused FROM gate_state WHERE id = 1`); paused != 0 {
			t.Fatalf("expected paused=0 when 10s-old /pause rejected under 5s max_command_age")
		}
	})
}
