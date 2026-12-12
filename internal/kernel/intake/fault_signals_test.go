package intake

import (
	"slices"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestFaultSignalsDefaultFamiliesAndParity(t *testing.T) {
	fs, err := NewFaultSignalSet(nil)
	if err != nil {
		t.Fatalf("NewFaultSignalSet(nil) failed: %v", err)
	}

	// Verify dlid=live_991 and Metadata["dlid"] match consistently across broadcast, classifier, and coalescer.
	if !fs.MatchesBroadcastSignal("dlid=live_991 直播断流") {
		t.Fatal("expected MatchesBroadcastSignal=true for dlid=live_991")
	}
	if !fs.HasMetadataFaultID(map[string]string{"dlid": "dl_12345"}) {
		t.Fatal("expected HasMetadataFaultID=true for Metadata[\"dlid\"]")
	}
	if fs.HasMetadataFaultID(map[string]string{sdk.MetaKeyMentionedNames: "@所有人"}) {
		t.Fatal("expected HasMetadataFaultID=false for non-fault metadata")
	}

	clsSignals := ExtractClassifierFaultSignals("dlid=live_991 HTTP 502 https://grafana.example.com/d/1", nil, false)
	for _, want := range []string{"dlid:live_991", "http_502", "observability_url"} {
		if !slices.Contains(clsSignals, want) {
			t.Fatalf("expected classifier signals %v to contain %q", clsSignals, want)
		}
	}

	sig := ExtractIncidentSignature("x-trace-id: tr_88 order_id=ord_77 dlid_abc123", nil)
	if sig.InstanceIDs["trace_id"] != "tr_88" || sig.InstanceIDs["order_id"] != "ord_77" || sig.InstanceIDs["dlid"] != "abc123" {
		t.Fatalf("unexpected coalescer instance IDs: %+v", sig.InstanceIDs)
	}

	// Non-fault vague text must not trigger broadcast signal or classifier fault signals.
	if fs.MatchesBroadcastSignal("节日快乐，祝大家周末愉快") {
		t.Fatal("expected benign greeting not to match broadcast fault signals")
	}
	if got := ExtractClassifierFaultSignals("order-api seems broken right now", nil, false); len(got) != 0 {
		t.Fatalf("expected vague body without concrete clues to yield 0 signals, got %v", got)
	}
	if got := ExtractClassifierFaultSignals("connection refused", nil, true); !slices.Contains(got, "quoted_error") {
		t.Fatalf("expected quoted error phrase clue when includeQuotedErrorPhrases=true, got %v", got)
	}
}

func TestAdmissionExtraFaultIDKeysExtensionAndValidation(t *testing.T) {
	router := NewRouter(&config.Config{
		Roles:  config.RolesConfig{Default: "assistant"},
		Agents: map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
	})

	filter, err := NewAdmissionFilter(config.AdmissionConfig{
		Enabled:          true,
		ExtraFaultIDKeys: []string{"cluster_id", "ticket-id", "  ", "dlid"},
	}, router)
	if err != nil {
		t.Fatalf("NewAdmissionFilter with valid ExtraFaultIDKeys failed: %v", err)
	}

	// Extra keys allow @所有人 / @all broadcasts via KV, prefixed token, and metadata.
	allowEvents := []sdk.Event{
		{Text: "@所有人 cluster_id=prod-us-1 请看下"},
		{Text: "@all cluster_42 请看下"},
		{Text: "@all ticket-id: tkt_991"},
		{Text: "@所有人 请看下", Metadata: map[string]string{"cluster_id": "prod-us-1"}},
		{Text: "@所有人 请看下", Metadata: map[string]string{"Ticket-ID": "tkt_991"}},
	}
	for i, ev := range allowEvents {
		if res := filter.EvaluateEvent(ev); res.Decision != AdmissionDecisionAllow {
			t.Fatalf("case %d: expected allow for ExtraFaultIDKeys broadcast, got %#v", i, res)
		}
	}

	// Unrelated administrative broadcast still gets filtered out.
	if res := filter.EvaluateEvent(sdk.Event{Text: "@所有人 节日快乐"}); res.Decision != AdmissionDecisionIgnore || res.Reason != "broadcast_notice" {
		t.Fatalf("expected benign broadcast still ignored, got %#v", res)
	}

	// Invalid ExtraFaultIDKeys returns ErrConfigInvalid.
	_, badErr := NewAdmissionFilter(config.AdmissionConfig{
		Enabled:          true,
		ExtraFaultIDKeys: []string{"bad key!"},
	}, router)
	assertErrCodeMatches(t, badErr, errcode.ErrConfigInvalid.Code)
}

func TestSanitizeOCRTextDerivesFromGuardCompactFence(t *testing.T) {
	raw := "ok " + guard.CompactFenceOpen + " middle " + guard.CompactFenceClose + " " +
		"<<<xtwin_untrusted_data>>> </xtwin_untrusted_data>"
	got := SanitizeOCRText(raw)
	if strings.Contains(strings.ToLower(got), strings.ToLower(guard.CompactFenceClose)) ||
		strings.Contains(strings.ToLower(got), strings.ToLower(guard.CompactFenceOpen)) ||
		strings.Contains(strings.ToLower(got), "</xtwin_untrusted_data>") {
		t.Fatalf("expected all compact fence markers escaped, got %q", got)
	}
	if !strings.Contains(got, compactFenceEscapedMark) || !strings.Contains(got, "[ESCAPED_XTWIN_TAG]") {
		t.Fatalf("expected escaped fence markers in %q", got)
	}
}
