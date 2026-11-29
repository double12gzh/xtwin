// Package pluginhost discovers L1 declarative packs, runs L2 out-of-process HTTP Webhook
// and stdio JSON-RPC 2.0 plugins, and bridges L3 compile-time Go SDK registrations.
package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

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

func (w *webhookPlugin) Stages() []sdk.HookStage {
	return w.manifest.Hooks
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
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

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
	u.Path = "/health"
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
