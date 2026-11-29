//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func runCleanGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	fullArgs := append([]string{"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	gitEnv := make([]string, 0, len(os.Environ())+7)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_CONFIG_") ||
			strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT=") ||
			strings.HasPrefix(kv, "GIT_DIR=") ||
			strings.HasPrefix(kv, "GIT_WORK_TREE=") {
			continue
		}
		gitEnv = append(gitEnv, kv)
	}
	cmd.Env = append(gitEnv,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=XTwin E2E",
		"GIT_AUTHOR_EMAIL=e2e@xtwin.local",
		"GIT_COMMITTER_NAME=XTwin E2E",
		"GIT_COMMITTER_EMAIL=e2e@xtwin.local",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v (dir=%s) failed: %v\nstdout:\n%s\nstderr:\n%s", fullArgs, dir, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func setGitTestEnv(env *xtwinEnv) {
	env.env["GIT_CONFIG_GLOBAL"] = "/dev/null"
	env.env["GIT_CONFIG_SYSTEM"] = "/dev/null"
	env.env["GIT_TERMINAL_PROMPT"] = "0"
}

func proposeDraftViaMockChat(t *testing.T, env *xtwinEnv, knowledgeYAML, title string, tags []string, summary, body string) (draftID, approvalID, draftRelPath string) {
	t.Helper()

	var toolCallsDone atomic.Int32
	argsMap := map[string]any{
		"title":         title,
		"tags":          tags,
		"summary":       summary,
		"markdown_body": body,
	}
	argsJSON := mustMarshalJSON(t, argsMap)
	ai := newMockOpenAIServer(t, func(req openAIChatRequest) openAIChatResponse {
		hasToolMsg := false
		for _, m := range req.Messages {
			if m.Role == "tool" {
				hasToolMsg = true
				break
			}
		}
		if !hasToolMsg && toolCallsDone.Add(1) == 1 {
			return openAIChatResponse{
				ID: "chatcmpl-propose-draft-1",
				Choices: []openAIChatChoice{{
					Message: openAIChatMessage{
						Role: "assistant",
						ToolCalls: []openAIToolCall{{
							ID:   "tc-propose-draft",
							Type: "function",
							Function: openAIToolCallFn{
								Name:      "kb__propose_draft",
								Arguments: argsJSON,
							},
						}},
					},
				}},
			}
		}
		return openAIChatResponse{
			ID: "chatcmpl-propose-draft-2",
			Choices: []openAIChatChoice{{
				Message: openAIChatMessage{Role: "assistant", Content: "draft proposed"},
			}},
		}
	})

	execYAML := fmt.Sprintf(`executor:
  type: openai
  model: gpt-4o-mini
  base_url: %s/v1
  timeout: 10s
`, ai.URL)
	setupKnowledgeSoloConfig(t, env, execYAML, knowledgeYAML)
	assertJSONOK(t, env.runCLI(t, "chat", "/engine openai"))

	chatRes := env.runCLI(t, "chat", "please propose a kb draft for "+title)
	assertJSONOK(t, chatRes)

	draftID = env.queryScalarString(t, `SELECT id FROM kb_drafts ORDER BY created_at DESC, rowid DESC LIMIT 1`)
	approvalID = env.queryScalarString(t, `SELECT approval_id FROM kb_drafts WHERE id = ?`, draftID)
	draftRelPath = env.queryScalarString(t, `SELECT draft_rel_path FROM kb_drafts WHERE id = ?`, draftID)
	return draftID, approvalID, draftRelPath
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := jsonMarshalString(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return b
}

func jsonMarshalString(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

func writeGitConflictWrapper(t *testing.T, logFile, workClone, targetRelPath string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate real git binary: %v", err)
	}
	realGitDir := filepath.Dir(realGit)
	counterFile := filepath.Join(t.TempDir(), "conflict-seq.txt")
	wrapperDir := t.TempDir()
	wrapperPath := filepath.Join(wrapperDir, "git")

	script := fmt.Sprintf(`#!/bin/sh
set -eu
LOG=%s
REAL_GIT=%s
REAL_GIT_DIR=%s
WORK_CLONE=%s
TARGET_REL=%s
COUNTER_FILE=%s

printf '%%s\n' "$*" >> "$LOG"

IS_PUSH=false
IS_PR_BRANCH=false
for arg in "$@"; do
  case "$arg" in
    push) IS_PUSH=true ;;
    *xtwin/kb-*) IS_PR_BRANCH=true ;;
  esac
done

if [ "$IS_PUSH" = "true" ] && [ "$IS_PR_BRANCH" = "false" ]; then
  SEQ=0
  if [ -f "$COUNTER_FILE" ]; then
    SEQ=$(cat "$COUNTER_FILE")
  fi
  SEQ=$((SEQ + 1))
  printf '%%s' "$SEQ" > "$COUNTER_FILE"
  (
    unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
    export PATH="$REAL_GIT_DIR:$PATH"
    export GIT_CONFIG_GLOBAL=/dev/null
    export GIT_CONFIG_SYSTEM=/dev/null
    export GIT_TERMINAL_PROMPT=0
    export GIT_AUTHOR_NAME="Concurrent Actor"
    export GIT_AUTHOR_EMAIL="concurrent@xtwin.local"
    export GIT_COMMITTER_NAME="Concurrent Actor"
    export GIT_COMMITTER_EMAIL="concurrent@xtwin.local"
    run_actor_git() {
      if ! out=$("$REAL_GIT" -c core.hooksPath=/dev/null "$@" 2>&1); then
        printf 'git-conflict-wrapper: git %%s failed:\n%%s\n' "$*" "$out" >&2
        exit 1
      fi
    }
    cd "$WORK_CLONE"
    run_actor_git fetch origin main
    run_actor_git reset --hard origin/main
    mkdir -p "$(dirname "$TARGET_REL")"
    printf -- '---\ntitle: Conflict Target\nstatus: published\ncuration_tier: published\n---\nCONCURRENT_UPSTREAM_EDIT_%%s\n' "$SEQ" > "$TARGET_REL"
    run_actor_git add "$TARGET_REL"
    run_actor_git -c commit.gpgsign=false commit -m "concurrent upstream edit $SEQ"
    run_actor_git push origin HEAD:main
  )
fi

exec "$REAL_GIT" "$@"
`, shellQuote(logFile), shellQuote(realGit), shellQuote(realGitDir), shellQuote(workClone), shellQuote(targetRelPath), shellQuote(counterFile))

	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	if err := os.Chmod(wrapperPath, 0o755); err != nil {
		t.Fatalf("chmod git wrapper: %v", err)
	}
	return wrapperDir
}

func TestTier1_F12_KnowledgeGovernanceAndGit(t *testing.T) {
	t.Parallel()

	t.Run("KBLintDetectsBrokenLinksInvalidFrontmatterExpiredAndZombies", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setupKnowledgeSoloConfig(t, env, "", defaultLocalKnowledgeYAML("", ""))

		env.writeFile(t, filepath.Join("vault", "01-Notes", "broken.md"), `---
title: Broken WikiLink Note
status: published
curation_tier: published
---

References [[missing-doc]] which does not exist.
`)
		env.writeFile(t, filepath.Join("vault", "01-Notes", "bad-fm.md"), `---
title: [unclosed-yaml-array
status: published
---

Body under malformed frontmatter.
`)
		env.writeFile(t, filepath.Join("vault", "01-Notes", "expired.md"), `---
title: Expired Runbook
status: published
curation_tier: published
valid_until: "2020-01-01"
---

Expired operational note.
`)
		env.writeFile(t, filepath.Join("vault", "01-Notes", "zombie.md"), `---
title: Zombie Note
status: published
curation_tier: published
---

Old note never retrieved by telemetry.
`)

		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))
		// Backdate zombie.md updated_at > 90 days ago with 0 kb_telemetry hits.
		env.execSQL(t, `UPDATE kb_notes SET updated_at = '2020-01-01T00:00:00Z' WHERE rel_path LIKE '%zombie.md'`)

		lintRes := env.runCLI(t, "kb", "lint", "--vault", "default")
		assertJSONOK(t, lintRes)

		issues := extractJSONSlice(t, lintRes.RawJSON, "issues", "findings", "items")
		if len(issues) < 4 {
			t.Fatalf("expected >= 4 lint issues (broken, invalid frontmatter, expired, zombie), got %d:\n%s", len(issues), lintRes.Stdout)
		}

		outLower := strings.ToLower(lintRes.Stdout)
		for _, want := range []string{"missing-doc", "bad-fm.md", "expired.md", "zombie.md"} {
			if !strings.Contains(outLower, strings.ToLower(want)) {
				t.Fatalf("expected lint JSON to report %q, got:\n%s", want, lintRes.Stdout)
			}
		}
		if !strings.Contains(outLower, "hint") && !strings.Contains(outLower, "remediation") && !strings.Contains(outLower, "suggestion") && !strings.Contains(outLower, "action") {
			t.Fatalf("expected remediation hints in kb lint output, got:\n%s", lintRes.Stdout)
		}
	})

	t.Run("GovernedDraftCaptureRedactsSecretsAndCreatesApproval", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")
		setupKnowledgeSoloConfig(t, env, "", knowledgeYAML)

		env.writeFile(t, filepath.Join("vault", "01-Notes", "redis-cache.md"), `---
title: Redis Cache Timeout Runbook
status: published
curation_tier: published
tags: [redis, cache]
summary: Troubleshoot Redis cache timeout and connection pool exhaustion
---

Troubleshoot Redis cache timeout and connection pool exhaustion in production.
`)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		const embeddedSecret = "sk-proj-secret1234567890abcdef"
		draftID, approvalID, draftRelPath := proposeDraftViaMockChat(
			t,
			env,
			knowledgeYAML,
			"Redis Cache Timeout Runbook Draft",
			[]string{"redis", "cache"},
			"Updated Redis cache timeout handling",
			"Authenticate with "+embeddedSecret+" and mitigate Redis cache timeout pool exhaustion.",
		)

		if draftID == "" || approvalID == "" || draftRelPath == "" {
			t.Fatalf("expected non-empty draftID=%q, approvalID=%q, draftRelPath=%q", draftID, approvalID, draftRelPath)
		}
		if !strings.HasPrefix(filepath.ToSlash(draftRelPath), "00-Drafts/") {
			t.Fatalf("expected draft placed under 00-Drafts/, got %q", draftRelPath)
		}

		// Published directory must remain untouched (still only redis-cache.md).
		pubEntries, err := os.ReadDir(filepath.Join(env.wsDir, "vault", "01-Notes"))
		if err != nil {
			t.Fatalf("readdir 01-Notes: %v", err)
		}
		if len(pubEntries) != 1 || pubEntries[0].Name() != "redis-cache.md" {
			t.Fatalf("expected 01-Notes untouched (only redis-cache.md), got %#v", pubEntries)
		}

		draftMD := env.readFile(t, filepath.Join("vault", filepath.FromSlash(draftRelPath)))
		if strings.Contains(draftMD, embeddedSecret) {
			t.Fatalf("secret %q leaked unredacted into draft file:\n%s", embeddedSecret, draftMD)
		}
		if !strings.Contains(draftMD, "status: draft") || !strings.Contains(draftMD, "curation_tier: raw_candidate") {
			t.Fatalf("expected status: draft and curation_tier: raw_candidate in draft file, got:\n%s", draftMD)
		}

		draftStatus := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID)
		if draftStatus != "pending_review" {
			t.Fatalf("expected kb_drafts.status=pending_review, got %q", draftStatus)
		}
		overlapJSON := env.queryScalarString(t, `SELECT overlap_json FROM kb_drafts WHERE id = ?`, draftID)
		if overlapJSON == "" || overlapJSON == "[]" || !strings.Contains(overlapJSON, "redis-cache.md") {
			t.Fatalf("expected overlap_json referencing redis-cache.md, got %q", overlapJSON)
		}

		aprKind := env.queryScalarString(t, `SELECT kind FROM approvals WHERE id = ?`, approvalID)
		aprStatus := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, approvalID)
		aprFP := env.queryScalarString(t, `SELECT target_fingerprint FROM approvals WHERE id = ?`, approvalID)
		if aprKind != "kb_promote" || aprStatus != "pending" || aprFP == "" {
			t.Fatalf("unexpected approval row: kind=%q status=%q fp=%q", aprKind, aprStatus, aprFP)
		}

		draftsRes := env.runCLI(t, "kb", "drafts")
		assertJSONOK(t, draftsRes)
		if !strings.Contains(draftsRes.Stdout, draftID) {
			t.Fatalf("expected xtwin kb drafts to include %q, got:\n%s", draftID, draftsRes.Stdout)
		}
	})

	t.Run("KBPromoteApprovalMovesAtomicallyUpdatesFrontmatterAndRewritesWikiLinks", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")

		// 1. Propose Draft 1 (to be promoted via `xtwin kb promote <draft-id>`).
		draftID1, _, draftRel1 := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Deployment Rollback Guide",
			[]string{"deploy", "ops"},
			"Safe rollback checklist",
			"Step 1: drain traffic. Step 2: rollback release.",
		)
		// 2. Propose Draft 2 (to be promoted via `xtwin approval approve <apr-id>`).
		draftID2, aprID2, draftRel2 := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Canary Verification Guide",
			[]string{"canary"},
			"Canary error budget checks",
			"Verify canary error budget before full rollout.",
		)

		oldRelStem1 := strings.TrimSuffix(filepath.ToSlash(draftRel1), ".md")
		// Seed a published note linking to Draft 1 both in prose and inside a fenced code block, with Obsidian unknown frontmatter keys.
		env.writeFile(t, filepath.Join("vault", "01-Notes", "index.md"), fmt.Sprintf(`---
title: Ops Index
aliases:
  - Main Ops Index
status: published
cssclasses:
  - index-grid
curation_tier: published
created: "2026-03-01"
tags: [index]
summary: Central runbook index
---

Prose link: [[%s]]

`+"```markdown\n[[%s]]\n```\n", oldRelStem1, oldRelStem1))

		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		// Promote Draft 1 via `xtwin kb promote <draft-id>`.
		promRes1 := env.runCLI(t, "kb", "promote", draftID1)
		assertJSONOK(t, promRes1)

		if _, err := os.Stat(filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel1))); !os.IsNotExist(err) {
			t.Fatalf("expected old draft file %q removed after promote, stat err=%v", draftRel1, err)
		}
		targetRel1 := env.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID1)
		if !strings.HasPrefix(filepath.ToSlash(targetRel1), "01-Notes/") {
			t.Fatalf("expected target_rel_path under 01-Notes/, got %q", targetRel1)
		}
		promotedMD1 := env.readFile(t, filepath.Join("vault", filepath.FromSlash(targetRel1)))
		if !strings.Contains(promotedMD1, "status: published") || !strings.Contains(promotedMD1, "curation_tier: published") {
			t.Fatalf("expected promoted note frontmatter updated to published, got:\n%s", promotedMD1)
		}
		if st1 := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID1); st1 != "promoted" {
			t.Fatalf("expected kb_drafts.status=promoted for %s, got %q", draftID1, st1)
		}

		// Verify index.md prose wikilink was rewritten while fenced code block and unknown Frontmatter keys/order stayed intact.
		indexMD := env.readFile(t, filepath.Join("vault", "01-Notes", "index.md"))
		newRelStem1 := strings.TrimSuffix(filepath.ToSlash(targetRel1), ".md")
		if !strings.Contains(indexMD, "[["+newRelStem1+"]]") {
			t.Fatalf("expected prose wikilink rewritten to [[%s]] in index.md, got:\n%s", newRelStem1, indexMD)
		}
		if !strings.Contains(indexMD, "```markdown\n[["+oldRelStem1+"]]\n```") {
			t.Fatalf("expected fenced wikilink [[%s]] untouched in index.md, got:\n%s", oldRelStem1, indexMD)
		}
		for _, want := range []string{"Main Ops Index", "index-grid", "2026-03-01"} {
			if !strings.Contains(indexMD, want) {
				t.Fatalf("expected unknown frontmatter value %q preserved in index.md, got:\n%s", want, indexMD)
			}
		}
		assertOrderedSubstrings(t, indexMD, "title:", "aliases:", "status:", "cssclasses:", "curation_tier:", "created:", "tags:", "summary:")

		// Search confirms promoted note is searchable without draft banner.
		searchRes := env.runCLI(t, "kb", "search", "Deployment Rollback Guide")
		assertJSONOK(t, searchRes)
		hits := extractJSONSlice(t, searchRes.RawJSON, "hits", "results", "items")
		if !hitSlicesContainRelPath(hits, filepath.Base(targetRel1)) {
			t.Fatalf("expected promoted note %q in search results, got:\n%s", targetRel1, searchRes.Stdout)
		}
		if strings.Contains(searchRes.Stdout, "[Draft - 待人工核验]") {
			t.Fatalf("did not expect draft banner on promoted note, got:\n%s", searchRes.Stdout)
		}

		// Promote Draft 2 via `xtwin approval approve <apr-id>`.
		aprRes2 := env.runCLI(t, "approval", "approve", aprID2)
		assertJSONOK(t, aprRes2)
		if _, err := os.Stat(filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel2))); !os.IsNotExist(err) {
			t.Fatalf("expected draft 2 file %q removed after approval approve, err=%v", draftRel2, err)
		}
		targetRel2 := env.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID2)
		promotedMD2 := env.readFile(t, filepath.Join("vault", filepath.FromSlash(targetRel2)))
		if !strings.Contains(promotedMD2, "status: published") {
			t.Fatalf("expected draft 2 promoted with status: published, got:\n%s", promotedMD2)
		}
		if st2 := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID2); st2 != "promoted" {
			t.Fatalf("expected kb_drafts.status=promoted for %s, got %q", draftID2, st2)
		}
	})

	t.Run("KBArchiveMarksArchivedAndExcludesFromSearch", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setupKnowledgeSoloConfig(t, env, "", defaultLocalKnowledgeYAML("", ""))

		env.writeFile(t, filepath.Join("vault", "01-Notes", "to-archive.md"), `---
title: Legacy ArchiveUniqueToken Note
aliases:
  - Old Note
status: published
cssclasses:
  - legacy-card
curation_tier: published
created: "2025-12-01"
tags: [legacy]
summary: Note scheduled for archival
---

ArchiveUniqueToken body text.
`)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		preSearch := env.runCLI(t, "kb", "search", "ArchiveUniqueToken")
		assertJSONOK(t, preSearch)
		if !hitSlicesContainRelPath(extractJSONSlice(t, preSearch.RawJSON, "hits", "results", "items"), "to-archive.md") {
			t.Fatalf("expected to-archive.md searchable prior to archiving, got:\n%s", preSearch.Stdout)
		}

		archRes := env.runCLI(t, "kb", "archive", "01-Notes/to-archive.md")
		assertJSONOK(t, archRes)

		archivedMD := env.readFile(t, filepath.Join("vault", "01-Notes", "to-archive.md"))
		if !strings.Contains(archivedMD, "status: archived") {
			t.Fatalf("expected status: archived in file, got:\n%s", archivedMD)
		}
		for _, want := range []string{"Old Note", "legacy-card", "2025-12-01"} {
			if !strings.Contains(archivedMD, want) {
				t.Fatalf("expected unknown frontmatter %q preserved on archive, got:\n%s", want, archivedMD)
			}
		}

		postSearch := env.runCLI(t, "kb", "search", "ArchiveUniqueToken")
		assertJSONOK(t, postSearch)
		postHits := extractJSONSlice(t, postSearch.RawJSON, "hits", "results", "items")
		if len(postHits) != 0 {
			t.Fatalf("expected archived note excluded from default search, got:\n%s", postSearch.Stdout)
		}
	})

	t.Run("ModeBGitVaultInboundSyncAndPRBranchWriteback", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setGitTestEnv(env)

		bareDir, workClone := env.initBareGitRepo(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-modeb"
		gl.mu.Unlock()
		env.env["GITLAB_TOKEN"] = "glpat-e2e-modeb"

		// Seed initial Markdown note in bare repo via workClone.
		notesDir := filepath.Join(workClone, "01-Notes")
		if err := os.MkdirAll(notesDir, 0o750); err != nil {
			t.Fatalf("mkdir workClone 01-Notes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(notesDir, "team-handbook.md"), []byte(`---
title: Team Handbook
status: published
curation_tier: published
tags: [team]
summary: Initial Mode B note
---

TeamHandbookInitial guidance stored in Git.
`), 0o600); err != nil {
			t.Fatalf("write team-handbook.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/team-handbook.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: add team handbook")
		runCleanGit(t, workClone, "push", "origin", "main")
		initialCommit := runCleanGit(t, workClone, "rev-parse", "HEAD")

		gitKnowledgeYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: pr_branch
  inject:
    enabled: false
`, bareDir)
		repoYAML := fmt.Sprintf(`repos:
  default:
    forge: gitlab
    api_base: %s/api/v4
    owner: acme
    repo: kb
    token_env: GITLAB_TOKEN
    default_branch: main
`, gl.URL)

		setupKnowledgeSoloConfig(t, env, "", gitKnowledgeYAML, repoYAML)

		// Inbound sync clones/fetches bare repo and records last_synced_commit in sync_cursors.
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))
		searchInit := env.runCLI(t, "kb", "search", "TeamHandbookInitial")
		assertJSONOK(t, searchInit)
		if !hitSlicesContainRelPath(extractJSONSlice(t, searchInit.RawJSON, "hits", "results", "items"), "team-handbook.md") {
			t.Fatalf("expected team-handbook.md indexed from bare git repo, got:\n%s", searchInit.Stdout)
		}
		cursorMatch := env.queryScalarInt(t, `SELECT COUNT(*) FROM sync_cursors WHERE cursor_id = ?`, initialCommit)
		if cursorMatch < 1 {
			t.Fatalf("expected sync_cursors row recording last_synced_commit %q", initialCommit)
		}

		// Propose a draft and promote it -> Mode B Outbox kb.git_publish pushes xtwin/kb-* branch & creates GitLab MR.
		draftID, _, _ := proposeDraftViaMockChat(
			t, env, gitKnowledgeYAML+repoYAML,
			"Mode B Writeback Note",
			[]string{"git", "kb"},
			"Git worktree PR writeback test",
			"Published via Mode B isolated worktree.",
		)
		promRes := env.runCLI(t, "kb", "promote", draftID)
		assertJSONOK(t, promRes)

		effCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE effect_kind = 'kb.git_publish' AND status = 'succeeded'`)
		if effCnt < 1 {
			t.Fatalf("expected >= 1 succeeded effects row with effect_kind='kb.git_publish', got %d", effCnt)
		}

		branches := runCleanGit(t, bareDir, "branch", "--list", "xtwin/kb-*")
		if !strings.Contains(branches, "xtwin/kb-") {
			t.Fatalf("expected xtwin/kb-* branch pushed to bare repo, got branches:\n%s", branches)
		}

		mrs := gl.CreatedMRs()
		if len(mrs) < 1 {
			t.Fatalf("expected >= 1 MR created in mockGitLabServer, got 0")
		}
		if !strings.HasPrefix(mrs[0].SourceBranch, "xtwin/kb-") || mrs[0].TargetBranch != "main" {
			t.Fatalf("unexpected MR branches: %#v", mrs[0])
		}

		// Push a new upstream commit directly to bare repo's main and verify `xtwin job run kb_vault_sync` picks it up.
		if err := os.WriteFile(filepath.Join(notesDir, "upstream-update.md"), []byte(`---
title: Upstream Commit Update
status: published
curation_tier: published
---

UpstreamCommitMarker pushed directly to origin main.
`), 0o600); err != nil {
			t.Fatalf("write upstream-update.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/upstream-update.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: upstream update")
		runCleanGit(t, workClone, "push", "origin", "main")
		newCommit := runCleanGit(t, workClone, "rev-parse", "HEAD")

		jobRes := env.runCLI(t, "job", "run", "kb_vault_sync")
		assertJSONOK(t, jobRes)

		newCursorMatch := env.queryScalarInt(t, `SELECT COUNT(*) FROM sync_cursors WHERE cursor_id = ?`, newCommit)
		if newCursorMatch < 1 {
			t.Fatalf("expected sync_cursors updated to %q after kb_vault_sync", newCommit)
		}
		searchUp := env.runCLI(t, "kb", "search", "UpstreamCommitMarker")
		assertJSONOK(t, searchUp)
		if !hitSlicesContainRelPath(extractJSONSlice(t, searchUp.RawJSON, "hits", "results", "items"), "upstream-update.md") {
			t.Fatalf("expected upstream-update.md searchable after kb_vault_sync, got:\n%s", searchUp.Stdout)
		}
	})

	t.Run("WebKBEndpointsDoctorKBCardsAndSoloCompat", func(t *testing.T) {
		t.Parallel()

		// Part A: Knowledge enabled -> Web /api/v1/kb/* endpoints & Doctor kb_index_freshness + kb_health cards.
		env := newInitializedSoloEnv(t)
		const token = "e2e-web-kb-token"
		env.env["XTWIN_WEB_TOKEN"] = token
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")

		env.writeFile(t, filepath.Join("vault", "01-Notes", "web-kb.md"), `---
title: Web KB Integration Note
status: published
curation_tier: published
tags: [web, api]
summary: Web console KB endpoint validation
---

WebKBMarker links to [[broken-web-link]].
`)
		draftID, _, _ := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Web Draft Listing Item",
			[]string{"web"},
			"Draft for /api/v1/kb/drafts",
			"Draft body for web API check.",
		)

		baseURL, stop := env.startServe(t)
		client := &http.Client{Timeout: 5 * time.Second}
		hdrs := map[string]string{
			"Authorization": "Bearer " + token,
			"Content-Type":  "application/json",
		}

		syncResp, syncBody := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/v1/kb/sync", []byte(`{"vault_id":"default"}`), hdrs)
		var syncJSON map[string]any
		if err := json.Unmarshal([]byte(syncBody), &syncJSON); err != nil {
			t.Fatalf("POST /api/v1/kb/sync invalid JSON (%d): %v\n%s", syncResp.StatusCode, err, syncBody)
		}
		okVal, _ := syncJSON["ok"].(bool)
		codeVal, hasCode := syncJSON["code"].(float64)
		if syncResp.StatusCode != http.StatusOK || !okVal || !hasCode || codeVal != 0 {
			t.Fatalf("POST /api/v1/kb/sync failed (%d): %s", syncResp.StatusCode, syncBody)
		}

		searchResp, searchBody := doHTTPRequest(t, client, http.MethodPost, baseURL+"/api/v1/kb/search", []byte(`{"query":"WebKBMarker","top_k":5}`), hdrs)
		if searchResp.StatusCode != http.StatusOK || !strings.Contains(searchBody, "web-kb.md") {
			t.Fatalf("POST /api/v1/kb/search failed (%d): %s", searchResp.StatusCode, searchBody)
		}

		lintResp, lintBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/api/v1/kb/lint", nil, hdrs)
		if lintResp.StatusCode != http.StatusOK || !strings.Contains(lintBody, "broken-web-link") {
			t.Fatalf("GET /api/v1/kb/lint failed (%d): %s", lintResp.StatusCode, lintBody)
		}

		draftsResp, draftsBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/api/v1/kb/drafts", nil, hdrs)
		if draftsResp.StatusCode != http.StatusOK || !strings.Contains(draftsBody, draftID) {
			t.Fatalf("GET /api/v1/kb/drafts failed (%d): %s", draftsResp.StatusCode, draftsBody)
		}
		stop()

		docRes := env.runCLI(t, "doctor")
		assertJSONOK(t, docRes)
		checks := extractJSONSlice(t, docRes.RawJSON, "checks")
		seenCards := make(map[string]map[string]any)
		for _, item := range checks {
			if m, ok := item.(map[string]any); ok {
				if name, _ := m["name"].(string); name != "" {
					seenCards[name] = m
				}
			}
		}
		for _, cardName := range []string{"kb_index_freshness", "kb_health"} {
			card, ok := seenCards[cardName]
			if !ok {
				t.Fatalf("expected doctor card %q when knowledge.enabled=true, got checks:\n%s", cardName, docRes.Stdout)
			}
			if st, _ := card["state"].(string); st == "skipped" {
				t.Fatalf("expected active doctor card %q (not skipped), got %#v", cardName, card)
			}
		}

		// Part B: Solo preset compatibility -> KB cards skipped cleanly when knowledge.enabled == false.
		soloEnv := newInitializedSoloEnv(t)
		soloDoc := soloEnv.runCLI(t, "doctor")
		assertJSONOK(t, soloDoc)
		if overall, _ := soloDoc.RawJSON["overall_state"].(string); overall == "danger" {
			t.Fatalf("expected solo doctor overall_state != danger, got %s", soloDoc.Stdout)
		}
		soloChecks := extractJSONSlice(t, soloDoc.RawJSON, "checks")
		for _, item := range soloChecks {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			if name == "kb_index_freshness" || name == "kb_health" {
				st, _ := m["state"].(string)
				detail, _ := m["detail"].(string)
				if st == "warning" || st == "danger" {
					t.Fatalf("expected KB card %q skipped/disabled cleanly in solo mode, got %#v", name, m)
				}
				if st != "skipped" && !strings.Contains(strings.ToLower(detail), "disabled") && !strings.Contains(strings.ToLower(detail), "skip") {
					t.Fatalf("expected KB card %q marked skipped/disabled when present in solo mode, got %#v", name, m)
				}
			}
		}
	})
}

func TestTier2_F12_KnowledgeGovernanceAndGit_Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("ModeBGitDirectPushConflictFallsBackToPRBranchWithoutForce", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setGitTestEnv(env)

		bareDir, workClone := env.initBareGitRepo(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-conflict"
		gl.mu.Unlock()
		env.env["GITLAB_TOKEN"] = "glpat-e2e-conflict"

		notesDir := filepath.Join(workClone, "01-Notes")
		if err := os.MkdirAll(notesDir, 0o750); err != nil {
			t.Fatalf("mkdir workClone 01-Notes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(notesDir, "seed.md"), []byte("---\ntitle: Seed\nstatus: published\ncuration_tier: published\n---\nseed\n"), 0o600); err != nil {
			t.Fatalf("write seed.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/seed.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: seed")
		runCleanGit(t, workClone, "push", "origin", "main")

		gitDirectYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: direct_push
  inject:
    enabled: false
`, bareDir)
		repoYAML := fmt.Sprintf(`repos:
  default:
    forge: gitlab
    api_base: %s/api/v4
    owner: acme
    repo: kb
    token_env: GITLAB_TOKEN
    default_branch: main
`, gl.URL)

		setupKnowledgeSoloConfig(t, env, "", gitDirectYAML, repoYAML)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		draftID, _, _ := proposeDraftViaMockChat(
			t, env, gitDirectYAML+repoYAML,
			"Conflict Runbook",
			[]string{"conflict"},
			"Direct push conflict fallback test",
			"Draft body competing for the same target file.",
		)
		targetRel := env.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID)
		if targetRel == "" {
			targetRel = "01-Notes/conflict-runbook.md"
		}

		gitLogFile := filepath.Join(t.TempDir(), "git-invocations.log")
		wrapperDir := writeGitConflictWrapper(t, gitLogFile, workClone, filepath.ToSlash(targetRel))
		origPATH := os.Getenv("PATH")
		extraEnv := map[string]string{
			"PATH": wrapperDir + string(os.PathListSeparator) + origPATH,
		}

		promRes := env.runCLIWithEnv(t, extraEnv, "kb", "promote", draftID)
		assertJSONOK(t, promRes)

		// Verify fallback to pr_branch + mockGitLabServer CreatePR.
		mrs := gl.CreatedMRs()
		if len(mrs) < 1 {
			t.Fatalf("expected fallback to pr_branch creating >= 1 MR in mockGitLabServer, got 0")
		}
		if !strings.HasPrefix(mrs[0].SourceBranch, "xtwin/kb-") {
			t.Fatalf("expected fallback MR from xtwin/kb-* branch, got %#v", mrs[0])
		}
		branches := runCleanGit(t, bareDir, "branch", "--list", "xtwin/kb-*")
		if !strings.Contains(branches, "xtwin/kb-") {
			t.Fatalf("expected xtwin/kb-* branch in bare repo after conflict fallback, got:\n%s", branches)
		}
		mainTarget := runCleanGit(t, bareDir, "show", "main:"+filepath.ToSlash(targetRel))
		if !strings.Contains(mainTarget, "CONCURRENT_UPSTREAM_EDIT_") {
			t.Fatalf("expected main:%s to retain CONCURRENT_UPSTREAM_EDIT_ after fallback, got:\n%s", targetRel, mainTarget)
		}

		// Assert zero `--force` / `-f` invocations on git push.
		logBytes, err := os.ReadFile(gitLogFile)
		if err != nil {
			t.Fatalf("read git invocation log: %v", err)
		}
		logText := string(logBytes)
		var sawPush bool
		for _, line := range strings.Split(logText, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			pushIdx := -1
			for idx, f := range fields {
				if f == "push" {
					pushIdx = idx
					sawPush = true
					break
				}
			}
			if pushIdx < 0 {
				continue
			}
			afterEndOfOpts := false
			for idx, f := range fields {
				if strings.HasPrefix(f, "--force") {
					t.Fatalf("FORBIDDEN force push flag %q detected in git invocation log:\n%s", f, logText)
				}
				if idx <= pushIdx {
					continue
				}
				if f == "--" {
					afterEndOfOpts = true
					continue
				}
				if !afterEndOfOpts && strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "--") && strings.ContainsRune(f[1:], 'f') {
					t.Fatalf("FORBIDDEN short force push flag %q detected in git invocation log:\n%s", f, logText)
				}
				if strings.HasPrefix(f, "+") {
					t.Fatalf("FORBIDDEN force refspec %q detected in git invocation log:\n%s", f, logText)
				}
			}
		}
		if !sawPush {
			t.Fatalf("expected at least one git push recorded in git invocation log:\n%s", logText)
		}
	})

	t.Run("ModeBGitReadonlyStrategyRejectsMutations", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		setGitTestEnv(env)

		bareDir, workClone := env.initBareGitRepo(t)
		notesDir := filepath.Join(workClone, "01-Notes")
		if err := os.MkdirAll(notesDir, 0o750); err != nil {
			t.Fatalf("mkdir workClone 01-Notes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(notesDir, "readonly-note.md"), []byte("---\ntitle: Readonly Note\nstatus: published\ncuration_tier: published\n---\nImmutable note.\n"), 0o600); err != nil {
			t.Fatalf("write readonly-note.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/readonly-note.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: add readonly note")
		runCleanGit(t, workClone, "push", "origin", "main")
		headBefore := runCleanGit(t, bareDir, "rev-parse", "refs/heads/main")

		gitReadonlyYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: readonly
  inject:
    enabled: false
`, bareDir)
		setupKnowledgeSoloConfig(t, env, "", gitReadonlyYAML)

		// Inbound read sync still succeeds in readonly strategy.
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		// Mutating operation (archive) must be rejected cleanly without modifying bare repo.
		archRes := env.runCLI(t, "kb", "archive", "01-Notes/readonly-note.md")
		if archRes.ExitCode == 0 {
			t.Fatalf("expected kb archive in readonly Git vault to fail, got exit 0: %s", archRes.Stdout)
		}
		if okVal, _ := archRes.RawJSON["ok"].(bool); okVal {
			t.Fatalf("expected ok=false for mutation in readonly vault, got %s", archRes.Stdout)
		}

		headAfter := runCleanGit(t, bareDir, "rev-parse", "refs/heads/main")
		if headAfter != headBefore {
			t.Fatalf("expected bare repo HEAD unchanged (%q != %q)", headAfter, headBefore)
		}
		extraBranches := runCleanGit(t, bareDir, "branch", "--list", "xtwin/*")
		if strings.TrimSpace(extraBranches) != "" {
			t.Fatalf("expected no xtwin/* branches created in readonly mode, got %q", extraBranches)
		}
	})

	t.Run("DirectWriteToPublishedDirWithoutApprovalBlocked", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")
		setupKnowledgeSoloConfig(t, env, "", knowledgeYAML)

		const origBody = "---\ntitle: Protected Note\nstatus: published\ncuration_tier: published\n---\nProtectedOriginalBody\n"
		env.writeFile(t, filepath.Join("vault", "01-Notes", "protected-note.md"), origBody)
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		// Even when LLM calls kb__propose_draft with matching title, published_dir is untouched until approval/promote.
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
					ID: "chatcmpl-protect-1",
					Choices: []openAIChatChoice{{
						Message: openAIChatMessage{
							Role: "assistant",
							ToolCalls: []openAIToolCall{{
								ID:   "tc-protect",
								Type: "function",
								Function: openAIToolCallFn{
									Name:      "kb__propose_draft",
									Arguments: `{"title":"Protected Note","tags":["ops"],"summary":"Attempt overwrite","markdown_body":"OVERWRITE_ATTEMPT"}`,
								},
							}},
						},
					}},
				}
			}
			return openAIChatResponse{
				ID: "chatcmpl-protect-2",
				Choices: []openAIChatChoice{{
					Message: openAIChatMessage{Role: "assistant", Content: "drafted"},
				}},
			}
		})
		execYAML := fmt.Sprintf("executor:\n  type: openai\n  model: gpt-4o-mini\n  base_url: %s/v1\n", ai.URL)
		setupKnowledgeSoloConfig(t, env, execYAML, knowledgeYAML)
		assertJSONOK(t, env.runCLI(t, "chat", "/engine openai"))

		assertJSONOK(t, env.runCLI(t, "chat", "update protected note"))

		reqs := ai.Requests()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 OpenAI turns (tool call -> tool result), got %d", len(reqs))
		}
		sawTools := make([]string, 0, len(reqs[0].Tools))
		for _, ts := range reqs[0].Tools {
			sawTools = append(sawTools, ts.Function.Name)
		}
		if len(sawTools) == 0 {
			t.Fatalf("expected KB tool definitions exposed to OpenAI executor, got 0")
		}
		var sawProposeDraft bool
		// No direct kb__write / kb__overwrite tool may be exposed to LLM.
		for _, tn := range sawTools {
			if tn == "kb__propose_draft" {
				sawProposeDraft = true
			}
			if tn == "kb__write" || tn == "kb__overwrite" || tn == "kb__delete" {
				t.Fatalf("unexpected direct-write KB tool %q exposed to LLM", tn)
			}
		}
		if !sawProposeDraft {
			t.Fatalf("expected kb__propose_draft in exposed tools %v", sawTools)
		}
		var turn2ToolMsg *openAIChatMessage
		for i := range reqs[1].Messages {
			if reqs[1].Messages[i].Role == "tool" {
				turn2ToolMsg = &reqs[1].Messages[i]
				break
			}
		}
		if turn2ToolMsg == nil || strings.TrimSpace(turn2ToolMsg.Content) == "" {
			t.Fatalf("expected non-empty turn-2 tool response message, got %#v", reqs[1].Messages)
		}
		if strings.HasPrefix(turn2ToolMsg.Content, "tool error:") || strings.HasPrefix(turn2ToolMsg.Content, "tool returned error:") {
			t.Fatalf("expected kb__propose_draft tool call to succeed in turn 2, got %q", turn2ToolMsg.Content)
		}

		// Verify draft captured in kb_drafts (pending_review), approvals (pending kb_promote), and 00-Drafts/.
		if cnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM kb_drafts WHERE status = 'pending_review'`); cnt != 1 {
			t.Fatalf("expected 1 pending_review row in kb_drafts, got %d", cnt)
		}
		aprID := env.queryScalarString(t, `SELECT approval_id FROM kb_drafts WHERE status = 'pending_review' LIMIT 1`)
		draftRel := env.queryScalarString(t, `SELECT draft_rel_path FROM kb_drafts WHERE status = 'pending_review' LIMIT 1`)
		if aprID == "" || draftRel == "" {
			t.Fatalf("expected non-empty approval_id and draft_rel_path, got apr=%q draftRel=%q", aprID, draftRel)
		}
		if aprCnt := env.queryScalarInt(t, `SELECT COUNT(*) FROM approvals WHERE id = ? AND kind = 'kb_promote' AND status = 'pending'`, aprID); aprCnt != 1 {
			t.Fatalf("expected 1 pending kb_promote approval for %s, got %d", aprID, aprCnt)
		}
		if !strings.HasPrefix(filepath.ToSlash(draftRel), "00-Drafts/") {
			t.Fatalf("expected draft placed under 00-Drafts/, got %q", draftRel)
		}
		if _, err := os.Stat(filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel))); err != nil {
			t.Fatalf("expected draft file %q created on disk: %v", draftRel, err)
		}

		// Original published note must remain completely unmodified.
		gotBody := env.readFile(t, filepath.Join("vault", "01-Notes", "protected-note.md"))
		if gotBody != origBody {
			t.Fatalf("expected published_dir note untouched, got:\n%s", gotBody)
		}

		// Promoting an invalid/nonexistent draft ID must fail cleanly.
		badProm := env.runCLI(t, "kb", "promote", "KBD-doesnotexist")
		if badProm.ExitCode == 0 {
			t.Fatalf("expected kb promote with invalid draft-id to fail, got exit 0: %s", badProm.Stdout)
		}
		if okVal, _ := badProm.RawJSON["ok"].(bool); okVal {
			t.Fatalf("expected ok=false for invalid draft-id, got %s", badProm.Stdout)
		}
	})

	t.Run("KnowledgePromoteFingerprintMismatch4006", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		knowledgeYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")
		setupKnowledgeSoloConfig(t, env, "", knowledgeYAML)

		draftID, aprID, draftRel := proposeDraftViaMockChat(
			t, env, knowledgeYAML,
			"Fingerprint Guarded Note",
			[]string{"security"},
			"Ensure kb_promote verifies target_fingerprint",
			"Original reviewed draft body.",
		)

		origFP := env.queryScalarString(t, `SELECT target_fingerprint FROM approvals WHERE id = ?`, aprID)
		if origFP == "" {
			t.Fatalf("expected non-empty target_fingerprint on kb_promote approval %s", aprID)
		}
		origPayloadJSON := env.queryScalarString(t, `SELECT payload_json FROM approvals WHERE id = ?`, aprID)
		payloadMap := map[string]any{}
		if strings.TrimSpace(origPayloadJSON) != "" {
			_ = json.Unmarshal([]byte(origPayloadJSON), &payloadMap)
		}
		payloadMap["prompt"] = "tampered kb_promote payload after approval request"
		payloadMap["tampered"] = "drift"
		mutatedPayloadJSON := mustMarshalJSON(t, payloadMap)

		draftDiskPath := filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel))
		origDraftBytes, err := os.ReadFile(draftDiskPath)
		if err != nil {
			t.Fatalf("read draft file %q: %v", draftDiskPath, err)
		}
		if err := os.WriteFile(draftDiskPath, append(origDraftBytes, []byte("\nTAMPERED_AFTER_DRAFT_PROPOSAL\n")...), 0o600); err != nil {
			t.Fatalf("tamper draft file %q: %v", draftDiskPath, err)
		}

		last := origFP[len(origFP)-1]
		replacement := byte('0')
		if last == '0' {
			replacement = '1'
		}
		tamperedFP := origFP[:len(origFP)-1] + string(replacement)
		env.execSQL(t, `UPDATE approvals SET payload_json = ?, target_fingerprint = ? WHERE id = ?`, mutatedPayloadJSON, tamperedFP, aprID)

		helpRes := env.runCLI(t, "approval", "approve", "--help")
		var res cliResult
		if strings.Contains(helpRes.Stdout, "expected-fingerprint") {
			res = env.runCLI(t, "approval", "approve", aprID, "--expected-fingerprint", origFP)
		} else {
			res = env.runCLI(t, "approval", "approve", aprID)
		}
		assertJSONError(t, res, 4006, 2)

		// Draft must remain unpromoted in 00-Drafts/ and pending_review in DB.
		if _, err := os.Stat(filepath.Join(env.wsDir, "vault", filepath.FromSlash(draftRel))); err != nil {
			t.Fatalf("expected draft file %q still present after 4006 rejection: %v", draftRel, err)
		}
		if st := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID); st != "pending_review" {
			t.Fatalf("expected kb_drafts.status=pending_review after 4006, got %q", st)
		}
		if aprSt := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprID); aprSt != "pending" {
			t.Fatalf("expected approvals.status=pending after 4006, got %q", aprSt)
		}
	})

	t.Run("WebKBEndpointsRequireAuthAndCSRF", func(t *testing.T) {
		t.Parallel()
		env := newInitializedSoloEnv(t)
		const token = "e2e-kb-web-csrf"
		env.env["XTWIN_WEB_TOKEN"] = token
		setupKnowledgeSoloConfig(t, env, "", defaultLocalKnowledgeYAML("", ""))
		assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

		baseURL, stop := env.startServe(t)
		defer stop()

		client := &http.Client{Timeout: 5 * time.Second}
		for _, ep := range []struct {
			method string
			path   string
			body   []byte
		}{
			{http.MethodPost, "/api/v1/kb/search", []byte(`{"query":"test"}`)},
			{http.MethodPost, "/api/v1/kb/sync", []byte(`{}`)},
			{http.MethodGet, "/api/v1/kb/lint", nil},
			{http.MethodGet, "/api/v1/kb/drafts", nil},
		} {
			resp, _ := doHTTPRequest(t, client, ep.method, baseURL+ep.path, ep.body, map[string]string{"Content-Type": "application/json"})
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("expected 401 for unauthenticated %s %s, got %d", ep.method, ep.path, resp.StatusCode)
			}
		}

		// Obtain session cookie + CSRF token via login-url ticket.
		urlRes := env.runCLI(t, "web", "login-url")
		assertJSONOK(t, urlRes)
		loginPath, _ := extractLoginTicketPath(t, urlRes.RawJSON, token)

		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatalf("cookiejar: %v", err)
		}
		cookieClient := &http.Client{
			Timeout: 5 * time.Second,
			Jar:     jar,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		loginResp, _ := doHTTPRequest(t, cookieClient, http.MethodGet, baseURL+loginPath, nil, nil)
		if loginResp.StatusCode != http.StatusFound {
			t.Fatalf("expected 302 from /console/login, got %d", loginResp.StatusCode)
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

		// Cookie POST without X-XTwin-CSRF must return 403.
		for _, postEp := range []string{"/api/v1/kb/search", "/api/v1/kb/sync"} {
			noCSRFResp, _ := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+postEp, []byte(`{"query":"test"}`), map[string]string{
				"Content-Type": "application/json",
				"Origin":       baseURL,
			})
			if noCSRFResp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 for cookie POST %s without X-XTwin-CSRF, got %d", postEp, noCSRFResp.StatusCode)
			}
		}

		// Cookie POST with valid Origin + X-XTwin-CSRF succeeds (200).
		okResp, okBody := doHTTPRequest(t, cookieClient, http.MethodPost, baseURL+"/api/v1/kb/search", []byte(`{"query":"test"}`), map[string]string{
			"Content-Type": "application/json",
			"Origin":       baseURL,
			"X-XTwin-CSRF": csrfToken,
		})
		if okResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for cookie POST /api/v1/kb/search with CSRF, got %d: %s", okResp.StatusCode, okBody)
		}
	})

	t.Run("InvalidKnowledgeConfigAndEmptyVaultBoundaries", func(t *testing.T) {
		t.Parallel()

		// 1. Invalid vault mode ("s3") -> ErrConfigInvalid (1004, exit 1).
		badModeEnv := newInitializedSoloEnv(t)
		setupKnowledgeSoloConfig(t, badModeEnv, "", `knowledge:
  enabled: true
  vaults:
    - id: default
      mode: s3
      root_path: ./vault
`)
		badModeRes := badModeEnv.runCLI(t, "doctor")
		assertJSONError(t, badModeRes, 1004, 1)

		// 2. Invalid git_write_strategy ("force_push") -> ErrConfigInvalid (1004, exit 1).
		badStratEnv := newInitializedSoloEnv(t)
		setupKnowledgeSoloConfig(t, badStratEnv, "", `knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      git_remote_url: file:///tmp/nonexistent.git
      git_write_strategy: force_push
`)
		badStratRes := badStratEnv.runCLI(t, "doctor")
		assertJSONError(t, badStratRes, 1004, 1)

		// 3. Empty local vault syncs, searches, and lints cleanly with ok: true.
		emptyEnv := newInitializedSoloEnv(t)
		setupKnowledgeSoloConfig(t, emptyEnv, "", defaultLocalKnowledgeYAML("", ""))
		if err := os.MkdirAll(filepath.Join(emptyEnv.wsDir, "vault"), 0o750); err != nil {
			t.Fatalf("mkdir empty vault: %v", err)
		}

		assertJSONOK(t, emptyEnv.runCLI(t, "kb", "sync", "--vault", "default"))

		searchRes := emptyEnv.runCLI(t, "kb", "search", "anything")
		assertJSONOK(t, searchRes)
		if hits := extractJSONSlice(t, searchRes.RawJSON, "hits", "results", "items"); len(hits) != 0 {
			t.Fatalf("expected 0 hits on empty vault, got %d", len(hits))
		}

		lintRes := emptyEnv.runCLI(t, "kb", "lint", "--vault", "default")
		assertJSONOK(t, lintRes)
		if issues := extractJSONSlice(t, lintRes.RawJSON, "issues", "findings", "items"); len(issues) != 0 {
			t.Fatalf("expected 0 lint issues on empty vault, got %d", len(issues))
		}
	})

	t.Run("ModeBGitPromoteWithoutOverwriteRejectsPreExistingUpstreamTarget", func(t *testing.T) {
		t.Parallel()
		for _, strategy := range []string{"direct_push", "pr_branch"} {
			env := newInitializedSoloEnv(t)
			setGitTestEnv(env)

			bareDir, workClone := env.initBareGitRepo(t)
			gl := newMockGitLabServer(t)
			gl.mu.Lock()
			gl.expectedToken = "glpat-e2e-overwrite-guard"
			gl.mu.Unlock()
			env.env["GITLAB_TOKEN"] = "glpat-e2e-overwrite-guard"

			notesDir := filepath.Join(workClone, "01-Notes")
			if err := os.MkdirAll(notesDir, 0o750); err != nil {
				t.Fatalf("[%s] mkdir workClone 01-Notes: %v", strategy, err)
			}
			if err := os.WriteFile(filepath.Join(notesDir, "seed.md"), []byte("---\ntitle: Seed\nstatus: published\ncuration_tier: published\n---\nseed\n"), 0o600); err != nil {
				t.Fatalf("[%s] write seed.md: %v", strategy, err)
			}
			runCleanGit(t, workClone, "add", "01-Notes/seed.md")
			runCleanGit(t, workClone, "commit", "-m", "docs: seed")
			runCleanGit(t, workClone, "push", "origin", "main")

			gitYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: %s
  inject:
    enabled: false
`, bareDir, strategy)
			repoYAML := fmt.Sprintf(`repos:
  default:
    forge: gitlab
    api_base: %s/api/v4
    owner: acme
    repo: kb
    token_env: GITLAB_TOKEN
    default_branch: main
`, gl.URL)

			setupKnowledgeSoloConfig(t, env, "", gitYAML, repoYAML)
			assertJSONOK(t, env.runCLI(t, "kb", "sync", "--vault", "default"))

			draftID, aprID, _ := proposeDraftViaMockChat(
				t, env, gitYAML+repoYAML,
				"Same File Target",
				[]string{"git"},
				"Conflict overwrite check",
				"XTWIN_DRAFT_CONTENT_OVERWROTE_UPSTREAM",
			)
			targetRel := env.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID)

			// Collaborator pushes target_rel_path to origin/main while local clone remains stale.
			runCleanGit(t, workClone, "fetch", "origin", "main")
			runCleanGit(t, workClone, "reset", "--hard", "origin/main")
			upstreamPath := filepath.Join(workClone, filepath.FromSlash(targetRel))
			if err := os.MkdirAll(filepath.Dir(upstreamPath), 0o750); err != nil {
				t.Fatalf("[%s] mkdir upstream target dir: %v", strategy, err)
			}
			if err := os.WriteFile(upstreamPath, []byte("COLLABORATOR_UPSTREAM_CONTENT\n"), 0o600); err != nil {
				t.Fatalf("[%s] write upstream target: %v", strategy, err)
			}
			runCleanGit(t, workClone, "add", filepath.ToSlash(targetRel))
			runCleanGit(t, workClone, "commit", "-m", "docs: collaborator creates target")
			runCleanGit(t, workClone, "push", "origin", "main")

			branchesBeforePromote := strings.TrimSpace(runCleanGit(t, bareDir, "branch", "--list", "xtwin/kb-*"))
			mrsBeforePromote := len(gl.CreatedMRs())

			// Promote without --overwrite MUST fail with code 4004 and leave upstream, draft, and approval intact.
			rejectRes := env.runCLI(t, "kb", "promote", draftID)
			assertJSONError(t, rejectRes, 4004, 1)

			if gotMain := runCleanGit(t, bareDir, "show", "main:"+filepath.ToSlash(targetRel)); gotMain != "COLLABORATOR_UPSTREAM_CONTENT" {
				t.Fatalf("[%s] expected main:%s preserved as COLLABORATOR_UPSTREAM_CONTENT, got:\n%s", strategy, targetRel, gotMain)
			}
			if branchesAfter := strings.TrimSpace(runCleanGit(t, bareDir, "branch", "--list", "xtwin/kb-*")); branchesAfter != branchesBeforePromote {
				t.Fatalf("[%s] expected no new xtwin/kb-* branches after 4004 rejection (before=%q after=%q)", strategy, branchesBeforePromote, branchesAfter)
			}
			if mrsAfter := gl.CreatedMRs(); len(mrsAfter) != mrsBeforePromote {
				t.Fatalf("[%s] expected no new MRs after 4004 rejection (before=%d after=%d)", strategy, mrsBeforePromote, len(mrsAfter))
			}
			if st := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID); st != "pending_review" {
				t.Fatalf("[%s] expected kb_drafts.status=pending_review after 4004, got %q", strategy, st)
			}
			if aprSt := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprID); aprSt != "pending" {
				t.Fatalf("[%s] expected approvals.status=pending after 4004, got %q", strategy, aprSt)
			}

			// Follow-up promote WITH --overwrite MUST succeed cleanly.
			okRes := env.runCLI(t, "kb", "promote", draftID, "--overwrite")
			assertJSONOK(t, okRes)

			if st := env.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID); st != "promoted" {
				t.Fatalf("[%s] expected kb_drafts.status=promoted after --overwrite, got %q", strategy, st)
			}
			if aprSt := env.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprID); aprSt != "approved" {
				t.Fatalf("[%s] expected approvals.status=approved after --overwrite, got %q", strategy, aprSt)
			}
			if strategy == "direct_push" {
				if gotMain := runCleanGit(t, bareDir, "show", "main:"+filepath.ToSlash(targetRel)); !strings.Contains(gotMain, "XTWIN_DRAFT_CONTENT_OVERWROTE_UPSTREAM") {
					t.Fatalf("expected main:%s updated after --overwrite, got:\n%s", targetRel, gotMain)
				}
			} else {
				mrs := gl.CreatedMRs()
				if len(mrs) != mrsBeforePromote+1 {
					t.Fatalf("expected 1 new xtwin/kb-* MR after --overwrite in pr_branch mode (before=%d after=%d)", mrsBeforePromote, len(mrs))
				}
				latestMR := mrs[len(mrs)-1]
				if !strings.HasPrefix(latestMR.SourceBranch, "xtwin/kb-") {
					t.Fatalf("expected xtwin/kb-* source branch on promote MR, got %#v", latestMR)
				}
				if gotBranch := runCleanGit(t, bareDir, "show", latestMR.SourceBranch+":"+filepath.ToSlash(targetRel)); !strings.Contains(gotBranch, "XTWIN_DRAFT_CONTENT_OVERWROTE_UPSTREAM") {
					t.Fatalf("expected %s:%s updated after --overwrite, got:\n%s", latestMR.SourceBranch, targetRel, gotBranch)
				}
				if gotMain := runCleanGit(t, bareDir, "show", "main:"+filepath.ToSlash(targetRel)); gotMain != "COLLABORATOR_UPSTREAM_CONTENT" {
					t.Fatalf("expected main:%s untouched in pr_branch mode, got:\n%s", targetRel, gotMain)
				}
			}
		}
	})

	t.Run("KBPromoteRepeatedNonOverwriteDoesNotExhaustOverwriteBudget", func(t *testing.T) {
		t.Parallel()

		// Part A: Mode A LocalVault — 4x non-overwrite rejections followed by successful --overwrite.
		envA := newInitializedSoloEnv(t)
		localYAML := defaultLocalKnowledgeYAML("", "  inject:\n    enabled: false\n")
		setupKnowledgeSoloConfig(t, envA, "", localYAML)

		draftID, aprID, _ := proposeDraftViaMockChat(
			t, envA, localYAML,
			"Mode A Collision Note",
			[]string{"ops"},
			"Repeated non-overwrite guard test",
			"NEW_OVERWRITE_BODY_MODE_A",
		)
		targetRel := envA.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftID)
		envA.writeFile(t, filepath.Join("vault", filepath.FromSlash(targetRel)), "---\ntitle: Existing\nstatus: published\n---\nKEEP_EXISTING_MODE_A\n")

		for i := 0; i < 4; i++ {
			rej := envA.runCLI(t, "kb", "promote", draftID)
			assertJSONError(t, rej, 4004, 1)
			if effCnt := envA.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE effect_kind = 'approval.kb_promote'`); effCnt != 0 {
				t.Fatalf("mode A attempt %d: expected 0 approval.kb_promote outbox effects burned, got %d", i+1, effCnt)
			}
			if got := envA.readFile(t, filepath.Join("vault", filepath.FromSlash(targetRel))); !strings.Contains(got, "KEEP_EXISTING_MODE_A") {
				t.Fatalf("mode A attempt %d: expected existing note untouched, got:\n%s", i+1, got)
			}
		}

		okA := envA.runCLI(t, "kb", "promote", draftID, "--overwrite")
		assertJSONOK(t, okA)
		if st := envA.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftID); st != "promoted" {
			t.Fatalf("mode A: expected draft status=promoted, got %q", st)
		}
		if aprSt := envA.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprID); aprSt != "approved" {
			t.Fatalf("mode A: expected approval status=approved, got %q", aprSt)
		}
		if got := envA.readFile(t, filepath.Join("vault", filepath.FromSlash(targetRel))); !strings.Contains(got, "NEW_OVERWRITE_BODY_MODE_A") {
			t.Fatalf("mode A: expected target overwritten after --overwrite, got:\n%s", got)
		}

		// Part B: Mode B GitVault (stale local clone) — 4x non-overwrite rejections followed by successful --overwrite.
		envB := newInitializedSoloEnv(t)
		setGitTestEnv(envB)
		bareDir, workClone := envB.initBareGitRepo(t)
		gl := newMockGitLabServer(t)
		gl.mu.Lock()
		gl.expectedToken = "glpat-e2e-retry-budget"
		gl.mu.Unlock()
		envB.env["GITLAB_TOKEN"] = "glpat-e2e-retry-budget"

		notesDir := filepath.Join(workClone, "01-Notes")
		if err := os.MkdirAll(notesDir, 0o750); err != nil {
			t.Fatalf("mkdir workClone 01-Notes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(notesDir, "seed.md"), []byte("---\ntitle: Seed\nstatus: published\ncuration_tier: published\n---\nseed\n"), 0o600); err != nil {
			t.Fatalf("write seed.md: %v", err)
		}
		runCleanGit(t, workClone, "add", "01-Notes/seed.md")
		runCleanGit(t, workClone, "commit", "-m", "docs: seed")
		runCleanGit(t, workClone, "push", "origin", "main")

		gitYAML := fmt.Sprintf(`knowledge:
  enabled: true
  vaults:
    - id: default
      mode: git
      root_path: ./vault-git
      drafts_dir: 00-Drafts
      published_dir: 01-Notes
      git_remote_url: file://%s
      git_default_branch: main
      git_write_strategy: pr_branch
  inject:
    enabled: false
`, bareDir)
		repoYAML := fmt.Sprintf(`repos:
  default:
    forge: gitlab
    api_base: %s/api/v4
    owner: acme
    repo: kb
    token_env: GITLAB_TOKEN
    default_branch: main
`, gl.URL)
		setupKnowledgeSoloConfig(t, envB, "", gitYAML, repoYAML)
		assertJSONOK(t, envB.runCLI(t, "kb", "sync", "--vault", "default"))

		draftIDB, aprIDB, _ := proposeDraftViaMockChat(
			t, envB, gitYAML+repoYAML,
			"Mode B Collision Note",
			[]string{"git"},
			"Mode B repeated non-overwrite test",
			"NEW_OVERWRITE_BODY_MODE_B",
		)
		targetRelB := envB.queryScalarString(t, `SELECT target_rel_path FROM kb_drafts WHERE id = ?`, draftIDB)

		runCleanGit(t, workClone, "fetch", "origin", "main")
		runCleanGit(t, workClone, "reset", "--hard", "origin/main")
		upstreamPath := filepath.Join(workClone, filepath.FromSlash(targetRelB))
		if err := os.MkdirAll(filepath.Dir(upstreamPath), 0o750); err != nil {
			t.Fatalf("mkdir upstream target dir: %v", err)
		}
		if err := os.WriteFile(upstreamPath, []byte("UPSTREAM_EXISTING_MODE_B\n"), 0o600); err != nil {
			t.Fatalf("write upstream target: %v", err)
		}
		runCleanGit(t, workClone, "add", filepath.ToSlash(targetRelB))
		runCleanGit(t, workClone, "commit", "-m", "docs: upstream collision")
		runCleanGit(t, workClone, "push", "origin", "main")

		for i := 0; i < 4; i++ {
			rej := envB.runCLI(t, "kb", "promote", draftIDB)
			assertJSONError(t, rej, 4004, 1)
			if effCnt := envB.queryScalarInt(t, `SELECT COUNT(*) FROM effects WHERE effect_kind = 'approval.kb_promote'`); effCnt != 0 {
				t.Fatalf("mode B attempt %d: expected 0 approval.kb_promote outbox effects burned, got %d", i+1, effCnt)
			}
		}

		okB := envB.runCLI(t, "kb", "promote", draftIDB, "--overwrite")
		assertJSONOK(t, okB)
		if st := envB.queryScalarString(t, `SELECT status FROM kb_drafts WHERE id = ?`, draftIDB); st != "promoted" {
			t.Fatalf("mode B: expected draft status=promoted, got %q", st)
		}
		if aprSt := envB.queryScalarString(t, `SELECT status FROM approvals WHERE id = ?`, aprIDB); aprSt != "approved" {
			t.Fatalf("mode B: expected approval status=approved, got %q", aprSt)
		}
	})
}
