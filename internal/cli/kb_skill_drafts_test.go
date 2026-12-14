package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/skills"
)

func TestCLIKBSkillDraftsLifecycle(t *testing.T) {
	ws := t.TempDir()
	pluginsDir := filepath.Join(ws, "plugins")
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vaultDir, 0o750); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: "1"
workspace:
  name: kb-skill-draft-cli-test
  task_id_prefix: SKD
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: auto
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: echo
knowledge:
  enabled: true
  auto_propose_skill_drafts: true
  vaults:
    - id: default
      mode: local
      root_path: ./vault
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Propose direct skill draft.
	stdout, err := runCLIForTest(t, "kb", "skill-drafts", "propose",
		"--workspace", ws,
		"--skill", "cache-warmup",
		"--title", "Cache Warmup Guide",
		"--body", "Warm critical keys prior to traffic shift.",
	)
	if err != nil {
		t.Fatalf("kb skill-drafts propose failed: %v\nout=%s", err, stdout)
	}
	var propEnv struct {
		OK         bool `json:"ok"`
		SkillDraft struct {
			ApprovalID string `json:"approval_id"`
			TargetPath string `json:"target_path"`
		} `json:"skill_draft"`
	}
	if err := json.Unmarshal([]byte(stdout), &propEnv); err != nil || !propEnv.OK || propEnv.SkillDraft.ApprovalID == "" {
		t.Fatalf("unexpected propose response: err=%v out=%s", err, stdout)
	}
	aprID := propEnv.SkillDraft.ApprovalID

	// 2. List pending skill drafts.
	listOut, err := runCLIForTest(t, "kb", "skill-drafts", "list", "--workspace", ws, "--status", "pending")
	if err != nil {
		t.Fatalf("kb skill-drafts list failed: %v\nout=%s", err, listOut)
	}
	var listEnv struct {
		OK    bool `json:"ok"`
		Count int  `json:"count"`
		Items []struct {
			ApprovalID string `json:"approval_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(listOut), &listEnv); err != nil || !listEnv.OK || listEnv.Count != 1 || listEnv.Items[0].ApprovalID != aprID {
		t.Fatalf("unexpected list output: err=%v out=%s", err, listOut)
	}

	// 3. Approve skill draft -> materializes SKILL.md passing frontmatter validation.
	appOut, err := runCLIForTest(t, "kb", "skill-drafts", "approve", "--workspace", ws, aprID)
	if err != nil {
		t.Fatalf("kb skill-drafts approve failed: %v\nout=%s", err, appOut)
	}
	skillBytes, err := os.ReadFile(filepath.Join(pluginsDir, "cache-warmup", "SKILL.md"))
	if err != nil {
		t.Fatalf("expected SKILL.md created: %v", err)
	}
	if _, fmErr := skills.ValidateSkillFrontmatter(skillBytes); fmErr != nil {
		t.Fatalf("expected valid frontmatter on approved SKILL.md: %v\n%s", fmErr, string(skillBytes))
	}

	// 4. Propose another draft and reject it.
	propOut2, err := runCLIForTest(t, "kb", "skill-drafts", "propose",
		"--workspace", ws,
		"--skill", "temp-draft-reject",
		"--title", "Temporary Rejected Draft",
		"--body", "Should be rejected.",
	)
	if err != nil {
		t.Fatalf("second propose failed: %v", err)
	}
	var propEnv2 struct {
		SkillDraft struct {
			ApprovalID string `json:"approval_id"`
		} `json:"skill_draft"`
	}
	if err := json.Unmarshal([]byte(propOut2), &propEnv2); err != nil {
		t.Fatal(err)
	}
	rejOut, err := runCLIForTest(t, "kb", "skill-drafts", "reject", "--workspace", ws, propEnv2.SkillDraft.ApprovalID, "--reason", "not needed")
	if err != nil {
		t.Fatalf("kb skill-drafts reject failed: %v\nout=%s", err, rejOut)
	}
	if _, statErr := os.Stat(filepath.Join(pluginsDir, "temp-draft-reject")); !os.IsNotExist(statErr) {
		t.Fatalf("expected rejected draft NOT materialized, statErr=%v", statErr)
	}
}
