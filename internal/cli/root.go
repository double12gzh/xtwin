// Package cli organizes XTwin's Cobra command tree and CLI presentation layer.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/cli/render"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/knowledge"
	"github.com/double12gzh/xtwin/internal/mcp"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/runtime"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/internal/web"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

// ExitError signals a non-zero exit code to main after structured JSON output has already been emitted.
type ExitError struct {
	Code    int
	Printed bool
	Err     error
}

// Error implements the error interface.
func (e *ExitError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap returns the underlying error.
func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type app struct {
	workspaceDir    string
	workspaceSource string
	configPath      string
	requestID       string
	logLevel        string
	serverURL       string
	format          string
	resolvedFormat  string
	detail          bool
	noColor         bool
}

type runtimeDeps struct {
	*runtime.Container
	cfg      *config.Config
	store    store.Repository
	host     *pluginhost.Host
	mcp      *mcp.Manager
	tools    sdk.ToolProvider
	kbVaults []knowledge.VaultProvider
}

func wrapRuntimeContainer(rt *runtime.Container) *runtimeDeps {
	if rt == nil {
		return nil
	}
	return &runtimeDeps{
		Container: rt,
		cfg:       rt.Config,
		store:     rt.Store,
		host:      rt.Host,
		mcp:       rt.MCP,
		tools:     rt.Tools,
		kbVaults:  rt.KBVaults,
	}
}

func (r *runtimeDeps) toolProvider() sdk.ToolProvider {
	if r == nil || r.Container == nil {
		return nil
	}
	return r.Container.ToolProvider()
}

func (r *runtimeDeps) newEngine() *kernel.Engine {
	if r == nil || r.Container == nil {
		return nil
	}
	return r.Container.NewEngine()
}

func (r *runtimeDeps) close() {
	if r == nil || r.Container == nil {
		return
	}
	_ = r.Container.Close()
}

// Run executes the root Cobra command and returns the process exit code.
func Run() int {
	ctx := context.Background()
	cmd := NewRootCmd()
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	failCtx := cmd.Context()
	if failCtx == nil {
		failCtx = ctx
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		if !exitErr.Printed && exitErr.Err != nil {
			_ = response.Fail(failCtx, exitErr.Err)
		}
		if exitErr.Code > 0 {
			return exitErr.Code
		}
		return 1
	}
	_ = response.Fail(failCtx, err)
	var ec *errcode.ErrCode
	if errors.As(err, &ec) {
		return ec.EffectiveExitCode()
	}
	return 1
}

// NewRootCmd constructs the complete XTwin Cobra command tree.
func NewRootCmd() *cobra.Command {
	a := &app{}
	root := &cobra.Command{
		Use:           "xtwin",
		Short:         "XTwin — lightweight, pluggable AI Twin & Digital Workforce Hub",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if strings.TrimSpace(a.requestID) != "" {
				ctx = logger.WithRequestID(ctx, a.requestID)
			} else {
				ctx, _ = logger.EnsureRequestID(ctx, "cli")
			}
			cmd.SetContext(ctx)
			cmd.Root().SetContext(ctx)

			isTTY := isWriterTTY(os.Stdout)
			formatExplicit := cmd.Flags().Changed("format")
			resolvedFormat, fmtErr := render.ResolveFormat(a.format, formatExplicit, os.Getenv("XTWIN_FORMAT"), isTTY)
			if fmtErr != nil {
				return fmtErr
			}
			a.resolvedFormat = resolvedFormat
			if resolvedFormat == render.FormatPretty {
				renderer := render.New(render.Options{
					CommandPath: cmd.CommandPath(),
					Detail:      a.detail,
					Color:       render.ShouldUseColor(a.noColor, isTTY),
				})
				ctx = response.WithRenderer(ctx, renderer)
				cmd.SetContext(ctx)
				cmd.Root().SetContext(ctx)
			}

			return a.resolveWorkspaceSelection(ctx, cmd)
		},
	}

	root.PersistentFlags().StringVarP(&a.workspaceDir, "workspace", "w", "", "Workspace directory containing config.yaml (or env XTWIN_WORKSPACE)")
	root.PersistentFlags().StringVarP(&a.configPath, "config", "c", "", "Explicit path to config.yaml")
	root.PersistentFlags().StringVar(&a.requestID, "request-id", "", "Trace X-Request-Id propagated across logs, hooks, and audit entries")
	root.PersistentFlags().StringVar(&a.logLevel, "log-level", "info", "Structured log level: debug|info|warn|error")
	root.PersistentFlags().StringVar(&a.serverURL, "server-url", "", "Forward supported control queries/actions to a remote XTwin Web API (http(s)://host:port)")
	root.PersistentFlags().StringVarP(&a.format, "format", "o", render.FormatAuto, "Output format: auto|pretty|json (auto uses pretty on TTY, json when piped; env XTWIN_FORMAT)")
	root.PersistentFlags().BoolVar(&a.detail, "detail", false, "Show expanded fields, paths, and metadata in pretty output")
	root.PersistentFlags().BoolVar(&a.noColor, "no-color", false, "Disable ANSI colors in pretty output (also honors NO_COLOR)")

	const (
		groupCore        = "core"
		groupWorkflow    = "workflow"
		groupExtensions  = "extensions"
		groupGovernance  = "governance"
		groupMaintenance = "maintenance"
	)
	root.AddGroup(
		&cobra.Group{ID: groupCore, Title: "Core Commands:"},
		&cobra.Group{ID: groupWorkflow, Title: "Workflow & Knowledge:"},
		&cobra.Group{ID: groupExtensions, Title: "Channels, Plugins & Tools:"},
		&cobra.Group{ID: groupGovernance, Title: "Governance & Diagnostics:"},
		&cobra.Group{ID: groupMaintenance, Title: "Storage & Recovery:"},
	)

	addGroupedCommands(root, groupCore,
		a.newInitCmd(),
		a.newOnboardCmd(),
		a.newDoctorCmd(),
		a.newChatCmd(),
		a.newServeCmd(),
		a.newWebCmd(),
		a.newHubCmd(),
		a.newServiceCmd(),
		a.newWorkspaceCmd(),
		a.newUpgradeCmd(),
	)
	addGroupedCommands(root, groupWorkflow,
		a.newTaskCmd(),
		a.newApprovalCmd(),
		a.newJobCmd(),
		a.newKBCmd(),
		a.newForgeCmd(),
		a.newSyncCmd(),
		a.newNodeCmd(),
	)
	addGroupedCommands(root, groupExtensions,
		a.newChannelCmd(),
		a.newPluginCmd(),
		a.newMCPCmd(),
		a.newSkillCmd(),
		a.newEnableCmd(),
		a.newDisableCmd(),
	)
	addGroupedCommands(root, groupGovernance,
		a.newGateCmd(),
		a.newAdmissionCmd(),
		a.newRouteCmd(),
		a.newSecurityCmd(),
		a.newAuditCmd(),
		a.newUsageCmd(),
		a.newWhyCmd(),
	)
	addGroupedCommands(root, groupMaintenance,
		a.newEffectCmd(),
		a.newDeferredCmd(),
		a.newStoreCmd(),
		a.newExportCmd(),
		a.newImportCmd(),
		a.newVersionCmd(),
	)

	a.configureRootHelp(root)
	a.installServerURLForwarder(root)
	return root
}

