// Package node implements XTwin's controlled pure-Go NDJSON-RPC remote node server (`xtwin node --stdio`)
// and SSH/subprocess client (`RemoteNodeClient`) + MCP-compatible `sdk.ToolProvider` with strict path confinement.
package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MethodPing checks remote node liveness and confinement metadata.
	MethodPing = "node.ping"
	// MethodFSRead reads a bounded byte slice from a regular file inside --allowed-root.
	MethodFSRead = "fs.read"
	// MethodFSList lists directory entries inside --allowed-root.
	MethodFSList = "fs.list"
	// MethodGitStatus runs parameterized `git status --porcelain=v1 -b` inside a confined repo.
	MethodGitStatus = "git.status"
	// MethodGitDiff runs parameterized `git diff` inside a confined repo.
	MethodGitDiff = "git.diff"
	// MethodGitLog runs parameterized `git log` inside a confined repo.
	MethodGitLog = "git.log"
	// MethodGitSwitchOrWorktree switches branches or creates a confined worktree (blocked when --readonly).
	MethodGitSwitchOrWorktree = "git.SwitchOrWorktree"
	methodGitSwitchLower      = "git.switch_or_worktree"

	defaultReadLimitBytes = 64 * 1024
	maxReadLimitBytes     = 256 * 1024
	maxRPCLineBytes       = 2 * 1024 * 1024
	defaultGitLogLimit    = 20
	maxGitLogLimit        = 100
)

var (
	reSafeSSHIdent = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reSafePathArg  = regexp.MustCompile(`^[A-Za-z0-9._/@:~-]+$`)
	reSafeGitRef   = regexp.MustCompile(`^[A-Za-z0-9._/~^-]+$`)
)

// ServerOptions configures an `xtwin node --stdio` NDJSON-RPC server loop.
type ServerOptions struct {
	AllowedRoot string
	Readonly    bool
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// PingResult reports node readiness and active confinement settings.
type PingResult struct {
	OK          bool   `json:"ok"`
	AllowedRoot string `json:"allowed_root"`
	Readonly    bool   `json:"readonly"`
}

// ReadFileResult holds a bounded slice returned by `fs.read`.
type ReadFileResult struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Offset    int64  `json:"offset"`
	BytesRead int    `json:"bytes_read"`
	TotalSize int64  `json:"total_size"`
	EOF       bool   `json:"eof"`
}

// DirEntry describes one entry returned by `fs.list`.
type DirEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

// SwitchOrWorktreeParams specifies parameters for `git.SwitchOrWorktree`.
type SwitchOrWorktreeParams struct {
	Repo     string `json:"repo"`
	Branch   string `json:"branch"`
	Worktree string `json:"worktree,omitempty"`
	Create   bool   `json:"create,omitempty"`
}

// SwitchOrWorktreeResult summarizes a completed branch switch or worktree creation.
type SwitchOrWorktreeResult struct {
	Branch       string `json:"branch"`
	WorktreePath string `json:"worktree_path,omitempty"`
}

type textOutputResult struct {
	Output string `json:"output"`
}

// ServeStdio runs a pure-Go NDJSON-RPC 2.0 server loop over in and out strictly confined to opts.AllowedRoot.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, opts ServerOptions) error {
	rawRoot := strings.TrimSpace(opts.AllowedRoot)
	if rawRoot == "" {
		return errcode.ErrParamMissing.WithMsg("--allowed-root is required for xtwin node --stdio")
	}
	absRoot, err := filepath.Abs(rawRoot)
	if err != nil {
		return errcode.ErrParamInvalid.WithMsg("invalid --allowed-root path").Wrap(err)
	}
	evalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed resolving --allowed-root %q: %v", absRoot, err)).Wrap(err)
	}
	info, err := os.Stat(evalRoot)
	if err != nil || !info.IsDir() {
		return errcode.ErrParamInvalid.WithMsg("--allowed-root must be an existing directory")
	}

	srv := &stdioServer{
		allowedRoot: filepath.Clean(evalRoot),
		readonly:    opts.Readonly,
	}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), maxRPCLineBytes)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if jErr := json.Unmarshal([]byte(line), &req); jErr != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}
		resp := srv.dispatch(ctx, req)
		if wErr := enc.Encode(resp); wErr != nil {
			return wErr
		}
	}
	return scanner.Err()
}

