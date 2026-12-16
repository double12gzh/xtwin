package cli

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestCLISkillListInstallStatusUninstall(t *testing.T) {
	outList, err := runCLIForTest(t, "skill", "list")
	if err != nil {
		t.Fatalf("skill list failed: %v\nout=%s", err, outList)
	}
	var listObj map[string]any
	if err := json.Unmarshal([]byte(outList), &listObj); err != nil {
		t.Fatalf("invalid JSON from skill list: %v\nout=%s", err, outList)
	}
	if ok, _ := listObj["ok"].(bool); !ok {
		t.Fatalf("expected ok=true in skill list: %v", listObj)
	}
	if !strings.Contains(outList, "xtwin-setup") || !strings.Contains(outList, "xtwin-ops") || !strings.Contains(outList, "xtwin-workflow") {
		t.Fatalf("expected xtwin-setup, xtwin-ops, and xtwin-workflow in skill list, got: %s", outList)
	}

	targetDir := filepath.Join(t.TempDir(), "agent-skills")
	outInst, err := runCLIForTest(t, "skill", "install", "--dir", targetDir)
	if err != nil {
		t.Fatalf("skill install failed: %v\nout=%s", err, outInst)
	}
	if !strings.Contains(outInst, `"installed"`) {
		t.Fatalf("expected installed status in output, got: %s", outInst)
	}

	outStat, err := runCLIForTest(t, "skill", "status", "--dir", targetDir)
	if err != nil {
		t.Fatalf("skill status failed: %v\nout=%s", err, outStat)
	}
	if !strings.Contains(outStat, `"up_to_date"`) {
		t.Fatalf("expected up_to_date in skill status, got: %s", outStat)
	}

	outUninst, err := runCLIForTest(t, "skill", "uninstall", "--dir", targetDir, "--skill", "xtwin-ops")
	if err != nil {
		t.Fatalf("skill uninstall failed: %v\nout=%s", err, outUninst)
	}
	if !strings.Contains(outUninst, `"removed"`) {
		t.Fatalf("expected removed in skill uninstall, got: %s", outUninst)
	}
}

func TestCLISkillMultiTargetInstallStatusUninstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	outInst, err := runCLIForTest(t, "skill", "install", "--target", "agents,claude")
	if err != nil {
		t.Fatalf("multi-target skill install failed: %v\nout=%s", err, outInst)
	}
	var instObj map[string]any
	if err := json.Unmarshal([]byte(outInst), &instObj); err != nil {
		t.Fatalf("invalid JSON from multi-target install: %v\nout=%s", err, outInst)
	}
	targets, ok := instObj["targets"].([]any)
	if !ok || len(targets) != 2 {
		t.Fatalf("expected 2 resolved targets in install output, got %v", instObj["targets"])
	}
	if !strings.Contains(outInst, filepath.Join(home, ".agents", "skills")) || !strings.Contains(outInst, filepath.Join(home, ".claude", "skills")) {
		t.Fatalf("expected both target directories in install output: %s", outInst)
	}

	outStat, err := runCLIForTest(t, "skill", "status", "--target", "agents,claude")
	if err != nil {
		t.Fatalf("multi-target skill status failed: %v\nout=%s", err, outStat)
	}
	if !strings.Contains(outStat, `"up_to_date"`) {
		t.Fatalf("expected up_to_date in multi-target status: %s", outStat)
	}

	outUninst, err := runCLIForTest(t, "skill", "uninstall", "--target", "agents,claude", "--skill", "xtwin-ops")
	if err != nil {
		t.Fatalf("multi-target skill uninstall failed: %v\nout=%s", err, outUninst)
	}
	if !strings.Contains(outUninst, `"removed"`) {
		t.Fatalf("expected removed in multi-target uninstall: %s", outUninst)
	}
}

func TestCLISkillSyncCommand(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), "version: \"1\"\npreset: solo\nroles:\n  default: assistant\nagents:\n  assistant:\n    soul_file: ./agents/assistant/SOUL.md\n")
	mustWriteWSFile(t, filepath.Join(ws, "agents", "assistant", "SOUL.md"), "Assistant.")
	mustWriteWSFile(t, filepath.Join(ws, "plugins", "demo-pack", "plugin.yaml"), "api_version: xtwin.io/v1alpha1\nname: demo-pack\nkind: pack\ntransport: declarative\n")
	mustWriteWSFile(t, filepath.Join(ws, "plugins", "demo-pack", "SKILL.md"), "---\nname: demo-pack\ndescription: Demo pack\n---\nHello\n")

	targetDir := filepath.Join(t.TempDir(), "client-skills")
	out, err := runCLIForTest(t, "skill", "sync", "--workspace", ws, "--dir", targetDir)
	if err != nil {
		t.Fatalf("skill sync failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(out, `"pack_count": 1`) {
		t.Fatalf("expected pack_count=1 in output: %s", out)
	}
	verOut, err := runCLIForTest(t, "skill", "sync", "--workspace", ws, "--dir", targetDir, "--verify")
	if err != nil {
		t.Fatalf("skill sync --verify failed: %v\nout=%s", err, verOut)
	}
	if !strings.Contains(verOut, `"drift_count": 0`) {
		t.Fatalf("expected drift_count=0: %s", verOut)
	}
}

