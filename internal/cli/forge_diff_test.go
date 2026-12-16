package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/gitutil"
)

func runGitForDiffTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitutil.CleanGitEnv(append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestForgeDiffLifecycleAndClassifier(t *testing.T) {
	tmp := t.TempDir()
	remoteBare := filepath.Join(tmp, "upstream", "acme", "sample-service.git")
	work := filepath.Join(tmp, "work")
	cacheDir := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(filepath.Dir(remoteBare), 0o750); err != nil {
		t.Fatal(err)
	}

	initBare := exec.Command("git", "init", "--bare", remoteBare)
	if out, err := initBare.CombinedOutput(); err != nil {
		t.Fatalf("git init bare failed: %v %s", err, string(out))
	}
	cloneCmd := exec.Command("git", "clone", remoteBare, work)
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v %s", err, string(out))
	}
	runGitForDiffTest(t, work, "checkout", "-b", "main")

	commitFile := func(msg, body string) string {
		if err := os.WriteFile(filepath.Join(work, "app.txt"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForDiffTest(t, work, "add", "app.txt")
		runGitForDiffTest(t, work, "commit", "-m", msg)
		return runGitForDiffTest(t, work, "rev-parse", "--short=7", "HEAD")
	}

	c1 := commitFile("chore: initial baseline", "v1\n")
	c2 := commitFile("feat(api): add rate limiter", "v2\n")
	_ = commitFile("fix: handle nil payload", "v3\n")
	_ = commitFile("feat: temporary toggle", "v4\n")
	_ = commitFile(`Revert "feat: temporary toggle"`, "v5\n")
	c6 := commitFile("Merge branch 'main' into dev", "v6\n")
	runGitForDiffTest(t, work, "push", "-u", "origin", "main")

	repoRemoteURL := "file://" + remoteBare

	// 1. Forward changed diff with Revert pair cancellation and classification.
	outChanged, err := runCLIForTest(t, "forge", "diff",
		"--repo", repoRemoteURL,
		"--from", c1,
		"--to", "main",
		"--cache-dir", cacheDir,
		"--web-url", "https://git.example.com/acme/sample-service",
	)
	if err != nil {
		t.Fatalf("forge diff changed failed: %v out=%s", err, outChanged)
	}
	var changedRes struct {
		OK         bool   `json:"ok"`
		Status     string `json:"status"`
		OldSHA     string `json:"old_sha"`
		NewSHA     string `json:"new_sha"`
		CompareURL string `json:"compare_url"`
		Categories struct {
			Feat  []string `json:"feat"`
			Fix   []string `json:"fix"`
			Other []string `json:"other"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(outChanged), &changedRes); err != nil || !changedRes.OK {
		t.Fatalf("unmarshal changedRes: %v raw=%s", err, outChanged)
	}
	if changedRes.Status != "changed" || changedRes.OldSHA != c1 || changedRes.NewSHA != c6 {
		t.Fatalf("unexpected diff summary: %+v", changedRes)
	}
	wantURL := "https://git.example.com/acme/sample-service/-/compare/" + c1 + "..." + c6
	if changedRes.CompareURL != wantURL {
		t.Fatalf("expected compare_url %q, got %q", wantURL, changedRes.CompareURL)
	}
	if !slices.Contains(changedRes.Categories.Feat, "[api] add rate limiter") || len(changedRes.Categories.Feat) != 1 {
		t.Fatalf("expected reverted toggle stripped and rate limiter kept, got feat=%v", changedRes.Categories.Feat)
	}
	if !slices.Contains(changedRes.Categories.Fix, "handle nil payload") {
		t.Fatalf("expected fix category item, got %v", changedRes.Categories.Fix)
	}

	// 2. Same commit.
	outSame, err := runCLIForTest(t, "forge", "diff",
		"--repo", repoRemoteURL,
		"--from", c6,
		"--to", "main",
		"--cache-dir", cacheDir,
		"--skip-fetch",
		"--web-url", "https://git.example.com/acme/sample-service",
	)
	if err != nil || !strings.Contains(outSame, `"status": "same"`) || !strings.Contains(outSame, `"compare_url": ""`) {
		t.Fatalf("expected status=same empty compare_url, got err=%v out=%s", err, outSame)
	}

	// 3. Rollback swaps compare_url refs.
	outRollback, err := runCLIForTest(t, "forge", "diff",
		"--repo", repoRemoteURL,
		"--from", c6,
		"--to", c2,
		"--cache-dir", cacheDir,
		"--skip-fetch",
		"--web-url", "https://github.com/acme/sample-service",
	)
	if err != nil {
		t.Fatalf("forge diff rollback failed: %v out=%s", err, outRollback)
	}
	wantRollbackURL := "https://github.com/acme/sample-service/compare/" + c2 + "..." + c6
	if !strings.Contains(outRollback, `"status": "rollback"`) || !strings.Contains(outRollback, wantRollbackURL) {
		t.Fatalf("expected rollback compare url %q, got %s", wantRollbackURL, outRollback)
	}

	// 4. Unknown old commit.
	outUnknown, err := runCLIForTest(t, "forge", "diff",
		"--repo", repoRemoteURL,
		"--from", "deadbeef1234",
		"--to", "main",
		"--cache-dir", cacheDir,
		"--skip-fetch",
	)
	if err != nil || !strings.Contains(outUnknown, `"status": "unknown_old"`) {
		t.Fatalf("expected unknown_old, got err=%v out=%s", err, outUnknown)
	}

	// 5. Timestamp resolution via --resolve-ts-only and repo alias from workspace config.
	outTS, err := runCLIForTest(t, "forge", "diff",
		"--repo", repoRemoteURL,
		"--to", "main",
		"--fallback-ts", "20990101000000",
		"--resolve-ts-only",
		"--cache-dir", cacheDir,
		"--skip-fetch",
	)
	if err != nil || !strings.Contains(outTS, c6) {
		t.Fatalf("expected --resolve-ts-only to resolve latest commit %s, got err=%v out=%s", c6, err, outTS)
	}

	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage
executor:
  type: echo
repos:
  sample-service:
    short: sample
    path: ` + work + `
    forge: github
    owner: acme
    repo: sample-service
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	outAlias, err := runCLIForTest(t, "forge", "diff",
		"--workspace", ws,
		"--repo-dir", work,
		"--repo", "sample",
		"--from", c1,
		"--to", "main",
		"--skip-fetch",
		"--summarize",
		"--noise-pattern", "(?i)handle nil payload",
	)
	if err != nil || !strings.Contains(outAlias, "github.com/acme/sample-service/compare/"+c1+"..."+c6) {
		t.Fatalf("expected alias config resolution, got err=%v out=%s", err, outAlias)
	}
	var sumRes struct {
		OK      bool `json:"ok"`
		Summary *struct {
			TotalCommits    int `json:"total_commits"`
			MeaningfulCount int `json:"meaningful_count"`
			FeatCount       int `json:"feat_count"`
			FixCount        int `json:"fix_count"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(outAlias), &sumRes); err != nil || !sumRes.OK || sumRes.Summary == nil {
		t.Fatalf("expected summary block with --summarize, got err=%v out=%s", err, outAlias)
	}
	if sumRes.Summary.FeatCount != 1 || sumRes.Summary.FixCount != 0 {
		t.Fatalf("expected custom --noise-pattern to exclude nil-payload fix commit, got %+v", sumRes.Summary)
	}
}

func TestNormalizeForgeWebURLAndCompareURL(t *testing.T) {
	if got := normalizeForgeWebURL("git@github.com:acme/sample-service.git"); got != "https://github.com/acme/sample-service" {
		t.Fatalf("unexpected SSH normalized URL: %q", got)
	}
	if got := normalizeForgeWebURL("https://oauth2:glpat-secret@git.example.com/acme/sample-service.git"); got != "https://git.example.com/acme/sample-service" {
		t.Fatalf("unexpected credential-stripped URL: %q", got)
	}
	if got := buildForgeCompareURL("https://git.example.com/acme/sample-service", "1111111", "2222222", "changed"); got != "https://git.example.com/acme/sample-service/-/compare/1111111...2222222" {
		t.Fatalf("unexpected GitLab compare URL: %q", got)
	}
}
