// Package node implements XTwin's controlled pure-Go NDJSON-RPC remote node server (`xtwin node --stdio`)
// and split read/write SSH/subprocess client (`RemoteNodeClient`) + MCP-compatible `sdk.ToolProvider`
// with dual-root symlink-safe path confinement.
package node

import (
	"encoding/json"
	"regexp"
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
