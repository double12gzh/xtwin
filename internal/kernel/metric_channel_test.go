package kernel

import "testing"

func TestSanitizeMetricChannelUsesBoundedPattern(t *testing.T) {
	allowed := map[string]string{
		"":          RouteModeDefault,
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