const (
	workspaceSourceFlag    = "flag"
	workspaceSourceConfig  = "config"
	workspaceSourceEnv     = "env"
	workspaceSourceDefault = "default_workspace"
	workspaceSourceCWD     = "cwd"
	workspaceSourceNone    = "none"
)

func (a *app) resolveWorkspaceSelection(ctx context.Context, cmd *cobra.Command) error {
	if wsRef := strings.TrimSpace(a.workspaceDir); wsRef != "" {
		a.workspaceSource = workspaceSourceFlag
		if strings.HasPrefix(wsRef, "@") {
			wsInfo, err := discovery.ResolveAlias(ctx, wsRef, discovery.Options{})
			if err != nil {
				return err
			}
			a.workspaceDir = wsInfo.RuntimeDir
		}
		return nil
	}
	if strings.TrimSpace(a.configPath) != "" {
		a.workspaceSource = workspaceSourceConfig
		return nil
	}
	if envWS := strings.TrimSpace(os.Getenv("XTWIN_WORKSPACE")); envWS != "" {
		a.workspaceSource = workspaceSourceEnv
		if strings.HasPrefix(envWS, "@") {
			wsInfo, err := discovery.ResolveAlias(ctx, envWS, discovery.Options{})
			if err != nil {
				return err
			}
			a.workspaceDir = wsInfo.RuntimeDir
		}
		return nil
	}
	if skipDefaultWorkspaceResolution(cmd) {
		return nil
	}
	home, _ := os.UserHomeDir()
	home = strings.TrimSpace(home)
	if home == "" {
		return nil
	}
	_, resolvedDir, _, err := discovery.ResolveDefaultWorkspace(ctx, discovery.Options{
		HomeDir:  home,
		ProbeWeb: false,
	})
	if err != nil {
		return err
	}
	if resolvedDir != "" {
		a.workspaceDir = resolvedDir
		a.workspaceSource = workspaceSourceDefault
	}
	return nil
}

