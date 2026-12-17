// Package feishu implements XTwin's optional Feishu/Lark Channel (sdk.ServeableChannel)
// and Bitable/Smart-Table Tracker (sdk.Tracker) backed by the official native Go lark-cli binary.
package feishu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ExecFunc allows unit tests to stub out lark-cli invocations cleanly.
type ExecFunc func(ctx context.Context, bin string, args []string, stdin string) (stdout, stderr string, err error)

const (
	identityBot   = "bot"
	senderTypeApp = "app"
)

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
	cfg               config.FeishuChannelConfig
	bin               string
	isNative          bool
	replyPrefix       string
	execFn            ExecFunc
	ownerMu           sync.RWMutex
	ownerSet          map[string]struct{}
	limiterMu         sync.RWMutex
	subprocessLimiter sdk.SubprocessAcquireFunc
	stream            channelStreamState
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

// SetOwnerIDs configures workspace owner OpenIDs for passive group reply auto-resolution.
func (c *Channel) SetOwnerIDs(ids []string) {
	if c == nil {
		return
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	c.ownerMu.Lock()
	c.ownerSet = set
	c.ownerMu.Unlock()
}

// SetSubprocessLimiter configures a fallback OS subprocess slot limiter used when ctx carries none.
func (c *Channel) SetSubprocessLimiter(fn sdk.SubprocessAcquireFunc) {
	if c == nil {
		return
	}
	c.limiterMu.Lock()
	c.subprocessLimiter = fn
	c.limiterMu.Unlock()
}

func (c *Channel) withFallbackLimiter(ctx context.Context) context.Context {
	if c == nil || sdk.SubprocessLimiterFromContext(ctx) != nil {
		return ctx
	}
	c.limiterMu.RLock()
	fn := c.subprocessLimiter
	c.limiterMu.RUnlock()
	if fn != nil {
		return sdk.WithSubprocessLimiter(ctx, fn)
	}
	return ctx
}

func (c *Channel) ownerIDSet() map[string]struct{} {
	if c == nil {
		return nil
	}
	c.ownerMu.RLock()
	defer c.ownerMu.RUnlock()
	if len(c.ownerSet) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(c.ownerSet))
	for k := range c.ownerSet {
		cp[k] = struct{}{}
	}
	return cp
}

// Name returns "feishu".
func (c *Channel) Name() string { return "feishu" }

// ChannelCapabilities declares the converged capability profile supported by Feishu.
func (c *Channel) ChannelCapabilities() sdk.ChannelCapabilities {
	return sdk.ChannelCapabilities{
		SupportsInboundListen:    true,
		SupportsOwnerDM:          true,
		SupportsInteractiveCards: true,
		SupportsMenuCardContext:  true,
		SupportsCardRef:          true,
		SupportsProgressCards:    true,
		SupportsEventEnrichment:  true,
		SupportsAttachments:      true,
		SupportsCommentReplies:   true,
		SupportsThreadActivity:   true,
	}
}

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
		replyTo = strings.TrimSpace(meta[sdk.MetaKeyReplyTo])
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

