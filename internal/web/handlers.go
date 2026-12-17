package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/doctor"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
	"github.com/double12gzh/xtwin/pkg/version"
)

type agentView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	RoutePrefix string `json:"route_prefix"`
	RouteLabel  string `json:"route_label"`
	IsDefault   bool   `json:"is_default"`
}

type pluginOverviewView struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Transport   string `json:"transport"`
	Version     string `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
}

type mcpOverviewView struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.currentConfig()
	host := s.currentHost()
	gate, _ := s.opts.Store.GetGateState(ctx)
	pending, _ := s.opts.Store.ListApprovals(ctx, store.ApprovalPending, 100)

	agents := make([]agentView, 0, len(cfg.Agents))
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		a := cfg.Agents[name]
		agents = append(agents, agentView{
			Name:        name,
			Description: a.Description,
			RoutePrefix: a.RoutePrefix,
			RouteLabel:  a.RouteLabel,
			IsDefault:   name == cfg.Roles.Default,
		})
	}

	channels := make([]string, 0, 3)
	executors := make([]string, 0, 6)
	plugins := make([]pluginOverviewView, 0)
	pluginCount := 0
	if host != nil {
		list := host.List()
		pluginCount = len(list)
		seenExec := make(map[string]struct{}, len(list))
		for _, p := range list {
			plugins = append(plugins, pluginOverviewView{
				Name:        p.Name,
				Kind:        string(p.Kind),
				Transport:   string(p.Transport),
				Version:     p.Version,
				Description: p.Description,
			})
			if p.Kind == sdk.PluginKindExecutor {
				if _, ok := seenExec[p.Name]; !ok {
					seenExec[p.Name] = struct{}{}
					executors = append(executors, p.Name)
				}
			}
		}
		sort.Slice(plugins, func(i, j int) bool {
			if plugins[i].Name != plugins[j].Name {
				return plugins[i].Name < plugins[j].Name
			}
			return plugins[i].Kind < plugins[j].Kind
		})
		sort.Strings(executors)
		for _, ch := range host.Channels() {
			channels = append(channels, ch.Name())
		}
	}

	mcpServers := make([]mcpOverviewView, 0, len(cfg.MCPServers))
	for _, srv := range cfg.MCPServers {
		mcpServers = append(mcpServers, mcpOverviewView{
			Name:      srv.Name,
			Transport: srv.Transport,
		})
	}
	sort.Slice(mcpServers, func(i, j int) bool {
		return mcpServers[i].Name < mcpServers[j].Name
	})

	activeExec := cfg.Executor.Type
	if strings.TrimSpace(gate.ExecutorType) != "" {
		activeExec = gate.ExecutorType
	}
	agentsDir := ""
	if cfg.WorkspaceRoot != "" {
		cand := filepath.Join(cfg.WorkspaceRoot, "agents")
		if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
			agentsDir = cand
		}
	}

	p50MS, p95MS := s.snapshotHTTPLatencyQuantiles()
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"workspace":                    cfg.Workspace.Name,
		"preset":                       cfg.Preset,
		"display_name":                 cfg.Identity.DisplayName,
		"executor_type":                activeExec,
		"executor_model":               cfg.Executor.Model,
		"available_executors":          executors,
		"gate":                         gate,
		"agents":                       agents,
		"channels":                     channels,
		"plugins":                      plugins,
		"mcp_servers":                  mcpServers,
		"plugin_count":                 pluginCount,
		"mcp_count":                    len(cfg.MCPServers),
		"pending_approvals":            len(pending),
		"plugins_dir":                  cfg.Workspace.PluginsDir,
		"agents_dir":                   agentsDir,
		"workspace_root":               cfg.WorkspaceRoot,
		"budget_limit_usd":             cfg.Budget.MonthlyLimitUSD,
		"store_backend":                s.opts.Store.BackendName(),
		"realtime_events":              s.eventsHub != nil,
		"http_request_duration_p50_ms": p50MS,
		"http_request_duration_p95_ms": p95MS,
		"drain":                        s.currentDrainStatus(),
		"version":                      version.Get(),
	})
}

func (s *Server) currentDrainStatus() execrt.DrainStatus {
	if s.opts.Dispatcher == nil {
		return execrt.DrainStatus{}
	}
	return s.opts.Dispatcher.DrainStatus()
}

func (s *Server) handleRuntimeDrainGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.currentConfig()
	configuredTimeout := ""
	if cfg != nil {
		configuredTimeout = cfg.Serve.DrainTimeoutDuration().String()
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"dispatcher_attached":      s.opts.Dispatcher != nil,
		"drain":                    s.currentDrainStatus(),
		"configured_drain_timeout": configuredTimeout,
	})
}

func (s *Server) handleRuntimeDrainPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.Dispatcher == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("ingress dispatcher is not initialized"))
		return
	}
	var req struct {
		Draining       *bool  `json:"draining"`
		Reason         string `json:"reason"`
		DrainTimeout   string `json:"drain_timeout"`
		ExitOnComplete *bool  `json:"exit_on_complete"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}

	actor := s.principalFromRequest(r)
	draining := true
	if req.Draining != nil {
		draining = *req.Draining
	}
	if !draining {
		cur := s.opts.Dispatcher.DrainStatus()
		if cur.QueuesClosed {
			writeFail(ctx, w, http.StatusConflict, errcode.ErrGateBlocked.WithMsg("cannot resume from terminal shutdown drain"))
			return
		}
		s.opts.Dispatcher.SetDraining(false)
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     actor,
			Action:    "runtime.drain_cancel",
			Target:    "serve",
			Status:    "ok",
			Summary:   "cancelled maintenance drain mode via web console",
		})
		writeJSON(ctx, w, http.StatusOK, map[string]any{
			"status": "active",
			"drain":  s.opts.Dispatcher.DrainStatus(),
		})
		return
	}

	cfg := s.currentConfig()
	timeout := config.DefaultServeDrainTimeout
	if cfg != nil {
		timeout = cfg.Serve.DrainTimeoutDuration()
	}
	if rawTimeout := strings.TrimSpace(req.DrainTimeout); rawTimeout != "" {
		d, err := time.ParseDuration(rawTimeout)
		if err != nil || d <= 0 {
			writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg("drain_timeout must be a positive duration"))
			return
		}
		timeout = d
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "web:" + actor
	}
	exitOnComplete := true
	if req.ExitOnComplete != nil {
		exitOnComplete = *req.ExitOnComplete
	}

	s.opts.Dispatcher.EnterMaintenance(reason, time.Now().UTC().Add(timeout))
	st := s.opts.Dispatcher.DrainStatus()
	_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     actor,
		Action:    "runtime.drain",
		Target:    "serve",
		Status:    "ok",
		Summary:   fmt.Sprintf("reason=%s drain_timeout=%s exit_on_complete=%v in_flight=%d", logger.RedactSecrets(reason), timeout, exitOnComplete, st.InFlight),
	})
	if s.opts.OnDrainTrigger != nil && exitOnComplete {
		s.opts.OnDrainTrigger(DrainTriggerRequest{
			Reason:         reason,
			DrainTimeout:   timeout,
			ExitOnComplete: exitOnComplete,
			Actor:          actor,
		})
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status":                   "draining",
		"drain":                    st,
		"configured_drain_timeout": timeout.String(),
		"exit_on_complete":         exitOnComplete,
	})
}