func skipDefaultWorkspaceResolution(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	path := cmd.CommandPath()
	switch path {
	case "xtwin init",
		"xtwin onboard",
		"xtwin import",
		"xtwin version",
		"xtwin workspace use",
		"xtwin workspace current",
		"xtwin workspace list",
		"xtwin service ps",
		"xtwin upgrade":
		return true
	}
	return path == "xtwin hub" || strings.HasPrefix(path, "xtwin hub ")
}

func addGroupedCommands(parent *cobra.Command, groupID string, cmds ...*cobra.Command) {
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}
		cmd.GroupID = groupID
		parent.AddCommand(cmd)
	}
}

func isWriterTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

func (a *app) shouldShowBanner(cmd *cobra.Command, w io.Writer) bool {
	isTTY := isWriterTTY(w)
	formatExplicit := cmd != nil && cmd.Flags().Changed("format")
	return render.ShouldShowBanner(a.format, formatExplicit, os.Getenv("XTWIN_FORMAT"), isTTY)
}

func (a *app) startProgress(title string) *render.Progress {
	stderrIsTTY := isWriterTTY(os.Stderr)
	p := render.NewProgress(title, render.ProgressOptions{
		Writer:  os.Stderr,
		Enabled: render.ShouldShowProgress(a.resolvedFormat, stderrIsTTY),
		Color:   render.ShouldUseColor(a.noColor, stderrIsTTY),
	})
	p.Start()
	return p
}

func (a *app) loadRuntime(ctx context.Context) (*runtimeDeps, error) {
	return a.loadRuntimeWithConsole(ctx, false)
}

func (a *app) loadRuntimeForDaemon(ctx context.Context) (*runtimeDeps, error) {
	return a.loadRuntimeWithConsole(ctx, runtime.DaemonConsoleLogs())
}

func (a *app) loadRuntimeWithConsole(ctx context.Context, consoleLogs bool) (*runtimeDeps, error) {
	rt, err := runtime.Bootstrap(ctx, runtime.Options{
		WorkspaceDir: a.workspaceDir,
		ConfigPath:   a.configPath,
		LogLevel:     a.logLevel,
		ConsoleLogs:  consoleLogs,
	})
	if err != nil {
		return nil, err
	}
	return wrapRuntimeContainer(rt), nil
}

func openWorkspaceStore(ctx context.Context, cfg *config.Config) (store.Repository, error) {
	return runtime.OpenWorkspaceStore(ctx, cfg)
}

func mountConfiguredAdapters(cfg *config.Config, st store.Repository, host *pluginhost.Host) {
	runtime.MountConfiguredAdapters(cfg, st, host)
}

func resolveACPMountConfig(cfg *config.Config) (config.ACPExecutorConfig, bool) {
	return runtime.ResolveACPMountConfig(cfg)
}

func (a *app) newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print XTwin binary version and build metadata",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return response.OK(cmd.Context(), map[string]any{
				"binary":  "xtwin",
				"version": version.Get(),
			})
		},
	}
}

func (a *app) installServerURLForwarder(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	if cmd.RunE != nil {
		origRunE := cmd.RunE
		cmd.RunE = func(c *cobra.Command, args []string) error {
			if strings.TrimSpace(a.serverURL) != "" {
				return a.forwardCommandToServer(c, args)
			}
			return origRunE(c, args)
		}
	}
	for _, sub := range cmd.Commands() {
		a.installServerURLForwarder(sub)
	}
}

