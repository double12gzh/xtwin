// Package node implements XTwin's controlled pure-Go NDJSON-RPC remote node server (`xtwin node --stdio`)
// and split read/write SSH/subprocess client (`RemoteNodeClient`) + MCP-compatible `sdk.ToolProvider`
// with dual-root symlink-safe path confinement.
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
	"path"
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
	// MethodFSRead reads a bounded byte slice from a regular file inside confined roots.
	MethodFSRead = "fs.read"
	// MethodFSList lists directory entries inside confined roots.
	MethodFSList = "fs.list"
	// MethodGitStatus runs parameterized `git status --porcelain=v1 -b` inside a confined repo.
	MethodGitStatus = "git.status"
	// MethodGitDiff runs parameterized `git diff` inside a confined repo.
	MethodGitDiff = "git.diff"
	// MethodGitLog runs parameterized `git log` inside a confined repo.
	MethodGitLog = "git.log"
	// MethodGitFetch runs parameterized `git fetch` inside a confined repo (blocked when --readonly).
	MethodGitFetch = "git.fetch"
	// MethodGitSwitchOrWorktree switches branches or creates a confined worktree (blocked when --readonly).
	MethodGitSwitchOrWorktree = "git.SwitchOrWorktree"
	methodGitSwitchLower      = "git.switch_or_worktree"
	// MethodGitWorktreeAdd creates a confined git worktree inside allowed-worktree-roots (blocked when --readonly).
	MethodGitWorktreeAdd = "git.worktree_add"
	// MethodGitWorktreeCleanup removes clean registered worktrees inside allowed-worktree-roots (blocked when --readonly).
	MethodGitWorktreeCleanup = "git.worktree_cleanup"
	// MethodGitCheckCommits checks commit ancestry against target refs / MR SHAs inside confined roots.
	MethodGitCheckCommits = "git.check_commits"
	// MethodGitPush executes review_sha-verified `git push --force-with-lease` (blocked when --readonly).
	MethodGitPush = "git.push"
	// MethodRepoInventory builds a cross-machine repository file & config-key inventory for `kb lint`.
	MethodRepoInventory = "repo.inventory"

	// ToolNodeReadFile reads a file from a configured remote node.
	ToolNodeReadFile = "node__read_file"
	// ToolNodeListDir lists directory entries on a configured remote node.
	ToolNodeListDir = "node__list_dir"
	// ToolNodeGitStatus runs git status on a configured remote node.
	ToolNodeGitStatus = "node__git_status"
	// ToolNodeGitDiff runs git diff on a configured remote node.
	ToolNodeGitDiff = "node__git_diff"
	// ToolNodeGitLog runs git log on a configured remote node.
	ToolNodeGitLog = "node__git_log"
	// ToolNodeGitFetch runs git fetch on a non-readonly configured remote node.
	ToolNodeGitFetch = "node__git_fetch"
	// ToolNodeSwitchOrWorktree switches branches or creates a worktree on a non-readonly configured remote node.
	ToolNodeSwitchOrWorktree = "node__switch_or_worktree"

	defaultReadLimitBytes = 64 * 1024
	maxReadLimitBytes     = 256 * 1024
	maxRPCLineBytes       = 2 * 1024 * 1024
	defaultGitLogLimit    = 20
	maxGitLogLimit        = 100
	defaultRemoteName     = "origin"
	defaultControlPath    = "~/.xtwin/ssh-ctl/%C"
	maxUnixSocketPathLen  = 103
	expandedCTokenLen     = 40

	rpcErrParse          = -32700
	rpcErrMethodNotFound = -32601
	rpcErrInternal       = -32603
	rpcErrApp            = -32000

	catSecurityHighRisk = "security_high_risk"
	catGateBlocked      = "gate_blocked"
	catEffectRejected   = "effect_rejected"
	catUnauthorized     = "unauthorized"
	catParamInvalid     = "param_invalid"
	catParamMissing     = "param_missing"
	catConfigInvalid    = "config_invalid"
)

var (
	reSafeSSHIdent = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reSafePathArg  = regexp.MustCompile(`^[A-Za-z0-9._/@:~-]+$`)
	reSafeGitRef   = regexp.MustCompile(`^[A-Za-z0-9._/~^-]+$`)
	reSafeRemote   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reSafeSlug     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	reSafeGitSHA   = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

	defaultPreferredInventoryRefs = []string{"origin/main", "origin/master", "HEAD"}
)

// ServerOptions configures an `xtwin node --stdio` NDJSON-RPC server loop.
type ServerOptions struct {
	AllowedRoot          string
	AllowedRepoRoots     []string
	AllowedWorktreeRoots []string
	Readonly             bool
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code     int    `json:"code"`
	Message  string `json:"message"`
	Category string `json:"category,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// PingResult reports node readiness and active confinement settings.
type PingResult struct {
	OK                   bool     `json:"ok"`
	AllowedRoot          string   `json:"allowed_root,omitempty"`
	AllowedRepoRoots     []string `json:"allowed_repo_roots,omitempty"`
	AllowedWorktreeRoots []string `json:"allowed_worktree_roots,omitempty"`
	Readonly             bool     `json:"readonly"`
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

// GitFetchParams specifies parameters for `git.fetch`.
type GitFetchParams struct {
	Repo   string `json:"repo"`
	Remote string `json:"remote,omitempty"`
	Prune  bool   `json:"prune,omitempty"`
}

// GitFetchResult summarizes a completed `git.fetch`.
type GitFetchResult struct {
	Repo   string `json:"repo"`
	Remote string `json:"remote"`
	Output string `json:"output,omitempty"`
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

// WorktreeAddParams specifies parameters for `git.worktree_add`.
type WorktreeAddParams struct {
	Repo     string `json:"repo"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch"`
	BaseRef  string `json:"base_ref,omitempty"`
	Reuse    bool   `json:"reuse,omitempty"`
}

