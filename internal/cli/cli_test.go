package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func runCLIForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w

	cmd := NewRootCmd()
	cmd.SetArgs(args)
	execErr := cmd.Execute()

	_ = w.Close()
	os.Stdout = origStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), execErr
}

func TestInitDoctorChatAuditFlow(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "my-twin")

	out, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws, "--request-id", "req-init-1")
	if err != nil {
		t.Fatalf("init failed: %v\nout=%s", err, out)
	}
	var initObj map[string]any
	if err := json.Unmarshal([]byte(out), &initObj); err != nil {
		t.Fatalf("invalid init JSON: %v\nout=%s", err, out)
	}
	if initObj["ok"] != true || initObj["request_id"] != "req-init-1" {
		t.Fatalf("unexpected init response: %#v", initObj)
	}

	docOut, err := runCLIForTest(t, "doctor", "--workspace", ws)
	if err != nil {
		t.Fatalf("doctor failed: %v\nout=%s", err, docOut)
	}
	var docObj map[string]any
	if err := json.Unmarshal([]byte(docOut), &docObj); err != nil {
		t.Fatalf("invalid doctor JSON: %v", err)
	}
	if docObj["ok"] != true || docObj["overall_state"] != "healthy" {
		t.Fatalf("unexpected doctor response: %#v", docObj)
	}

	chatOut, err := runCLIForTest(t, "chat", "--workspace", ws, "--request-id", "req-chat-1", "hello xtwin")
	if err != nil {
		t.Fatalf("chat failed: %v\nout=%s", err, chatOut)
	}
	var chatObj map[string]any
	if err := json.Unmarshal([]byte(chatOut), &chatObj); err != nil {
		t.Fatalf("invalid chat JSON: %v", err)
	}
	if chatObj["ok"] != true || chatObj["status"] != "ok" {
		t.Fatalf("unexpected chat response: %#v", chatObj)
	}

	auditOut, err := runCLIForTest(t, "audit", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("audit list failed: %v\nout=%s", err, auditOut)
	}
	var auditObj map[string]any
	if err := json.Unmarshal([]byte(auditOut), &auditObj); err != nil {
		t.Fatalf("invalid audit JSON: %v", err)
	}
	if auditObj["count"] != float64(1) {
		t.Fatalf("expected 1 audit record, got %#v", auditObj)
	}

	taskOut, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Verify Phase 2")
	if err != nil {
		t.Fatalf("task create failed: %v\nout=%s", err, taskOut)
	}
	var taskObj map[string]any
	if err := json.Unmarshal([]byte(taskOut), &taskObj); err != nil {
		t.Fatalf("invalid task create JSON: %v", err)
	}
	if taskObj["ok"] != true {
		t.Fatalf("unexpected task create output: %#v", taskObj)
	}

	listOut, err := runCLIForTest(t, "task", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("task list failed: %v\nout=%s", err, listOut)
	}
	var listObj map[string]any
	if err := json.Unmarshal([]byte(listOut), &listObj); err != nil {
		t.Fatalf("invalid task list JSON: %v", err)
	}
	if listObj["count"] != float64(1) {
		t.Fatalf("expected 1 task, got %#v", listObj)
	}
}