func (a *app) forwardCommandToServer(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	path := cmd.CommandPath()
	switch path {
	case "xtwin doctor":
		payload, err := a.forwardWebAPI(ctx, http.MethodGet, "/api/doctor", nil, nil)
		if err != nil {
			return err
		}
		if writeErr := response.JSON(ctx, payload); writeErr != nil {
			return writeErr
		}
		if codeNum, ok := jsonNumberInt(payload["exit_code"]); ok && codeNum != 0 {
			return &ExitError{Code: codeNum, Printed: true, Err: errcode.ErrDoctorFailed}
		}
		return nil

	case "xtwin gate status":
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/gate", nil, nil)

	case "xtwin gate set":
		mode := strings.ToUpper(strings.TrimSpace(args[0]))
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/gate", nil, map[string]any{"mode": mode})

	case "xtwin gate pause":
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/gate", nil, map[string]any{"paused": true})

	case "xtwin gate resume":
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/gate", nil, map[string]any{"paused": false})

	case "xtwin approval list":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/approvals", q, nil)

	case "xtwin approval approve", "xtwin approval defer", "xtwin approval reject":
		verb := strings.TrimPrefix(path, "xtwin approval ")
		fp, _ := cmd.Flags().GetString(expectedFingerprintFlag)
		body := map[string]any{"action": verb}
		if strings.TrimSpace(fp) != "" {
			body[expectedFingerprintMeta] = strings.TrimSpace(fp)
		}
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/approvals/"+url.PathEscape(args[0])+"/decide", nil, body)

	case "xtwin approval decide":
		action, _ := cmd.Flags().GetString("action")
		fp, _ := cmd.Flags().GetString(expectedFingerprintFlag)
		editReply, _ := cmd.Flags().GetString("edit-reply")
		selectedOpt, _ := cmd.Flags().GetString("selected-option")
		body := map[string]any{
			"action":                strings.TrimSpace(action),
			expectedFingerprintMeta: strings.TrimSpace(fp),
			"edited_draft_reply":    editReply,
			"selected_option":       strings.TrimSpace(selectedOpt),
		}
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/approvals/"+url.PathEscape(args[0])+"/decide", nil, body)

	case "xtwin audit list":
		q := url.Values{}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/audit", q, nil)

	case "xtwin job list":
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/jobs", nil, nil)

	case "xtwin job run":
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/jobs/"+url.PathEscape(args[0])+"/run", nil, map[string]any{"dry_run": dryRun})

	case "xtwin effect list":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/effects", q, nil)

	case "xtwin effect reconcile":
		toVal, _ := cmd.Flags().GetString("to")
		evidence, _ := cmd.Flags().GetString("evidence")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/effects/"+url.PathEscape(args[0])+"/reconcile", nil, map[string]any{
			"to":       strings.TrimSpace(toVal),
			"evidence": strings.TrimSpace(evidence),
		})

	case "xtwin deferred list":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/deferred", q, nil)

	case "xtwin deferred replay":
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/deferred/replay", nil, map[string]any{"dry_run": dryRun})

	case "xtwin why":
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/why/"+url.PathEscape(strings.TrimSpace(args[0])), nil, nil)

	case "xtwin usage summary":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("month"); strings.TrimSpace(v) != "" {
			q.Set("month", strings.TrimSpace(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/usage", q, nil)

	case "xtwin chat":
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/chat", nil, map[string]any{"text": args[0]})

	case "xtwin kb sync":
		vaultID, _ := cmd.Flags().GetString("vault")
		rebuild, _ := cmd.Flags().GetBool("rebuild")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/kb/sync", nil, map[string]any{
			"vault_id": strings.TrimSpace(vaultID),
			"rebuild":  rebuild,
		})

	case "xtwin kb search":
		vaultID, _ := cmd.Flags().GetString("vault")
		topK, _ := cmd.Flags().GetInt("top-k")
		includeDrafts, _ := cmd.Flags().GetBool("include-drafts")
		tags, _ := cmd.Flags().GetStringSlice("tags")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/kb/search", nil, map[string]any{
			"query":          strings.Join(args, " "),
			"vault_id":       strings.TrimSpace(vaultID),
			"top_k":          topK,
			"tags":           tags,
			"include_drafts": includeDrafts,
		})

	case "xtwin kb lint":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("vault"); strings.TrimSpace(v) != "" {
			q.Set("vault_id", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("stale-days"); err == nil && v > 0 {
			q.Set("stale_days", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/kb/lint", q, nil)

	case "xtwin kb drafts":
		q := url.Values{}
		if v, _ := cmd.Flags().GetString("vault"); strings.TrimSpace(v) != "" {
			q.Set("vault_id", strings.TrimSpace(v))
		}
		if v, _ := cmd.Flags().GetString("status"); strings.TrimSpace(v) != "" {
			q.Set("status", strings.TrimSpace(v))
		}
		if v, err := cmd.Flags().GetInt("limit"); err == nil && v > 0 {
			q.Set("limit", strconv.Itoa(v))
		}
		return a.forwardAndEmitJSON(ctx, http.MethodGet, "/api/v1/kb/drafts", q, nil)

	case "xtwin admission test":
		ch, _ := cmd.Flags().GetString("channel")
		actor, _ := cmd.Flags().GetString("actor")
		return a.forwardAndEmitJSON(ctx, http.MethodPost, "/api/v1/route/dry-run", nil, map[string]any{
			"channel":  strings.TrimSpace(ch),
			"actor_id": strings.TrimSpace(actor),
			"text":     args[0],
		})

	default:
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("command %q does not support --server-url remote forwarding", path))
	}
}

func (a *app) forwardAndEmitJSON(ctx context.Context, method, apiPath string, query url.Values, body any) error {
	payload, err := a.forwardWebAPI(ctx, method, apiPath, query, body)
	if err != nil {
		return err
	}
	return response.JSON(ctx, payload)
}

func (a *app) forwardWebAPI(ctx context.Context, method, apiPath string, query url.Values, body any) (map[string]any, error) {
	base, err := parseServerBaseURL(a.serverURL)
	if err != nil {
		return nil, err
	}
	target := *base
	target.Path = strings.TrimRight(base.Path, "/") + apiPath
	if len(query) > 0 {
		target.RawQuery = query.Encode()
	}

	var reqReader io.Reader
	if body != nil {
		rawBody, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			return nil, errcode.ErrInternal.Wrap(marshalErr)
		}
		reqReader = bytes.NewReader(rawBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, target.String(), reqReader)
	if err != nil {
		return nil, errcode.ErrParamInvalid.Wrap(err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}
	if tok := a.resolveServerAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("remote server request failed: %s", logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawResp))
	dec.UseNumber()
	if decErr := dec.Decode(&payload); decErr != nil || payload == nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("remote server returned HTTP %d", resp.StatusCode))
		}
		return nil, errcode.ErrInternal.WithMsg("invalid JSON response from remote server")
	}

	okVal, hasOK := payload["ok"].(bool)
	if resp.StatusCode >= http.StatusBadRequest || (hasOK && !okVal && apiPath != "/api/doctor") {
		return nil, parseRemoteWebError(resp.StatusCode, payload)
	}
	return payload, nil
}