type stdioServer struct {
	allowedRoot string
	readonly    bool
}

func (s *stdioServer) dispatch(ctx context.Context, req rpcRequest) rpcResponse {
	var (
		res any
		err error
	)
	switch req.Method {
	case MethodPing:
		res = PingResult{
			OK:          true,
			AllowedRoot: s.allowedRoot,
			Readonly:    s.readonly,
		}
	case MethodFSRead:
		res, err = s.handleFSRead(req.Params)
	case MethodFSList:
		res, err = s.handleFSList(req.Params)
	case MethodGitStatus:
		res, err = s.handleGitStatus(ctx, req.Params)
	case MethodGitDiff:
		res, err = s.handleGitDiff(ctx, req.Params)
	case MethodGitLog:
		res, err = s.handleGitLog(ctx, req.Params)
	case MethodGitSwitchOrWorktree, methodGitSwitchLower:
		res, err = s.handleGitSwitchOrWorktree(ctx, req.Params)
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("unknown method %q", req.Method)},
		}
	}
	if err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32000, Message: logger.RedactSecrets(err.Error())},
		}
	}
	raw, mErr := json.Marshal(res)
	if mErr != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32603, Message: "failed encoding response"},
		}
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  raw,
	}
}

func (s *stdioServer) resolveConfinedExisting(relOrSub string) (string, error) {
	p := strings.TrimSpace(relOrSub)
	if p == "" {
		p = "."
	}
	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(s.allowedRoot, p))
	}
	if !isWithinRoot(s.allowedRoot, candidate) {
		return "", errcode.ErrSecurityHighRisk.WithMsg("path escapes allowed-root")
	}
	lfi, err := os.Lstat(candidate)
	if err != nil {
		return "", err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		evalTarget, evalErr := filepath.EvalSymlinks(candidate)
		if evalErr != nil || !isWithinRoot(s.allowedRoot, filepath.Clean(evalTarget)) {
			return "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed-root")
		}
		return filepath.Clean(evalTarget), nil
	}
	evalTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	cleanEval := filepath.Clean(evalTarget)
	if !isWithinRoot(s.allowedRoot, cleanEval) {
		return "", errcode.ErrSecurityHighRisk.WithMsg("resolved path escapes allowed-root")
	}
	return cleanEval, nil
}

