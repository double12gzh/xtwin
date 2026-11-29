package response

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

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
