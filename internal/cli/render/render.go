// Package render provides human-readable terminal formatting for XTwin CLI outputs.
package render

import (
	"encoding/json"
	"io"
	"os"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	// FormatAuto automatically chooses pretty output for TTYs and JSON otherwise.
	FormatAuto = "auto"
	// FormatPretty forces human-readable terminal tables and summaries.
	FormatPretty = "pretty"
	// FormatJSON forces canonical JSON output.
	FormatJSON = "json"
)

// Options configures a PrettyRenderer instance.
type Options struct {
	CommandPath string
	Detail      bool
	Color       bool
}

// PrettyRenderer formats CLI payloads into human-readable terminal output.
type PrettyRenderer struct {
	opts  Options
	style styler
}

// New constructs a PrettyRenderer configured by opts.
func New(opts Options) *PrettyRenderer {
	return &PrettyRenderer{
		opts:  opts,
		style: styler{color: opts.Color},
	}
}

// ResolveFormat resolves the effective output format ("pretty" or "json") from flags,
// environment variables, and stdout TTY detection.
func ResolveFormat(flagVal string, flagExplicit bool, envVal string, isTTY bool) (string, error) {
	raw := strings.TrimSpace(strings.ToLower(envVal))
	if flagExplicit {
		raw = strings.TrimSpace(strings.ToLower(flagVal))
	} else if raw == "" {
		raw = strings.TrimSpace(strings.ToLower(flagVal))
	}
	if raw == "" {
		raw = FormatAuto
	}

	switch raw {
	case FormatPretty, FormatJSON:
		return raw, nil
	case FormatAuto:
		if isTTY {
			return FormatPretty, nil
		}
		return FormatJSON, nil
	default:
		return "", errcode.ErrParamInvalid.
			WithMsg("invalid --format value: " + raw + " (want auto, pretty, or json)").
			WithHint("pass --format auto|pretty|json (or -o json)")
	}
}

// ShouldUseColor decides whether ANSI color escapes should be emitted.
func ShouldUseColor(noColorFlag, isTTY bool) bool {
	if noColorFlag || !isTTY {
		return false
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb") {
		return false
	}
	return true
}

// RenderOK renders a canonical response.OK map in pretty format.
func (r *PrettyRenderer) RenderOK(w io.Writer, payload map[string]any) error {
	obj, ok := normalizeObject(payload)
	if !ok {
		return writeIndentedJSONFallback(w, payload)
	}
	return r.renderObject(w, obj)
}

// RenderJSON renders an arbitrary response.JSON payload in pretty format.
func (r *PrettyRenderer) RenderJSON(w io.Writer, payload any) error {
	obj, ok := normalizeObject(payload)
	if !ok {
		return writeIndentedJSONFallback(w, payload)
	}
	return r.renderObject(w, obj)
}

// RenderFail renders a canonical error response in pretty format.
func (r *PrettyRenderer) RenderFail(w io.Writer, payload map[string]any) error {
	obj, ok := normalizeObject(payload)
	if !ok {
		return writeIndentedJSONFallback(w, payload)
	}
	out := renderFailObject(obj, r.opts.Detail, r.style)
	_, err := io.WriteString(w, out)
	return err
}

func (r *PrettyRenderer) renderObject(w io.Writer, obj map[string]any) error {
	var out string
	switch r.opts.CommandPath {
	case "xtwin version":
		out = renderVersion(obj, r.opts.Detail, r.style)
	case "xtwin doctor":
		out = renderDoctor(obj, r.opts.Detail, r.style)
	case "xtwin service ps":
		out = renderServicePS(obj, r.opts.Detail, r.style)
	case "xtwin service status":
		out = renderServiceStatus(obj, r.opts.Detail, r.style)
	case "xtwin workspace list":
		out = renderWorkspaceList(obj, r.opts.Detail, r.style)
	case "xtwin approval list":
		out = renderApprovalList(obj, r.opts.Detail, r.style)
	case "xtwin task list":
		out = renderTaskList(obj, r.opts.Detail, r.style)
	case "xtwin audit list":
		out = renderAuditList(obj, r.opts.Detail, r.style)
	case "xtwin usage summary":
		out = renderUsageSummary(obj, r.opts.Detail, r.style)
	case "xtwin why":
		out = renderWhyTrace(obj, r.opts.Detail, r.style)
	case "xtwin security scan":
		out = renderSecurityScan(obj, r.opts.Detail, r.style)
	case "xtwin kb search":
		out = renderKBSearch(obj, r.opts.Detail, r.style)
	case "xtwin kb lint":
		out = renderKBLint(obj, r.opts.Detail, r.style)
	case "xtwin effect list":
		out = renderEffectList(obj, r.opts.Detail, r.style)
	case "xtwin deferred list":
		out = renderDeferredList(obj, r.opts.Detail, r.style)
	case "xtwin job list":
		out = renderJobList(obj, r.opts.Detail, r.style)
	case "xtwin job scheduled":
		out = renderJobScheduled(obj, r.opts.Detail, r.style)
	case "xtwin skill list":
		out = renderSkillList(obj, r.opts.Detail, r.style)
	case "xtwin skill status":
		out = renderSkillStatus(obj, r.opts.Detail, r.style)
	case "xtwin channel list":
		out = renderChannelList(obj, r.opts.Detail, r.style)
	case "xtwin plugin list":
		out = renderPluginList(obj, r.opts.Detail, r.style)
	case "xtwin mcp list":
		out = renderMCPList(obj, r.opts.Detail, r.style)
	case "xtwin route eval":
		out = renderRouteEval(obj, r.opts.Detail, r.style)
	case "xtwin web login-url", "xtwin hub login-url":
		out = renderLoginURL(obj, r.opts.CommandPath, r.opts.Detail, r.style)
	default:
		if hasExplicitFailError(obj) {
			out = renderFailObject(obj, r.opts.Detail, r.style)
		} else {
			out = renderGenericObject(obj, r.opts.CommandPath, r.opts.Detail, r.style)
		}
	}
	_, err := io.WriteString(w, out)
	return err
}

func hasExplicitFailError(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	okVal, hasOK := obj["ok"].(bool)
	return hasOK && !okVal && strVal(obj, "error") != ""
}

func writeIndentedJSONFallback(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
