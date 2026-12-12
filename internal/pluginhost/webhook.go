// Package pluginhost discovers L1 declarative packs, runs L2 out-of-process HTTP Webhook
// and stdio JSON-RPC 2.0 plugins, and bridges L3 compile-time Go SDK registrations.
package pluginhost

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type webhookPlugin struct {
	manifest sdk.PluginManifest
	client   *http.Client
	timeout  time.Duration
}

func newWebhookPlugin(m sdk.PluginManifest) *webhookPlugin {
	timeout := parsePluginTimeout(m.Timeout, 5*time.Second)
	return &webhookPlugin{
		manifest: m,
		timeout:  timeout,
		client:   &http.Client{Timeout: timeout},
	}
}

func (w *webhookPlugin) Name() string {
	return w.manifest.Name
}

func (w *webhookPlugin) Manifest() sdk.PluginManifest {
	return w.manifest
}

func (w *webhookPlugin) Stages() []sdk.HookStage {
	return w.manifest.Hooks
}

func (w *webhookPlugin) CallRPC(ctx context.Context, method string, params any) (json.RawMessage, error) {
	reqObj := jsonRPCRequest{
		JSONRPC: jsonRPCVersion,
		ID:      newRequestID(ctx),
		Method:  method,
		Params:  params,
	}
	body, err := json.Marshal(reqObj)
	if err != nil {
		return nil, errcode.ErrPluginFailed.Wrap(err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, w.manifest.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(logger.RedactSecrets(err.Error())).Wrap(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(logger.RedactSecrets(err.Error())).Wrap(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, errcode.ErrPluginFailed.Wrap(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, errcode.ErrPluginFailed.WithMsg(
			fmt.Sprintf("webhook %q (%s) HTTP %d: %s", w.manifest.Name, method, resp.StatusCode, logger.RedactSecrets(strings.TrimSpace(string(raw)))),
		)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(trimmed, &rpcResp); err == nil && (rpcResp.JSONRPC != "" || rpcResp.Error != nil || len(rpcResp.Result) > 0) {
		if rpcResp.Error != nil {
			return nil, errcode.ErrPluginFailed.
				WithMsg(fmt.Sprintf("webhook %q (%s) error (%d): %s", w.manifest.Name, method, rpcResp.Error.Code, logger.RedactSecrets(rpcResp.Error.Message))).
				Wrap(rpcResp.Error)
		}
		return rpcResp.Result, nil
	}
	return json.RawMessage(trimmed), nil
}

func (w *webhookPlugin) Evaluate(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error) {
	payload.Stage = stage
	body, err := json.Marshal(payload)
	if err != nil {
		return sdk.HookDecision{}, errcode.ErrPluginFailed.Wrap(err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, w.manifest.Endpoint, bytes.NewReader(body))
	if err != nil {
		return w.handleHookError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return w.handleHookError(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return w.handleHookError(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return w.handleHookError(fmt.Errorf("webhook %q returned HTTP %d: %s", w.manifest.Name, resp.StatusCode, strings.TrimSpace(string(raw))))
	}
	var dec sdk.HookDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		return w.handleHookError(fmt.Errorf("webhook %q returned invalid JSON: %w", w.manifest.Name, err))
	}
	return dec, nil
}

func (w *webhookPlugin) Execute(ctx context.Context, reqPayload sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	body, err := json.Marshal(reqPayload)
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.Wrap(err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, w.manifest.Endpoint, bytes.NewReader(body))
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.Wrap(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.WithMsg(logger.RedactSecrets(err.Error())).Wrap(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.Wrap(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("webhook executor %q HTTP %d: %s", w.manifest.Name, resp.StatusCode, logger.RedactSecrets(string(raw))))
	}
	var res sdk.DispatchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.Wrap(err)
	}
	if res.Executor == "" {
		res.Executor = w.manifest.Name
	}
	if res.AgentName == "" {
		res.AgentName = reqPayload.AgentName
	}
	if res.DurationMS == 0 {
		res.DurationMS = time.Since(start).Milliseconds()
	}
	return res, nil
}

func (w *webhookPlugin) Health(ctx context.Context) sdk.HealthReport {
	healthURL := deriveHealthURL(w.manifest.Endpoint)
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, http.NoBody)
	if err != nil {
		return sdk.HealthReport{
			Name:       w.manifest.Name,
			Kind:       string(w.manifest.Kind),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("invalid endpoint %q", w.manifest.Endpoint),
			ActionHint: "fix plugin.yaml endpoint URL",
		}
	}
	resp, err := w.client.Do(req)
	if err != nil {
		state := sdk.HealthDanger
		if w.manifest.FailOpen {
			state = sdk.HealthWarning
		}
		return sdk.HealthReport{
			Name:       w.manifest.Name,
			Kind:       string(w.manifest.Kind),
			State:      state,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: fmt.Sprintf("start webhook plugin %q at %s or disable it in plugins/", w.manifest.Name, w.manifest.Endpoint),
		}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	var parsed sdk.HealthReport
	if len(raw) > 0 && json.Unmarshal(bytes.TrimSpace(raw), &parsed) == nil && isValidHealthState(parsed.State) {
		parsed.Name = w.manifest.Name
		parsed.Kind = string(w.manifest.Kind)
		if strings.TrimSpace(parsed.Detail) == "" {
			parsed.Detail = fmt.Sprintf("reachable at %s", healthURL)
		}
		if resp.StatusCode >= http.StatusBadRequest && parsed.State == sdk.HealthHealthy {
			parsed.State = sdk.HealthWarning
		}
		return parsed
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return sdk.HealthReport{
			Name:       w.manifest.Name,
			Kind:       string(w.manifest.Kind),
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("health endpoint %s returned HTTP %d", healthURL, resp.StatusCode),
			ActionHint: "verify plugin health endpoint",
		}
	}
	return sdk.HealthReport{
		Name:   w.manifest.Name,
		Kind:   string(w.manifest.Kind),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("reachable at %s", healthURL),
	}
}

func (w *webhookPlugin) ListenChannel(ctx context.Context, opts l2ManifestOptions, onEvent func(context.Context, sdk.Event)) error {
	switch opts.ListenMode {
	case l2ListenModeWebhook:
		return w.listenWebhookPush(ctx, opts, onEvent)
	case l2ListenModeSSE, l2ListenModeStream:
		return w.listenSSE(ctx, opts, onEvent)
	default:
		return runChannelPollLoop(ctx, w, opts.PollInterval, onEvent)
	}
}

func (w *webhookPlugin) listenWebhookPush(ctx context.Context, opts l2ManifestOptions, onEvent func(context.Context, sdk.Event)) error {
	addr := strings.TrimSpace(opts.ListenAddr)
	if addr == "" {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("webhook channel %q requires listen_addr for listen_mode=webhook", w.manifest.Name))
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("webhook channel %q listen %s failed: %s", w.manifest.Name, addr, logger.RedactSecrets(err.Error()))).Wrap(err)
	}

	mux := http.NewServeMux()
	mux.Handle(opts.InboundPath, w.inboundWebhookHandler(opts, onEvent))
	mux.HandleFunc(defaultL2HealthPath, func(rw http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(rw, http.StatusOK, map[string]any{"state": string(sdk.HealthHealthy), "channel": w.manifest.Name})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case srvErr := <-errCh:
		if srvErr != nil && !errors.Is(srvErr, http.ErrServerClosed) {
			return errcode.ErrPluginFailed.Wrap(srvErr)
		}
		return nil
	}
}

func (w *webhookPlugin) inboundWebhookHandler(opts l2ManifestOptions, onEvent func(context.Context, sdk.Event)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONResponse(rw, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if opts.WebhookSecret != "" && !verifyWebhookSecret(r, opts.WebhookSecret) {
			writeJSONResponse(rw, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			writeJSONResponse(rw, http.StatusBadRequest, map[string]string{"error": "failed reading request body"})
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			writeJSONResponse(rw, http.StatusBadRequest, map[string]string{"error": "empty request body"})
			return
		}

		var batch struct {
			Events []sdk.Event `json:"events"`
		}
		var events []sdk.Event
		if json.Unmarshal(trimmed, &batch) == nil && len(batch.Events) > 0 {
			events = batch.Events
		} else {
			var single sdk.Event
			if err := json.Unmarshal(trimmed, &single); err != nil {
				writeJSONResponse(rw, http.StatusBadRequest, map[string]string{"error": "invalid event JSON"})
				return
			}
			events = []sdk.Event{single}
		}

		for _, ev := range events {
			dispatchInboundEvent(r.Context(), w.manifest.Name, ev, onEvent)
		}
		writeJSONResponse(rw, http.StatusAccepted, map[string]any{
			"ok":       true,
			"accepted": len(events),
		})
	}
}

func (w *webhookPlugin) listenSSE(ctx context.Context, opts l2ManifestOptions, onEvent func(context.Context, sdk.Event)) error {
	streamURL := strings.TrimSpace(opts.StreamURL)
	if streamURL == "" {
		streamURL = deriveEventsURL(w.manifest.Endpoint, opts.InboundPath)
	}
	sseClient := &http.Client{}
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, http.NoBody)
		if err != nil {
			return errcode.ErrPluginInvalid.Wrap(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		if opts.WebhookSecret != "" {
			req.Header.Set("X-XTwin-Token", opts.WebhookSecret)
		}

		resp, err := sseClient.Do(req)
		select {
		case <-ctx.Done():
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil
		default:
		}
		if err != nil {
			logger.Warn(ctx, "webhook channel sse connect failed",
				zap.String("channel", w.manifest.Name),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
		} else {
			func() {
				defer resp.Body.Close()
				if resp.StatusCode >= http.StatusBadRequest {
					logger.Warn(ctx, "webhook channel sse returned HTTP error",
						zap.String("channel", w.manifest.Name),
						zap.Int("status", resp.StatusCode),
					)
					return
				}
				if streamErr := readSSEEventStream(ctx, resp.Body, w.manifest.Name, onEvent); streamErr != nil && ctx.Err() == nil {
					logger.Warn(ctx, "webhook channel sse stream ended",
						zap.String("channel", w.manifest.Name),
						zap.String("error", logger.RedactSecrets(streamErr.Error())),
					)
				}
			}()
		}

		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func verifyWebhookSecret(r *http.Request, expected string) bool {
	tok := strings.TrimSpace(r.Header.Get("X-XTwin-Token"))
	if tok == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			tok = strings.TrimSpace(auth[7:])
		}
	}
	return len(tok) == len(expected) && subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) == 1
}

func (w *webhookPlugin) handleHookError(err error) (sdk.HookDecision, error) {
	if w.manifest.FailOpen {
		return sdk.HookDecision{
			Allow:     true,
			ExtraMeta: map[string]string{"hook_fail_open_" + w.manifest.Name: "true"},
		}, nil
	}
	return sdk.HookDecision{}, errcode.ErrPluginFailed.
		WithMsg(fmt.Sprintf("hook %q failed: %s", w.manifest.Name, logger.RedactSecrets(err.Error()))).
		WithHint(fmt.Sprintf("check webhook plugin %q at %s or set fail_open: true", w.manifest.Name, w.manifest.Endpoint)).
		Wrap(err)
}

func deriveHealthURL(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return endpoint
	}
	u.Path = defaultL2HealthPath
	u.RawQuery = ""
	return u.String()
}

func deriveEventsURL(endpoint, inboundPath string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return endpoint
	}
	if inboundPath == "" {
		inboundPath = defaultL2InboundPath
	}
	u.Path = inboundPath
	u.RawQuery = ""
	return u.String()
}

func parsePluginTimeout(raw string, fallback time.Duration) time.Duration {
	if s := strings.TrimSpace(raw); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}
