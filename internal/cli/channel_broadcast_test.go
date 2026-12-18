package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/double12gzh/xtwin/internal/adapters/dingtalk"
)

func setupBroadcastTestWorkspace(t *testing.T, webhookURLEnv, secretEnv string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "bcast-ws")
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
        webhook_url_env: `+webhookURLEnv+`
        secret_env: `+secretEnv+`
        services: [api-gw]
        tags: [release]
        delivery_mode: webhook
`)
	mustWriteWSFile(t, filepath.Join(ws, "agents", "ops", "SOUL.md"), "Ops.")
	return ws
}

func runCLIWithStdinForTest(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	execErr := cmd.Execute()

	_ = w.Close()
	os.Stdout = origStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), execErr
}

func TestCLIChannelBroadcastBodyFileAndAtFlags(t *testing.T) {
	ws := setupBroadcastTestWorkspace(t, "TEST_CLI_BCAST_URL", "TEST_CLI_BCAST_SECRET")
	bodyPath := filepath.Join(t.TempDir(), "notice.md")
	if err := os.WriteFile(bodyPath, []byte("### Release Notice\nLine one\nLine two\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. --body-file + --at-all + --at-user in --dry-run=true mode.
	out, err := runCLIForTest(t, "channel", "broadcast",
		"--workspace", ws,
		"--target", "grp_ops",
		"--title", "Release v2.0",
		"--body-file", bodyPath,
		"--at-all",
		"--at-user", "u1, u2 , u1",
		"--dry-run=true",
	)
	if err != nil {
		t.Fatalf("channel broadcast --body-file --dry-run failed: %v\nout=%s", err, out)
	}
	var dryObj map[string]any
	if err := json.Unmarshal([]byte(out), &dryObj); err != nil {
		t.Fatalf("invalid dry-run JSON: %v\nout=%s", err, out)
	}
	atObj, _ := dryObj["at"].(map[string]any)
	if atObj == nil {
		t.Fatalf("expected 'at' metadata in dry-run response, got: %s", out)
	}
	if isAtAll, _ := atObj["is_at_all"].(bool); !isAtAll {
		t.Fatalf("expected at.is_at_all=true, got %+v", atObj)
	}
	rawUIDs, _ := atObj["at_user_ids"].([]any)
	if len(rawUIDs) != 2 || rawUIDs[0] != "u1" || rawUIDs[1] != "u2" {
		t.Fatalf("expected deduplicated at_user_ids [u1 u2], got %+v", rawUIDs)
	}
	cardObj, _ := dryObj["card"].(map[string]any)
	if cardObj == nil || !strings.Contains(cardObj["summary"].(string), "Release Notice") {
		t.Fatalf("expected file markdown summary in preview card, got %+v", cardObj)
	}

	// 2. --body-file - reads markdown body from stdin.
	stdinOut, err := runCLIWithStdinForTest(t, "Body from stdin\n", "channel", "broadcast",
		"--workspace", ws,
		"--target", "grp_ops",
		"--title", "Stdin Release",
		"--body-file", "-",
		"--at-all",
		"--dry-run=true",
	)
	if err != nil {
		t.Fatalf("channel broadcast --body-file - failed: %v\nout=%s", err, stdinOut)
	}
	if !strings.Contains(stdinOut, "Body from stdin") || !strings.Contains(stdinOut, `"is_at_all": true`) {
		t.Fatalf("expected stdin body and is_at_all in dry-run output, got:\n%s", stdinOut)
	}

	// 3. Mutual exclusion: both --body and --body-file -> error.
	if _, err := runCLIForTest(t, "channel", "broadcast",
		"--workspace", ws,
		"--target", "grp_ops",
		"--title", "Conflict",
		"--body", "inline",
		"--body-file", bodyPath,
	); err == nil {
		t.Fatal("expected error when both --body and --body-file are provided")
	}

	// 4. Missing body: neither --body nor --body-file -> error.
	if _, err := runCLIForTest(t, "channel", "broadcast",
		"--workspace", ws,
		"--target", "grp_ops",
		"--title", "Missing",
	); err == nil {
		t.Fatal("expected error when neither --body nor --body-file is provided")
	}

	// 5. Live webhook delivery (--dry-run=false) against local httptest.Server.
	var (
		mu          sync.Mutex
		gotPayloads []dingtalk.WebhookMarkdownPayload
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var pl dingtalk.WebhookMarkdownPayload
		_ = json.NewDecoder(r.Body).Decode(&pl)
		mu.Lock()
		gotPayloads = append(gotPayloads, pl)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_CLI_BCAST_URL", srv.URL+"/robot/send?access_token=cli_tok")
	t.Setenv("TEST_CLI_BCAST_SECRET", "SEC_cli_secret")

	liveOut, err := runCLIForTest(t, "channel", "broadcast",
		"--workspace", ws,
		"--target", "grp_ops",
		"--title", "Live Broadcast",
		"--body-file", bodyPath,
		"--at-all",
		"--at-user", "u1",
		"--at-user", "u2",
		"--dry-run=false",
	)
	if err != nil {
		t.Fatalf("live channel broadcast failed: %v\nout=%s", err, liveOut)
	}
	if !strings.Contains(liveOut, `"dry_run": false`) || !strings.Contains(liveOut, `"ok": true`) {
		t.Fatalf("unexpected live broadcast output:\n%s", liveOut)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotPayloads) != 1 {
		t.Fatalf("expected 1 delivered webhook payload, got %d", len(gotPayloads))
	}
	pl := gotPayloads[0]
	if pl.MsgType != "markdown" || pl.Markdown.Title != "Live Broadcast" {
		t.Fatalf("unexpected payload header: %+v", pl)
	}
	if !strings.HasPrefix(pl.Markdown.Text, "@所有人 @u1 @u2\n\n### Release Notice") {
		t.Fatalf("expected @所有人 @u1 @u2 prefix and normalized markdown body, got %q", pl.Markdown.Text)
	}
	if pl.At == nil || !pl.At.IsAtAll || len(pl.At.AtUserIDs) != 2 || pl.At.AtUserIDs[0] != "u1" || pl.At.AtUserIDs[1] != "u2" {
		t.Fatalf("unexpected At block in delivered webhook payload: %+v", pl.At)
	}
}