func (s *stdioServer) resolveConfinedNewTarget(relOrSub string) (string, error) {
	p := strings.TrimSpace(relOrSub)
	if p == "" || p == "." {
		return "", errcode.ErrParamInvalid.WithMsg("target path is required")
	}
	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(s.allowedRoot, p))
	}
	if !isWithinRoot(s.allowedRoot, candidate) || candidate == s.allowedRoot {
		return "", errcode.ErrSecurityHighRisk.WithMsg("target path escapes allowed-root")
	}
	parent := filepath.Dir(candidate)
	if mkErr := os.MkdirAll(parent, 0o750); mkErr != nil {
		return "", mkErr
	}
	evalParent, err := filepath.EvalSymlinks(parent)
	if err != nil || !isWithinRoot(s.allowedRoot, filepath.Clean(evalParent)) {
		return "", errcode.ErrSecurityHighRisk.WithMsg("target parent directory escapes allowed-root")
	}
	return filepath.Join(filepath.Clean(evalParent), filepath.Base(candidate)), nil
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *stdioServer) handleFSRead(rawParams json.RawMessage) (ReadFileResult, error) {
	var p struct {
		Path   string `json:"path"`
		Offset int64  `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return ReadFileResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	if strings.TrimSpace(p.Path) == "" {
		return ReadFileResult{}, errcode.ErrParamMissing.WithMsg("path is required")
	}
	if p.Offset < 0 {
		return ReadFileResult{}, errcode.ErrParamInvalid.WithMsg("offset must be >= 0")
	}
	limit := p.Limit
	if limit <= 0 {
		limit = defaultReadLimitBytes
	}
	if limit > maxReadLimitBytes {
		limit = maxReadLimitBytes
	}

	resolved, err := s.resolveConfinedExisting(p.Path)
	if err != nil {
		return ReadFileResult{}, err
	}
	fi, err := os.Lstat(resolved)
	if err != nil {
		return ReadFileResult{}, err
	}
	if !fi.Mode().IsRegular() {
		return ReadFileResult{}, errcode.ErrParamInvalid.WithMsg("path must be a regular file")
	}

	f, err := os.Open(resolved) // #nosec G304 -- resolved and symlink-verified regular file inside allowedRoot
	if err != nil {
		return ReadFileResult{}, err
	}
	defer func() { _ = f.Close() }()

	fInfo, err := f.Stat()
	if err != nil {
		return ReadFileResult{}, err
	}
	if !fInfo.Mode().IsRegular() {
		return ReadFileResult{}, errcode.ErrParamInvalid.WithMsg("opened descriptor is not a regular file")
	}

	total := fInfo.Size()
	if p.Offset >= total {
		return ReadFileResult{
			Path:      p.Path,
			Content:   "",
			Offset:    p.Offset,
			BytesRead: 0,
			TotalSize: total,
			EOF:       true,
		}, nil
	}
	if _, seekErr := f.Seek(p.Offset, io.SeekStart); seekErr != nil {
		return ReadFileResult{}, seekErr
	}
	buf, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return ReadFileResult{}, err
	}
	return ReadFileResult{
		Path:      p.Path,
		Content:   string(buf),
		Offset:    p.Offset,
		BytesRead: len(buf),
		TotalSize: total,
		EOF:       p.Offset+int64(len(buf)) >= total,
	}, nil
}

func (s *stdioServer) handleFSList(rawParams json.RawMessage) ([]DirEntry, error) {
	var p struct {
		Path string `json:"path"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	resolved, err := s.resolveConfinedExisting(p.Path)
	if err != nil {
		return nil, err
	}
	dirEntries, err := os.ReadDir(resolved)
	if err != nil {
		return nil, err
	}
	out := make([]DirEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if de.Type()&os.ModeSymlink != 0 {
			continue
		}
		var sz int64
		if fi, iErr := de.Info(); iErr == nil {
			sz = fi.Size()
		}
		out = append(out, DirEntry{
			Name:  de.Name(),
			IsDir: de.IsDir(),
			Size:  sz,
		})
	}
	return out, nil
}

func (s *stdioServer) resolveSafeGitRepo(repoRel string) (string, error) {
	resolved, err := s.resolveConfinedExisting(repoRel)
	if err != nil {
		return "", err
	}
	if err := s.verifyConfinedDotGit(resolved); err != nil {
		return "", err
	}
	if err := gitutil.ScanDangerousRepoConfig(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func (s *stdioServer) verifyConfinedDotGit(startDir string) error {
	cur := filepath.Clean(startDir)
	var repoRoot, dotGitPath string
	var fi os.FileInfo
	for isWithinRoot(s.allowedRoot, cur) {
		cand := filepath.Join(cur, ".git")
		info, lErr := os.Lstat(cand)
		if lErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry must not be a symlink")
			}
			repoRoot = cur
			dotGitPath = cand
			fi = info
			break
		}
		if cur == s.allowedRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if dotGitPath == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("git repository root not found within allowed-root")
	}
	if fi.IsDir() {
		evalGit, err := filepath.EvalSymlinks(dotGitPath)
		if err != nil || !isWithinRoot(s.allowedRoot, filepath.Clean(evalGit)) {
			return errcode.ErrSecurityHighRisk.WithMsg("repository .git directory escapes allowed-root")
		}
		return nil
	}
	if !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry has unsupported file mode")
	}
	raw, err := os.ReadFile(dotGitPath) // #nosec G304 -- Lstat-verified regular .git pointer inside allowedRoot
	if err != nil {
		return err
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	firstLine = strings.TrimSpace(strings.TrimSuffix(firstLine, "\r"))
	if !strings.HasPrefix(strings.ToLower(firstLine), "gitdir:") {
		return errcode.ErrSecurityHighRisk.WithMsg("invalid .git worktree pointer file")
	}
	gitDirRef := strings.TrimSpace(firstLine[len("gitdir:"):])
	if gitDirRef == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("empty gitdir target in .git file")
	}
	gitDir := gitDirRef
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, gitDir)
	}
	evalGitDir, err := filepath.EvalSymlinks(filepath.Clean(gitDir))
	if err != nil || !isWithinRoot(s.allowedRoot, filepath.Clean(evalGitDir)) {
		return errcode.ErrSecurityHighRisk.WithMsg("worktree gitdir escapes allowed-root")
	}
	commonFile := filepath.Join(filepath.Clean(evalGitDir), "commondir")
	if cfi, cErr := os.Lstat(commonFile); cErr == nil {
		if cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir must be a regular non-symlink file")
		}
		cRaw, rErr := os.ReadFile(commonFile) // #nosec G304 -- Lstat-verified regular commondir file inside allowedRoot
		if rErr != nil {
			return rErr
		}
		if cRef := strings.TrimSpace(string(cRaw)); cRef != "" {
			cDir := cRef
			if !filepath.IsAbs(cDir) {
				cDir = filepath.Join(filepath.Clean(evalGitDir), cDir)
			}
			evalCommon, ecErr := filepath.EvalSymlinks(filepath.Clean(cDir))
			if ecErr != nil || !isWithinRoot(s.allowedRoot, filepath.Clean(evalCommon)) {
				return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir escapes allowed-root")
			}
		}
	}
	return nil
}

