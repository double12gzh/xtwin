package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

// BuildSSHArgs constructs hardened parameterized `ssh` arguments using cfg.Readonly,
// short `ControlPath=~/.xtwin/ssh-ctl/%C`, and explicit `["sh", "-c", quoted]` remote invocation.
func BuildSSHArgs(cfg config.RemoteNodeConfig) ([]string, error) {
	return BuildSSHArgsForMode(cfg, cfg.Readonly)
}

// BuildSSHArgsForMode constructs hardened parameterized `ssh` arguments for an explicit readonly/readwrite session.
func BuildSSHArgsForMode(cfg config.RemoteNodeConfig, readonly bool) ([]string, error) {
	bin := strings.TrimSpace(cfg.XTwinBin)
	if bin == "" {
		bin = "xtwin"
	}
	if strings.HasPrefix(bin, "-") || !reSafePathArg.MatchString(bin) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node xtwin_bin %q", cfg.XTwinBin))
	}

	args, dest, err := buildHardenedSSHBaseArgs(cfg)
	if err != nil {
		return nil, err
	}

	remoteTokens, err := buildRemoteNodeCommandTokens(bin, cfg, readonly)
	if err != nil {
		return nil, err
	}

	innerCmd := strings.Join(remoteTokens, " ")
	args = append(args, "--", dest, "sh", "-c", shellSingleQuote(innerCmd))
	return args, nil
}

func buildHardenedSSHBaseArgs(cfg config.RemoteNodeConfig) ([]string, string, error) {
	host := strings.TrimSpace(cfg.Host)
	if host == "" || strings.HasPrefix(host, "-") || !reSafeSSHIdent.MatchString(host) {
		return nil, "", errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node host %q", cfg.Host))
	}
	user := strings.TrimSpace(cfg.User)
	if user != "" && (strings.HasPrefix(user, "-") || !reSafeSSHIdent.MatchString(user)) {
		return nil, "", errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node user %q", cfg.User))
	}
	ctlPath, err := validateControlPath(cfg.ControlPath)
	if err != nil {
		return nil, "", err
	}

	args := []string{
		"-T",
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60s",
		"-o", "ControlPath=" + ctlPath,
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
	}
	if cfg.Port > 0 {
		args = append(args, "-p", strconv.Itoa(cfg.Port))
	}
	if idFile := strings.TrimSpace(cfg.IdentityFile); idFile != "" {
		if strings.HasPrefix(idFile, "-") {
			return nil, "", errcode.ErrConfigInvalid.WithMsg("identity_file must not start with '-'")
		}
		args = append(args, "-i", idFile)
	}

	dest := host
	if user != "" {
		dest = user + "@" + host
	}
	return args, dest, nil
}

func validateControlPath(raw string) (string, error) {
	ctl := strings.TrimSpace(raw)
	if ctl == "" {
		ctl = defaultControlPath
	}
	if strings.HasPrefix(ctl, "-") || strings.ContainsAny(ctl, " \t\r\n\x00") {
		return "", errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid ssh control_path %q", raw))
	}
	effectiveLen := len(ctl)
	if strings.Contains(ctl, "%C") {
		effectiveLen += expandedCTokenLen - len("%C")
	}
	if strings.HasPrefix(ctl, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			effectiveLen += len(home) - 1
		}
	}
	if effectiveLen > maxUnixSocketPathLen {
		return "", errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("ssh control_path %q exceeds macOS %d-byte Unix socket limit", ctl, maxUnixSocketPathLen))
	}
	return ctl, nil
}