// Listen starts staggered managed `lark-cli event consume` goroutines per configured event key
// until ctx is canceled.
func (c *Channel) Listen(ctx context.Context, onEvent func(context.Context, sdk.Event)) error {
	if _, err := exec.LookPath(c.bin); err != nil {
		return errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("lark-cli binary %q not found", c.bin)).
			WithHint("install @larksuite/cli or set channels.feishu.cli_bin in config.yaml").
			Wrap(err)
	}
	var wg sync.WaitGroup
	stagger := []time.Duration{0, 2 * time.Second, 3500 * time.Millisecond}
	idx := 0
	for _, evKey := range c.cfg.Events {
		key := strings.TrimSpace(evKey)
		if key == "" {
			continue
		}
		identity := identityBot
		if strings.HasPrefix(key, "drive.") {
			identity = "user"
		}
		var startDelay time.Duration
		if idx < len(stagger) {
			startDelay = stagger[idx]
		} else {
			startDelay = time.Duration(idx) * 2 * time.Second
		}
		idx++
		wg.Add(1)
		go func(eventKey, asIdentity string, delay time.Duration) {
			defer wg.Done()
			if delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			c.consumeLoop(ctx, eventKey, asIdentity, onEvent)
		}(key, identity, startDelay)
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
		sawReady, rotated := c.runConsumerSession(ctx, eventKey, identity, onEvent)
		if ctx.Err() != nil {
			return
		}
		if rotated {
			attempt = 0
			continue
		}
		delay := 3 * time.Second
		if sawReady {
			attempt = 0
		} else {
			exp := attempt
			if exp > 3 {
				exp = 3
			}
			backoff := math.Min(30, 3*math.Pow(2, float64(exp)))
			delay = time.Duration(backoff) * time.Second
			attempt++
		}
		logger.Warn(ctx, "feishu event consumer exited, scheduling retry",
			zap.String("event_key", eventKey),
			zap.Bool("saw_ready", sawReady),
			zap.Duration("retry_in", delay),
		)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (c *Channel) runConsumerSession(ctx context.Context, eventKey, identity string, onEvent func(context.Context, sdk.Event)) (ready, rotated bool) {
	cmd := exec.Command(c.bin, "event", "consume", eventKey, "--as", identity) // #nosec G204 -- configured lark-cli binary
	cmd.Env = larkEnv()
	// Keep stdin open so lark-cli does not interpret EOF as a shutdown signal.
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return false, false
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return false, false
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return false, false
	}
	startedAt := time.Now().UTC()
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		c.recordStreamExit(false, false, err, time.Now().UTC())
		logger.Warn(ctx, "failed starting feishu event consumer", zap.String("event_key", eventKey), zap.Error(err))
		return false, false
	}
	childPID := 0
	if cmd.Process != nil {
		childPID = cmd.Process.Pid
		c.registerActiveChild(eventKey, childPID)
	}
	defer c.unregisterActiveChild(eventKey, childPID)

	var (
		lastActivityNano atomic.Int64
		wasRotated       atomic.Bool
	)
	lastActivityNano.Store(startedAt.UnixNano())

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			c.terminateOwnedChild(ctx, eventKey, cmd, childPID, stdinPipe, doneCh)
		case <-doneCh:
		}
	}()
	c.startLeaseMonitor(ctx, eventKey, cmd, childPID, startedAt, &lastActivityNano, stdinPipe, doneCh, &wasRotated)

	var (
		sawReady bool
		readyMu  sync.Mutex
		errDone  = make(chan struct{})
	)
	go func() {
		defer close(errDone)
		errScanner := bufio.NewScanner(stderr)
		errScanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for errScanner.Scan() {
			line := strings.TrimSpace(errScanner.Text())
			if line == "" {
				continue
			}
			now := time.Now().UTC()
			if strings.Contains(line, "ready event_key=") || strings.Contains(line, `"type":"ready"`) {
				lastActivityNano.Store(now.UnixNano())
				c.recordStreamReady(eventKey, now)
				readyMu.Lock()
				sawReady = true
				readyMu.Unlock()
			} else {
				c.recordStreamStderr(line, now)
			}
			logger.Info(ctx, "feishu event consumer status",
				zap.String("event_key", eventKey),
				zap.String("detail", logger.RedactSecrets(line)),
			)
		}
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		now := time.Now().UTC()
		lastActivityNano.Store(now.UnixNano())
		if strings.Contains(line, `"type":"ready"`) {
			c.recordStreamReady(eventKey, now)
			readyMu.Lock()
			sawReady = true
			readyMu.Unlock()
			continue
		}
		c.recordStreamActivity(now)
		if ev, ok := ParseInboundEventWithBotAndOwners(eventKey, line, c.cfg.BotOpenID, c.ownerIDSet()); ok && onEvent != nil {
			evCtx, _ := logger.EnsureRequestID(ctx, "feishu")
			ev.RequestID = logger.RequestIDFromContext(evCtx)
			onEvent(evCtx, ev)
		}
	}
	<-errDone
	waitErr := cmd.Wait()
	close(doneCh)
	_ = stdinPipe.Close()

	readyMu.Lock()
	ready = sawReady
	readyMu.Unlock()
	rotated = wasRotated.Load()
	if ctx.Err() == nil {
		c.recordStreamExit(ready, rotated, waitErr, time.Now().UTC())
	}
	return ready, rotated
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
		state := sdk.HealthWarning
		if IsAuthExpiredError(err.Error()) {
			state = sdk.HealthDanger
		}
		c.recordAuthCheckResult(state, err.Error(), time.Now().UTC())
		return sdk.HealthReport{
			Name:       c.Name(),
			Kind:       string(sdk.PluginKindChannel),
			State:      state,
			Detail:     logger.RedactSecrets(err.Error()),
			ActionHint: feishuAuthRefreshHint,
		}
	}
	mode := "wrapper"
	if c.isNative {
		mode = "native-go"
	}
	now := time.Now().UTC()
	state, oauthDetail, hint := EvaluateOAuthHealth(authRes, c.cfg.WarnHours, now)
	c.recordAuthCheckResult(state, oauthDetail, now)
	if state == sdk.HealthHealthy {
		if snap := c.HealthSnapshot(); snap.AuthExpired {
			return sdk.HealthReport{
				Name:       c.Name(),
				Kind:       string(sdk.PluginKindChannel),
				State:      sdk.HealthDanger,
				Detail:     snap.LastError,
				ActionHint: snap.ActionHint,
			}
		}
	}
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
		{Command: "menu", Description: "Open interactive XTwin control menu (0-Token)"},
		{Command: "digest", Description: "Summarize pending draft replies and approvals (0-Token)"},
		{Command: "gate", Description: "Inspect or switch approval gate (AUTO|AUTO_LOW_RISK|ALL_MANUAL)"},
		{Command: "engine", Description: "Inspect or switch active executor backend (0-Token)"},
		{Command: "radar", Description: "Inspect or switch mention radar policy (DM_DRAFT|AUTO_LOW_RISK|OFF)"},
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
	return runLarkJSON(c.withFallbackLimiter(ctx), c.bin, c.execFn, args, stdin)
}