type reloadActorContextKey struct{}

// WithReloadActor attaches the caller principal/actor identifier to ctx for runtime reload auditing.
func WithReloadActor(ctx context.Context, actor string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, reloadActorContextKey{}, trimmed)
}

// ReloadActorFromContext extracts the reload actor attached via WithReloadActor, or "" when unset.
func ReloadActorFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(reloadActorContextKey{}).(string)
	return strings.TrimSpace(v)
}

func (s *Server) handleRuntimeReloadPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.opts.OnReload == nil {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrConfigInvalid.WithMsg("runtime reload handler is not initialized"))
		return
	}
	actor := s.principalFromRequest(r)
	res, err := s.opts.OnReload(WithReloadActor(ctx, actor))
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status": "reloaded",
		"reload": res,
	})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	summary := doctor.RunWithTools(ctx, s.currentConfig(), s.opts.Store, s.currentHost(), s.opts.Tools)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = response.WriteJSON(ctx, w, summary)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Text   string `json:"text"`
		Stream bool   `json:"stream,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamMissing.WithMsg("text is required"))
		return
	}
	actor := s.principalFromRequest(r)
	if s.opts.Dispatcher != nil && s.opts.Dispatcher.IsDraining() {
		lane := execrt.ClassifyEventLane(s.opts.Engine.Router(), sdk.Event{
			Channel: "web",
			ActorID: actor,
			Kind:    "message",
			Text:    req.Text,
		})
		if lane == execrt.LaneWork {
			writeFail(ctx, w, httpStatusForError(errcode.ErrGateBlocked), errcode.ErrGateBlocked.WithMsg(s.opts.Dispatcher.MaintenanceMessage()))
			return
		}
	}
	if s.isTrustedControlPlane(actor) {
		ctx = kernel.WithTrustedControlPlane(ctx)
	}

	reqID := logger.RequestIDFromContext(ctx)
	ev := sdk.Event{
		ID:        logger.NewRequestID("webmsg"),
		RequestID: reqID,
		Channel:   "web",
		ActorID:   actor,
		Kind:      "message",
		Text:      req.Text,
		Timestamp: time.Now().UTC(),
	}

	wantsSSE := req.Stream || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	if !wantsSSE {
		if s.eventsHub != nil {
			ctx = sdk.WithProgressFunc(ctx, func(status string) {
				s.eventsHub.broadcastProgress(reqID, actor, status)
			})
		}
		res, err := s.opts.Engine.HandleEvent(ctx, ev)
		if err != nil {
			writeFail(ctx, w, httpStatusForError(err), err)
			return
		}
		if res.Attention == nil && res.Dispatch != nil && res.Dispatch.Attention != nil {
			res.Attention = res.Dispatch.Attention.Normalize()
		}
		writeJSON(ctx, w, http.StatusOK, map[string]any{"result": res})
		return
	}

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	_ = rc.Flush()

	var sseMu sync.Mutex
	writeSSEFrame := func(eventName string, payload any) {
		raw, mErr := json.Marshal(payload)
		if mErr != nil {
			return
		}
		sseMu.Lock()
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, raw)
		_ = rc.Flush()
		sseMu.Unlock()
	}

	ctx = sdk.WithProgressFunc(ctx, func(status string) {
		trimmed := strings.TrimSpace(status)
		if trimmed == "" {
			return
		}
		if s.eventsHub != nil {
			s.eventsHub.broadcastProgress(reqID, actor, trimmed)
		}
		writeSSEFrame("progress", ChatProgressEvent{
			RequestID: reqID,
			Actor:     actor,
			Status:    trimmed,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		})
	})

	res, err := s.opts.Engine.HandleEvent(ctx, ev)
	if err != nil {
		writeSSEFrame("error", buildChatErrorPayload(reqID, err))
		return
	}
	if res.Attention == nil && res.Dispatch != nil && res.Dispatch.Attention != nil {
		res.Attention = res.Dispatch.Attention.Normalize()
	}
	writeSSEFrame("result", map[string]any{
		"ok":         true,
		"code":       errcode.OK.Code,
		"request_id": reqID,
		"result":     res,
	})
}

func buildChatErrorPayload(requestID string, err error) map[string]any {
	code := errcode.ErrInternal.Code
	category := errcode.ErrInternal.Category
	msg := errcode.ErrInternal.Msg
	hint := ""
	if err != nil {
		msg = logger.RedactSecrets(err.Error())
		var ec *errcode.ErrCode
		if errors.As(err, &ec) && ec != nil {
			code = ec.Code
			if ec.Category != "" {
				category = ec.Category
			}
			if ec.Msg != "" {
				msg = logger.RedactSecrets(ec.Msg)
			}
			hint = ec.ActionHint
		}
	}
	out := map[string]any{
		"ok":         false,
		"code":       code,
		"category":   category,
		"error":      msg,
		"request_id": requestID,
	}
	if hint != "" {
		out["action_hint"] = hint
	}
	return out
}

func (s *Server) handleGateGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gs, err := s.opts.Store.GetGateState(ctx)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"gate": gs})
}

func (s *Server) handleGateSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Mode         string `json:"mode"`
		Paused       *bool  `json:"paused"`
		ExecutorType string `json:"executor_type"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	actor := s.principalFromRequest(r)
	var (
		gs  store.GateState
		err error
	)
	if mode := strings.ToUpper(strings.TrimSpace(req.Mode)); mode != "" {
		switch mode {
		case config.GateAuto, config.GateAutoLowRisk, config.GateAllManual:
		default:
			writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported gate mode %q", req.Mode)))
			return
		}
		gs, err = s.opts.Store.SetGateMode(ctx, mode, actor)
		if err != nil {
			writeFail(ctx, w, http.StatusInternalServerError, err)
			return
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			Actor:   actor,
			Action:  "gate.set_mode",
			Target:  mode,
			Status:  "ok",
			Summary: "updated via web console",
		})
	}
	if execType := strings.ToLower(strings.TrimSpace(req.ExecutorType)); execType != "" {
		if host := s.currentHost(); host != nil {
			if _, ok := host.ResolveExecutor(execType); !ok {
				writeFail(ctx, w, http.StatusBadRequest, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("executor %q is not registered", execType)))
				return
			}
		}
		gs, err = s.opts.Store.SetExecutorType(ctx, execType, actor)
		if err != nil {
			writeFail(ctx, w, http.StatusInternalServerError, err)
			return
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			Actor:   actor,
			Action:  "gate.set_executor",
			Target:  execType,
			Status:  "ok",
			Summary: "switched executor via web console",
		})
	}
	if req.Paused != nil {
		gs, err = s.opts.Store.SetPaused(ctx, *req.Paused, actor)
		if err != nil {
			writeFail(ctx, w, http.StatusInternalServerError, err)
			return
		}
		act := "gate.resume"
		if *req.Paused {
			act = "gate.pause"
		}
		_ = s.opts.Store.RecordAudit(ctx, store.AuditEntry{
			Actor:   actor,
			Action:  act,
			Target:  "workspace",
			Status:  "ok",
			Summary: "toggled via web console",
		})
	}
	if gs.Mode == "" {
		gs, _ = s.opts.Store.GetGateState(ctx)
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"gate": gs})
}