func (s *stdioServer) runGitParameterized(ctx context.Context, repoDir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoDir}, args...)...) // #nosec G204 -- strictly parameterized git invocation without shell
	env := gitutil.CleanGitEnv(os.Environ())
	if ceiling := filepath.Dir(s.allowedRoot); ceiling != "" && ceiling != s.allowedRoot {
		env = append(env, "GIT_CEILING_DIRECTORIES="+ceiling)
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(errBuf.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("git %s failed: %s", args[0], detail)
	}
	return outBuf.String(), nil
}

func (s *stdioServer) handleGitStatus(ctx context.Context, rawParams json.RawMessage) (textOutputResult, error) {
	var p struct {
		Repo string `json:"repo"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return textOutputResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, err := s.resolveSafeGitRepo(p.Repo)
	if err != nil {
		return textOutputResult{}, err
	}
	out, err := s.runGitParameterized(ctx, repoDir, "status", "--porcelain=v1", "-b")
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitDiff(ctx context.Context, rawParams json.RawMessage) (textOutputResult, error) {
	var p struct {
		Repo string `json:"repo"`
		Base string `json:"base"`
		Path string `json:"path"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return textOutputResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, err := s.resolveSafeGitRepo(p.Repo)
	if err != nil {
		return textOutputResult{}, err
	}
	args := []string{"diff"}
	if base := strings.TrimSpace(p.Base); base != "" {
		if err := validateGitRefArg(base); err != nil {
			return textOutputResult{}, err
		}
		args = append(args, base)
	}
	if subPath := strings.TrimSpace(p.Path); subPath != "" {
		if strings.HasPrefix(subPath, "-") || strings.HasPrefix(subPath, ":") || filepath.IsAbs(subPath) || strings.Contains(subPath, "..") {
			return textOutputResult{}, errcode.ErrParamInvalid.WithMsg("invalid diff path parameter")
		}
		args = append(args, "--", subPath)
	}
	out, err := s.runGitParameterized(ctx, repoDir, args...)
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitLog(ctx context.Context, rawParams json.RawMessage) (textOutputResult, error) {
	var p struct {
		Repo  string `json:"repo"`
		Limit int    `json:"limit"`
	}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return textOutputResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, err := s.resolveSafeGitRepo(p.Repo)
	if err != nil {
		return textOutputResult{}, err
	}
	limit := p.Limit
	if limit <= 0 {
		limit = defaultGitLogLimit
	}
	if limit > maxGitLogLimit {
		limit = maxGitLogLimit
	}
	out, err := s.runGitParameterized(ctx, repoDir, "log", "-n", strconv.Itoa(limit), "--oneline", "--no-decorate")
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitSwitchOrWorktree(ctx context.Context, rawParams json.RawMessage) (SwitchOrWorktreeResult, error) {
	if s.readonly {
		return SwitchOrWorktreeResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.SwitchOrWorktree is prohibited")
	}
	var p SwitchOrWorktreeParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return SwitchOrWorktreeResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	branch := strings.TrimSpace(p.Branch)
	if err := validateGitRefArg(branch); err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	repoDir, err := s.resolveSafeGitRepo(p.Repo)
	if err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	if wt := strings.TrimSpace(p.Worktree); wt != "" {
		wtPath, wtErr := s.resolveConfinedNewTarget(wt)
		if wtErr != nil {
			return SwitchOrWorktreeResult{}, wtErr
		}
		if _, err := s.runGitParameterized(ctx, repoDir, "worktree", "add", "-b", branch, wtPath, "HEAD"); err != nil {
			return SwitchOrWorktreeResult{}, err
		}
		return SwitchOrWorktreeResult{Branch: branch, WorktreePath: wtPath}, nil
	}

	args := []string{"switch"}
	if p.Create {
		args = append(args, "-c")
	}
	args = append(args, branch)
	if _, err := s.runGitParameterized(ctx, repoDir, args...); err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	return SwitchOrWorktreeResult{Branch: branch}, nil
}

func validateGitRefArg(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || !reSafeGitRef.MatchString(ref) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git ref %q", ref))
	}
	return nil
}

// BuildSSHArgs constructs hardened parameterized `ssh` arguments (`ControlMaster=auto`,
// `ControlPersist=60s`, `BatchMode=yes`) to invoke `xtwin node --stdio` on a remote host.
func BuildSSHArgs(cfg config.RemoteNodeConfig) ([]string, error) {
	host := strings.TrimSpace(cfg.Host)
	if host == "" || strings.HasPrefix(host, "-") || !reSafeSSHIdent.MatchString(host) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node host %q", cfg.Host))
	}
	user := strings.TrimSpace(cfg.User)
	if user != "" && (strings.HasPrefix(user, "-") || !reSafeSSHIdent.MatchString(user)) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node user %q", cfg.User))
	}
	root := strings.TrimSpace(cfg.AllowedRoot)
	if root == "" || strings.HasPrefix(root, "-") || !reSafePathArg.MatchString(root) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node allowed_root %q", cfg.AllowedRoot))
	}
	bin := strings.TrimSpace(cfg.XTwinBin)
	if bin == "" {
		bin = "xtwin"
	}
	if strings.HasPrefix(bin, "-") || !reSafePathArg.MatchString(bin) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node xtwin_bin %q", cfg.XTwinBin))
	}

	args := []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60s",
		"-o", "BatchMode=yes",
	}
	if cfg.Port > 0 {
		args = append(args, "-p", strconv.Itoa(cfg.Port))
	}
	if idFile := strings.TrimSpace(cfg.IdentityFile); idFile != "" {
		if strings.HasPrefix(idFile, "-") {
			return nil, errcode.ErrConfigInvalid.WithMsg("identity_file must not start with '-'")
		}
		args = append(args, "-i", idFile)
	}

	dest := host
	if user != "" {
		dest = user + "@" + host
	}
	remoteCmd := fmt.Sprintf("%s node --stdio --allowed-root %s", bin, root)
	if cfg.Readonly {
		remoteCmd += " --readonly"
	}
	args = append(args, "--", dest, remoteCmd)
	return args, nil
}

