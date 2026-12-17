package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func runRootCaptureOut(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func TestTopLevelCommandCountMatchesDocs(t *testing.T) {
	root := NewRootCmd()
	var count int
	for _, sub := range root.Commands() {
		name := sub.Name()
		if name == helpCommandName || name == "completion" {
			continue
		}
		if sub.Hidden {
			t.Errorf("top-level command %q must remain visible (not Hidden)", name)
		}
		count++
	}
	const expectedTopLevelCommands = 36
	if count != expectedTopLevelCommands {
		t.Fatalf("expected %d XTwin top-level commands, got %d", expectedTopLevelCommands, count)
	}
}

func TestDefaultConciseHelp(t *testing.T) {
	wantCommands := []string{
		"init", "onboard", "doctor", "chat", "serve", "web", "hub", "service", "workspace",
		"task", "approval", "kb",
	}
	omittedGroups := []string{
		"Channels, Plugins & Tools:",
		"Governance & Diagnostics:",
		"Storage & Recovery:",
	}
	omittedCommands := []string{
		"\n  effect ",
		"\n  why ",
		"\n  deferred ",
		"\n  forge ",
		"\n  gate ",
		"\n  admission ",
		"\n  store ",
	}

	for _, args := range [][]string{{"--help"}, {"-h"}, {}, {helpCommandName}} {
		out, err := runRootCaptureOut(t, args...)
		if err != nil {
			t.Fatalf("xtwin %v failed: %v", args, err)
		}
		if !strings.Contains(out, "Core Commands:") || !strings.Contains(out, "Workflow & Knowledge:") {
			t.Fatalf("xtwin %v missing core/workflow headings:\n%s", args, out)
		}
		for _, name := range wantCommands {
			if !strings.Contains(out, "\n  "+name+" ") {
				t.Fatalf("xtwin %v missing concise command %q:\n%s", args, name, out)
			}
		}
		for _, grp := range omittedGroups {
			if strings.Contains(out, grp) {
				t.Fatalf("xtwin %v should omit group %q in concise view:\n%s", args, grp, out)
			}
		}
		for _, cmdLine := range omittedCommands {
			if strings.Contains(out, cmdLine) {
				t.Fatalf("xtwin %v should omit %q in concise view:\n%s", args, strings.TrimSpace(cmdLine), out)
			}
		}
		if !strings.Contains(out, conciseHelpFooter) {
			t.Fatalf("xtwin %v missing footer %q:\n%s", args, conciseHelpFooter, out)
		}
		if !strings.Contains(out, "--help-all") {
			t.Fatalf("xtwin %v missing --help-all flag documentation:\n%s", args, out)
		}
	}
}

func TestHelpAllDisplaysAllGroupsAndCommands(t *testing.T) {
	allGroups := []string{
		"Core Commands:",
		"Workflow & Knowledge:",
		"Channels, Plugins & Tools:",
		"Governance & Diagnostics:",
		"Storage & Recovery:",
	}
	allCommands := []string{
		"init", "onboard", "doctor", "chat", "serve", "web", "hub", "service", "workspace", "upgrade",
		"task", "approval", "job", "kb", "forge", "sync", "node",
		"channel", "plugin", "mcp", "skill", "enable", "disable",
		"gate", "admission", "route", "security", "audit", "usage", "why",
		"effect", "deferred", "store", "export", "import", "version",
	}

	cases := [][]string{
		{"--help-all"},
		{"--help-all", "--help"},
		{"--help", "--help-all"},
		{helpCommandName, "--all"},
	}

	for _, args := range cases {
		out, err := runRootCaptureOut(t, args...)
		if err != nil {
			t.Fatalf("xtwin %v failed: %v", args, err)
		}
		for _, grp := range allGroups {
			if !strings.Contains(out, grp) {
				t.Fatalf("xtwin %v missing group %q:\n%s", args, grp, out)
			}
		}
		for _, name := range allCommands {
			if !strings.Contains(out, "\n  "+name+" ") {
				t.Fatalf("xtwin %v missing command %q:\n%s", args, name, out)
			}
		}
		if strings.Contains(out, conciseHelpFooter) {
			t.Fatalf("xtwin %v should not include concise footer in full help:\n%s", args, out)
		}
	}
}

func TestSubcommandHelpAndExecutionUnaffected(t *testing.T) {
	// Subcommands omitted from concise root help still resolve, display full help, and execute normally.
	for _, sub := range []string{"effect", "why", "deferred", "gate", "store", "version"} {
		out, err := runRootCaptureOut(t, sub, "--help")
		if err != nil {
			t.Fatalf("xtwin %s --help failed: %v", sub, err)
		}
		if !strings.Contains(out, "Usage:") {
			t.Fatalf("xtwin %s --help missing Usage block:\n%s", sub, out)
		}
		if strings.Contains(out, conciseHelpFooter) {
			t.Fatalf("xtwin %s --help should not print root concise footer:\n%s", sub, out)
		}

		helpSubOut, err := runRootCaptureOut(t, helpCommandName, sub)
		if err != nil {
			t.Fatalf("xtwin help %s failed: %v", sub, err)
		}
		if !strings.Contains(helpSubOut, "Usage:") {
			t.Fatalf("xtwin help %s missing Usage block:\n%s", sub, helpSubOut)
		}
	}

	// Execute a non-concise top-level subcommand (`version`) and confirm canonical JSON output is unchanged.
	versionOut, err := runRootCaptureStdout(t, "version")
	if err != nil {
		t.Fatalf("xtwin version failed: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(versionOut), &payload); err != nil {
		t.Fatalf("xtwin version returned invalid JSON: %v\nout=%s", err, versionOut)
	}
	wantBinary := NewRootCmd().Name()
	if payload["ok"] != true || payload["binary"] != wantBinary {
		t.Fatalf("unexpected version payload: %#v", payload)
	}
}
