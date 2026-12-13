package render

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/version"
)

const (
	ansiReset = "\x1b[0m"

	bannerWordmarkRow0 = "      █        ▀"
	bannerWordmarkRow1 = "▀▄▄▀ ▀█▀ █ ▄ █ █ █▀▀▄"
	bannerWordmarkRow2 = "▄▀▀▄  █▄ ▀▄▀▄▀ █ █  █"

	bannerDefaultSubtitle = "AI Twin & Digital Workforce Hub"
	bannerLeftPad         = "  "
	bannerColumnGap       = "   "
	bannerMetaIndent      = "  "
	bannerMetaDash        = "-"
)

var welcomeTips = []string{
	"Run `xtwin doctor` to verify config, channels, MCP servers, and budget health.",
	"Run `xtwin service ps` to inspect all XTwin workspaces and daemon health on this host.",
	"Run `xtwin serve --web` to start the daemon with the embedded single-binary Web Console.",
	"Run `xtwin hub serve` to monitor multiple XTwin workspaces in one read-only Hub Console.",
	"Pass `-o json` (or pipe stdout) on any subcommand for machine-readable JSON output.",
	"Pass `--detail` on pretty commands to expand full paths, IDs, and metadata.",
	"Target any registered workspace anywhere with `-w @<alias>` (e.g. `xtwin -w @work doctor`).",
	"Run `xtwin approval list` to review pending human-in-the-loop gates and draft replies.",
	"Run `xtwin why <id>` to trace the causal chain for any request, task, approval, or effect.",
	"Run `xtwin usage report` to track token spend, cache savings, and monthly cost forecasts.",
}

// BannerOptions configures the root XTwin welcome banner.
type BannerOptions struct {
	Version   version.Info
	Color     bool
	TrueColor bool
	TipIndex  int
}

// ServeBannerOptions configures the foreground `xtwin serve` startup header.
type ServeBannerOptions struct {
	Version          version.Info
	WorkspaceName    string
	Preset           string
	Executor         string
	Channels         []string
	SchedulerEnabled bool
	SchedulerJobs    int
	WebEnabled       bool
	WebURL           string
	Color            bool
	TrueColor        bool
}

// HubBannerOptions configures the foreground `xtwin hub serve` startup header.
type HubBannerOptions struct {
	Version         version.Info
	ListenURL       string
	LoginURL        string
	LoginTTLSeconds int
	Color           bool
	TrueColor       bool
}

// ShouldUseTrueColor reports whether 24-bit RGB ANSI sequences should be emitted.
func ShouldUseTrueColor(noColorFlag, isTTY bool) bool {
	if !ShouldUseColor(noColorFlag, isTTY) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("COLORTERM"))) {
	case "truecolor", "24bit":
		return true
	default:
		return false
	}
}

// ShouldShowBanner reports whether human-readable startup banners should be emitted
// given the --format flag, XTWIN_FORMAT environment variable, and target writer TTY state.
func ShouldShowBanner(formatFlag string, formatExplicit bool, envVal string, isTTY bool) bool {
	resolved, err := ResolveFormat(formatFlag, formatExplicit, envVal, isTTY)
	return err == nil && resolved == FormatPretty
}

// WelcomeBanner renders the compact Twin-X pixel emblem, wordmark, version, and tip.
func WelcomeBanner(opts BannerOptions) string {
	bs := bannerStyler{color: opts.Color, trueColor: opts.TrueColor}
	verLine := formatBannerVersionLine(opts.Version)
	header := renderBannerHeader(verLine, bannerDefaultSubtitle, bs)

	tip := selectWelcomeTip(opts.TipIndex)
	tipLabel := bs.tipAccent("Tip:")
	tipText := bs.italic(tip)

	var b strings.Builder
	b.WriteString(header)
	b.WriteByte('\n')
	b.WriteString(bannerLeftPad)
	b.WriteString(tipLabel)
	b.WriteByte(' ')
	b.WriteString(tipText)
	b.WriteString("\n\n")
	return b.String()
}

// ServeBanner renders the foreground startup header for `xtwin serve`.
func ServeBanner(opts ServeBannerOptions) string {
	bs := bannerStyler{color: opts.Color, trueColor: opts.TrueColor}
	verLine := formatBannerVersionLine(opts.Version)

	subtitle := "Daemon"
	if ws := strings.TrimSpace(opts.WorkspaceName); ws != "" {
		subtitle = "Daemon · " + ws
	}

	var b strings.Builder
	b.WriteString(renderBannerHeader(verLine, subtitle, bs))
	b.WriteByte('\n')

	wsSummary := strings.TrimSpace(opts.WorkspaceName)
	if wsSummary == "" {
		wsSummary = bannerMetaDash
	}
	if preset := strings.TrimSpace(opts.Preset); preset != "" {
		wsSummary += " (" + preset + ")"
	}
	writeBannerKV(&b, bs, "workspace", wsSummary)

	channelsVal := bs.dim("none")
	if len(opts.Channels) > 0 {
		channelsVal = strings.Join(opts.Channels, ", ")
	}
	writeBannerKV(&b, bs, "channels", channelsVal)

	schedVal := bs.dim("disabled")
	if opts.SchedulerEnabled {
		schedVal = fmt.Sprintf("enabled (%d jobs)", opts.SchedulerJobs)
	}
	writeBannerKV(&b, bs, "scheduler", schedVal)

	if opts.WebEnabled {
		webVal := "enabled"
		if u := strings.TrimSpace(opts.WebURL); u != "" {
			webVal = u
		}
		writeBannerKV(&b, bs, "web", webVal)
	}
	if exec := strings.TrimSpace(opts.Executor); exec != "" {
		writeBannerKV(&b, bs, "executor", exec)
	}

	b.WriteByte('\n')
	b.WriteString(bannerMetaIndent)
	b.WriteString(bs.dim("Press Ctrl+C to drain and stop gracefully."))
	b.WriteString("\n\n")
	return b.String()
}