// RemoteNodeClient aliases Client for external callers.
type RemoteNodeClient = Client

// Client manages a persistent or on-demand NDJSON-RPC session to a local subprocess or SSH `xtwin node --stdio` server.
type Client struct {
	name string
	cfg  config.RemoteNodeConfig

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	seq    atomic.Int64
}

// NewClient validates cfg and returns a lazy-connecting RemoteNodeClient.
func NewClient(name string, cfg config.RemoteNodeConfig) (*Client, error) {
	if len(cfg.Command) == 0 {
		if _, err := BuildSSHArgs(cfg); err != nil {
			return nil, err
		}
	}
	return &Client{
		name: strings.TrimSpace(name),
		cfg:  cfg,
	}, nil
}

func (c *Client) ensureStartedLocked() error {
	if c.cmd != nil && c.stdin != nil && c.reader != nil {
		return nil
	}
	var (
		bin  string
		args []string
	)
	if len(c.cfg.Command) > 0 {
		bin = c.cfg.Command[0]
		args = c.cfg.Command[1:]
	} else {
		sshArgs, err := BuildSSHArgs(c.cfg)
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
	c.cmd = cmd
	c.stdin = stdinPipe
	c.reader = bufio.NewReaderSize(stdoutPipe, maxRPCLineBytes)
	return nil
}

func (c *Client) call(ctx context.Context, method string, params any, dst any) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.ensureStartedLocked(); err != nil {
		return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed starting remote node %q: %s", c.name, logger.RedactSecrets(err.Error()))).Wrap(err)
	}

	id := c.seq.Add(1)
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return errcode.ErrInternal.Wrap(err)
		}
		rawParams = b
	}
	reqBytes, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  rawParams,
	})
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	reqBytes = append(reqBytes, '\n')

	type readResult struct {
		line string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		if _, wErr := c.stdin.Write(reqBytes); wErr != nil {
			done <- readResult{err: wErr}
			return
		}
		line, rErr := c.reader.ReadString('\n')
		done <- readResult{line: line, err: rErr}
	}()

	select {
	case <-ctx.Done():
		c.resetLocked()
		return ctx.Err()
	case out := <-done:
		if out.err != nil {
			c.resetLocked()
			return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("remote node %q I/O failed: %s", c.name, logger.RedactSecrets(out.err.Error()))).Wrap(out.err)
		}
		var resp rpcResponse
		if jErr := json.Unmarshal([]byte(strings.TrimSpace(out.line)), &resp); jErr != nil {
			c.resetLocked()
			return errcode.ErrExecutorFailed.WithMsg("invalid JSON-RPC response from remote node").Wrap(jErr)
		}
		if resp.ID != id {
			c.resetLocked()
			return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("mismatched JSON-RPC response id %d (expected %d)", resp.ID, id))
		}
		if resp.Error != nil {
			return errcode.ErrExecutorFailed.WithMsg(resp.Error.Message)
		}
		if dst != nil && len(resp.Result) > 0 {
			if uErr := json.Unmarshal(resp.Result, dst); uErr != nil {
				return errcode.ErrInternal.Wrap(uErr)
			}
		}
		return nil
	}
}