func buildRemoteNodeCommandTokens(bin string, cfg config.RemoteNodeConfig, readonly bool) ([]string, error) {
	tokens := []string{shellSingleQuoteIfNeeded(bin), "node", "--stdio"}
	if cfg.HasDualRoots() {
		repoRoots := cfg.EffectiveRepoRoots()
		wtRoots := cfg.EffectiveWorktreeRoots()
		if len(repoRoots) == 0 && len(wtRoots) == 0 {
			return nil, errcode.ErrConfigInvalid.WithMsg("remote node dual-root config has no valid roots")
		}
		for _, r := range repoRoots {
			if err := validateSafeRootArg(r, "allowed_repo_roots"); err != nil {
				return nil, err
			}
			tokens = append(tokens, "--allowed-repo-roots", shellSingleQuoteIfNeeded(r))
		}
		for _, w := range wtRoots {
			if err := validateSafeRootArg(w, "allowed_worktree_roots"); err != nil {
				return nil, err
			}
			tokens = append(tokens, "--allowed-worktree-roots", shellSingleQuoteIfNeeded(w))
		}
	} else {
		root := strings.TrimSpace(cfg.AllowedRoot)
		if err := validateSafeRootArg(root, "allowed_root"); err != nil {
			return nil, err
		}
		tokens = append(tokens, "--allowed-root", shellSingleQuoteIfNeeded(root))
	}
	if readonly {
		tokens = append(tokens, "--readonly")
	}
	return tokens, nil
}

func validateSafeRootArg(root, field string) error {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || !reSafePathArg.MatchString(trimmed) {
		return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node %s %q", field, root))
	}
	return nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func shellSingleQuoteIfNeeded(s string) string {
	if reSafePathArg.MatchString(s) && !strings.HasPrefix(s, "~") {
		return s
	}
	return shellSingleQuote(s)
}

func isReadonlyMethod(method string) bool {
	switch method {
	case MethodPing,
		MethodFSRead,
		MethodFSList,
		MethodGitStatus,
		MethodGitDiff,
		MethodGitLog,
		MethodGitCheckCommits,
		MethodRepoInventory,
		MethodTaskAttach,
		MethodTaskStatus:
		return true
	default:
		return false
	}
}

// RemoteNodeClient aliases Client for external callers.
type RemoteNodeClient = Client

// Client manages separate read-only and read-write persistent NDJSON-RPC sessions
// to a local subprocess, SSH `xtwin node --stdio`, or local Unix socket `xtwin node --unix-socket` server.
type Client struct {
	name string
	cfg  config.RemoteNodeConfig

	roSession *rpcSession
	rwSession *rpcSession
}

type rpcSession struct {
	name     string
	cfg      config.RemoteNodeConfig
	readonly bool

	mu     sync.Mutex
	cmd    *exec.Cmd
	conn   net.Conn
	writer io.WriteCloser
	reader *bufio.Reader
	seq    atomic.Int64
}

// NewClient validates cfg and returns a lazy-connecting split-session RemoteNodeClient.
func NewClient(name string, cfg config.RemoteNodeConfig) (*Client, error) {
	hasUnix := strings.TrimSpace(cfg.UnixSocket) != ""
	if len(cfg.Command) == 0 && !hasUnix {
		if _, err := BuildSSHArgsForMode(cfg, true); err != nil {
			return nil, err
		}
	}
	if len(cfg.Command) == 0 && hasUnix {
		if _, err := validateSocketPathFormat(cfg.UnixSocket); err != nil {
			return nil, err
		}
	}
	cleanName := strings.TrimSpace(name)
	return &Client{
		name: cleanName,
		cfg:  cfg,
		roSession: &rpcSession{
			name:     cleanName,
			cfg:      cfg,
			readonly: true,
		},
		rwSession: &rpcSession{
			name:     cleanName,
			cfg:      cfg,
			readonly: false,
		},
	}, nil
}

func ensureSSHControlDir(rawControlPath string) {
	ctl := strings.TrimSpace(rawControlPath)
	if ctl == "" {
		ctl = defaultControlPath
	}
	if strings.HasPrefix(ctl, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return
		}
		ctl = filepath.Join(home, strings.TrimPrefix(ctl, "~/"))
	}
	dir := filepath.Dir(ctl)
	if lfi, err := os.Lstat(dir); err == nil && lfi.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = os.MkdirAll(dir, 0o700)
	_ = os.Chmod(dir, 0o700)
}

func (s *rpcSession) ensureControlDir() {
	if len(s.cfg.Command) > 0 {
		return
	}
	ensureSSHControlDir(s.cfg.ControlPath)
}

