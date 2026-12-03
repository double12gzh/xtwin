package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type stdioPlugin struct {
	manifest sdk.PluginManifest
	timeout  time.Duration
}

func newStdioPlugin(m sdk.PluginManifest) *stdioPlugin {
	return &stdioPlugin{
		manifest: m,
		timeout:  parsePluginTimeout(m.Timeout, 15*time.Second),
	}
}

func (s *stdioPlugin) Name() string {
	return s.manifest.Name
}

func (s *stdioPlugin) Stages() []sdk.HookStage {
	return s.manifest.Hooks
}

func (s *stdioPlugin) Evaluate(ctx context.Context, stage sdk.HookStage, payload sdk.HookPayload) (sdk.HookDecision, error) {
	payload.Stage = stage
	raw, err := s.call(ctx, "hook.evaluate", payload)
	if err != nil {
		if s.manifest.FailOpen {
			return sdk.HookDecision{Allow: true}, nil
		}
		return sdk.HookDecision{}, err
	}
	var dec sdk.HookDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		if s.manifest.FailOpen {
			return sdk.HookDecision{Allow: true}, nil
		}
		return sdk.HookDecision{}, errcode.ErrPluginFailed.WithMsg("invalid stdio hook JSON result").Wrap(err)
	}
	return dec, nil
}

func (s *stdioPlugin) Execute(ctx context.Context, reqPayload sdk.DispatchRequest) (sdk.DispatchResult, error) {
	start := time.Now()
	raw, err := s.call(ctx, "executor.execute", reqPayload)
	if err != nil {
		return sdk.DispatchResult{}, err
	}
	var res sdk.DispatchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return sdk.DispatchResult{}, errcode.ErrPluginFailed.WithMsg("invalid stdio executor JSON result").Wrap(err)
	}
	if res.Executor == "" {
		res.Executor = s.manifest.Name
	}
	if res.AgentName == "" {
		res.AgentName = reqPayload.AgentName
	}
	if res.DurationMS == 0 {
		res.DurationMS = time.Since(start).Milliseconds()
	}
	return res, nil
}

func (s *stdioPlugin) Health(_ context.Context) sdk.HealthReport {
	if len(s.manifest.Command) == 0 || strings.TrimSpace(s.manifest.Command[0]) == "" {
		return sdk.HealthReport{
			Name:       s.manifest.Name,
			Kind:       string(s.manifest.Kind),
			State:      sdk.HealthDanger,
			Detail:     "empty command in plugin.yaml",
			ActionHint: "set command: [<executable>, ...] in plugin.yaml",
		}
	}
	bin := s.manifest.Command[0]
	if _, err := exec.LookPath(bin); err != nil {
		return sdk.HealthReport{
			Name:       s.manifest.Name,
			Kind:       string(s.manifest.Kind),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("executable %q not found in PATH", bin),
			ActionHint: fmt.Sprintf("install %q or use an absolute path in plugin.yaml", bin),
		}
	}
	return sdk.HealthReport{
		Name:   s.manifest.Name,
		Kind:   string(s.manifest.Kind),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("stdio executable ready (%s)", bin),
	}
}

func (s *stdioPlugin) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if len(s.manifest.Command) == 0 {
		return nil, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("stdio plugin %q missing command", s.manifest.Name))
	}
	runCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	reqObj := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      logger.RequestIDFromContext(ctx),
		Method:  method,
		Params:  params,
	}
	inBytes, err := json.Marshal(reqObj)
	if err != nil {
		return nil, errcode.ErrPluginFailed.Wrap(err)
	}
	inBytes = append(inBytes, '\n')

	release, acqErr := sdk.AcquireSubprocess(runCtx)
	if acqErr != nil {
		return nil, acqErr
	}
	defer release()

	cmd := exec.CommandContext(runCtx, s.manifest.Command[0], s.manifest.Command[1:]...) // #nosec G204 -- explicit user-configured plugin executable
	cmd.Env = append(os.Environ(), flattenEnv(s.manifest.Env)...)
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		cmd.Env = append(cmd.Env, "XTWIN_REQUEST_ID="+reqID)
	}
	cmd.Stdin = bytes.NewReader(inBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errMsg := logger.RedactSecrets(strings.TrimSpace(stderr.String()))
		if errMsg == "" {
			errMsg = logger.RedactSecrets(err.Error())
		}
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("stdio plugin %q failed: %s", s.manifest.Name, errMsg)).Wrap(err)
	}

	var resp jsonRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &resp); err != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("stdio plugin %q returned non-JSON-RPC output", s.manifest.Name)).Wrap(err)
	}
	if resp.Error != nil {
		return nil, errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("stdio plugin %q error (%d): %s", s.manifest.Name, resp.Error.Code, logger.RedactSecrets(resp.Error.Message)))
	}
	return resp.Result, nil
}

func flattenEnv(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		if strings.TrimSpace(k) != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}