func (c *Client) resetLocked() {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
	if c.cmd != nil {
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		_ = c.cmd.Wait()
		c.cmd = nil
	}
	c.reader = nil
}

// Close shuts down the underlying stdio/SSH subprocess cleanly.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetLocked()
	return nil
}

// Ping invokes `node.ping`.
func (c *Client) Ping(ctx context.Context) (PingResult, error) {
	var res PingResult
	err := c.call(ctx, MethodPing, nil, &res)
	return res, err
}

// ReadFile invokes `fs.read` with bounded offset and limit.
func (c *Client) ReadFile(ctx context.Context, relPath string, offset int64, limit int) (ReadFileResult, error) {
	var res ReadFileResult
	err := c.call(ctx, MethodFSRead, map[string]any{
		"path":   relPath,
		"offset": offset,
		"limit":  limit,
	}, &res)
	return res, err
}

// ListDir invokes `fs.list`.
func (c *Client) ListDir(ctx context.Context, relPath string) ([]DirEntry, error) {
	var res []DirEntry
	err := c.call(ctx, MethodFSList, map[string]any{"path": relPath}, &res)
	return res, err
}

// GitStatus invokes `git.status`.
func (c *Client) GitStatus(ctx context.Context, repoRel string) (string, error) {
	var res textOutputResult
	err := c.call(ctx, MethodGitStatus, map[string]any{"repo": repoRel}, &res)
	return res.Output, err
}