// WorktreeAddResult summarizes a newly created worktree.
type WorktreeAddResult struct {
	Repo         string `json:"repo"`
	WorktreePath string `json:"worktree_path"`
	Branch       string `json:"branch"`
	BaseRef      string `json:"base_ref,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
}

// WorktreeCleanupParams specifies parameters for `git.worktree_cleanup`.
type WorktreeCleanupParams struct {
	Repos            []string `json:"repos"`
	Slug             string   `json:"slug,omitempty"`
	AllowedRepoNames []string `json:"allowed_repo_names,omitempty"`
	ManagedRoots     []string `json:"managed_roots,omitempty"`
	ExactPaths       []string `json:"exact_paths,omitempty"`
	Force            bool     `json:"force,omitempty"`
}

// WorktreeCleanupResult summarizes worktree cleanup and prune outcomes.
type WorktreeCleanupResult struct {
	OK                  bool     `json:"ok"`
	Dirty               bool     `json:"dirty"`
	DirtyPaths          []string `json:"dirty_paths,omitempty"`
	RemovedPaths        []string `json:"removed_paths,omitempty"`
	SkippedUnregistered []string `json:"skipped_unregistered,omitempty"`
	PrunedRepos         []string `json:"pruned_repos,omitempty"`
}

// CommitCheckItem specifies one commit ancestry check for `git.check_commits`.
type CommitCheckItem struct {
	SHA       string `json:"sha"`
	TargetRef string `json:"target_ref"`
	MRSHA     string `json:"mr_sha,omitempty"`
}

// CheckCommitsParams specifies parameters for `git.check_commits`.
type CheckCommitsParams struct {
	Repo   string            `json:"repo"`
	Remote string            `json:"remote,omitempty"`
	Fetch  bool              `json:"fetch,omitempty"`
	Checks []CommitCheckItem `json:"checks"`
}

// CommitCheckResultItem reports the outcome for a single CommitCheckItem.
type CommitCheckResultItem struct {
	SHA         string `json:"sha"`
	TargetRef   string `json:"target_ref"`
	MRSHA       string `json:"mr_sha,omitempty"`
	MRSHAExists bool   `json:"mr_sha_exists"`
	SHAInMRSHA  bool   `json:"sha_in_mr_sha"`
	InTarget    bool   `json:"in_target"`
	Error       string `json:"error,omitempty"`
}

// CheckCommitsResult aggregates all ancestry check results for `git.check_commits`.
type CheckCommitsResult struct {
	Repo       string                  `json:"repo"`
	Remote     string                  `json:"remote"`
	Fetched    bool                    `json:"fetched"`
	FetchOK    bool                    `json:"fetch_ok"`
	FetchError string                  `json:"fetch_error,omitempty"`
	Results    []CommitCheckResultItem `json:"results"`
}

// GitPushParams specifies parameters for `review_sha`-verified `git.push --force-with-lease`.
type GitPushParams struct {
	Repo          string `json:"repo"`
	Remote        string `json:"remote,omitempty"`
	Branch        string `json:"branch"`
	ReviewSHA     string `json:"review_sha"`
	ExpectedLease string `json:"expected_lease,omitempty"`
}

// GitPushResult summarizes a completed verified `git.push`.
type GitPushResult struct {
	Repo      string `json:"repo"`
	Remote    string `json:"remote"`
	Branch    string `json:"branch"`
	PushedSHA string `json:"pushed_sha"`
	Output    string `json:"output,omitempty"`
}

// RepoInventoryTarget binds a logical project name to a repository path on the node.
type RepoInventoryTarget struct {
	Project  string `json:"project"`
	RepoPath string `json:"repo_path"`
}

// RepoInventoryParams specifies parameters for `repo.inventory`.
type RepoInventoryParams struct {
	Targets             []RepoInventoryTarget `json:"targets"`
	PreferredRefs       []string              `json:"preferred_refs,omitempty"`
	ConfigKeysByProject map[string][]string   `json:"config_keys_by_project,omitempty"`
}

// ProjectInventory holds tracked files and matched config keys for one project.
type ProjectInventory struct {
	Repos           []string `json:"repos"`
	Files           []string `json:"files"`
	ConfigKeysFound []string `json:"config_keys_found,omitempty"`
}

// RepoInventoryResult maps project names to their repository inventory.
type RepoInventoryResult struct {
	Projects map[string]ProjectInventory `json:"projects"`
}

type textOutputResult struct {
	Output string `json:"output"`
}

// ServeStdio runs a pure-Go NDJSON-RPC 2.0 server loop over in and out strictly confined to configured roots.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, opts ServerOptions) error {
	srv, err := buildStdioServer(opts)
	if err != nil {
		return err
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
				Error:   &rpcError{Code: rpcErrParse, Message: "parse error"},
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

func buildStdioServer(opts ServerOptions) (*stdioServer, error) {
	hasDual := hasNonEmptyEntries(opts.AllowedRepoRoots) || hasNonEmptyEntries(opts.AllowedWorktreeRoots)
	rawLegacy := strings.TrimSpace(opts.AllowedRoot)

	if !hasDual {
		if rawLegacy == "" {
			return nil, errcode.ErrParamMissing.WithMsg("--allowed-root is required for xtwin node --stdio")
		}
		evalRoot, err := resolveRootPath(rawLegacy, false, "--allowed-root")
		if err != nil {
			return nil, err
		}
		return &stdioServer{
			allowedRoot:   evalRoot,
			repoRoots:     []string{evalRoot},
			worktreeRoots: []string{evalRoot},
			combinedRoots: []string{evalRoot},
			readonly:      opts.Readonly,
		}, nil
	}

	var err error
	repoRoots, err := resolveRootList(opts.AllowedRepoRoots, false, "--allowed-repo-roots")
	if err != nil {
		return nil, err
	}
	worktreeRoots, err := resolveRootList(opts.AllowedWorktreeRoots, true, "--allowed-worktree-roots")
	if err != nil {
		return nil, err
	}

	var legacyEval string
	if rawLegacy != "" {
		legacyEval, err = resolveRootPath(rawLegacy, false, "--allowed-root")
		if err != nil {
			return nil, err
		}
		if len(repoRoots) == 0 {
			repoRoots = []string{legacyEval}
		}
	}

	combined := mergeUniqueStrings(repoRoots, worktreeRoots)
	if len(combined) == 0 {
		return nil, errcode.ErrParamMissing.WithMsg("at least one valid root is required for xtwin node --stdio")
	}

	return &stdioServer{
		allowedRoot:   legacyEval,
		repoRoots:     repoRoots,
		worktreeRoots: worktreeRoots,
		combinedRoots: combined,
		readonly:      opts.Readonly,
	}, nil
}

func hasNonEmptyEntries(items []string) bool {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func resolveRootList(raws []string, allowMissing bool, flagName string) ([]string, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raws))
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		resolved, err := resolveRootPath(raw, allowMissing, flagName)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out, nil
}

func resolveRootPath(raw string, allowMissing bool, flagName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid %s path %q", flagName, raw))
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid %s path", flagName)).Wrap(err)
	}
	cleanAbs := filepath.Clean(absRoot)
	if isFilesystemRoot(cleanAbs) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s '/' is forbidden", flagName))
	}
	if !allowMissing {
		evalRoot, evalErr := filepath.EvalSymlinks(cleanAbs)
		if evalErr != nil {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed resolving %s %q: %v", flagName, cleanAbs, evalErr)).Wrap(evalErr)
		}
		cleanEval := filepath.Clean(evalRoot)
		if isFilesystemRoot(cleanEval) {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s '/' is forbidden", flagName))
		}
		info, statErr := os.Stat(cleanEval)
		if statErr != nil || !info.IsDir() {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s must be an existing directory", flagName))
		}
		return cleanEval, nil
	}

	evalRoot, err := evalPathAllowMissing(cleanAbs)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed resolving %s %q: %v", flagName, cleanAbs, err)).Wrap(err)
	}
	if isFilesystemRoot(evalRoot) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s '/' is forbidden", flagName))
	}
	if info, statErr := os.Stat(evalRoot); statErr == nil && !info.IsDir() {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s must be a directory", flagName))
	}
	return evalRoot, nil
}

func isFilesystemRoot(p string) bool {
	clean := filepath.Clean(p)
	vol := filepath.VolumeName(clean)
	return clean == string(filepath.Separator) || clean == vol+string(filepath.Separator)
}

func evalPathAllowMissing(cleanAbs string) (string, error) {
	if _, err := os.Lstat(cleanAbs); err == nil {
		eval, evalErr := filepath.EvalSymlinks(cleanAbs)
		if evalErr != nil {
			return "", evalErr
		}
		return filepath.Clean(eval), nil
	}
	cur := cleanAbs
	var tail []string
	for !isFilesystemRoot(cur) {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		tail = append(tail, filepath.Base(cur))
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	baseEval, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	info, statErr := os.Stat(baseEval)
	if statErr != nil || !info.IsDir() {
		return "", fmt.Errorf("ancestor %q is not a directory", baseEval)
	}
	res := filepath.Clean(baseEval)
	for i := len(tail) - 1; i >= 0; i-- {
		res = filepath.Join(res, tail[i])
	}
	return filepath.Clean(res), nil
}

func mergeUniqueStrings(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, grp := range groups {
		for _, item := range grp {
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

type stdioServer struct {
	allowedRoot   string
	repoRoots     []string
	worktreeRoots []string
	combinedRoots []string
	readonly      bool
}

func (s *stdioServer) dispatch(ctx context.Context, req rpcRequest) rpcResponse {
	var (
		res any
		err error
	)
	switch req.Method {
	case MethodPing:
		res = PingResult{
			OK:                   true,
			AllowedRoot:          s.allowedRoot,
			AllowedRepoRoots:     slicesClone(s.repoRoots),
			AllowedWorktreeRoots: slicesClone(s.worktreeRoots),
			Readonly:             s.readonly,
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
	case MethodGitFetch:
		res, err = s.handleGitFetch(ctx, req.Params)
	case MethodGitSwitchOrWorktree, methodGitSwitchLower:
		res, err = s.handleGitSwitchOrWorktree(ctx, req.Params)
	case MethodGitWorktreeAdd:
		res, err = s.handleGitWorktreeAdd(ctx, req.Params)
	case MethodGitWorktreeCleanup:
		res, err = s.handleGitWorktreeCleanup(ctx, req.Params)
	case MethodGitCheckCommits:
		res, err = s.handleGitCheckCommits(ctx, req.Params)
	case MethodGitPush:
		res, err = s.handleGitPush(ctx, req.Params)
	case MethodRepoInventory:
		res, err = s.handleRepoInventory(ctx, req.Params)
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: rpcErrMethodNotFound, Message: fmt.Sprintf("unknown method %q", req.Method), Category: catParamInvalid},
		}
	}
	if err != nil {
		category := ""
		var ec *errcode.ErrCode
		if errors.As(err, &ec) && ec != nil {
			category = ec.Category
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: rpcErrApp, Message: logger.RedactSecrets(err.Error()), Category: category},
		}
	}
	raw, mErr := json.Marshal(res)
	if mErr != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: rpcErrInternal, Message: "failed encoding response"},
		}
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  raw,
	}
}

func slicesClone(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := make([]string, len(in))
	copy(cp, in)
	return cp
}

func hasDotDotSegment(p string) bool {
	cleaned := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func findContainingRoot(roots []string, target string) (string, bool) {
	cleanTarget := filepath.Clean(target)
	for _, root := range roots {
		if isWithinRoot(root, cleanTarget) {
			return root, true
		}
	}
	return "", false
}

func (s *stdioServer) resolveConfinedExisting(relOrSub string, roots []string) (string, string, error) {
	if len(roots) == 0 {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("no allowed roots configured").Wrap(errcode.ErrEffectRejected)
	}
	p := strings.TrimSpace(relOrSub)
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", "", errcode.ErrParamInvalid.WithMsg("invalid path characters")
	}
	if hasDotDotSegment(p) {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("path traversal '..' escapes allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	if p == "" || p == "." {
		return roots[0], roots[0], nil
	}
	if filepath.IsAbs(p) {
		clean := filepath.Clean(p)
		lfi, lErr := os.Lstat(clean)
		if lErr != nil {
			// Check whether the non-existent absolute path would even be inside roots.
			eval, evalErr := evalPathAllowMissing(clean)
			if evalErr != nil {
				return "", "", lErr
			}
			if _, ok := findContainingRoot(roots, eval); !ok {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			return "", "", lErr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			evalTarget, evalErr := filepath.EvalSymlinks(clean)
			if evalErr != nil {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			cleanEval := filepath.Clean(evalTarget)
			root, ok := findContainingRoot(roots, cleanEval)
			if !ok {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			return cleanEval, root, nil
		}
		evalTarget, evalErr := filepath.EvalSymlinks(clean)
		if evalErr != nil {
			return "", "", evalErr
		}
		cleanEval := filepath.Clean(evalTarget)
		root, ok := findContainingRoot(roots, cleanEval)
		if !ok {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("resolved path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		return cleanEval, root, nil
	}

	var lastNotExist error
	for _, root := range roots {
		candidate := filepath.Clean(filepath.Join(root, p))
		if !isWithinRoot(root, candidate) {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		lfi, lErr := os.Lstat(candidate)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				lastNotExist = lErr
				continue
			}
			return "", "", lErr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			evalTarget, evalErr := filepath.EvalSymlinks(candidate)
			if evalErr != nil || !isWithinRoot(root, filepath.Clean(evalTarget)) {
				return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			return filepath.Clean(evalTarget), root, nil
		}
		evalTarget, evalErr := filepath.EvalSymlinks(candidate)
		if evalErr != nil {
			return "", "", evalErr
		}
		cleanEval := filepath.Clean(evalTarget)
		if !isWithinRoot(root, cleanEval) {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("resolved path escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		return cleanEval, root, nil
	}
	if lastNotExist != nil {
		return "", "", lastNotExist
	}
	return "", "", os.ErrNotExist
}

func (s *stdioServer) resolveConfinedWorktreeTarget(relOrSub string, allowMissing, rejectSymlinkLeaf, createParent bool) (string, string, error) {
	if len(s.worktreeRoots) == 0 {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("no writable allowed-worktree-roots configured").Wrap(errcode.ErrEffectRejected)
	}
	p := strings.TrimSpace(relOrSub)
	if p == "" || p == "." {
		return "", "", errcode.ErrParamInvalid.WithMsg("worktree target path is required")
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", "", errcode.ErrParamInvalid.WithMsg("invalid target path characters")
	}
	if hasDotDotSegment(p) {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("target path traversal '..' escapes allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
	}

	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Clean(filepath.Join(s.worktreeRoots[0], p))
		if !isWithinRoot(s.worktreeRoots[0], candidate) || candidate == s.worktreeRoots[0] {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("target path escapes allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
	}

	if rejectSymlinkLeaf {
		if lfi, lErr := os.Lstat(candidate); lErr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			return "", "", errcode.ErrSecurityHighRisk.WithMsg("symlink leaf rejected inside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
	}

	var evalTarget string
	var err error
	if allowMissing {
		evalTarget, err = evalPathAllowMissing(candidate)
	} else {
		evalTarget, err = filepath.EvalSymlinks(candidate)
	}
	if err != nil {
		if !allowMissing && os.IsNotExist(err) {
			return "", "", err
		}
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("failed resolving target path inside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
	}
	evalTarget = filepath.Clean(evalTarget)
	root, ok := findContainingRoot(s.worktreeRoots, evalTarget)
	if !ok || evalTarget == root {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg("target path is outside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
	}
	if createParent {
		parent := filepath.Dir(evalTarget)
		if mkErr := os.MkdirAll(parent, 0o750); mkErr != nil {
			return "", "", mkErr
		}
	}
	return evalTarget, root, nil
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

	resolved, _, err := s.resolveConfinedExisting(p.Path, s.combinedRoots)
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

	f, err := os.Open(resolved) // #nosec G304 -- resolved and symlink-verified regular file inside confined roots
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
	resolved, _, err := s.resolveConfinedExisting(p.Path, s.combinedRoots)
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

func (s *stdioServer) resolveSafeGitRepo(repoRel string, roots []string) (string, string, error) {
	resolved, containingRoot, err := s.resolveConfinedExisting(repoRel, roots)
	if err != nil {
		return "", "", err
	}
	if err := s.verifyConfinedDotGit(resolved, containingRoot); err != nil {
		return "", "", err
	}
	if err := gitutil.ScanDangerousRepoConfig(resolved); err != nil {
		return "", "", errcode.ErrSecurityHighRisk.WithMsg(err.Error()).Wrap(errcode.ErrEffectRejected)
	}
	return resolved, containingRoot, nil
}

func (s *stdioServer) verifyConfinedDotGit(startDir, dirRoot string) error {
	cur := filepath.Clean(startDir)
	var repoRoot, dotGitPath string
	var fi os.FileInfo
	for isWithinRoot(dirRoot, cur) {
		cand := filepath.Join(cur, ".git")
		info, lErr := os.Lstat(cand)
		if lErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry must not be a symlink").Wrap(errcode.ErrEffectRejected)
			}
			repoRoot = cur
			dotGitPath = cand
			fi = info
			break
		}
		if cur == dirRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if dotGitPath == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("git repository root not found within allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	if fi.IsDir() {
		evalGit, err := filepath.EvalSymlinks(dotGitPath)
		if err != nil {
			return errcode.ErrSecurityHighRisk.WithMsg("repository .git directory cannot be resolved").Wrap(errcode.ErrEffectRejected)
		}
		if _, ok := findContainingRoot(s.combinedRoots, filepath.Clean(evalGit)); !ok {
			return errcode.ErrSecurityHighRisk.WithMsg("repository .git directory escapes allowed roots").Wrap(errcode.ErrEffectRejected)
		}
		return nil
	}
	if !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("repository .git entry has unsupported file mode").Wrap(errcode.ErrEffectRejected)
	}
	raw, err := os.ReadFile(dotGitPath) // #nosec G304 -- Lstat-verified regular .git pointer inside confined roots
	if err != nil {
		return err
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	firstLine = strings.TrimSpace(strings.TrimSuffix(firstLine, "\r"))
	if !strings.HasPrefix(strings.ToLower(firstLine), "gitdir:") {
		return errcode.ErrSecurityHighRisk.WithMsg("invalid .git worktree pointer file").Wrap(errcode.ErrEffectRejected)
	}
	gitDirRef := strings.TrimSpace(firstLine[len("gitdir:"):])
	if gitDirRef == "" {
		return errcode.ErrSecurityHighRisk.WithMsg("empty gitdir target in .git file").Wrap(errcode.ErrEffectRejected)
	}
	gitDir := gitDirRef
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, gitDir)
	}
	evalGitDir, err := filepath.EvalSymlinks(filepath.Clean(gitDir))
	if err != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("worktree gitdir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	cleanGitDir := filepath.Clean(evalGitDir)
	if _, ok := findContainingRoot(s.combinedRoots, cleanGitDir); !ok {
		return errcode.ErrSecurityHighRisk.WithMsg("worktree gitdir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
	}
	commonFile := filepath.Join(cleanGitDir, "commondir")
	if cfi, cErr := os.Lstat(commonFile); cErr == nil {
		if cfi.Mode()&os.ModeSymlink != 0 || !cfi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir must be a regular non-symlink file").Wrap(errcode.ErrEffectRejected)
		}
		cRaw, rErr := os.ReadFile(commonFile) // #nosec G304 -- Lstat-verified regular commondir file inside confined roots
		if rErr != nil {
			return rErr
		}
		if cRef := strings.TrimSpace(string(cRaw)); cRef != "" {
			cDir := cRef
			if !filepath.IsAbs(cDir) {
				cDir = filepath.Join(cleanGitDir, cDir)
			}
			evalCommon, ecErr := filepath.EvalSymlinks(filepath.Clean(cDir))
			if ecErr != nil {
				return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
			if _, ok := findContainingRoot(s.combinedRoots, filepath.Clean(evalCommon)); !ok {
				return errcode.ErrSecurityHighRisk.WithMsg("worktree commondir escapes allowed roots").Wrap(errcode.ErrEffectRejected)
			}
		}
	}
	return nil
}

func (s *stdioServer) runGitParameterized(ctx context.Context, repoDir, ceilingRoot string, args ...string) (string, error) {
	out, _, err := s.runGitExitCode(ctx, repoDir, ceilingRoot, args...)
	if err != nil {
		return "", err
	}
	return out, nil
}

func (s *stdioServer) runGitExitCode(ctx context.Context, repoDir, ceilingRoot string, args ...string) (string, int, error) {
	gitArgs := make([]string, 0, len(args)+6)
	gitArgs = append(gitArgs, "-C", repoDir, "-c", "core.hooksPath=/dev/null", "-c", "advice.detachedHead=false")
	gitArgs = append(gitArgs, args...)
	cmd := exec.CommandContext(ctx, "git", gitArgs...) // #nosec G204 -- strictly parameterized git invocation without shell
	env := gitutil.CleanGitEnv(os.Environ())
	if ceilingRoot != "" {
		if ceiling := filepath.Dir(ceilingRoot); ceiling != "" && ceiling != ceilingRoot {
			env = append(env, "GIT_CEILING_DIRECTORIES="+ceiling)
		}
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		exitCode := 1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
		detail := strings.TrimSpace(errBuf.String())
		if detail == "" {
			detail = err.Error()
		}
		sub := ""
		if len(args) > 0 {
			sub = args[0]
		}
		return outBuf.String(), exitCode, fmt.Errorf("git %s failed: %s", sub, detail)
	}
	return outBuf.String(), 0, nil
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
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return textOutputResult{}, err
	}
	out, err := s.runGitParameterized(ctx, repoDir, root, "status", "--porcelain=v1", "-b")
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
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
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
	out, err := s.runGitParameterized(ctx, repoDir, root, args...)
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
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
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
	out, err := s.runGitParameterized(ctx, repoDir, root, "log", "-n", strconv.Itoa(limit), "--oneline", "--no-decorate")
	if err != nil {
		return textOutputResult{}, err
	}
	return textOutputResult{Output: out}, nil
}

func (s *stdioServer) handleGitFetch(ctx context.Context, rawParams json.RawMessage) (GitFetchResult, error) {
	if s.readonly {
		return GitFetchResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.fetch is prohibited")
	}
	var p GitFetchParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return GitFetchResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return GitFetchResult{}, err
	}
	remote, err := validateGitRemoteArg(p.Remote)
	if err != nil {
		return GitFetchResult{}, err
	}
	args := []string{"fetch", remote}
	if p.Prune {
		args = append(args, "--prune")
	}
	out, err := s.runGitParameterized(ctx, repoDir, root, args...)
	if err != nil {
		return GitFetchResult{}, err
	}
	return GitFetchResult{
		Repo:   repoDir,
		Remote: remote,
		Output: out,
	}, nil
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
	if wt := strings.TrimSpace(p.Worktree); wt != "" {
		repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
		if err != nil {
			return SwitchOrWorktreeResult{}, err
		}
		wtPath, _, wtErr := s.resolveConfinedWorktreeTarget(wt, true, true, true)
		if wtErr != nil {
			return SwitchOrWorktreeResult{}, wtErr
		}
		if _, err := s.runGitParameterized(ctx, repoDir, root, "worktree", "add", "-b", branch, wtPath, "HEAD"); err != nil {
			return SwitchOrWorktreeResult{}, err
		}
		return SwitchOrWorktreeResult{Branch: branch, WorktreePath: wtPath}, nil
	}

	// In-place `git switch` mutates the working tree, so target repo MUST live in writable worktreeRoots.
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.worktreeRoots)
	if err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	args := []string{"switch"}
	if p.Create {
		args = append(args, "-c")
	}
	args = append(args, branch)
	if _, err := s.runGitParameterized(ctx, repoDir, root, args...); err != nil {
		return SwitchOrWorktreeResult{}, err
	}
	return SwitchOrWorktreeResult{Branch: branch}, nil
}

func (s *stdioServer) handleGitWorktreeAdd(ctx context.Context, rawParams json.RawMessage) (WorktreeAddResult, error) {
	if s.readonly {
		return WorktreeAddResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.worktree_add is prohibited")
	}
	var p WorktreeAddParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return WorktreeAddResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	branch := strings.TrimSpace(p.Branch)
	if err := validateGitRefArg(branch); err != nil {
		return WorktreeAddResult{}, err
	}
	baseRef := strings.TrimSpace(p.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	if err := validateGitRefArg(baseRef); err != nil {
		return WorktreeAddResult{}, err
	}
	repoDir, repoRoot, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return WorktreeAddResult{}, err
	}
	wtPath, wtRoot, err := s.resolveConfinedWorktreeTarget(p.Worktree, true, true, true)
	if err != nil {
		return WorktreeAddResult{}, err
	}

	_, _, _ = s.runGitExitCode(ctx, repoDir, repoRoot, "worktree", "prune")

	var addArgs []string
	if p.Reuse {
		if _, code, _ := s.runGitExitCode(ctx, repoDir, repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); code == 0 {
			addArgs = []string{"worktree", "add", wtPath, branch}
		}
	}
	if len(addArgs) == 0 {
		addArgs = []string{"worktree", "add", "-b", branch, wtPath, baseRef}
	}
	if _, addErr := s.runGitParameterized(ctx, repoDir, repoRoot, addArgs...); addErr != nil {
		return WorktreeAddResult{}, addErr
	}
	headOut, headErr := s.runGitParameterized(ctx, wtPath, wtRoot, "rev-parse", "HEAD")
	headSHA := ""
	if headErr == nil {
		headSHA = strings.TrimSpace(headOut)
	}
	return WorktreeAddResult{
		Repo:         repoDir,
		WorktreePath: wtPath,
		Branch:       branch,
		BaseRef:      baseRef,
		HeadSHA:      headSHA,
	}, nil
}

func (s *stdioServer) handleGitWorktreeCleanup(ctx context.Context, rawParams json.RawMessage) (WorktreeCleanupResult, error) {
	if s.readonly {
		return WorktreeCleanupResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.worktree_cleanup is prohibited")
	}
	var p WorktreeCleanupParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return WorktreeCleanupResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	if len(p.Repos) == 0 {
		return WorktreeCleanupResult{}, errcode.ErrParamInvalid.WithMsg("repos must be a non-empty list")
	}
	if len(s.worktreeRoots) == 0 {
		return WorktreeCleanupResult{}, errcode.ErrSecurityHighRisk.WithMsg("no writable allowed-worktree-roots configured").Wrap(errcode.ErrEffectRejected)
	}

	repos := make([]string, 0, len(p.Repos))
	repoCeilings := make(map[string]string, len(p.Repos))
	for _, rawRepo := range p.Repos {
		repoDir, ceiling, err := s.resolveSafeGitRepo(rawRepo, s.combinedRoots)
		if err != nil {
			return WorktreeCleanupResult{}, err
		}
		repos = append(repos, repoDir)
		repoCeilings[repoDir] = ceiling
	}

	slug := strings.TrimSpace(p.Slug)
	if len(p.ExactPaths) == 0 {
		if slug == "" || !reSafeSlug.MatchString(slug) {
			return WorktreeCleanupResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid worktree slug %q", p.Slug))
		}
	} else if slug != "" && !reSafeSlug.MatchString(slug) {
		return WorktreeCleanupResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid worktree slug %q", p.Slug))
	}

	managedRoots, err := s.resolveCleanupManagedRoots(p.ManagedRoots)
	if err != nil {
		return WorktreeCleanupResult{}, err
	}
	candidates, err := s.collectCleanupCandidates(p.ExactPaths, managedRoots, slug)
	if err != nil {
		return WorktreeCleanupResult{}, err
	}

	registered := s.registeredWorktreesAcrossRepos(ctx, repos, repoCeilings)
	toDelete, skippedUnregistered, dirtyPaths, err := s.evaluateCleanupCandidates(ctx, candidates, managedRoots, p.AllowedRepoNames, slug, p.Force, registered)
	if err != nil {
		return WorktreeCleanupResult{}, err
	}

	if len(dirtyPaths) > 0 {
		return WorktreeCleanupResult{
			OK:                  false,
			Dirty:               true,
			DirtyPaths:          dirtyPaths,
			SkippedUnregistered: skippedUnregistered,
		}, nil
	}

	removed := make([]string, 0, len(toDelete))
	for _, cand := range toDelete {
		if rmErr := os.RemoveAll(cand); rmErr != nil {
			return WorktreeCleanupResult{}, rmErr
		}
		removed = append(removed, cand)
	}

	pruned := make([]string, 0, len(repos))
	for _, rpath := range repos {
		if info, sErr := os.Stat(rpath); sErr == nil && info.IsDir() {
			_, _, _ = s.runGitExitCode(ctx, rpath, repoCeilings[rpath], "worktree", "prune")
			pruned = append(pruned, rpath)
		}
	}

	return WorktreeCleanupResult{
		OK:                  true,
		Dirty:               false,
		RemovedPaths:        removed,
		SkippedUnregistered: skippedUnregistered,
		PrunedRepos:         pruned,
	}, nil
}

func (s *stdioServer) resolveCleanupManagedRoots(rawRoots []string) ([]string, error) {
	if len(rawRoots) == 0 {
		return slicesClone(s.worktreeRoots), nil
	}
	out := make([]string, 0, len(rawRoots))
	for _, raw := range rawRoots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if hasDotDotSegment(trimmed) || strings.ContainsAny(trimmed, "\x00\r\n") {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("managed_root escapes allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
		var cand string
		if filepath.IsAbs(trimmed) {
			cand = filepath.Clean(trimmed)
		} else {
			cand = filepath.Clean(filepath.Join(s.worktreeRoots[0], trimmed))
		}
		eval, err := evalPathAllowMissing(cand)
		if err != nil {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("failed resolving managed_root").Wrap(errcode.ErrEffectRejected)
		}
		if _, ok := findContainingRoot(s.worktreeRoots, eval); !ok {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("managed_root is outside allowed-worktree-roots").Wrap(errcode.ErrEffectRejected)
		}
		out = append(out, eval)
	}
	return mergeUniqueStrings(out), nil
}

func (s *stdioServer) collectCleanupCandidates(exactPaths, managedRoots []string, slug string) ([]string, error) {
	seen := make(map[string]struct{})
	var candidates []string
	addCand := func(p string) {
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		candidates = append(candidates, p)
	}

	if len(exactPaths) > 0 {
		for _, raw := range exactPaths {
			cand, _, err := s.resolveConfinedWorktreeTarget(raw, true, true, false)
			if err != nil {
				return nil, err
			}
			addCand(cand)
		}
		return candidates, nil
	}

	for _, mroot := range managedRoots {
		patterns := []string{
			filepath.Join(mroot, slug),
			filepath.Join(mroot, "*-"+slug),
			filepath.Join(mroot, "*-"+slug+"-r*"),
		}
		for _, pat := range patterns {
			hits, gErr := filepath.Glob(pat)
			if gErr != nil {
				continue
			}
			sort.Strings(hits)
			for _, hit := range hits {
				addCand(filepath.Clean(hit))
			}
		}
	}
	return candidates, nil
}

func (s *stdioServer) registeredWorktreesAcrossRepos(ctx context.Context, repos []string, ceilings map[string]string) map[string]struct{} {
	registered := make(map[string]struct{})
	for _, rpath := range repos {
		out, code, _ := s.runGitExitCode(ctx, rpath, ceilings[rpath], "worktree", "list", "--porcelain")
		if code != 0 {
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			if !strings.HasPrefix(line, "worktree ") {
				continue
			}
			wt := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			if wt == "" {
				continue
			}
			cleanWT := filepath.Clean(wt)
			registered[cleanWT] = struct{}{}
			if evalWT, err := filepath.EvalSymlinks(cleanWT); err == nil {
				registered[filepath.Clean(evalWT)] = struct{}{}
			}
		}
	}
	return registered
}

func (s *stdioServer) evaluateCleanupCandidates(
	ctx context.Context,
	candidates, managedRoots, allowedRepoNames []string,
	slug string,
	force bool,
	registered map[string]struct{},
) (toDelete, skippedUnregistered, dirtyPaths []string, err error) {
	for _, cand := range candidates {
		lfi, lErr := os.Lstat(cand)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				continue
			}
			return nil, nil, nil, lErr
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return nil, nil, nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("worktree cleanup rejected symlink %q", cand)).Wrap(errcode.ErrEffectRejected)
		}
		if !lfi.IsDir() {
			continue
		}
		resolved, wtRoot, wErr := s.resolveConfinedWorktreeTarget(cand, false, true, false)
		if wErr != nil {
			return nil, nil, nil, wErr
		}
		if !matchesCleanupOwner(resolved, allowedRepoNames, managedRoots, slug) {
			return nil, nil, nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("unmanaged worktree path %q", resolved)).Wrap(errcode.ErrEffectRejected)
		}
		if _, ok := registered[resolved]; !ok {
			if _, okRaw := registered[cand]; !okRaw {
				skippedUnregistered = append(skippedUnregistered, resolved)
				continue
			}
		}
		if !force {
			stOut, code, stErr := s.runGitExitCode(ctx, resolved, wtRoot, "status", "--porcelain")
			if code != 0 || stErr != nil {
				return nil, nil, nil, errcode.ErrGateBlocked.WithMsg(fmt.Sprintf("worktree status check failed for %q", resolved)).Wrap(errcode.ErrEffectRejected)
			}
			if strings.TrimSpace(stOut) != "" {
				dirtyPaths = append(dirtyPaths, resolved)
			}
		}
		toDelete = append(toDelete, resolved)
	}
	return toDelete, skippedUnregistered, dirtyPaths, nil
}

func matchesCleanupOwner(candidate string, allowedRepoNames, managedRoots []string, slug string) bool {
	if len(allowedRepoNames) == 0 {
		return true
	}
	parent := filepath.Dir(candidate)
	base := filepath.Base(candidate)
	rootSet := make(map[string]struct{}, len(managedRoots))
	for _, r := range managedRoots {
		rootSet[filepath.Clean(r)] = struct{}{}
	}
	if _, ok := rootSet[filepath.Clean(parent)]; !ok {
		return false
	}
	for _, rawName := range allowedRepoNames {
		rname := strings.TrimSpace(rawName)
		if rname == "" {
			continue
		}
		if base == "wt-"+rname+"-"+slug || base == rname+"-"+slug || strings.HasPrefix(base, rname+"-"+slug+"-r") {
			return true
		}
	}
	return false
}

func (s *stdioServer) handleGitCheckCommits(ctx context.Context, rawParams json.RawMessage) (CheckCommitsResult, error) {
	var p CheckCommitsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return CheckCommitsResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return CheckCommitsResult{}, err
	}
	remote, err := validateGitRemoteArg(p.Remote)
	if err != nil {
		return CheckCommitsResult{}, err
	}

	res := CheckCommitsResult{
		Repo:    repoDir,
		Remote:  remote,
		Fetched: p.Fetch,
		FetchOK: true,
		Results: make([]CommitCheckResultItem, 0, len(p.Checks)),
	}
	if p.Fetch {
		if _, code, fErr := s.runGitExitCode(ctx, repoDir, root, "fetch", remote, "--prune"); code != 0 || fErr != nil {
			res.FetchOK = false
			if fErr != nil {
				res.FetchError = fErr.Error()
			}
		}
	}

	for _, item := range p.Checks {
		sha := strings.TrimSpace(item.SHA)
		targetRef := strings.TrimSpace(item.TargetRef)
		if err := validateGitRefArg(sha); err != nil {
			return CheckCommitsResult{}, err
		}
		if err := validateGitRefArg(targetRef); err != nil {
			return CheckCommitsResult{}, err
		}

		entry := CommitCheckResultItem{
			SHA:       sha,
			TargetRef: targetRef,
			MRSHA:     strings.TrimSpace(item.MRSHA),
		}
		cand := sha
		if entry.MRSHA != "" {
			if err := validateGitRefArg(entry.MRSHA); err != nil {
				return CheckCommitsResult{}, err
			}
			_, catCode, _ := s.runGitExitCode(ctx, repoDir, root, "cat-file", "-e", entry.MRSHA+"^{commit}")
			entry.MRSHAExists = catCode == 0
			if entry.MRSHAExists {
				_, ancCode, _ := s.runGitExitCode(ctx, repoDir, root, "merge-base", "--is-ancestor", sha, entry.MRSHA)
				entry.SHAInMRSHA = ancCode == 0
				if entry.SHAInMRSHA {
					cand = entry.MRSHA
				}
			}
		}

		fullTarget := s.resolveCheckTargetRef(ctx, repoDir, root, remote, p.Remote == "", targetRef)
		_, mbCode, mbErr := s.runGitExitCode(ctx, repoDir, root, "merge-base", "--is-ancestor", cand, fullTarget)
		entry.InTarget = mbCode == 0
		if mbCode != 0 && mbCode != 1 && mbErr != nil {
			entry.Error = mbErr.Error()
		}
		res.Results = append(res.Results, entry)
	}
	return res, nil
}

func (s *stdioServer) resolveCheckTargetRef(ctx context.Context, repoDir, root, remote string, defaultRemote bool, targetRef string) string {
	if strings.HasPrefix(targetRef, "refs/") || strings.HasPrefix(targetRef, remote+"/") {
		return targetRef
	}
	remoteCandidate := remote + "/" + targetRef
	if _, code, _ := s.runGitExitCode(ctx, repoDir, root, "rev-parse", "--verify", "--quiet", "refs/remotes/"+remoteCandidate); code == 0 {
		return remoteCandidate
	}
	if defaultRemote {
		if _, code, _ := s.runGitExitCode(ctx, repoDir, root, "rev-parse", "--verify", "--quiet", "refs/heads/"+targetRef); code == 0 {
			return targetRef
		}
	}
	return remoteCandidate
}

func (s *stdioServer) handleGitPush(ctx context.Context, rawParams json.RawMessage) (GitPushResult, error) {
	if s.readonly {
		return GitPushResult{}, errcode.ErrUnauthorized.WithMsg("readonly mode: git.push is prohibited")
	}
	var p GitPushParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return GitPushResult{}, errcode.ErrParamInvalid.Wrap(err)
	}
	remote, err := validateGitRemoteArg(p.Remote)
	if err != nil {
		return GitPushResult{}, err
	}
	branch := strings.TrimSpace(p.Branch)
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if err := validateGitPushBranch(branch); err != nil {
		return GitPushResult{}, err
	}
	reviewSHA := strings.TrimSpace(p.ReviewSHA)
	if reviewSHA == "" {
		return GitPushResult{}, errcode.ErrGateBlocked.
			WithMsg("git.push requires non-empty review_sha").
			Wrap(errcode.ErrEffectRejected)
	}
	if !reSafeGitSHA.MatchString(reviewSHA) {
		return GitPushResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid review_sha %q", p.ReviewSHA))
	}

	leaseArg := "--force-with-lease"
	if lease := strings.TrimSpace(p.ExpectedLease); lease != "" {
		if !reSafeGitSHA.MatchString(lease) {
			return GitPushResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid expected_lease %q", p.ExpectedLease))
		}
		leaseArg = fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, lease)
	}

	repoDir, root, err := s.resolveSafeGitRepo(p.Repo, s.combinedRoots)
	if err != nil {
		return GitPushResult{}, err
	}

	headOut, headErr := s.runGitParameterized(ctx, repoDir, root, "rev-parse", "HEAD")
	if headErr != nil {
		return GitPushResult{}, headErr
	}
	headSHA := strings.TrimSpace(headOut)
	if !strings.EqualFold(reviewSHA, headSHA) {
		return GitPushResult{}, errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("review_sha %q does not match current HEAD %q", reviewSHA, headSHA)).
			Wrap(errcode.ErrEffectRejected)
	}

	refspec := headSHA + ":refs/heads/" + branch
	out, pushErr := s.runGitParameterized(ctx, repoDir, root, "push", leaseArg, remote, refspec)
	if pushErr != nil {
		return GitPushResult{}, pushErr
	}
	return GitPushResult{
		Repo:      repoDir,
		Remote:    remote,
		Branch:    branch,
		PushedSHA: headSHA,
		Output:    out,
	}, nil
}

func (s *stdioServer) handleRepoInventory(ctx context.Context, rawParams json.RawMessage) (RepoInventoryResult, error) {
	var p RepoInventoryParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return RepoInventoryResult{}, errcode.ErrParamInvalid.Wrap(err)
		}
	}
	prefRefs := make([]string, 0, len(p.PreferredRefs)+1)
	if len(p.PreferredRefs) == 0 {
		prefRefs = append(prefRefs, defaultPreferredInventoryRefs...)
	} else {
		for _, rawRef := range p.PreferredRefs {
			ref := strings.TrimSpace(rawRef)
			if ref == "" {
				continue
			}
			if err := validateGitRefArg(ref); err != nil {
				return RepoInventoryResult{}, err
			}
			prefRefs = append(prefRefs, ref)
		}
		if len(prefRefs) == 0 {
			prefRefs = append(prefRefs, defaultPreferredInventoryRefs...)
		}
	}
	if !containsString(prefRefs, "HEAD") {
		prefRefs = append(prefRefs, "HEAD")
	}

	ckNorm := make(map[string][]string, len(p.ConfigKeysByProject))
	for k, vals := range p.ConfigKeysByProject {
		projKey := strings.ToLower(strings.TrimSpace(k))
		if projKey == "" {
			continue
		}
		ckNorm[projKey] = mergeUniqueStrings(ckNorm[projKey], trimNonEmptySlice(vals))
	}

	invRoots := s.repoRoots
	if len(invRoots) == 0 {
		invRoots = s.combinedRoots
	}

	projects := make(map[string]ProjectInventory)
	for _, tgt := range p.Targets {
		proj := strings.TrimSpace(tgt.Project)
		if proj == "" {
			continue
		}
		repoDir, root, err := s.resolveSafeGitRepo(tgt.RepoPath, invRoots)
		if err != nil {
			return RepoInventoryResult{}, err
		}
		repoBase := filepath.Base(repoDir)
		validRefs := s.collectUniqueValidRefs(ctx, repoDir, root, prefRefs)
		fileSet := make(map[string]struct{})
		for _, ref := range validRefs {
			out, code, _ := s.runGitExitCode(ctx, repoDir, root, "ls-tree", "-r", "--name-only", ref)
			if code != 0 {
				continue
			}
			for _, ln := range strings.Split(out, "\n") {
				rel := strings.TrimSpace(ln)
				if rel == "" {
					continue
				}
				fileSet[path.Join(repoBase, filepath.ToSlash(rel))] = struct{}{}
			}
		}

		ckFoundSet := make(map[string]struct{})
		for _, ck := range ckNorm[strings.ToLower(proj)] {
			for _, ref := range validRefs {
				_, code, _ := s.runGitExitCode(ctx, repoDir, root, "grep", "-IFq", "--", ck, ref)
				if code == 0 {
					ckFoundSet[ck] = struct{}{}
					break
				}
			}
		}

		if len(fileSet) > 0 || len(ckFoundSet) > 0 {
			slot := projects[proj]
			if !containsString(slot.Repos, repoBase) {
				slot.Repos = append(slot.Repos, repoBase)
			}
			for f := range fileSet {
				slot.Files = append(slot.Files, f)
			}
			for ck := range ckFoundSet {
				slot.ConfigKeysFound = append(slot.ConfigKeysFound, ck)
			}
			slot.Files = mergeUniqueStrings(slot.Files)
			slot.ConfigKeysFound = mergeUniqueStrings(slot.ConfigKeysFound)
			sort.Strings(slot.Repos)
			sort.Strings(slot.Files)
			sort.Strings(slot.ConfigKeysFound)
			projects[proj] = slot
		}
	}

	return RepoInventoryResult{Projects: projects}, nil
}

func (s *stdioServer) collectUniqueValidRefs(ctx context.Context, repoDir, root string, refs []string) []string {
	seenSHAs := make(map[string]struct{}, len(refs))
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		shaOut, code, _ := s.runGitExitCode(ctx, repoDir, root, "rev-parse", "--verify", "--quiet", ref)
		if code != 0 {
			continue
		}
		sha := strings.TrimSpace(shaOut)
		if sha != "" {
			if _, dup := seenSHAs[sha]; dup {
				continue
			}
			seenSHAs[sha] = struct{}{}
		}
		out = append(out, ref)
	}
	return out
}

func trimNonEmptySlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, item := range in {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func containsString(items []string, needle string) bool {
	for _, item := range items {
		if item == needle {
			return true
		}
	}
	return false
}

func validateGitRefArg(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || !reSafeGitRef.MatchString(ref) {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git ref %q", ref))
	}
	return nil
}

func validateGitPushBranch(branch string) error {
	if branch == "" || strings.HasPrefix(branch, "+") || strings.Contains(branch, ":") {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git push branch %q", branch))
	}
	return validateGitRefArg(branch)
}

func validateGitRemoteArg(raw string) (string, error) {
	remote := strings.TrimSpace(raw)
	if remote == "" {
		remote = defaultRemoteName
	}
	if strings.HasPrefix(remote, "-") || !reSafeRemote.MatchString(remote) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git remote %q", raw))
	}
	return remote, nil
}

// BuildSSHArgs constructs hardened parameterized `ssh` arguments using cfg.Readonly,
// short `ControlPath=~/.xtwin/ssh-ctl/%C`, and explicit `["sh", "-c", quoted]` remote invocation.
func BuildSSHArgs(cfg config.RemoteNodeConfig) ([]string, error) {
	return BuildSSHArgsForMode(cfg, cfg.Readonly)
}

// BuildSSHArgsForMode constructs hardened parameterized `ssh` arguments for an explicit readonly/readwrite session.
func BuildSSHArgsForMode(cfg config.RemoteNodeConfig, readonly bool) ([]string, error) {
	host := strings.TrimSpace(cfg.Host)
	if host == "" || strings.HasPrefix(host, "-") || !reSafeSSHIdent.MatchString(host) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node host %q", cfg.Host))
	}
	user := strings.TrimSpace(cfg.User)
	if user != "" && (strings.HasPrefix(user, "-") || !reSafeSSHIdent.MatchString(user)) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node user %q", cfg.User))
	}
	bin := strings.TrimSpace(cfg.XTwinBin)
	if bin == "" {
		bin = "xtwin"
	}
	if strings.HasPrefix(bin, "-") || !reSafePathArg.MatchString(bin) {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid remote node xtwin_bin %q", cfg.XTwinBin))
	}

	ctlPath, err := validateControlPath(cfg.ControlPath)
	if err != nil {
		return nil, err
	}

	remoteTokens, err := buildRemoteNodeCommandTokens(bin, cfg, readonly)
	if err != nil {
		return nil, err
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
			return nil, errcode.ErrConfigInvalid.WithMsg("identity_file must not start with '-'")
		}
		args = append(args, "-i", idFile)
	}

	dest := host
	if user != "" {
		dest = user + "@" + host
	}
	innerCmd := strings.Join(remoteTokens, " ")
	args = append(args, "--", dest, "sh", "-c", shellSingleQuote(innerCmd))
	return args, nil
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
		MethodRepoInventory:
		return true
	default:
		return false
	}
}

// RemoteNodeClient aliases Client for external callers.
type RemoteNodeClient = Client

// Client manages separate read-only and read-write persistent NDJSON-RPC sessions
// to a local subprocess or SSH `xtwin node --stdio` server.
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
	stdin  io.WriteCloser
	reader *bufio.Reader
	seq    atomic.Int64
}

// NewClient validates cfg and returns a lazy-connecting split-session RemoteNodeClient.
func NewClient(name string, cfg config.RemoteNodeConfig) (*Client, error) {
	if len(cfg.Command) == 0 {
		if _, err := BuildSSHArgsForMode(cfg, true); err != nil {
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

func (s *rpcSession) ensureControlDir() {
	if len(s.cfg.Command) > 0 {
		return
	}
	ctl := strings.TrimSpace(s.cfg.ControlPath)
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

func (s *rpcSession) ensureStartedLocked() error {
	if s.cmd != nil && s.stdin != nil && s.reader != nil {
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
	s.stdin = stdinPipe
	s.reader = bufio.NewReaderSize(stdoutPipe, maxRPCLineBytes)
	return nil
}

func (s *rpcSession) resetLocked() {
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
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
		if err := s.ensureStartedLocked(); err != nil {
			startErr := errcode.ErrExecutorFailed.
				WithMsg(fmt.Sprintf("failed starting remote node %q: %s", s.name, logger.RedactSecrets(err.Error()))).
				Wrap(errcode.ErrEffectRejected)
			if s.readonly && attempt+1 < attempts {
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
	stdin := s.stdin
	reader := s.reader
	go func() {
		if _, wErr := stdin.Write(reqBytes); wErr != nil {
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

// ToolProvider exposes configured RemoteNodes as MCP-compatible `node__*` tools (`sdk.ToolProvider`).
type ToolProvider struct {
	mu          sync.Mutex
	defaultNode string
	hasWritable bool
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
	hasWritable := false
	for k, v := range nodes {
		clean := strings.TrimSpace(k)
		if clean == "" {
			continue
		}
		names = append(names, clean)
		cp[clean] = v
		if !v.Readonly {
			hasWritable = true
		}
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
		hasWritable: hasWritable,
		configs:     cp,
		clients:     make(map[string]*Client, len(cp)),
	}
}

// ListTools returns `node__read_file`, `node__list_dir`, `node__git_status`, `node__git_diff`,
// `node__git_log`, plus non-readonly `node__git_fetch` and `node__switch_or_worktree` when writable nodes exist.
func (p *ToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || len(p.configs) == 0 {
		return nil, nil
	}
	tools := []sdk.ToolDefinition{
		{
			Server:        "node",
			Name:          "read_file",
			QualifiedName: ToolNodeReadFile,
			Description:   "Read a bounded slice of a regular file inside a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node":   map[string]any{"type": "string", "description": "Configured remote_nodes key (optional when only one node is configured)."},
					"path":   map[string]any{"type": "string", "description": "Relative or confined file path."},
					"offset": map[string]any{"type": "integer", "description": "Byte offset (>=0)."},
					"limit":  map[string]any{"type": "integer", "description": "Max bytes to read (<=262144)."},
				},
				"required": []string{"path"},
			},
		},
		{
			Server:        "node",
			Name:          "list_dir",
			QualifiedName: ToolNodeListDir,
			Description:   "List directory entries inside a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative or confined directory path (defaults to root)."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_status",
			QualifiedName: ToolNodeGitStatus,
			Description:   "Inspect git working tree status for a repository under a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative or confined repository path."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_diff",
			QualifiedName: ToolNodeGitDiff,
			Description:   "Inspect parameterized git diff for a repository under a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node": map[string]any{"type": "string"},
					"path": map[string]any{"type": "string", "description": "Relative or confined repository path."},
					"base": map[string]any{"type": "string", "description": "Optional base commit/branch ref."},
					"file": map[string]any{"type": "string", "description": "Optional relative file filter."},
				},
			},
		},
		{
			Server:        "node",
			Name:          "git_log",
			QualifiedName: ToolNodeGitLog,
			Description:   "Read recent one-line git commit history for a repository under a remote node's allowed roots.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"node":  map[string]any{"type": "string"},
					"path":  map[string]any{"type": "string", "description": "Relative or confined repository path."},
					"limit": map[string]any{"type": "integer", "description": "Maximum commits to return (default 20, max 100)."},
				},
			},
		},
	}

	if p.hasWritable {
		tools = append(tools,
			sdk.ToolDefinition{
				Server:        "node",
				Name:          "git_fetch",
				QualifiedName: ToolNodeGitFetch,
				Description:   "Fetch remote tracking refs for a repository on a non-readonly remote node.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"node":   map[string]any{"type": "string"},
						"repo":   map[string]any{"type": "string", "description": "Relative or confined repository path."},
						"remote": map[string]any{"type": "string", "description": "Remote name (default origin)."},
						"prune":  map[string]any{"type": "boolean", "description": "Prune deleted remote branches."},
					},
					"required": []string{"repo"},
				},
			},
			sdk.ToolDefinition{
				Server:        "node",
				Name:          "switch_or_worktree",
				QualifiedName: ToolNodeSwitchOrWorktree,
				Description:   "Create a confined worktree under allowed_worktree_roots or switch branches on a non-readonly remote node.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"node":     map[string]any{"type": "string"},
						"repo":     map[string]any{"type": "string", "description": "Relative or confined repository path."},
						"branch":   map[string]any{"type": "string", "description": "Branch name to switch to or create."},
						"worktree": map[string]any{"type": "string", "description": "Optional target worktree path under allowed_worktree_roots."},
						"create":   map[string]any{"type": "boolean", "description": "Create branch when switching in-place."},
					},
					"required": []string{"repo", "branch"},
				},
			},
		)
	}
	return tools, nil
}

// CallTool executes one `node__*` tool call against the target RemoteNodeClient.
func (p *ToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || len(p.configs) == 0 {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("no remote_nodes configured")
	}
	var args struct {
		Node     string `json:"node"`
		Path     string `json:"path"`
		Repo     string `json:"repo"`
		Base     string `json:"base"`
		File     string `json:"file"`
		Remote   string `json:"remote"`
		Branch   string `json:"branch"`
		Worktree string `json:"worktree"`
		Create   bool   `json:"create"`
		Prune    bool   `json:"prune"`
		Offset   int64  `json:"offset"`
		Limit    int    `json:"limit"`
	}
	if raw := strings.TrimSpace(argsJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for node tool").Wrap(err)
		}
	}
	cli, cfg, err := p.resolveClientAndConfig(args.Node)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	repoRel := strings.TrimSpace(args.Repo)
	if repoRel == "" {
		repoRel = strings.TrimSpace(args.Path)
	}

	switch qualifiedName {
	case ToolNodeReadFile:
		res, callErr := cli.ReadFile(ctx, args.Path, args.Offset, args.Limit)
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	case ToolNodeListDir:
		res, callErr := cli.ListDir(ctx, args.Path)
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
	case ToolNodeGitFetch:
		if cfg.Readonly {
			return sdk.ToolCallResult{}, errcode.ErrUnauthorized.WithMsg("node__git_fetch is prohibited on readonly remote node")
		}
		res, callErr := cli.GitFetch(ctx, GitFetchParams{
			Repo:   repoRel,
			Remote: args.Remote,
			Prune:  args.Prune,
		})
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	case ToolNodeSwitchOrWorktree:
		if cfg.Readonly {
			return sdk.ToolCallResult{}, errcode.ErrUnauthorized.WithMsg("node__switch_or_worktree is prohibited on readonly remote node")
		}
		res, callErr := cli.GitSwitchOrWorktree(ctx, SwitchOrWorktreeParams{
			Repo:     repoRel,
			Branch:   args.Branch,
			Worktree: args.Worktree,
			Create:   args.Create,
		})
		if callErr != nil {
			return sdk.ToolCallResult{}, callErr
		}
		b, _ := json.Marshal(res)
		return sdk.ToolCallResult{Content: string(b)}, nil
	default:
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown node tool %q", qualifiedName))
	}
}

func (p *ToolProvider) resolveClientAndConfig(requested string) (*Client, config.RemoteNodeConfig, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = p.defaultNode
	}
	if name == "" {
		return nil, config.RemoteNodeConfig{}, errcode.ErrParamMissing.WithMsg("node parameter is required when multiple remote_nodes are configured")
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	cfg, ok := p.configs[name]
	if !ok {
		return nil, config.RemoteNodeConfig{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown remote node %q", name))
	}
	if c, ok := p.clients[name]; ok {
		return c, cfg, nil
	}
	cli, err := NewClient(name, cfg)
	if err != nil {
		return nil, config.RemoteNodeConfig{}, err
	}
	p.clients[name] = cli
	return cli, cfg, nil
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
		cli, _, err := p.resolveClientAndConfig(name)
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
		detail := fmt.Sprintf("allowed_root=%s readonly=%v", ping.AllowedRoot, ping.Readonly)
		if ping.AllowedRoot == "" {
			detail = fmt.Sprintf("repo_roots=%v worktree_roots=%v readonly=%v", ping.AllowedRepoRoots, ping.AllowedWorktreeRoots, ping.Readonly)
		}
		out = append(out, sdk.HealthReport{
			Name:   "node:" + name,
			Kind:   "remote_node",
			State:  sdk.HealthHealthy,
			Detail: detail,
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
