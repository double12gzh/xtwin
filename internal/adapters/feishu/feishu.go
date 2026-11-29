// Package feishu implements XTwin's optional Feishu/Lark Channel (sdk.ServeableChannel)
// and Bitable/Smart-Table Tracker (sdk.Tracker) backed by the official native Go lark-cli binary.
package feishu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ExecFunc allows unit tests to stub out lark-cli invocations cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string, stdin string) (stdout, stderr string, err error)

var (
	reAtPlaceholder = regexp.MustCompile(`@_user_\d+`)
	reMultiSpace    = regexp.MustCompile(`\s+`)
)

// SlashCommand describes one dynamically generated Feishu slash command.
type SlashCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// Channel implements sdk.ServeableChannel for Feishu using the native Go lark-cli sidecar.
type Channel struct {
	cfg      config.FeishuChannelConfig
	bin      string
	isNative bool
	execFn   ExecFunc
}

// NewChannel creates a Feishu Channel bound to cfg.
func NewChannel(cfg config.FeishuChannelConfig) *Channel {
	bin, native := ResolveNativeLarkCLI(cfg.CLIBin)
	if len(cfg.Events) == 0 {
		cfg.Events = []string{"im.message.receive_v1"}
	}
	return &Channel{
		cfg:      cfg,
		bin:      bin,
		isNative: native,
	}
}

// Name returns "feishu".
func (c *Channel) Name() string { return "feishu" }

// Binary returns the resolved lark-cli path and whether it is a native binary (bypassing Node shims).
func (c *Channel) Binary() (string, bool) { return c.bin, c.isNative }

// Send delivers a text message (or quoted reply when meta["reply_to"] is set) via Bot identity.
func (c *Channel) Send(ctx context.Context, threadID, text string, meta map[string]string) error {
	contentBytes, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	replyTo := ""
	if meta != nil {
		replyTo = strings.TrimSpace(meta["reply_to"])
	}
	if replyTo != "" {
		bodyBytes, _ := json.Marshal(map[string]any{
			"msg_type":        "text",
			"content":         string(contentBytes),
			"reply_in_thread": false,
		})
		_, err = c.runJSON(ctx, []string{
			"api", "POST", fmt.Sprintf("/open-apis/im/v1/messages/%s/reply", replyTo),
			"--as", "bot", "--data", "-", "--json",
		}, string(bodyBytes))
		return err
	}

	target := strings.TrimSpace(threadID)
	if target == "" {
		target = c.cfg.DefaultChatID
	}
	if target == "" {
		return errcode.ErrParamMissing.WithMsg("feishu Send requires threadID or channels.feishu.default_chat_id")
	}
	receiveType := "chat_id"
	if strings.HasPrefix(target, "ou_") {
		receiveType = "open_id"
	}
	paramsJSON, _ := json.Marshal(map[string]string{"receive_id_type": receiveType})
	bodyBytes, _ := json.Marshal(map[string]any{
		"receive_id": target,
		"msg_type":   "text",
		"content":    string(contentBytes),
	})
	_, err = c.runJSON(ctx, []string{
		"api", "POST", "/open-apis/im/v1/messages",
		"--as", "bot", "--params", string(paramsJSON), "--data", "-", "--json",
	}, string(bodyBytes))
	return err
}

// Listen starts one managed `lark-cli event consume` goroutine per configured event key
// until ctx is canceled.
func (c *Channel) Listen(ctx context.Context, onEvent func(context.Context, sdk.Event)) error {
	if _, err := exec.LookPath(c.bin); err != nil {
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("lark-cli binary %q not found", c.bin)).
			WithHint("install @larksuite/cli or set channels.feishu.cli_bin in config.yaml").
			Wrap(err)
	}
	var wg sync.WaitGroup
	for _, evKey := range c.cfg.Events {
		key := strings.TrimSpace(evKey)
		if key == "" {
			continue
		}
		identity := "bot"
		if strings.HasPrefix(key, "drive.") {
			identity = "user"
		}
		wg.Add(1)
		go func(eventKey, asIdentity string) {
			defer wg.Done()
			c.consumeLoop(ctx, eventKey, asIdentity, onEvent)
		}(key, identity)
	}
	wg.Wait()
	return ctx.Err()
}