// HasActorActivitySince implements sdk.ThreadActivityReader via read-only `lark-cli im +chat-messages-list`
// when channels.feishu.radar_poll_history is enabled.
func (c *Channel) HasActorActivitySince(ctx context.Context, threadID, afterMessageID string, afterTime time.Time, actorIDs []string) (bool, string, error) {
	if c == nil || !c.cfg.RadarPollHistory {
		return false, "", nil
	}
	chatID := strings.TrimSpace(threadID)
	if chatID == "" || len(actorIDs) == 0 {
		return false, "", nil
	}
	actors := make(map[string]struct{}, len(actorIDs))
	for _, id := range actorIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			actors[trimmed] = struct{}{}
		}
	}
	if len(actors) == 0 {
		return false, "", nil
	}

	refMsgID := strings.TrimSpace(afterMessageID)
	args := []string{
		"im", "+chat-messages-list",
		"--as", identityBot,
		"--chat-id", chatID,
		"--page-size", "20",
	}
	if !afterTime.IsZero() {
		startTime := afterTime.UTC()
		if refMsgID != "" {
			startTime = startTime.Add(-15 * time.Minute)
		}
		args = append(args, "--start", startTime.Format(time.RFC3339))
	}
	args = append(args, "--json")

	res, err := c.runJSON(ctx, args, "")
	if err != nil {
		return false, "", err
	}
	items := extractFeishuHistoryItems(res)
	floor := afterTime.UTC().Truncate(time.Second)
	botID := strings.TrimSpace(c.cfg.BotOpenID)

	for _, item := range items {
		msgID, _ := item["message_id"].(string)
		if msgID == "" {
			msgID, _ = item["id"].(string)
		}
		if msgID != "" && msgID == refMsgID {
			if reactorID := findFeishuReactionActor(item, actors, botID); reactorID != "" {
				return true, reactorID, nil
			}
			continue
		}
		senderID, senderType := extractFeishuHistorySender(item)
		stLower := strings.ToLower(strings.TrimSpace(senderType))
		if stLower == identityBot || stLower == senderTypeApp || (botID != "" && senderID == botID) {
			continue
		}
		if _, match := actors[senderID]; !match {
			continue
		}
		parentID, _ := item["parent_id"].(string)
		if refMsgID != "" && strings.TrimSpace(parentID) == refMsgID {
			return true, senderID, nil
		}
		if !floor.IsZero() {
			ts, ok := parseFeishuMessageTime(item)
			if !ok || ts.UTC().Truncate(time.Second).Before(floor) {
				continue
			}
		}
		return true, senderID, nil
	}
	return false, "", nil
}