func (s *rpcSession) ensureStartedLocked(ctx context.Context) error {
	if s.writer != nil && s.reader != nil {
		return nil
	}
	if len(s.cfg.Command) == 0 && strings.TrimSpace(s.cfg.UnixSocket) != "" {
		conn, err := dialVerifiedUnixSocket(ctx, s.cfg.UnixSocket)
		if err != nil {
			return err
		}
		s.conn = conn
		s.writer = conn
		s.reader = bufio.NewReaderSize(conn, maxRPCLineBytes)
		return nil
	}

	var (
		bin  string
		args []string
	)
	if len(s.cfg.Command) > 0 {
		bin = s.cfg.Command[0]
		args = s.cfg.Command[1:]
	} else {
		s.ensureControlDir()
		sshArgs, err := BuildSSHArgsForMode(s.cfg, s.readonly)
		if err != nil {
			return err
		}
		bin = "ssh"
		args = sshArgs
	}

	cmd := exec.Command(bin, args...) // #nosec G204 -- validated ssh or configured test subprocess command
	cmd.Env = gitutil.CleanGitEnv(os.Environ())
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return err
	}
	s.cmd = cmd
	s.writer = stdinPipe
	s.reader = bufio.NewReaderSize(stdoutPipe, maxRPCLineBytes)
	return nil
}

func (s *rpcSession) resetLocked() {
	if s.writer != nil {
		_ = s.writer.Close()
		s.writer = nil
	}
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
	if s.cmd != nil {
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		_ = s.cmd.Wait()
		s.cmd = nil
	}
	s.reader = nil
}

func (s *rpcSession) call(ctx context.Context, method string, params any, dst any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	attempts := 1
	if s.readonly {
		attempts = 2
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if err := s.ensureStartedLocked(ctx); err != nil {
			var ec *errcode.ErrCode
			var startErr error
			if errors.As(err, &ec) && ec != nil {
				startErr = errcode.ErrExecutorFailed.
					WithMsg(fmt.Sprintf("failed starting remote node %q: %s", s.name, logger.RedactSecrets(err.Error()))).
					Wrap(err)
			} else {
				startErr = errcode.ErrExecutorFailed.
					WithMsg(fmt.Sprintf("failed starting remote node %q: %s", s.name, logger.RedactSecrets(err.Error()))).
					Wrap(errcode.ErrEffectRejected)
			}
			if s.readonly && attempt+1 < attempts && !errors.Is(err, errcode.ErrSecurityHighRisk) && !errors.Is(err, errcode.ErrUnauthorized) {
				s.resetLocked()
				lastErr = startErr
				continue
			}
			return startErr
		}

		retriable, err := s.callOnceLocked(ctx, method, params, dst)
		if err == nil {
			return nil
		}
		lastErr = err
		if s.readonly && retriable && attempt+1 < attempts && ctx.Err() == nil {
			continue
		}
		return err
	}
	return lastErr
}

func (s *rpcSession) callOnceLocked(ctx context.Context, method string, params any, dst any) (retriable bool, err error) {
	id := s.seq.Add(1)
	var rawParams json.RawMessage
	if params != nil {
		b, mErr := json.Marshal(params)
		if mErr != nil {
			return false, errcode.ErrInternal.Wrap(mErr)
		}
		rawParams = b
	}
	reqBytes, mErr := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  rawParams,
	})
	if mErr != nil {
		return false, errcode.ErrInternal.Wrap(mErr)
	}
	reqBytes = append(reqBytes, '\n')

	type readResult struct {
		line string
		err  error
	}
	done := make(chan readResult, 1)
	writer := s.writer
	reader := s.reader
	go func() {
		if _, wErr := writer.Write(reqBytes); wErr != nil {
			done <- readResult{err: wErr}
			return
		}
		line, rErr := reader.ReadString('\n')
		done <- readResult{line: line, err: rErr}
	}()

	select {
	case <-ctx.Done():
		s.resetLocked()
		if !s.readonly {
			return false, errcode.ErrEffectUncertain.
				WithMsg(fmt.Sprintf("remote node %q write %s interrupted: %s", s.name, method, logger.RedactSecrets(ctx.Err().Error()))).
				Wrap(ctx.Err())
		}
		return false, ctx.Err()
	case out := <-done:
		if out.err != nil {
			s.resetLocked()
			return true, s.wrapTransportFailure(method, out.err)
		}
		var resp rpcResponse
		if jErr := json.Unmarshal([]byte(strings.TrimSpace(out.line)), &resp); jErr != nil {
			s.resetLocked()
			return true, s.wrapTransportFailure(method, fmt.Errorf("invalid JSON-RPC response: %w", jErr))
		}
		if resp.ID != id {
			s.resetLocked()
			return true, s.wrapTransportFailure(method, fmt.Errorf("mismatched JSON-RPC response id %d (expected %d)", resp.ID, id))
		}
		if resp.Error != nil {
			return false, decodeRPCError(resp.Error)
		}
		if dst != nil && len(resp.Result) > 0 {
			if uErr := json.Unmarshal(resp.Result, dst); uErr != nil {
				return false, errcode.ErrInternal.Wrap(uErr)
			}
		}
		return false, nil
	}
}