func (c *Channel) consumeLoop(ctx context.Context, eventKey, identity string, onEvent func(context.Context, sdk.Event)) {
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		sawReady := c.runConsumerOnce(ctx, eventKey, identity, onEvent)
		if ctx.Err() != nil {
			return
		}
		delay := 3 * time.Second
		if sawReady {
			attempt = 0
		} else {
			backoff := math.Min(30, 3*math.Pow(2, float64(attempt)))
			delay = time.Duration(backoff) * time.Second
			attempt++
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (c *Channel) runConsumerOnce(ctx context.Context, eventKey, identity string, onEvent func(context.Context, sdk.Event)) bool {
	cmd := exec.CommandContext(ctx, c.bin, "event", "consume", eventKey, "--as", identity) // #nosec G204 -- configured lark-cli binary
	cmd.Env = larkEnv()
	// Keep stdin open so lark-cli does not interpret EOF as a shutdown signal.
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return false
	}
	defer stdinPipe.Close()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	if err := cmd.Start(); err != nil {
		return false
	}

	sawReady := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.Contains(line, `"type":"ready"`) || strings.Contains(line, `"ready"`) {
			sawReady = true
		}
		if ev, ok := ParseInboundEvent(eventKey, line); ok && onEvent != nil {
			evCtx, _ := logger.EnsureRequestID(ctx, "feishu")
			ev.RequestID = logger.RequestIDFromContext(evCtx)
			onEvent(evCtx, ev)
		}
	}
	_ = cmd.Wait()
	return sawReady
}

// ParseInboundEvent converts a raw lark-cli JSON event line into a canonical sdk.Event
// (handling both IM messages and card.action.trigger interactive button callbacks).
func ParseInboundEvent(eventKey, rawLine string) (sdk.Event, bool) {
	if eventKey == "card.action.trigger" {
		if act, ok := ParseCardActionEvent(rawLine); ok {
			return sdk.Event{
				ID:       fmt.Sprintf("card:%s:%s", act.ApprovalID, act.CallbackToken),
				Channel:  "feishu",
				ActorID:  act.ActorID,
				ThreadID: act.ThreadID,
				Kind:     "action",
				Text:     act.Action,
				Metadata: map[string]string{
					"approval_id":    act.ApprovalID,
					"action":         act.Action,
					"callback_token": act.CallbackToken,
					"event_key":      eventKey,
				},
				Timestamp: time.Now().UTC(),
			}, true
		}
		return sdk.Event{}, false
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(rawLine), &envelope); err != nil {
		return sdk.Event{}, false
	}
	evMap, ok := envelope["event"].(map[string]any)
	if !ok {
		return sdk.Event{}, false
	}
	header, _ := envelope["header"].(map[string]any)
	eventID, _ := header["event_id"].(string)

	msgMap, _ := evMap["message"].(map[string]any)
	senderMap, _ := evMap["sender"].(map[string]any)
	senderIDMap, _ := senderMap["sender_id"].(map[string]any)
	actorID, _ := senderIDMap["open_id"].(string)
	chatID, _ := msgMap["chat_id"].(string)
	msgID, _ := msgMap["message_id"].(string)
	rawContent, _ := msgMap["content"].(string)

	text := extractTextFromContent(rawContent)
	if text == "" {
		return sdk.Event{}, false
	}
	if eventID == "" {
		eventID = msgID
	}
	return sdk.Event{
		ID:        eventID,
		Channel:   "feishu",
		ActorID:   actorID,
		ThreadID:  chatID,
		Kind:      eventKey,
		Text:      text,
		Metadata:  map[string]string{"chat_id": chatID, "message_id": msgID, "event_key": eventKey},
		Timestamp: time.Now().UTC(),
	}, true
}

func extractTextFromContent(rawContent string) string {
	rawContent = strings.TrimSpace(rawContent)
	if rawContent == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rawContent), &obj); err == nil {
		if t, ok := obj["text"].(string); ok {
			cleaned := reAtPlaceholder.ReplaceAllString(t, " ")
			return strings.TrimSpace(reMultiSpace.ReplaceAllString(cleaned, " "))
		}
	}
	return rawContent
}

