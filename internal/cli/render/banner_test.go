package render

import (
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/pkg/version"
)

func TestShouldUseTrueColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	t.Setenv("COLORTERM", "truecolor")
	if !ShouldUseTrueColor(false, true) {
		t.Fatal("expected truecolor enabled when COLORTERM=truecolor on TTY")
	}
	if ShouldUseTrueColor(true, true) {
		t.Fatal("expected noColorFlag=true to disable truecolor")
	}
	if ShouldUseTrueColor(false, false) {
		t.Fatal("expected non-TTY to disable truecolor")
	}

	t.Setenv("COLORTERM", "24bit")
	if !ShouldUseTrueColor(false, true) {
		t.Fatal("expected truecolor enabled when COLORTERM=24bit on TTY")
	}

	t.Setenv("COLORTERM", "")
	if ShouldUseTrueColor(false, true) {
		t.Fatal("expected truecolor disabled when COLORTERM is empty")
	}

	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("NO_COLOR", "1")
	if ShouldUseTrueColor(false, true) {
		t.Fatal("expected NO_COLOR=1 to disable truecolor")
	}
}

func TestShouldShowBanner(t *testing.T) {
	cases := []struct {
		name           string
		formatFlag     string
		formatExplicit bool
		envVal         string
		isTTY          bool
		want           bool
	}{
		{name: "auto_tty", formatFlag: FormatAuto, isTTY: true, want: true},
		{name: "auto_non_tty", formatFlag: FormatAuto, isTTY: false, want: false},
		{name: "explicit_pretty_non_tty", formatFlag: FormatPretty, formatExplicit: true, isTTY: false, want: true},
		{name: "explicit_json_tty", formatFlag: FormatJSON, formatExplicit: true, isTTY: true, want: false},
		{name: "env_json_tty", formatFlag: FormatAuto, envVal: FormatJSON, isTTY: true, want: false},
		{name: "env_pretty_non_tty", formatFlag: FormatAuto, envVal: FormatPretty, isTTY: false, want: true},
		{name: "explicit_pretty_overrides_env_json", formatFlag: FormatPretty, formatExplicit: true, envVal: FormatJSON, isTTY: false, want: true},
		{name: "explicit_json_overrides_env_pretty", formatFlag: FormatJSON, formatExplicit: true, envVal: FormatPretty, isTTY: true, want: false},
		{name: "invalid_format", formatFlag: "bogus", formatExplicit: true, isTTY: true, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ShouldShowBanner(tc.formatFlag, tc.formatExplicit, tc.envVal, tc.isTTY)
			if got != tc.want {
				t.Fatalf("ShouldShowBanner(%q, %v, %q, %v) = %v, want %v",
					tc.formatFlag, tc.formatExplicit, tc.envVal, tc.isTTY, got, tc.want)
			}
		})
	}
}

func TestWelcomeBanner(t *testing.T) {
	info := version.Info{
		Version:  "v1.2.3",
		Platform: "darwin/arm64",
	}

	mono := WelcomeBanner(BannerOptions{
		Version:  info,
		Color:    false,
		TipIndex: 1,
	})
	if strings.Contains(mono, "\x1b[") {
		t.Fatalf("expected zero ANSI escapes in monochrome welcome banner:\n%s", mono)
	}
	for _, want := range []string{"██", bannerWordmarkRow1, "v1.2.3 · darwin/arm64", bannerDefaultSubtitle, "Tip:", welcomeTips[1]} {
		if !strings.Contains(mono, want) {
			t.Fatalf("expected monochrome welcome banner to contain %q:\n%s", want, mono)
		}
	}
	for i, line := range strings.Split(strings.TrimSuffix(mono, "\n"), "\n") {
		if strings.HasSuffix(line, " ") {
			t.Fatalf("line %d has trailing space: %q", i, line)
		}
		if i < 5 && displayWidth(line) > 64 {
			t.Fatalf("header line %d exceeds 64 columns (%d): %q", i, displayWidth(line), line)
		}
	}

	ansi16 := WelcomeBanner(BannerOptions{
		Version:   info,
		Color:     true,
		TrueColor: false,
		TipIndex:  0,
	})
	if !strings.Contains(ansi16, "\x1b[") {
		t.Fatalf("expected ANSI escapes when Color=true:\n%s", ansi16)
	}
	if strings.Contains(ansi16, "\x1b[38;2;") {
		t.Fatalf("expected no 24-bit RGB escapes when TrueColor=false:\n%s", ansi16)
	}

	trueColor := WelcomeBanner(BannerOptions{
		Version:   info,
		Color:     true,
		TrueColor: true,
		TipIndex:  -1,
	})
	if !strings.Contains(trueColor, "\x1b[38;2;") {
		t.Fatalf("expected 24-bit RGB escapes when TrueColor=true:\n%s", trueColor)
	}
	if !strings.Contains(trueColor, "Tip:") {
		t.Fatalf("expected dynamic tip in truecolor welcome banner:\n%s", trueColor)
	}
}