// GitDiff invokes `git.diff`.
func (c *Client) GitDiff(ctx context.Context, repoRel, baseRef, filePath string) (string, error) {
	var res textOutputResult
	err := c.call(ctx, MethodGitDiff, map[string]any{
		"repo": repoRel,
		"base": baseRef,
		"path": filePath,
	}, &res)
	return res.Output, err
}

// GitLog invokes `git.log`.
func (c *Client) GitLog(ctx context.Context, repoRel string, limit int) (string, error) {
	var res textOutputResult
	err := c.call(ctx, MethodGitLog, map[string]any{
		"repo":  repoRel,
		"limit": limit,
	}, &res)
	return res.Output, err
}

// GitSwitchOrWorktree invokes `git.SwitchOrWorktree`.
func (c *Client) GitSwitchOrWorktree(ctx context.Context, params SwitchOrWorktreeParams) (SwitchOrWorktreeResult, error) {
	var res SwitchOrWorktreeResult
	err := c.call(ctx, MethodGitSwitchOrWorktree, params, &res)
	return res, err
}

const (
	// ToolNodeReadFile reads a file from a configured remote node.
	ToolNodeReadFile = "node__read_file"
	// ToolNodeGitStatus runs git status on a configured remote node.
	ToolNodeGitStatus = "node__git_status"
	// ToolNodeGitDiff runs git diff on a configured remote node.
	ToolNodeGitDiff = "node__git_diff"
	// ToolNodeGitLog runs git log on a configured remote node.
	ToolNodeGitLog = "node__git_log"
)

// ToolProvider exposes configured RemoteNodes as MCP-compatible `node__*` tools (`sdk.ToolProvider`).
type ToolProvider struct {
	mu          sync.Mutex
	defaultNode string
	configs     map[string]config.RemoteNodeConfig
	clients     map[string]*Client
}

// NewToolProvider constructs a sdk.ToolProvider backed by `remote_nodes` in config.yaml.
func NewToolProvider(nodes map[string]config.RemoteNodeConfig) *ToolProvider {
	if len(nodes) == 0 {
		return nil
	}
	names := make([]string, 0, len(nodes))
	cp := make(map[string]config.RemoteNodeConfig, len(nodes))
	for k, v := range nodes {
		clean := strings.TrimSpace(k)
		if clean == "" {
			continue
		}
		names = append(names, clean)
		cp[clean] = v
	}
	if len(cp) == 0 {
		return nil
	}
	sort.Strings(names)
	def := ""
	if len(names) == 1 {
		def = names[0]
	}
	return &ToolProvider{
		defaultNode: def,
		configs:     cp,
		clients:     make(map[string]*Client, len(cp)),
	}
}

// ListTools returns `node__read_file`, `node__git_status`, `node__git_diff`, and `node__git_log`.
func (p *ToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || len(p.configs) == 0 {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        "node",
			Name:          "read_file",
			QualifiedName: ToolNodeReadFile,
			Description:   "Read a bounded slice of a regular file inside a remote node's allowed_root.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node":   map[string]any{"type": "string", "description": "Configured remote_nodes key (optional when only one node is configured)."},
					"path":   map[string]any{"type": "string", "description": "Relative file path under allowed_root."},
					"offset": map[string]any{"type": "integer", "description": "Byte offset (>=0)."},
					"limit":  map[string]any{"type": "integer", "description": "Max bytes to read (<=262144)."},
				},
				"required": []string{"path"},
			},
		},
		{
			Server:        "node",
			Name:          "git_status",
			QualifiedName: ToolNodeGitStatus,
			Description:   "Inspect git working tree status for a repository under a remote node's allowed_root.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative repository path under allowed_root."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_diff",
			QualifiedName: ToolNodeGitDiff,
			Description:   "Inspect parameterized git diff for a repository under a remote node's allowed_root.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative repository path under allowed_root."},
					"base": map[string]any{"type": "string", "description": "Optional base commit/branch ref."},
					"file": map[string]any{"type": "string", "description": "Optional relative file filter."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_log",
			QualifiedName: ToolNodeGitLog,
			Description:   "Read recent one-line git commit history for a repository under a remote node's allowed_root.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node":  map[string]any{"type": "string"},
					"path":  map[string]any{"type": "string", "description": "Relative repository path under allowed_root."},
					"limit": map[string]any{"type": "integer", "description": "Maximum commits to return (default 20, max 100)."},
				},
			},
		},
	}, nil
}

