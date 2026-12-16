package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/logfilter"
)

func TestCLIJobPostCheckFilterLogsAndProbeFile(t *testing.T) {
	tmp := t.TempDir()
	wlPath := filepath.Join(tmp, "whitelist.yaml")
	if err := os.WriteFile(wlPath, []byte("log_noise_patterns:\n  - \"websocket: close 1006\"\nwaiting_fatal_reasons:\n  - \"CrashLoopBackOff\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logsPath := filepath.Join(tmp, "logs.json")
	if err := os.WriteFile(logsPath, []byte(`{
  "logs": [
    {"line": "2026-12-01 10:00:00 websocket: close 1006", "pod": "p1"},
    {"line": "2026-12-01 10:00:01 [INFO] noisy info line with ERROR", "pod": "p1"},
    {"line": "2026-12-01 10:00:02 panic: nil pointer at req 123", "pod": "p2"},
    {"line": "2026-12-01 10:00:03 panic: nil pointer at req 456", "pod": "p3"}
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runCLIForTest(t, "job", "post-check", "--filter-logs", "--logs-file", logsPath, "--whitelist", wlPath)
	if err != nil {
		t.Fatalf("post-check --filter-logs failed: %v\nout=%s", err, out)
	}
	var filterEnv struct {
		OK            bool               `json:"ok"`
		FilteredCount int                `json:"filtered_count"`
		Entries       []logfilter.Entry  `json:"entries"`
		Verdicts      []filterLogVerdict `json:"verdicts"`
	}
	if err := json.Unmarshal([]byte(out), &filterEnv); err != nil {
		t.Fatalf("unmarshal filter output failed: %v", err)
	}
	if !filterEnv.OK || filterEnv.FilteredCount != 1 || len(filterEnv.Verdicts) != 4 || !filterEnv.Verdicts[0].IsNoise || filterEnv.Verdicts[2].IsNoise {
		t.Fatalf("unexpected filter output: %+v", filterEnv)
	}

	probePath := filepath.Join(tmp, "probe.json")
	if err := os.WriteFile(probePath, []byte(`{
  "deployed_versions": {"sample-service": ["v1.0.0"]},
  "expected_targets": ["sample-service"],
  "waiting_pods": [{"pod": "sample-1", "namespace": "test", "reason": "CrashLoopBackOff"}],
  "raw_logs": [{"message": "2026-12-01 10:00:00 websocket: close 1006"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	probeOut, err := runCLIForTest(t, "job", "post-check", "--probe-file", probePath, "--whitelist", wlPath, "--service", "sample-service", "--env", "test")
	if err != nil {
		t.Fatalf("post-check --probe-file failed: %v\nout=%s", err, probeOut)
	}
	var probeEnv struct {
		OK     bool                      `json:"ok"`
		Report logfilter.PostCheckReport `json:"report"`
	}
	if err := json.Unmarshal([]byte(probeOut), &probeEnv); err != nil {
		t.Fatalf("unmarshal probe output failed: %v", err)
	}
	if !probeEnv.OK || probeEnv.Report.Healthy || probeEnv.Report.Status != logfilter.PostCheckStatusUnhealthy || len(probeEnv.Report.WaitingPods) != 1 || len(probeEnv.Report.ErrorLogs) != 0 {
		t.Fatalf("unexpected probe report: %+v", probeEnv)
	}
}