func (a *app) resolveServerAuthToken() string {
	if tok := strings.TrimSpace(os.Getenv(config.DefaultWebAuthTokenEnv)); tok != "" {
		return tok
	}
	if cfg, err := config.Load(a.workspaceDir, a.configPath); err == nil && cfg != nil {
		return strings.TrimSpace(web.ReadWorkspaceAuthToken(cfg))
	}
	return ""
}

func parseServerBaseURL(raw string) (*url.URL, error) {
	const (
		schemeHTTP  = "http"
		schemeHTTPS = "https"
	)
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) || strings.TrimSpace(u.Host) == "" {
		return nil, errcode.ErrParamInvalid.WithMsg("invalid --server-url (expected http(s)://host[:port])")
	}
	return u, nil
}

func parseRemoteWebError(status int, payload map[string]any) error {
	code := errcode.ErrExecutorFailed.Code
	if c, ok := jsonNumberInt(payload["code"]); ok && c > 0 {
		code = c
	} else if status == http.StatusUnauthorized || status == http.StatusForbidden {
		code = errcode.ErrUnauthorized.Code
	} else if status == http.StatusBadRequest {
		code = errcode.ErrParamInvalid.Code
	}
	cat, _ := payload["category"].(string)
	msg, _ := payload["error"].(string)
	if msg == "" {
		msg, _ = payload["msg"].(string)
	}
	if msg == "" {
		msg = fmt.Sprintf("remote server error (HTTP %d)", status)
	}
	hint, _ := payload["action_hint"].(string)
	return &errcode.ErrCode{
		Code:       code,
		Category:   cat,
		Msg:        logger.RedactSecrets(msg),
		ActionHint: logger.RedactSecrets(hint),
		ExitCode:   1,
	}
}

func jsonNumberInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.Atoi(n.String())
		return i, err == nil
	case float64:
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}