func TestServeBanner(t *testing.T) {
	info := version.Info{
		Version:  "v1.2.3",
		Platform: "linux/amd64",
	}

	enabled := ServeBanner(ServeBannerOptions{
		Version:          info,
		WorkspaceName:    "rd-team",
		Preset:           "rd-team",
		Executor:         "openai",
		Channels:         []string{"dingtalk", "feishu"},
		SchedulerEnabled: true,
		SchedulerJobs:    4,
		WebEnabled:       true,
		WebURL:           "http://127.0.0.1:8080",
		Color:            false,
	})
	for _, want := range []string{
		bannerWordmarkRow1,
		"Daemon · rd-team",
		"rd-team (rd-team)",
		"dingtalk, feishu",
		"enabled (4 jobs)",
		"http://127.0.0.1:8080",
		"openai",
		"Press Ctrl+C to drain and stop gracefully.",
	} {
		if !strings.Contains(enabled, want) {
			t.Fatalf("expected serve banner to contain %q:\n%s", want, enabled)
		}
	}

	minimal := ServeBanner(ServeBannerOptions{
		Version:          info,
		Color:            true,
		TrueColor:        true,
		SchedulerEnabled: false,
		WebEnabled:       false,
	})
	for _, want := range []string{"\x1b[38;2;", "Daemon", "none", "disabled"} {
		if !strings.Contains(minimal, want) {
			t.Fatalf("expected minimal colored serve banner to contain %q:\n%s", want, minimal)
		}
	}
	if strings.Contains(minimal, "web       ") {
		t.Fatalf("did not expect web row when WebEnabled=false:\n%s", minimal)
	}
}

func TestHubBanner(t *testing.T) {
	info := version.Info{
		Version:  "v1.2.3",
		Platform: "darwin/arm64",
	}

	withLogin := HubBanner(HubBannerOptions{
		Version:         info,
		ListenURL:       "http://127.0.0.1:8070",
		LoginURL:        "http://127.0.0.1:8070/hub/login?ticket=abc",
		LoginTTLSeconds: 30,
		Color:           false,
	})
	for _, want := range []string{
		bannerWordmarkRow1,
		"Hub Console · Read-Only Fleet",
		"http://127.0.0.1:8070",
		"http://127.0.0.1:8070/hub/login?ticket=abc (valid 30s)",
		"xtwin hub login-url",
	} {
		if !strings.Contains(withLogin, want) {
			t.Fatalf("expected hub banner to contain %q:\n%s", want, withLogin)
		}
	}

	noLogin := HubBanner(HubBannerOptions{
		Version:   info,
		ListenURL: "http://127.0.0.1:8070",
		Color:     true,
		TrueColor: false,
	})
	if !strings.Contains(noLogin, "\x1b[") {
		t.Fatalf("expected ANSI escapes in colored hub banner:\n%s", noLogin)
	}
	if strings.Contains(noLogin, "login url") {
		t.Fatalf("did not expect login url row when LoginURL is empty:\n%s", noLogin)
	}
}
