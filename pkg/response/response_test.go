package response

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

type stubRenderer struct {
	kind    string
	payload any
}

func (s *stubRenderer) RenderOK(w io.Writer, payload map[string]any) error {
	s.kind = "ok"
	s.payload = payload
	_, err := fmt.Fprintf(w, "OK:%v", payload["hello"])
	return err
}

func (s *stubRenderer) RenderJSON(w io.Writer, payload any) error {
	s.kind = "json"
	s.payload = payload
	_, err := io.WriteString(w, "JSON_CUSTOM")
	return err
}

func (s *stubRenderer) RenderFail(w io.Writer, payload map[string]any) error {
	s.kind = "fail"
	s.payload = payload
	_, err := fmt.Fprintf(w, "FAIL:%v", payload["error"])
	return err
}

func TestWriteOKAndFail(t *testing.T) {
	ctx := logger.WithRequestID(context.Background(), "req-test-1")

	var okBuf bytes.Buffer
	if err := WriteOK(ctx, &okBuf, map[string]any{"hello": "world"}); err != nil {
		t.Fatalf("WriteOK failed: %v", err)
	}
	var okObj map[string]any
	if err := json.Unmarshal(okBuf.Bytes(), &okObj); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if okObj["ok"] != true || okObj["request_id"] != "req-test-1" || okObj["code"] != float64(0) {
		t.Fatalf("unexpected ok payload: %#v", okObj)
	}

	var failBuf bytes.Buffer
	errWithSecret := errcode.ErrExecutorFailed.WithMsg("failed with Bearer topsecret123")
	if err := WriteFail(ctx, &failBuf, errWithSecret); err != nil {
		t.Fatalf("WriteFail failed: %v", err)
	}
	if strings.Contains(failBuf.String(), "topsecret123") {
		t.Fatalf("expected secret redacted from WriteFail output: %s", failBuf.String())
	}
	var failObj map[string]any
	if err := json.Unmarshal(failBuf.Bytes(), &failObj); err != nil {
		t.Fatalf("invalid fail json: %v", err)
	}
	if failObj["ok"] != false || failObj["code"] != float64(errcode.ErrExecutorFailed.Code) || failObj["action_hint"] == "" {
		t.Fatalf("unexpected fail payload: %#v", failObj)
	}
}

func TestWriteWithCustomRenderer(t *testing.T) {
	stub := &stubRenderer{}
	ctx := WithRenderer(logger.WithRequestID(context.Background(), "req-render-1"), stub)

	var okBuf bytes.Buffer
	if err := WriteOK(ctx, &okBuf, map[string]any{"hello": "pretty"}); err != nil {
		t.Fatalf("WriteOK failed: %v", err)
	}
	if okBuf.String() != "OK:pretty" || stub.kind != "ok" {
		t.Fatalf("unexpected custom ok output: %q (kind=%q)", okBuf.String(), stub.kind)
	}
	okMap, _ := stub.payload.(map[string]any)
	if okMap["request_id"] != "req-render-1" || okMap["ok"] != true || okMap["code"] != errcode.OK.Code {
		t.Fatalf("expected canonical envelope fields in ok payload: %#v", okMap)
	}

	var jsonBuf bytes.Buffer
	if err := WriteJSON(ctx, &jsonBuf, struct {
		OK   bool   `json:"ok"`
		Name string `json:"name"`
	}{OK: true, Name: "demo"}); err != nil {
		t.Fatalf("WriteJSON failed: %v", err)
	}
	if jsonBuf.String() != "JSON_CUSTOM" || stub.kind != "json" {
		t.Fatalf("unexpected custom json output: %q (kind=%q)", jsonBuf.String(), stub.kind)
	}
	jsonMap, _ := stub.payload.(map[string]any)
	if jsonMap["request_id"] != "req-render-1" || jsonMap["name"] != "demo" {
		t.Fatalf("expected normalized json payload: %#v", jsonMap)
	}

	var failBuf bytes.Buffer
	errWithSecret := errcode.ErrExecutorFailed.WithMsg("failed with Bearer topsecret123")
	if err := WriteFail(ctx, &failBuf, errWithSecret); err != nil {
		t.Fatalf("WriteFail failed: %v", err)
	}
	if stub.kind != "fail" || strings.Contains(failBuf.String(), "topsecret123") {
		t.Fatalf("unexpected custom fail output: %q (kind=%q)", failBuf.String(), stub.kind)
	}
	failMap, _ := stub.payload.(map[string]any)
	if failMap["ok"] != false || failMap["request_id"] != "req-render-1" || failMap["action_hint"] == "" {
		t.Fatalf("unexpected fail map passed to renderer: %#v", failMap)
	}
}