func (s *rpcSession) wrapTransportFailure(method string, cause error) error {
	redacted := logger.RedactSecrets(cause.Error())
	if !s.readonly {
		return errcode.ErrEffectUncertain.
			WithMsg(fmt.Sprintf("remote node %q write %s disconnected (%s); outcome uncertain", s.name, method, redacted)).
			Wrap(cause)
	}
	return errcode.ErrExecutorFailed.
		WithMsg(fmt.Sprintf("remote node %q I/O failed: %s", s.name, redacted)).
		Wrap(cause)
}

func decodeRPCError(re *rpcError) error {
	msg := logger.RedactSecrets(re.Message)
	switch re.Category {
	case catSecurityHighRisk:
		return errcode.ErrSecurityHighRisk.WithMsg(msg).Wrap(errcode.ErrEffectRejected)
	case catGateBlocked:
		return errcode.ErrGateBlocked.WithMsg(msg).Wrap(errcode.ErrEffectRejected)
	case catEffectRejected:
		return errcode.ErrEffectRejected.WithMsg(msg)
	case catUnauthorized:
		return errcode.ErrUnauthorized.WithMsg(msg)
	case catParamInvalid:
		return errcode.ErrParamInvalid.WithMsg(msg)
	case catParamMissing:
		return errcode.ErrParamMissing.WithMsg(msg)
	case catConfigInvalid:
		return errcode.ErrConfigInvalid.WithMsg(msg)
	case catTaskNotFound:
		return errcode.ErrTaskNotFound.WithMsg(msg)
	default:
		return errcode.ErrExecutorFailed.WithMsg(msg)
	}
}

func (s *rpcSession) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
}

func (c *Client) call(ctx context.Context, method string, params any, dst any) error {
	if isReadonlyMethod(method) {
		return c.roSession.call(ctx, method, params, dst)
	}
	if c.cfg.Readonly {
		return errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("readonly node %q prohibits mutating method %s", c.name, method))
	}
	return c.rwSession.call(ctx, method, params, dst)
}

// Close shuts down both read-only and read-write stdio/SSH subprocesses cleanly.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.roSession.close()
	c.rwSession.close()
	return nil
}

// Ping invokes `node.ping` on the read-only session.
func (c *Client) Ping(ctx context.Context) (PingResult, error) {
	var res PingResult
	err := c.call(ctx, MethodPing, nil, &res)
	return res, err
}

// ReadFile invokes `fs.read` with bounded offset and limit on the read-only session.
func (c *Client) ReadFile(ctx context.Context, relPath string, offset int64, limit int) (ReadFileResult, error) {
	var res ReadFileResult
	err := c.call(ctx, MethodFSRead, map[string]any{
		"path":   relPath,
		"offset": offset,
		"limit":  limit,
	}, &res)
	return res, err
}

// ListDir invokes `fs.list` on the read-only session.
func (c *Client) ListDir(ctx context.Context, relPath string) ([]DirEntry, error) {
	var res []DirEntry
	err := c.call(ctx, MethodFSList, map[string]any{"path": relPath}, &res)
	return res, err
}

// GitStatus invokes `git.status` on the read-only session.
func (c *Client) GitStatus(ctx context.Context, repoRel string) (string, error) {
	var res textOutputResult
	err := c.call(ctx, MethodGitStatus, map[string]any{"repo": repoRel}, &res)
	return res.Output, err
}

// GitDiff invokes `git.diff` on the read-only session.
func (c *Client) GitDiff(ctx context.Context, repoRel, baseRef, filePath string) (string, error) {
	var res textOutputResult
	err := c.call(ctx, MethodGitDiff, map[string]any{
		"repo": repoRel,
		"base": baseRef,
		"path": filePath,
	}, &res)
	return res.Output, err
}