func TestBundledSkillsCoverAllTopLevelCommandsAndRejectBrokenExamples(t *testing.T) {
	bundledDir := filepath.Join("..", "..", "internal", "skills", "bundled")
	var corpusBuilder strings.Builder
	err := filepath.WalkDir(bundledDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		data, readErr := os.ReadFile(p) // #nosec G304 -- test reads bundled markdown skills
		if readErr != nil {
			return readErr
		}
		corpusBuilder.WriteString("\n--- " + p + " ---\n")
		corpusBuilder.Write(data)
		return nil
	})
	if err != nil {
		t.Fatalf("failed reading bundled skills: %v", err)
	}
	corpus := corpusBuilder.String()

	root := NewRootCmd()
	for _, sub := range root.Commands() {
		name := sub.Name()
		if name == "help" || name == "completion" {
			continue
		}
		needle := "xtwin " + name
		if !strings.Contains(corpus, needle) {
			t.Errorf("top-level command %q not referenced in bundled skills", needle)
		}
	}

	if strings.Contains(corpus, "xtwin task show") {
		t.Errorf("bundled skills still contain removed command 'xtwin task show'")
	}
	if strings.Contains(corpus, `route eval --workspace "$WS" "<message>"`) {
		t.Errorf("bundled skills still contain invalid positional 'route eval' example")
	}
	for _, line := range strings.Split(corpus, "\n") {
		if strings.Contains(line, "effect reconcile") && strings.Contains(line, "--status") {
			t.Errorf("bundled skills contain invalid 'effect reconcile --status' flag on line: %s", line)
		}
	}
}

type stubCardLifecycle struct {
	calls int
}

func (s *stubCardLifecycle) CreateStatusCard(_ context.Context, _ sdk.StatusCardSpec) (string, error) {
	s.calls++
	return "biz_cli_1", nil
}

func (s *stubCardLifecycle) UpdateStatusCard(_ context.Context, _ string, _ sdk.StatusCardSpec) error {
	return nil
}

func TestCLIChannelBroadcastRoutingAndCardCommands(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: ops
agents:
  ops:
    soul_file: ./agents/ops/SOUL.md
channels:
  dingtalk_broadcast:
    enabled: true
    targets:
      grp_ops:
        group_name: Ops Room
        conversation_id: cid_ops_1
        services: [api-gw]
        tags: [release]
        delivery_mode: card
      grp_qa:
        group_name: QA Room
        conversation_id: cid_qa_1
        services: [web-app]
        tags: [qa]
        delivery_mode: webhook
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "ops", "SOUL.md"), "Ops.")

	// 1. Resolve broadcast targets by --service and --tag in --dry-run mode.
	out, err := runCLIForTest(t, "channel", "broadcast",
		"--workspace", ws,
		"--service", "api-gw",
		"--tag", "qa",
		"--title", "Release v1.2",
		"--body", "All checks green",
		"--dry-run=true",
	)
	if err != nil {
		t.Fatalf("channel broadcast --dry-run failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(out, `"grp_ops"`) || !strings.Contains(out, `"grp_qa"`) || !strings.Contains(out, `"card"`) {
		t.Fatalf("expected service/tag targets and per-target delivery_mode in output:\n%s", out)
	}

	// 2. Card create/update --dry-run.
	cardOut, err := runCLIForTest(t, "channel", "card", "create",
		"--workspace", ws,
		"--target", "cid_ops_1",
		"--title", "Deploy Card",
		"--body", "Starting...",
		"--idempotency-key", "rel-1",
		"--dry-run=true",
	)
	if err != nil || !strings.Contains(cardOut, `"Deploy Card"`) || !strings.Contains(cardOut, `"rel-1"`) {
		t.Fatalf("channel card create --dry-run failed: err=%v out=%s", err, cardOut)
	}
	updOut, err := runCLIForTest(t, "channel", "card", "update",
		"--workspace", ws,
		"--card-id", "biz_cli_1",
		"--body", "Completed.",
		"--status", "finish",
		"--dry-run=true",
	)
	if err != nil || !strings.Contains(updOut, `"biz_cli_1"`) {
		t.Fatalf("channel card update --dry-run failed: err=%v out=%s", err, updOut)
	}

	// 3. Outbox idempotency helper creates once and reuses cached card_id on replay.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(ws, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	stub := &stubCardLifecycle{}
	id1, reused1, err := createStatusCardWithIdempotency(ctx, st, stub, sdk.StatusCardSpec{
		Target: "cid_ops_1", Title: "T", Body: "B", IdempotencyKey: "k1",
	})
	if err != nil || reused1 || id1 != "biz_cli_1" || stub.calls != 1 {
		t.Fatalf("unexpected first create: id=%q reused=%v calls=%d err=%v", id1, reused1, stub.calls, err)
	}
	id2, reused2, err := createStatusCardWithIdempotency(ctx, st, stub, sdk.StatusCardSpec{
		Target: "cid_ops_1", Title: "T", Body: "B", IdempotencyKey: "k1",
	})
	if err != nil || !reused2 || id2 != "biz_cli_1" || stub.calls != 1 {
		t.Fatalf("expected cached card_id without second call: id=%q reused=%v calls=%d err=%v", id2, reused2, stub.calls, err)
	}
}
