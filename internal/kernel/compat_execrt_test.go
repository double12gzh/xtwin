package kernel

import (
	"errors"
	"testing"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func assertErrCodeMatches(t *testing.T, err error, wantCode int) {
	t.Helper()
	if wantCode == 0 {
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected error code %d, got nil", wantCode)
	}
	var ec *errcode.ErrCode
	if !errors.As(err, &ec) || ec == nil {
		t.Fatalf("expected *errcode.ErrCode(%d), got %T (%v)", wantCode, err, err)
	}
	if ec.Code != wantCode {
		t.Fatalf("expected error code %d, got %d (%v)", wantCode, ec.Code, err)
	}
}
