package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMatchToolPattern(t *testing.T) {
	cases := []struct {
		pattern string
		tool    string
		want    bool
	}{
		{pattern: "node__git_fetch", tool: "node__git_fetch", want: true},
		{pattern: "node__git_fetch", tool: "node__git_status", want: false},
		{pattern: "node__*", tool: "node__git_fetch", want: true},
		{pattern: "node__*", tool: "node__read_file", want: true},
		{pattern: "node__*", tool: "mcp__read_file", want: false},
		{pattern: "mcp__write*", tool: "mcp__write_file", want: true},
		{pattern: "mcp__write*", tool: "mcp__write", want: true},
		{pattern: "mcp__write*", tool: "mcp__read_file", want: false},
		{pattern: "*__delete_*", tool: "fs__delete_file", want: true},
		{pattern: "*__delete_*", tool: "kb__delete_note", want: true},
		{pattern: "fs__v?_write", tool: "fs__v1_write", want: true},
		{pattern: "fs__v?_write", tool: "fs__v10_write", want: false},
		{pattern: "__*", tool: "admin__delete", want: false},
		{pattern: "", tool: "node__git_fetch", want: false},
		{pattern: "node__*", tool: "", want: false},
	}
	for _, tc := range cases {
		if got := MatchToolPattern(tc.pattern, tc.tool); got != tc.want {
			t.Errorf("MatchToolPattern(%q, %q) = %v, want %v", tc.pattern, tc.tool, got, tc.want)
		}
	}
}

func TestNormalizeMCPApprovalPatternAndEffectiveConfig(t *testing.T) {
	if got := NormalizeMCPApprovalPattern("fs", "write*"); got != "fs__write*" {
		t.Fatalf("NormalizeMCPApprovalPattern(fs, write*) = %q, want fs__write*", got)
	}
	if got := NormalizeMCPApprovalPattern("fs", "*"); got != "fs__*" {
		t.Fatalf("NormalizeMCPApprovalPattern(fs, *) = %q, want fs__*", got)
	}
	if got := NormalizeMCPApprovalPattern("my.srv", "delete_file"); got != "my_srv__delete_file" {
		t.Fatalf("NormalizeMCPApprovalPattern(my.srv, delete_file) = %q, want my_srv__delete_file", got)
	}
	if got := NormalizeMCPApprovalPattern("fs", "node__git_fetch"); got != "node__git_fetch" {
		t.Fatalf("NormalizeMCPApprovalPattern(fs, node__git_fetch) = %q, want node__git_fetch", got)
	}

	cfg := &Config{
		Executor: ExecutorConfig{
			RequireApprovalTools: []string{"node__git_fetch", "mcp__write*"},
		},
		MCPServers: []MCPServerConfig{
			{Name: "fs", Transport: "stdio", RequireApprovalTools: []string{"write*", "mcp__write*", "delete_file"}},
		},
		Agents: map[string]AgentConfig{
			"Ops": {
				RequireApprovalTools: []string{"node__*", "node__git_fetch"},
			},
		},
	}

	got := cfg.EffectiveRequireApprovalTools("ops")
	want := []string{"node__git_fetch", "mcp__write*", "fs__write*", "fs__delete_file", "node__*"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EffectiveRequireApprovalTools(ops) = %v, want %v", got, want)
	}
}

func TestLoadConfigWithRequireApprovalToolsYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlBody := `version: "1"
preset: solo
workspace:
  name: approval-cfg-test
  task_id_prefix: T
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids: ["owner-1"]
roles:
  default: assistant
agents:
  assistant:
    require_approval_tools:
      - "node__*"
      - "mcp__write*"
executor:
  type: openai
  model: gpt-4o-mini
  require_approval_tools:
    - "danger__exec"
mcp_servers:
  - name: fs
    transport: stdio
    command: ["echo", "ok"]
    require_approval_tools:
      - "write_file"
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir, cfgPath)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	got := cfg.EffectiveRequireApprovalTools("assistant")
	want := []string{"danger__exec", "fs__write_file", "node__*", "mcp__write*"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EffectiveRequireApprovalTools = %v, want %v", got, want)
	}
}
