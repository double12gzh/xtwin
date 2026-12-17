package feishu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestIsAuthExpiredError(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "feishu invalid access token code", raw: `{"code":99991663,"msg":"Invalid access token"}`, want: true},
		{name: "feishu refresh token expired code", raw: `error code 99991669: refresh token expired`, want: true},
		{name: "feishu token expired code", raw: `lark-cli failed: 99991677`, want: true},
		{name: "oauth token revoked", raw: `Feishu User OAuth token revoked; please re-login`, want: true},
		{name: "http 401 unauthorized", raw: `upstream returned HTTP 401 Unauthorized`, want: true},
		{name: "cli login hint", raw: `not logged in, run lark-cli auth login`, want: true},
		{name: "network timeout not auth", raw: `dial tcp 10.0.0.1:443: i/o timeout`, want: false},
		{name: "normal ready line", raw: `ready event_key=im.message.receive_v1`, want: false},
		{name: "empty", raw: "", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAuthExpiredError(tc.raw); got != tc.want {
				t.Fatalf("IsAuthExpiredError(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFeishuStreamLeaseRotationGracefulSIGTERM(t *testing.T) {
	dir := t.TempDir()
	termLog := filepath.Join(dir, "signals.log")
	fakeLark := filepath.Join(dir, "lark-rotate.sh")
	script := fmt.Sprintf(`#!/bin/sh
trap 'echo SIGTERM >> %q; exit 0' TERM
echo 'ready event_key=im.message.receive_v1' >&2
echo '{"header":{"event_id":"evt_rot_1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_rot_1","chat_id":"oc_rot","chat_type":"p2p","message_type":"text","content":"{\"text\":\"ping\"}"}}}'
while true; do
  sleep 1
done
`, termLog)
	if err := os.WriteFile(fakeLark, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ch := NewChannel(config.FeishuChannelConfig{
		Enabled: true,
		CLIBin:  fakeLark,
		Events:  []string{"im.message.receive_v1"},
	})
	ch.setLeaseTimingForTest(80*time.Millisecond, 500*time.Millisecond, 20*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		mu         sync.Mutex
		deliveries int
	)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- ch.Listen(ctx, func(_ context.Context, _ sdk.Event) {
			mu.Lock()
			deliveries++
			n := deliveries
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
		})
	}()

	select {
	case <-doneCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for feishu stream lease rotation and seamless reconnect")
	}

	mu.Lock()
	gotDeliveries := deliveries
	mu.Unlock()
	if gotDeliveries < 2 {
		t.Fatalf("expected >= 2 deliveries across feishu stream rotation reconnect, got %d", gotDeliveries)
	}
	sigBytes, err := os.ReadFile(termLog)
	if err != nil || !strings.Contains(string(sigBytes), "SIGTERM") {
		t.Fatalf("expected feishu child consumer rotated cleanly via SIGTERM, log=%q err=%v", string(sigBytes), err)
	}
	snap := ch.HealthSnapshot()
	if snap.RotationCount < 1 || snap.LastRotatedAt == "" {
		t.Fatalf("expected HealthSnapshot rotation metrics populated, got %#v", snap)
	}
}

func TestFeishuStreamSIGTERMGraceWindowEscalatesToSIGKILL(t *testing.T) {
	dir := t.TempDir()
	fakeLark := filepath.Join(dir, "lark-wedged.sh")
	script := `#!/bin/sh
trap '' TERM
echo 'ready event_key=im.message.receive_v1' >&2
echo '{"header":{"event_id":"evt_wedged_1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_bob"},"sender_type":"user"},"message":{"message_id":"om_w_1","chat_id":"oc_w","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hello\"}"}}}'
while true; do
  sleep 1
done
`
	if err := os.WriteFile(fakeLark, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ch := NewChannel(config.FeishuChannelConfig{
		Enabled: true,
		CLIBin:  fakeLark,
		Events:  []string{"im.message.receive_v1"},
	})
	ch.setLeaseTimingForTest(50*time.Millisecond, 500*time.Millisecond, 15*time.Millisecond)
	ch.setLeaseGraceForTest(40 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	var (
		mu    sync.Mutex
		count int
	)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- ch.Listen(ctx, func(_ context.Context, _ sdk.Event) {
			mu.Lock()
			count++
			n := count
			mu.Unlock()
			if n >= 2 {
				cancel()
			}
		})
	}()

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Listen hung when wedged feishu child ignored SIGTERM")
	}

	mu.Lock()
	gotCount := count
	mu.Unlock()
	if gotCount < 2 {
		t.Fatalf("expected >= 2 deliveries after SIGKILL grace recovery, got %d", gotCount)
	}
}

func TestFeishuStreamAuthExpiryDetectionAndSecretRedaction(t *testing.T) {
	dir := t.TempDir()
	fakeLark := filepath.Join(dir, "lark-auth-expired.sh")
	secretToken := "t-g104secretaccess1234567890"
	script := fmt.Sprintf(`#!/bin/sh
echo 'error code=99991663 invalid access token Bearer %s (token_expired)' >&2
exit 1
`, secretToken)
	if err := os.WriteFile(fakeLark, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	ch := NewChannel(config.FeishuChannelConfig{
		Enabled: true,
		CLIBin:  fakeLark,
		Events:  []string{"im.message.receive_v1"},
	})

	ready, rotated := ch.runConsumerSession(context.Background(), "im.message.receive_v1", identityBot, nil)
	if ready || rotated {
		t.Fatalf("expected ready=false rotated=false on auth-expired exit, got ready=%v rotated=%v", ready, rotated)
	}

	snap := ch.HealthSnapshot()
	if !snap.AuthExpired {
		t.Fatalf("expected HealthSnapshot.AuthExpired=true, got %#v", snap)
	}
	if snap.State != sdk.HealthDanger {
		t.Fatalf("expected HealthSnapshot.State=danger, got %#v", snap)
	}
	if strings.Contains(snap.LastError, secretToken) {
		t.Fatalf("HealthSnapshot.LastError leaked secret token: %q", snap.LastError)
	}
	if snap.ActionHint == "" {
		t.Fatalf("expected non-empty ActionHint for auth expiry, got %#v", snap)
	}

	// Health(ctx) with stubbed auth probe returning healthy should still surface live stream auth expiry
	// until stream recovers.
	ch.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return `{"ok":true}`, "", nil
	}
	rep := ch.Health(context.Background())
	if rep.State != sdk.HealthDanger {
		t.Fatalf("expected Health() to surface danger when stream auth_expired is active, got %#v", rep)
	}

	// Once stream signals ready again, auth_expired clears cleanly.
	ch.recordStreamReady("im.message.receive_v1", time.Now().UTC())
	recovered := ch.HealthSnapshot()
	if recovered.AuthExpired || recovered.State != sdk.HealthHealthy {
		t.Fatalf("expected recovered healthy snapshot after stream ready, got %#v", recovered)
	}
}

func TestFeishuHealthProbeAuthExpiredRecordsRedactedSnapshot(t *testing.T) {
	ch := NewChannel(config.FeishuChannelConfig{Enabled: true, AppID: "cli_test"})
	secret := "sk-feishu-super-secret-value-99999"
	ch.execFn = func(_ context.Context, _ string, _ []string, _ string) (string, string, error) {
		return "", fmt.Sprintf(`{"code":99991669,"msg":"refresh_token expired for token=%s"}`, secret), errors.New("exit status 1")
	}

	rep := ch.Health(context.Background())
	if rep.State != sdk.HealthDanger {
		t.Fatalf("expected HealthDanger for auth-expired auth probe, got %#v", rep)
	}
	if strings.Contains(rep.Detail, secret) {
		t.Fatalf("Health().Detail leaked secret: %q", rep.Detail)
	}
	snap := ch.HealthSnapshot()
	if !snap.AuthExpired || snap.State != sdk.HealthDanger {
		t.Fatalf("expected HealthSnapshot.AuthExpired=true after auth probe failure, got %#v", snap)
	}
	if strings.Contains(snap.LastError, secret) {
		t.Fatalf("HealthSnapshot.LastError leaked secret: %q", snap.LastError)
	}
}