// HubBanner renders the foreground startup header for `xtwin hub serve`.
func HubBanner(opts HubBannerOptions) string {
	bs := bannerStyler{color: opts.Color, trueColor: opts.TrueColor}
	verLine := formatBannerVersionLine(opts.Version)

	var b strings.Builder
	b.WriteString(renderBannerHeader(verLine, "Hub Console · Read-Only Fleet", bs))
	b.WriteByte('\n')

	listenVal := strings.TrimSpace(opts.ListenURL)
	if listenVal == "" {
		listenVal = bannerMetaDash
	}
	writeBannerKV(&b, bs, "listen", listenVal)

	if loginURL := strings.TrimSpace(opts.LoginURL); loginURL != "" {
		if opts.LoginTTLSeconds > 0 {
			loginURL = fmt.Sprintf("%s (valid %ds)", loginURL, opts.LoginTTLSeconds)
		}
		writeBannerKV(&b, bs, "login url", loginURL)
	}

	b.WriteByte('\n')
	b.WriteString(bannerMetaIndent)
	b.WriteString(bs.tipAccent("Tip:"))
	b.WriteByte(' ')
	b.WriteString(bs.italic("Run 'xtwin hub login-url' in another terminal for a fresh link. Press Ctrl+C to stop."))
	b.WriteString("\n\n")
	return b.String()
}

type emblemRow struct {
	glyphs string
	r      uint8
	g      uint8
	b      uint8
	ansi16 string
}

var twinXEmblemRows = [5]emblemRow{
	{glyphs: "██      ██", r: 224, g: 86, b: 253, ansi16: "35"},
	{glyphs: "  ██  ██  ", r: 168, g: 85, b: 247, ansi16: "35"},
	{glyphs: "    ██    ", r: 99, g: 102, b: 241, ansi16: "34"},
	{glyphs: "  ██  ██  ", r: 59, g: 130, b: 246, ansi16: "36"},
	{glyphs: "▒▒      ██", r: 6, g: 182, b: 212, ansi16: "36"},
}

func renderBannerHeader(verLine, subtitle string, bs bannerStyler) string {
	rightRows := [5]string{
		bs.bold(bannerWordmarkRow0),
		bs.bold(bannerWordmarkRow1),
		bs.bold(bannerWordmarkRow2),
		bs.dim(strings.TrimRight(verLine, " ")),
		bs.dim(strings.TrimRight(subtitle, " ")),
	}

	var b strings.Builder
	for i, row := range twinXEmblemRows {
		left := bs.paintEmblem(row)
		right := rightRows[i]
		b.WriteString(bannerLeftPad)
		b.WriteString(left)
		if right != "" {
			b.WriteString(bannerColumnGap)
			b.WriteString(right)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func formatBannerVersionLine(info version.Info) string {
	ver := strings.TrimSpace(info.Version)
	if ver == "" {
		ver = "dev"
	}
	platform := strings.TrimSpace(info.Platform)
	if platform == "" {
		return ver
	}
	return ver + " · " + platform
}

func selectWelcomeTip(idx int) string {
	n := len(welcomeTips)
	if n == 0 {
		return ""
	}
	if idx >= 0 {
		return welcomeTips[idx%n]
	}
	now := time.Now().UnixNano()
	if now < 0 {
		now = -now
	}
	return welcomeTips[int(uint64(now)%uint64(n))]
}

func writeBannerKV(b *strings.Builder, bs bannerStyler, key, val string) {
	paddedKey := padRight(key, 10)
	b.WriteString(bannerMetaIndent)
	b.WriteString(bs.dim(paddedKey))
	b.WriteString("  ")
	b.WriteString(val)
	b.WriteByte('\n')
}

type bannerStyler struct {
	color     bool
	trueColor bool
}

func (s bannerStyler) wrapCode(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + ansiReset
}

func (s bannerStyler) rgb(r, g, b uint8, ansi16Code, text string) string {
	if !s.color || text == "" {
		return text
	}
	if s.trueColor {
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm%s%s", r, g, b, text, ansiReset)
	}
	return s.wrapCode(ansi16Code, text)
}

func (s bannerStyler) paintEmblem(row emblemRow) string {
	return s.rgb(row.r, row.g, row.b, row.ansi16, row.glyphs)
}

func (s bannerStyler) bold(text string) string   { return s.wrapCode("1", text) }
func (s bannerStyler) dim(text string) string    { return s.wrapCode("2", text) }
func (s bannerStyler) italic(text string) string { return s.wrapCode("3", text) }
func (s bannerStyler) tipAccent(text string) string {
	return s.rgb(224, 86, 253, "35", text)
}
