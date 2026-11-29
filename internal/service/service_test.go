package service

import (
	"context"
	"strings"
	"testing"
)

func TestRenderDarwinAndLinuxServices(t *testing.T) {
	macSpec, err := BuildSpec("darwin", "io.xtwin.personal", "/usr/local/bin/xtwin", "/tmp/ws", "/tmp/ws/logs")
	if err != nil {
		t.Fatalf("BuildSpec darwin failed: %v", err)
	}
	if !strings.HasSuffix(macSpec.ServiceFile, "io.xtwin.personal.plist") ||
		!strings.Contains(macSpec.Content, "<string>serve</string>") ||
		!strings.Contains(macSpec.Content, "<key>EnvironmentVariables</key>") ||
		!strings.Contains(macSpec.Content, "<key>PATH</key>") {
		t.Fatalf("unexpected darwin spec: %#v", macSpec)
	}

	linSpec, err := BuildSpec("linux", "io.xtwin.team", "/usr/local/bin/xtwin", "/tmp/ws", "/tmp/ws/logs")
	if err != nil {
		t.Fatalf("BuildSpec linux failed: %v", err)
	}
	if !strings.HasSuffix(linSpec.ServiceFile, "io.xtwin.team.service") || !strings.Contains(linSpec.Content, "ExecStart=/usr/local/bin/xtwin serve") {
		t.Fatalf("unexpected linux spec: %#v", linSpec)
	}

	dryRes, err := Install(context.Background(), macSpec, true, false)
	if err != nil || dryRes["dry_run"] != true {
		t.Fatalf("unexpected dry-run install result: %#v err=%v", dryRes, err)
	}
}