// CallTool executes one `node__*` tool call against the target RemoteNodeClient.
func (p *ToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || len(p.configs) == 0 {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("no remote_nodes configured")
	}
	var args struct {
		Node   string `json:"node"`
		Path   string `json:"path"`
		Repo   string `json:"repo"`
		Base   string `json:"base"`
		File   string `json:"file"`
		Offset int64  `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if raw := strings.TrimSpace(argsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for node tool").Wrap(err)
		}
	}
	cli, err := p.resolveClient(args.Node)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	repoRel := strings.TrimSpace(args.Path)
	if repoRel == "" {
		repoRel = strings.TrimSpace(args.Repo)
	}

	switch qualifiedName {
	case ToolNodeReadFile:
		res, callErr := cli.ReadFile(ctx, args.Path, args.Offset, args.Limit)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	case ToolNodeGitStatus:
		out, callErr := cli.GitStatus(ctx, repoRel)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		return sdk.ToolCallResult{Content: out}, nil
	case ToolNodeGitDiff:
		out, callErr := cli.GitDiff(ctx, repoRel, args.Base, args.File)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		return sdk.ToolCallResult{Content: out}, nil
	case ToolNodeGitLog:
		out, callErr := cli.GitLog(ctx, repoRel, args.Limit)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		return sdk.ToolCallResult{Content: out}, nil
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown node tool %q", qualifiedName))
	}
}

func (p *ToolProvider) resolveClient(requested string) (*Client, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = p.defaultNode
	}
	if name == "" {
		return nil, errcode.ErrParamMissing.WithMsg("node parameter is required when multiple remote_nodes are configured")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[name]; ok {
		return c, nil
	}
	cfg, ok := p.configs[name]
	if !ok {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown remote node %q", name))
	}
	cli, err := NewClient(name, cfg)
	if err != nil {
		return nil, err
	}
	p.clients[name] = cli
	return cli, nil
}

// Health pings each configured remote node on demand for `xtwin doctor`.
func (p *ToolProvider) Health(ctx context.Context) []sdk.HealthReport {
	if p == nil || len(p.configs) == 0 {
		return nil
	}
	names := make([]string, 0, len(p.configs))
	for k := range p.configs {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]sdk.HealthReport, 0, len(names))
	for _, name := range names {
		cli, err := p.resolveClient(name)
		if err != nil {
			out = append(out, sdk.HealthReport{
				Name:   "node:" + name,
				Kind:   "remote_node",
				State:  sdk.HealthDanger,
				Detail: logger.RedactSecrets(err.Error()),
			})
			continue
		}
		ping, pErr := cli.Ping(ctx)
		if pErr != nil || !ping.OK {
			detail := "ping failed"
			if pErr != nil {
				detail = logger.RedactSecrets(pErr.Error())
			}
			out = append(out, sdk.HealthReport{
				Name:       "node:" + name,
				Kind:       "remote_node",
				State:      sdk.HealthWarning,
				Detail:     detail,
				ActionHint: "verify SSH connectivity and 'xtwin' binary on remote host",
			})
			continue
		}
		out = append(out, sdk.HealthReport{
			Name:   "node:" + name,
			Kind:   "remote_node",
			State:  sdk.HealthHealthy,
			Detail: fmt.Sprintf("allowed_root=%s readonly=%v", ping.AllowedRoot, ping.Readonly),
		})
	}
	return out
}

// Close closes all active remote node subprocesses.
func (p *ToolProvider) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var firstErr error
	for name, cli := range p.clients {
		if err := cli.Close(); err != nil && firstErr == nil {
			firstErr = errors.Join(firstErr, err)
		}
		delete(p.clients, name)
	}
	return firstErr
}