// GitLog invokes `git.log` on the read-only session.
func (c *Client) GitLog(ctx context.Context, repoRel string, limit int) (string, error) {
	var res textOutputResult
	err := c.call(ctx, MethodGitLog, map[string]any{
		"repo":  repoRel,
		"limit": limit,
	}, &res)
	return res.Output, err
}

// GitFetch invokes `git.fetch` on the non-readonly write session.
func (c *Client) GitFetch(ctx context.Context, params GitFetchParams) (GitFetchResult, error) {
	var res GitFetchResult
	err := c.call(ctx, MethodGitFetch, params, &res)
	return res, err
}

// GitSwitchOrWorktree invokes `git.SwitchOrWorktree` on the write session.
func (c *Client) GitSwitchOrWorktree(ctx context.Context, params SwitchOrWorktreeParams) (SwitchOrWorktreeResult, error) {
	var res SwitchOrWorktreeResult
	err := c.call(ctx, MethodGitSwitchOrWorktree, params, &res)
	return res, err
}

// GitWorktreeAdd invokes `git.worktree_add` on the write session.
func (c *Client) GitWorktreeAdd(ctx context.Context, params WorktreeAddParams) (WorktreeAddResult, error) {
	var res WorktreeAddResult
	err := c.call(ctx, MethodGitWorktreeAdd, params, &res)
	return res, err
}

// GitWorktreeCleanup invokes `git.worktree_cleanup` on the write session.
func (c *Client) GitWorktreeCleanup(ctx context.Context, params WorktreeCleanupParams) (WorktreeCleanupResult, error) {
	var res WorktreeCleanupResult
	err := c.call(ctx, MethodGitWorktreeCleanup, params, &res)
	return res, err
}

// GitCheckCommits invokes `git.check_commits` on the read-only session.
func (c *Client) GitCheckCommits(ctx context.Context, params CheckCommitsParams) (CheckCommitsResult, error) {
	var res CheckCommitsResult
	err := c.call(ctx, MethodGitCheckCommits, params, &res)
	return res, err
}

// GitPush invokes `review_sha`-verified `git.push --force-with-lease` on the write session.
func (c *Client) GitPush(ctx context.Context, params GitPushParams) (GitPushResult, error) {
	if strings.TrimSpace(params.ReviewSHA) == "" {
		return GitPushResult{}, errcode.ErrGateBlocked.
			WithMsg("git.push requires non-empty review_sha").
			Wrap(errcode.ErrEffectRejected)
	}
	var res GitPushResult
	err := c.call(ctx, MethodGitPush, params, &res)
	return res, err
}

// RepoInventory invokes `repo.inventory` on the read-only session.
func (c *Client) RepoInventory(ctx context.Context, params RepoInventoryParams) (RepoInventoryResult, error) {
	var res RepoInventoryResult
	err := c.call(ctx, MethodRepoInventory, params, &res)
	return res, err
}

// TaskStart launches a detached subprocess on the node host and returns its handle.
func (c *Client) TaskStart(ctx context.Context, params TaskStartParams) (TaskStartResult, error) {
	var res TaskStartResult
	err := c.call(ctx, MethodTaskStart, params, &res)
	return res, err
}

// TaskAttach drains buffered output chunks since AfterSeq and returns completion status and usage.
func (c *Client) TaskAttach(ctx context.Context, params TaskAttachParams) (TaskAttachResult, error) {
	var res TaskAttachResult
	err := c.call(ctx, MethodTaskAttach, params, &res)
	return res, err
}

// TaskStatus queries the current execution status, ring-buffer watermarks, and usage of a detached task.
func (c *Client) TaskStatus(ctx context.Context, handle string) (TaskStatusResult, error) {
	var res TaskStatusResult
	err := c.call(ctx, MethodTaskStatus, TaskStatusParams{Handle: handle}, &res)
	return res, err
}

// TaskCancel terminates a running detached task handle on the write session.
func (c *Client) TaskCancel(ctx context.Context, params TaskCancelParams) (TaskCancelResult, error) {
	var res TaskCancelResult
	err := c.call(ctx, MethodTaskCancel, params, &res)
	return res, err
}
