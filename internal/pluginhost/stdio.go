package pluginhost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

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

func (e *jsonRPCError) Error() string {
	return fmt.Sprintf("jsonrpc error (%d): %s", e.Code, e.Message)
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type stdioPlugin struct {
	manifest  sdk.PluginManifest
	pluginDir string
	timeout   time.Duration
}

func newStdioPlugin(m sdk.PluginManifest) *stdioPlugin {
	pluginDir := ""
	if m.SourcePath != "" && strings.EqualFold(filepath.Base(m.SourcePath), "plugin.yaml") {
		pluginDir = filepath.Dir(m.SourcePath)
	}
	return &stdioPlugin{
		manifest:  m,
		pluginDir: pluginDir,
		timeout:   parsePluginTimeout(m.Timeout, 15*time.Second),
	}
}

func (s *stdioPlugin) Name() string {
	return s.manifest.Name
}

func (s *stdioPlugin) Manifest() sdk.PluginManifest {
	return s.manifest
}

func (s *stdioPlugin) Stages() []sdk.HookStage {
	return s.manifest.Hooks
}

func (s *stdioPlugin) CallRPC(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return s.call(ctx, method, params)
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

func (s *stdioPlugin) Health(ctx context.Context) sdk.HealthReport {
	if len(s.manifest.Command) == 0 || strings.TrimSpace(s.manifest.Command[0]) == "" {
		return sdk.HealthReport{
			Name:       s.manifest.Name,
			Kind:       string(s.manifest.Kind),
			State:      sdk.HealthDanger,
			Detail:     "empty command in plugin.yaml",
			ActionHint: "set command: [<executable>, ...] in plugin.yaml",
		}
	}
	bin := s.resolveCommandBin()
	if _, err := s.lookupCommandBin(bin); err != nil {
		return sdk.HealthReport{
			Name:       s.manifest.Name,
			Kind:       string(s.manifest.Kind),
			State:      sdk.HealthDanger,
			Detail:     fmt.Sprintf("executable %q not found in PATH", s.manifest.Command[0]),
			ActionHint: fmt.Sprintf("install %q or use an absolute path in plugin.yaml", s.manifest.Command[0]),
		}
	}

	raw, err := s.call(ctx, "plugin.health", struct{}{})
	if err != nil {
		if isJSONRPCMethodNotFound(err) {
			return sdk.HealthReport{
				Name:   s.manifest.Name,
				Kind:   string(s.manifest.Kind),
				State:  sdk.HealthHealthy,
				Detail: fmt.Sprintf("stdio executable ready (%s)", bin),
			}
		}
		state := sdk.HealthDanger
		if s.manifest.FailOpen {
			state = sdk.HealthWarning
		}
		return sdk.HealthReport{
			Name:       s.manifest.Name,
			Kind:       string(s.manifest.Kind),
			State:      state,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: fmt.Sprintf("verify stdio plugin %q command %s", s.manifest.Name, bin),
		}
	}
	if len(raw) > 0 {
		var rep sdk.HealthReport
		if json.Unmarshal(raw, &rep) == nil && isValidHealthState(rep.State) {
			rep.Name = s.manifest.Name
			rep.Kind = string(s.manifest.Kind)
			if strings.TrimSpace(rep.Detail) == "" {
				rep.Detail = fmt.Sprintf("stdio plugin %s (%s)", rep.State, bin)
			}
			return rep
		}
	}
	return sdk.HealthReport{
		Name:   s.manifest.Name,
		Kind:   string(s.manifest.Kind),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("stdio executable ready (%s)", bin),
	}
}

func (s *stdioPlugin) ListenChannel(ctx context.Context, opts l2ManifestOptions, onEvent func(context.Context, sdk.Event)) error {
	if opts.ListenMode != l2ListenModeStream {
		return runChannelPollLoop(ctx, s, opts.PollInterval, onEvent)
	}
	if len(s.manifest.Command) == 0 {
		return errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("stdio plugin %q missing command", s.manifest.Name))
	}
	bin := s.resolveCommandBin()
	cmd := exec.CommandContext(ctx, bin, s.manifest.Command[1:]...) // #nosec G204 -- explicit user-configured plugin executable
	if s.pluginDir != "" {
		cmd.Dir = s.pluginDir
	}
	cmd.Env = append(os.Environ(), flattenEnv(s.manifest.Env)...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return errcode.ErrPluginFailed.Wrap(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errcode.ErrPluginFailed.Wrap(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Env = buildStdioPluginEnv(os.Environ(), s.manifest.Env, logger.RequestIDFromContext(ctx))

	if err := cmd.Start(); err != nil {
		return errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("stdio channel %q failed to start: %s", s.manifest.Name, logger.RedactSecrets(err.Error()))).Wrap(err)
	}

	reqBytes, err := json.Marshal(jsonRPCRequest{
		JSONRPC: jsonRPCVersion,
		ID:      newRequestID(ctx),
		Method:  "channel.listen",
		Params:  map[string]any{},
	})
	if err != nil {
		_ = stdin.Close()
		_ = cmd.Wait()
		return errcode.ErrPluginFailed.Wrap(err)
	}
	reqBytes = append(reqBytes, '\n')
	if _, writeErr := stdin.Write(reqBytes); writeErr != nil {
		_ = stdin.Close()
		_ = cmd.Wait()
		return errcode.ErrPluginFailed.Wrap(writeErr)
	}
	_ = stdin.Close()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		ev, ok, decErr := decodeInboundChannelLine(scanner.Bytes())
		if decErr != nil {
			logger.Warn(ctx, "stdio channel stream skipped invalid event line",
				zap.String("channel", s.manifest.Name),
				zap.String("error", logger.RedactSecrets(decErr.Error())),
			)
			continue
		}
		if !ok {
			continue
		}
		dispatchInboundEvent(ctx, s.manifest.Name, ev, onEvent)
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	if scanErr != nil {
		return errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("stdio channel %q stream read failed: %s", s.manifest.Name, logger.RedactSecrets(scanErr.Error()))).Wrap(scanErr)
	}
	if waitErr != nil {
		errMsg := logger.RedactSecrets(strings.TrimSpace(stderr.String()))
		if errMsg == "" {
			errMsg = logger.RedactSecrets(waitErr.Error())
		}
		return errcode.ErrPluginFailed.WithMsg(fmt.Sprintf("stdio channel %q stream exited: %s", s.manifest.Name, errMsg)).Wrap(waitErr)
	}
	return nil
}

func (s *stdioPlugin) resolveCommandBin() string {
	if len(s.manifest.Command) == 0 {
		return ""
	}
	bin := s.manifest.Command[0]
	if s.pluginDir != "" && !filepath.IsAbs(bin) && strings.ContainsRune(bin, filepath.Separator) {
		return filepath.Clean(filepath.Join(s.pluginDir, bin))
	}
	return bin
}

func (s *stdioPlugin) lookupCommandBin(bin string) (string, error) {
	if filepath.IsAbs(bin) || strings.ContainsRune(bin, filepath.Separator) {
		fi, err := os.Stat(bin)
		if err != nil {
			return "", err
		}
		if fi.IsDir() {
			return "", fmt.Errorf("%s is a directory", bin)
		}
		return bin, nil
	}
	return exec.LookPath(bin)
}

func (s *stdioPlugin) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if len(s.manifest.Command) == 0 {
		return nil, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("stdio plugin %q missing command", s.manifest.Name))
	}
	runCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	reqObj := jsonRPCRequest{
		JSONRPC: jsonRPCVersion,
		ID:      newRequestID(ctx),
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

	bin := s.resolveCommandBin()
	cmd := exec.CommandContext(runCtx, bin, s.manifest.Command[1:]...) // #nosec G204 -- explicit user-configured plugin executable
	if s.pluginDir != "" {
		cmd.Dir = s.pluginDir
	}
	cmd.Env = buildStdioPluginEnv(os.Environ(), s.manifest.Env, logger.RequestIDFromContext(ctx))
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
		return nil, errcode.ErrPluginFailed.
			WithMsg(fmt.Sprintf("stdio plugin %q error (%d): %s", s.manifest.Name, resp.Error.Code, logger.RedactSecrets(resp.Error.Message))).
			Wrap(resp.Error)
	}
	return resp.Result, nil
}

func buildStdioPluginEnv(base []string, manifestEnv map[string]string, reqID string) []string {
	out := make([]string, 0, len(base)+len(manifestEnv)+2)
	hasXtwinBin := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "XTWIN_BIN=") && strings.TrimSpace(strings.TrimPrefix(kv, "XTWIN_BIN=")) != "" {
			hasXtwinBin = true
		}
		out = append(out, kv)
	}
	for _, kv := range flattenEnv(manifestEnv) {
		if strings.HasPrefix(kv, "XTWIN_BIN=") && strings.TrimSpace(strings.TrimPrefix(kv, "XTWIN_BIN=")) != "" {
			hasXtwinBin = true
		}
		out = append(out, kv)
	}
	if !hasXtwinBin {
		if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
			out = append(out, "XTWIN_BIN="+exe)
		}
	}
	if reqID != "" {
		out = append(out, "XTWIN_REQUEST_ID="+reqID)
	}
	return out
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