// Health inspects native lark-cli binary presence and Feishu auth/bus readiness.
func (c *Channel) Health(ctx context.Context) sdk.HealthReport {
	if c.execFn == nil {
		if _, err := exec.LookPath(c.bin); err != nil {
			return sdk.HealthReport{
				Name:       c.Name(),
				Kind:       string(sdk.PluginKindChannel),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("lark-cli binary %q not found", c.bin),
				ActionHint: "install @larksuite/cli or configure channels.feishu.cli_bin",
			}
		}
	}
	authRes, err := c.runJSON(ctx, []string{"auth", "status", "--json"}, "")
	if err != nil {
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      sdk.HealthWarning,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: "run 'lark-cli auth login --recommend' to refresh Feishu authorization",
		}
	}
	mode := "wrapper"
	if c.isNative {
		mode = "native-go"
	}
	state, oauthDetail, hint := EvaluateOAuthHealth(authRes, c.cfg.WarnHours, time.Now().UTC())
	return sdk.HealthReport{
		Name:       c.Name(),
		Kind:       string(sdk.PluginKindChannel),
		State:      state,
		Detail:     fmt.Sprintf("lark-cli ready (%s, app=%s); %s", mode, c.cfg.AppID, oauthDetail),
		ActionHint: hint,
	}
}

// DynamicSlashCommands derives Feishu slash commands cleanly from workspace Agents (zero hardcoding).
func DynamicSlashCommands(cfg *config.Config) []SlashCommand {
	cmds := []SlashCommand{
		{Command: "status", Description: "Inspect XTwin gate, executor, and health status (0-Token)"},
		{Command: "help", Description: "List available XTwin commands"},
		{Command: "gate", Description: "Inspect or switch approval gate (AUTO|AUTO_LOW_RISK|ALL_MANUAL)"},
	}
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		agent := cfg.Agents[name]
		pfx := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(agent.RoutePrefix)), "/")
		if pfx == "" {
			continue
		}
		desc := strings.TrimSpace(agent.Description)
		if desc == "" {
			desc = "Route directly to agent " + name
		}
		cmds = append(cmds, SlashCommand{Command: pfx, Description: desc})
	}
	return cmds
}

func (c *Channel) runJSON(ctx context.Context, args []string, stdin string) (map[string]any, error) {
	return runLarkJSON(ctx, c.bin, c.execFn, args, stdin)
}

// BaseTracker implements sdk.Tracker for Feishu Bitable / Smart Table via lark-cli.
type BaseTracker struct {
	cfg    config.FeishuBaseTrackerConfig
	bin    string
	execFn ExecFunc
}

// NewBaseTracker constructs a Feishu Base sdk.Tracker.
func NewBaseTracker(cfg config.FeishuBaseTrackerConfig) *BaseTracker {
	bin, _ := ResolveNativeLarkCLI(cfg.CLIBin)
	return &BaseTracker{cfg: cfg, bin: bin}
}

// Name returns "feishu_base".
func (b *BaseTracker) Name() string { return "feishu_base" }

// SyncTask upserts a task record into the configured Feishu Base table.
func (b *BaseTracker) SyncTask(ctx context.Context, taskID, status string, fields map[string]any) error {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return errcode.ErrConfigInvalid.
			WithMsg("feishu_base tracker requires base_token and table_id").
			WithHint("set trackers.feishu_base.base_token and table_id in config.yaml or .env")
	}
	payload := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		payload[k] = v
	}
	payload["task_id"] = taskID
	payload["status"] = b.mapStatus(status)
	raw, err := json.Marshal(payload)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	_, err = runLarkJSON(ctx, b.bin, b.execFn, []string{
		"base", "+record-upsert", "--as", "user",
		"--base-token", b.cfg.BaseToken,
		"--table-id", b.cfg.TableID,
		"--json", string(raw),
	}, "")
	return err
}

