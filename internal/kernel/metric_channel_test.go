package kernel

import (
	"fmt"
	"testing"

	"github.com/double12gzh/xtwin/internal/kernel/intake"
)

func TestSanitizeMetricChannelUsesBoundedPattern(t *testing.T) {
	allowed := map[string]string{
		"":          intake.RouteModeDefault,
		"feishu":    "feishu",
		"slack":     "slack",
		"dingtalk":  "dingtalk",
		"my-bot_1":  "my-bot_1",
		"newvendor": "newvendor",
	}
	for in, want := range allowed {
		if got := sanitizeMetricChannel(in); got != want {
			t.Fatalf("sanitizeMetricChannel(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"Bad Name", "channel:with:colon", "../etc", "UPPER!"} {
		if got := sanitizeMetricChannel(bad); got != metricOtherLabel {
			t.Fatalf("expected %q to collapse to %q, got %q", bad, metricOtherLabel, got)
		}
	}
}

func TestRecordEventMetricCapsDistinctChannels(t *testing.T) {
	eng := &Engine{}
	for i := range maxDistinctMetricChannels + 6 {
		eng.recordEventMetric(fmt.Sprintf("ch-%02d", i), "ok")
	}

	snap := eng.MetricsSnapshot()
	distinct := make(map[string]struct{})
	for k := range snap.EventsByChannelStatus {
		distinct[k.Channel] = struct{}{}
	}
	if len(distinct) > maxDistinctMetricChannels+1 {
		t.Fatalf("expected at most %d distinct channel labels, got %d", maxDistinctMetricChannels+1, len(distinct))
	}
	if got := snap.EventsByChannelStatus[EventMetricKey{Channel: metricOtherLabel, Status: "ok"}]; got != 6 {
		t.Fatalf("expected 6 overflow events rolled into %q, got %d", metricOtherLabel, got)
	}
}