func (s *Server) handleApprovalsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	items, err := s.opts.Store.ListApprovals(ctx, status, limit)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []store.Approval{}
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count":     len(items),
		"limit":     limit,
		"truncated": len(items) == limit,
		"items":     items,
	})
}

func (s *Server) handleApprovalDecide(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	approvalID := strings.TrimSpace(r.PathValue("id"))
	var req struct {
		Action              string `json:"action"`
		ExpectedFingerprint string `json:"expected_fingerprint"`
		EditedDraftReply    string `json:"edited_draft_reply"`
		SelectedOption      string `json:"selected_option"`
		AllowSimilar        bool   `json:"allow_similar,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeFail(ctx, w, http.StatusBadRequest, err)
		return
	}
	action := strings.TrimSpace(req.Action)
	if req.AllowSimilar {
		switch strings.ToLower(action) {
		case "", sdk.ApprovalActionApprove, "approve_task", sdk.ApprovalActionApproveSimilar:
			action = sdk.ApprovalActionApproveSimilar
		default:
			writeFail(ctx, w, httpStatusForError(errcode.ErrSecurityHighRisk),
				errcode.ErrSecurityHighRisk.WithMsg("allow_similar is only permitted for eligible approve actions"))
			return
		}
	}
	actor := s.principalFromRequest(r)
	var meta map[string]string
	if fp := strings.TrimSpace(req.ExpectedFingerprint); fp != "" {
		meta = map[string]string{"expected_fingerprint": fp}
	}
	if s.isTrustedControlPlane(actor) {
		if meta == nil {
			meta = make(map[string]string, 1)
		}
		meta[guard.MetaTrustedControlPlane] = "true"
		ctx = kernel.WithTrustedControlPlane(ctx)
	}
	outcome, err := s.opts.Engine.HandleAction(ctx, sdk.ActionEvent{
		ApprovalID:       approvalID,
		Action:           action,
		ActorID:          actor,
		Channel:          "web",
		EditedDraftReply: req.EditedDraftReply,
		SelectedOption:   strings.TrimSpace(req.SelectedOption),
		Metadata:         meta,
	})
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{"outcome": outcome})
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	cfg := s.currentConfig()
	sum, err := s.opts.Store.MonthlyUsageSummary(ctx, month, cfg.Budget.MonthlyLimitUSD, cfg.Budget.WarnPercent)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"hard_stop": cfg.Budget.HardStop,
		"summary":   sum,
	})
}

func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	limit := parseLimit(q.Get("limit"), 50, 200)
	offset := parseOffset(q.Get("offset"))
	filter := store.AuditFilter{
		RequestID: strings.TrimSpace(q.Get("request_id")),
		Target:    strings.TrimSpace(q.Get("target")),
		Actor:     strings.TrimSpace(q.Get("actor")),
		Action:    strings.TrimSpace(q.Get("action")),
		Status:    strings.TrimSpace(q.Get("status")),
		Query:     strings.TrimSpace(q.Get("q")),
		Limit:     limit,
		Offset:    offset,
	}
	items, err := s.opts.Store.QueryAudits(ctx, filter)
	if err != nil {
		writeFail(ctx, w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []store.AuditEntry{}
	}
	total := offset + len(items)
	if counter, ok := s.opts.Store.(store.AuditCounter); ok {
		cnt, cntErr := counter.CountAudits(ctx, filter)
		if cntErr != nil {
			writeFail(ctx, w, http.StatusInternalServerError, cntErr)
			return
		}
		total = cnt
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count":    len(items),
		"total":    total,
		"limit":    limit,
		"offset":   offset,
		"has_more": offset+len(items) < total,
		"items":    items,
	})
}

func (s *Server) handleTasksList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	var (
		items []store.Task
		err   error
	)
	if status != "" {
		items, err = s.opts.Store.ListTasksByStatus(ctx, status, limit)
	} else {
		items, err = s.opts.Store.ListTasks(ctx, limit)
	}
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	if items == nil {
		items = []store.Task{}
	}
	outStatus := status
	if outStatus == "" {
		outStatus = store.EffectFilterAll
	}
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"status":    outStatus,
		"count":     len(items),
		"limit":     limit,
		"truncated": len(items) == limit,
		"items":     items,
	})
}

type attentionItem struct {
	ID        string               `json:"id"`
	Category  string               `json:"category"`
	Priority  int                  `json:"priority"`
	Status    string               `json:"status"`
	Title     string               `json:"title"`
	AgentName string               `json:"agent_name,omitempty"`
	Channel   string               `json:"channel,omitempty"`
	WhyRef    string               `json:"why_ref,omitempty"`
	CreatedAt string               `json:"created_at,omitempty"`
	Attention *sdk.Attention       `json:"attention,omitempty"`
	Approval  *store.Approval      `json:"approval,omitempty"`
	Effect    *store.Effect        `json:"effect,omitempty"`
	Deferred  *store.DeferredEvent `json:"deferred,omitempty"`
	Task      *store.Task          `json:"task,omitempty"`
}

func (s *Server) handleAttentionList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)

	uncertainAprs, err := s.opts.Store.ListApprovals(ctx, store.ApprovalUncertain, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	pendingAprs, err := s.opts.Store.ListApprovals(ctx, store.ApprovalPending, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	effects, err := s.opts.Store.ListEffects(ctx, store.EffectFilterUncertain, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	deadDeferred, err := s.opts.Store.ListDeadLetterDeferredEvents(ctx, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	pendingDeferred, err := s.opts.Store.ListPendingDeferredEvents(ctx, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	tasks, err := s.opts.Store.ListTasks(ctx, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}
	failedActions, err := s.opts.Store.ListScheduledActions(ctx, store.ScheduledActionStatusFailed, limit)
	if err != nil {
		writeFail(ctx, w, httpStatusForError(err), err)
		return
	}

	items := make([]attentionItem, 0, len(uncertainAprs)+len(pendingAprs)+len(effects)+len(deadDeferred)+len(pendingDeferred))
	appendApproval := func(apr store.Approval) {
		confirmURL := ""
		if s.opts.Engine != nil {
			confirmURL = s.opts.Engine.MintActionConfirmURL(apr)
		}
		aprCopy := apr
		items = append(items, attentionItem{
			ID:        apr.ID,
			Category:  "approval",
			Priority:  1,
			Status:    apr.Status,
			Title:     apr.Subject,
			AgentName: apr.TargetAgent,
			Channel:   apr.Channel,
			WhyRef:    apr.ID,
			CreatedAt: apr.CreatedAt,
			Attention: kernel.AttentionFromApproval(apr, confirmURL),
			Approval:  &aprCopy,
		})
	}
	for _, apr := range uncertainAprs {
		appendApproval(apr)
	}
	for _, apr := range pendingAprs {
		appendApproval(apr)
	}

	for _, eff := range effects {
		effCopy := eff
		items = append(items, attentionItem{
			ID:        eff.ID,
			Category:  "effect",
			Priority:  2,
			Status:    eff.Status,
			Title:     eff.EffectKind,
			WhyRef:    eff.ID,
			CreatedAt: eff.UpdatedAt,
			Attention: &sdk.Attention{
				Kind:     sdk.AttentionKindBlocker,
				Question: fmt.Sprintf("Reconcile uncertain outbox effect %s?", eff.ID),
				Detail:   fmt.Sprintf("kind=%s status=%s attempts=%d/%d", eff.EffectKind, eff.Status, eff.AttemptCount, eff.MaxAttempts),
				Options:  []string{"succeeded", "dropped"},
				Urgency:  "high",
				RefID:    eff.ID,
			},
			Effect: &effCopy,
		})
	}

	appendDeferred := func(df store.DeferredEvent, priority int, urgency string) {
		dfCopy := df
		whyRef := df.ExternalEventID
		if strings.TrimSpace(whyRef) == "" {
			whyRef = df.ID
		}
		items = append(items, attentionItem{
			ID:        df.ID,
			Category:  "deferred",
			Priority:  priority,
			Status:    df.Status,
			Title:     fmt.Sprintf("%s · %s", df.Source, df.ExternalEventID),
			Channel:   df.Source,
			WhyRef:    whyRef,
			CreatedAt: df.CreatedAt,
			Attention: &sdk.Attention{
				Kind:     sdk.AttentionKindConfirm,
				Question: fmt.Sprintf("Replay deferred event %s?", df.ID),
				Detail:   df.DeferReason,
				Urgency:  urgency,
				RefID:    df.ID,
			},
			Deferred: &dfCopy,
		})
	}
	for _, df := range deadDeferred {
		appendDeferred(df, 2, "high")
	}
	for _, df := range pendingDeferred {
		appendDeferred(df, 3, "normal")
	}

	taskAttentionCount := 0
	for _, t := range tasks {
		st := strings.ToLower(strings.TrimSpace(t.Status))
		switch st {
		case "blocked", "pending_approval", "awaiting_answer", "failed", "needs_attention":
		default:
			continue
		}
		taskAttentionCount++
		tCopy := t
		items = append(items, attentionItem{
			ID:        t.ID,
			Category:  "task",
			Priority:  3,
			Status:    t.Status,
			Title:     t.Title,
			AgentName: t.AgentName,
			Channel:   t.Channel,
			WhyRef:    t.ID,
			CreatedAt: t.UpdatedAt,
			Attention: &sdk.Attention{
				Kind:     sdk.AttentionKindQuestion,
				Question: fmt.Sprintf("Task %s requires attention (%s)", t.ID, t.Status),
				Detail:   t.Title,
				Urgency:  "normal",
				RefID:    t.ID,
			},
			Task: &tCopy,
		})
	}

	for _, sa := range failedActions {
		items = append(items, attentionItem{
			ID:        sa.ID,
			Category:  "scheduled_action",
			Priority:  4,
			Status:    sa.Status,
			Title:     guard.TruncateRunes(sa.Prompt, 120),
			AgentName: sa.TargetAgent,
			Channel:   sa.Channel,
			WhyRef:    sa.ID,
			CreatedAt: sa.UpdatedAt,
			Attention: &sdk.Attention{
				Kind:     sdk.AttentionKindBlocker,
				Question: fmt.Sprintf("Scheduled action %s failed", sa.ID),
				Detail:   guard.TruncateRunes(sa.Prompt, 240),
				Urgency:  "normal",
				RefID:    sa.ID,
			},
		})
	}

	approvalCount := len(uncertainAprs) + len(pendingAprs)
	deferredCount := len(deadDeferred) + len(pendingDeferred)
	writeJSON(ctx, w, http.StatusOK, map[string]any{
		"count": len(items),
		"limit": limit,
		"counts": map[string]int{
			"total":             len(items),
			"approvals":         approvalCount,
			"uncertain_effects": len(effects),
			"deferred":          deferredCount,
			"tasks":             taskAttentionCount,
			"scheduled_failed":  len(failedActions),
		},
		"items": items,
	})
}