// DownloadAttachment implements sdk.AttachmentDownloader for Feishu image resources
// via `lark-cli im +messages-resources-download`.
func (c *Channel) DownloadAttachment(ctx context.Context, ev sdk.Event, att sdk.AttachmentRef, maxBytes int64) ([]byte, string, error) {
	if maxBytes <= 0 {
		maxBytes = 6 * 1024 * 1024
	}
	fileKey := strings.TrimSpace(att.FileID)
	if fileKey == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("feishu attachment requires file_id (image_key)")
	}
	msgID := ""
	if ev.Metadata != nil {
		msgID = strings.TrimSpace(ev.Metadata[sdk.MetaKeyMessageID])
	}
	if msgID == "" {
		msgID = strings.TrimSpace(ev.ID)
	}
	if msgID == "" {
		return nil, "", errcode.ErrParamMissing.WithMsg("feishu attachment download requires message_id")
	}

	tmpDir, err := os.MkdirTemp("", "xtwin-feishu-att-*")
	if err != nil {
		return nil, "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	relOut := "resource.bin"
	resType := sdk.AttachmentKindImage
	if strings.EqualFold(strings.TrimSpace(att.Kind), sdk.AttachmentKindFile) {
		resType = sdk.AttachmentKindFile
	}
	args := []string{
		"im", "+messages-resources-download",
		"--as", identityBot,
		"--message-id", msgID,
		"--file-key", fileKey,
		"--type", resType,
		"--output", relOut,
		"--json",
	}
	if _, err := runLarkJSONInDir(c.withFallbackLimiter(ctx), c.bin, tmpDir, c.execFn, args, ""); err != nil {
		return nil, "", err
	}
	target := resolveDownloadedTempFile(tmpDir, relOut)
	f, err := os.Open(target) // #nosec G304 -- file written inside dedicated temporary directory
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, "", errcode.ErrExecutorFailed.Wrap(err)
	}
	mimeType := strings.TrimSpace(att.MimeType)
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	return data, mimeType, nil
}

func resolveDownloadedTempFile(tmpDir, preferredRel string) string {
	direct := filepath.Join(tmpDir, preferredRel)
	if fi, err := os.Lstat(direct); err == nil && fi.Mode().IsRegular() {
		return direct
	}
	entries, err := os.ReadDir(tmpDir)
	if err == nil {
		for _, ent := range entries {
			if !ent.IsDir() && ent.Type().IsRegular() {
				return filepath.Join(tmpDir, ent.Name())
			}
		}
	}
	return direct
}

func runLarkJSON(ctx context.Context, bin string, execFn ExecFunc, args []string, stdin string) (map[string]any, error) {
	return runLarkJSONInDir(ctx, bin, "", execFn, args, stdin)
}

func runLarkJSONInDir(ctx context.Context, bin, dir string, execFn ExecFunc, args []string, stdin string) (map[string]any, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
	}
	release, acqErr := sdk.AcquireSubprocess(ctx)
	if acqErr != nil {
		return nil, acqErr
	}
	defer release()

	var stdout, stderr string
	var err error
	if execFn != nil {
		stdout, stderr, err = execFn(ctx, bin, args, stdin)
	} else {
		cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- configured lark-cli sidecar binary
		if dir != "" {
			cmd.Dir = dir
		}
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
	if s := strings.TrimSpace(configured); s != "" && s != "lark-cli" {
		if info, err := os.Stat(s); err == nil && !info.IsDir() {
			if isNativeBinary(s) {
				return s, true
			}
			if resolved, rErr := filepath.EvalSymlinks(s); rErr == nil {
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
			return s, false
		}
		return s, false
	}
	home, _ := os.UserHomeDir()
	candidates := make([]string, 0, 8)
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