// Health verifies Feishu Base configuration and lark-cli availability.
func (b *BaseTracker) Health(_ context.Context) sdk.HealthReport {
	if strings.TrimSpace(b.cfg.BaseToken) == "" || strings.TrimSpace(b.cfg.TableID) == "" {
		return sdk.HealthReport{
			Name:       b.Name(),
			Kind:       string(sdk.PluginKindTracker),
			State:      sdk.HealthWarning,
			Detail:     "base_token or table_id is not configured",
			ActionHint: "set trackers.feishu_base.base_token and table_id in config.yaml",
		}
	}
	if b.execFn == nil {
		if _, err := exec.LookPath(b.bin); err != nil {
			return sdk.HealthReport{
				Name:       b.Name(),
				Kind:       string(sdk.PluginKindTracker),
				State:      sdk.HealthDanger,
				Detail:     fmt.Sprintf("lark-cli binary %q not found", b.bin),
				ActionHint: "install @larksuite/cli",
			}
		}
	}
	return sdk.HealthReport{
		Name:   b.Name(),
		Kind:   string(sdk.PluginKindTracker),
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("configured for base=%s table=%s", b.cfg.BaseToken, b.cfg.TableID),
	}
}

func runLarkJSON(ctx context.Context, bin string, execFn ExecFunc, args []string, stdin string) (map[string]any, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
	}
	var stdout, stderr string
	var err error
	if execFn != nil {
		stdout, stderr, err = execFn(ctx, bin, args, stdin)
	} else {
		cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- configured lark-cli sidecar binary
		cmd.Env = larkEnv()
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err = cmd.Run()
		stdout = outBuf.String()
		stderr = errBuf.String()
	}
	raw := strings.TrimSpace(stdout)
	if raw == "" {
		raw = strings.TrimSpace(stderr)
	}
	parsed := map[string]any{}
	if raw != "" {
		if jErr := json.Unmarshal([]byte(raw), &parsed); jErr != nil {
			parsed = map[string]any{"ok": err == nil, "raw": raw}
		}
	}
	okVal, hasOK := parsed["ok"].(bool)
	if err != nil || (hasOK && !okVal) {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("lark-cli failed: %s", logger.RedactSecrets(raw))).
			Wrap(err)
	}
	return parsed, nil
}

func larkEnv() []string {
	return append(os.Environ(),
		"LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1",
		"LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1",
	)
}

// ResolveNativeLarkCLI locates the native Go lark-cli binary, bypassing Node wrapper shims when present.
func ResolveNativeLarkCLI(configured string) (string, bool) {
	home, _ := os.UserHomeDir()
	candidates := make([]string, 0, 8)
	if s := strings.TrimSpace(configured); s != "" {
		candidates = append(candidates, s)
	}
	if p, err := exec.LookPath("lark-cli"); err == nil {
		candidates = append(candidates, p)
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "tools", "nodejs", "lib", "node_modules", "@larksuite", "cli", "bin", "lark-cli"),
			filepath.Join(home, "tools", "nodejs", "bin", "lark-cli"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/lib/node_modules/@larksuite/cli/bin/lark-cli",
		"/usr/local/lib/node_modules/@larksuite/cli/bin/lark-cli",
		"/opt/homebrew/bin/lark-cli",
		"/usr/local/bin/lark-cli",
	)

	var fallback string
	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() {
			continue
		}
		if fallback == "" {
			fallback = cand
		}
		if isNativeBinary(cand) {
			return cand, true
		}
		if resolved, err := filepath.EvalSymlinks(cand); err == nil {
			if isNativeBinary(resolved) {
				return resolved, true
			}
			dir := filepath.Dir(resolved)
			for _, probe := range []string{
				filepath.Join(dir, "lark-cli"),
				filepath.Join(filepath.Dir(dir), "bin", "lark-cli"),
			} {
				if pInfo, pErr := os.Stat(probe); pErr == nil && !pInfo.IsDir() && isNativeBinary(probe) {
					return probe, true
				}
			}
		}
	}
	if fallback != "" {
		return fallback, isNativeBinary(fallback)
	}
	return "lark-cli", false
}

func isNativeBinary(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- probing known lark-cli binary candidates
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	n, err := f.Read(magic[:])
	if err != nil || n < 4 {
		return false
	}
	if magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F' {
		return true
	}
	switch {
	case magic[0] == 0xcf && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe,
		magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xcf,
		magic[0] == 0xce && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe,
		magic[0] == 0xca && magic[1] == 0xfe && magic[2] == 0xba && magic[3] == 0xbe:
		return true
	}
	return false
}
