// Package node implements XTwin's controlled pure-Go NDJSON-RPC execution host
// (`xtwin node --stdio` and `xtwin node --unix-socket`) and split read/write
// SSH/subprocess/Unix-socket client (`RemoteNodeClient`) + MCP-compatible `sdk.ToolProvider`
// with dual-root symlink-safe path confinement and reconnectable detached task buffering.
package node

import (
	"encoding/json"
	"regexp"
	"time"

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
	// MethodTaskStart launches a detached subprocess on the node host and returns a task handle.
	MethodTaskStart = "node.task_start"
	// MethodTaskAttach drains buffered output from a detached task handle and reports completion/usage.
	MethodTaskAttach = "node.task_attach"
	// MethodTaskStatus queries current status, buffer cursors, and usage for a detached task handle.
	MethodTaskStatus = "node.task_status"
	// MethodTaskCancel terminates a running detached task handle.
	MethodTaskCancel = "node.task_cancel"

	// TaskStateRunning indicates the hosted subprocess is currently executing.
	TaskStateRunning = "running"
	// TaskStateSucceeded indicates the hosted subprocess exited cleanly with status 0.
	TaskStateSucceeded = "succeeded"
	// TaskStateFailed indicates the hosted subprocess exited with a non-zero status or start/wait error.
	TaskStateFailed = "failed"
	// TaskStateCanceled indicates the hosted subprocess was canceled via node.task_cancel or host shutdown.
	TaskStateCanceled = "canceled"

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

	defaultReadLimitBytes      = 64 * 1024
	maxReadLimitBytes          = 256 * 1024
	maxRPCLineBytes            = 2 * 1024 * 1024
	defaultGitLogLimit         = 20
	maxGitLogLimit             = 100
	defaultRemoteName          = "origin"
	defaultControlPath         = "~/.xtwin/ssh-ctl/%C"
	maxUnixSocketPathLen       = 103
	expandedCTokenLen          = 40
	defaultTaskBufferBytes     = 1024 * 1024
	maxTaskBufferBytes         = 16 * 1024 * 1024
	defaultTaskChunkBytes      = 32 * 1024
	defaultTaskRetention       = time.Hour
	defaultMaxRetainedTasks    = 128
	defaultTaskAttachWaitMS    = 5000
	maxTaskAttachWaitMS        = 30000
	defaultTaskAttachMaxChunks = 256
	taskCancelGracePeriod      = 2 * time.Second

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
	catTaskNotFound     = "task_not_found"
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

// ServerOptions configures an `xtwin node --stdio` or `xtwin node --unix-socket` NDJSON-RPC server loop.
type ServerOptions struct {
	AllowedRoot          string
	AllowedRepoRoots     []string
	AllowedWorktreeRoots []string
	Readonly             bool
	UnixSocket           string
	AllowedTaskCommands  []string
	TaskBufferBytes      int
	TaskRetention        time.Duration
	MaxRetainedTasks     int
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
	Transport            string   `json:"transport,omitempty"`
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

// TaskStartParams specifies parameters for `node.task_start`.
type TaskStartParams struct {
	Handle     string            `json:"handle,omitempty"`
	Command    string            `json:"command"`
	Args       []string          `json:"args,omitempty"`
	CWD        string            `json:"cwd,omitempty"`
	Stdin      string            `json:"stdin,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// TaskStartResult summarizes a launched (or idempotently matched) detached task handle.
type TaskStartResult struct {
	Handle    string `json:"handle"`
	Status    string `json:"status"`
	PID       int    `json:"pid,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	StartedAt string `json:"started_at"`
	Reused    bool   `json:"reused,omitempty"`
}

// TaskOutputChunk represents one sequenced stdout/stderr chunk in a hosted task's ring buffer.
type TaskOutputChunk struct {
	Seq       int64  `json:"seq"`
	Stream    string `json:"stream"` // stdout | stderr
	Data      string `json:"data"`
	Timestamp string `json:"timestamp"`
}

// TaskAttachParams specifies parameters for `node.task_attach`.
type TaskAttachParams struct {
	Handle    string `json:"handle"`
	AfterSeq  int64  `json:"after_seq,omitempty"`
	WaitMS    int    `json:"wait_ms,omitempty"`
	MaxChunks int    `json:"max_chunks,omitempty"`
}

// TaskAttachResult returns buffered output chunks since `after_seq` plus current task state and usage.
type TaskAttachResult struct {
	Handle        string            `json:"handle"`
	Status        string            `json:"status"`
	Completed     bool              `json:"completed"`
	ExitCode      int               `json:"exit_code"`
	Error         string            `json:"error,omitempty"`
	Model         string            `json:"model,omitempty"`
	Chunks        []TaskOutputChunk `json:"chunks,omitempty"`
	NextSeq       int64             `json:"next_seq"`
	EarliestSeq   int64             `json:"earliest_seq"`
	Truncated     bool              `json:"truncated,omitempty"`
	DroppedBytes  int64             `json:"dropped_bytes,omitempty"`
	BufferedBytes int64             `json:"buffered_bytes"`
	TotalBytes    int64             `json:"total_bytes"`
	StartedAt     string            `json:"started_at"`
	FinishedAt    string            `json:"finished_at,omitempty"`
	DurationMS    int64             `json:"duration_ms,omitempty"`
	Usage         *sdk.UsageMetrics `json:"usage,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// TaskStatusParams specifies parameters for `node.task_status`.
type TaskStatusParams struct {
	Handle string `json:"handle"`
}

// TaskStatusResult reports current execution status, ring-buffer watermarks, and usage for a detached task.
type TaskStatusResult struct {
	Handle        string            `json:"handle"`
	Status        string            `json:"status"`
	Completed     bool              `json:"completed"`
	PID           int               `json:"pid,omitempty"`
	CWD           string            `json:"cwd,omitempty"`
	ExitCode      int               `json:"exit_code"`
	Error         string            `json:"error,omitempty"`
	Model         string            `json:"model,omitempty"`
	NextSeq       int64             `json:"next_seq"`
	EarliestSeq   int64             `json:"earliest_seq"`
	DroppedBytes  int64             `json:"dropped_bytes,omitempty"`
	BufferedBytes int64             `json:"buffered_bytes"`
	TotalBytes    int64             `json:"total_bytes"`
	StartedAt     string            `json:"started_at"`
	FinishedAt    string            `json:"finished_at,omitempty"`
	DurationMS    int64             `json:"duration_ms,omitempty"`
	Usage         *sdk.UsageMetrics `json:"usage,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// TaskCancelParams specifies parameters for `node.task_cancel`.
type TaskCancelParams struct {
	Handle string `json:"handle"`
	Reason string `json:"reason,omitempty"`
}

// TaskCancelResult reports the outcome of `node.task_cancel`.
type TaskCancelResult struct {
	Handle      string `json:"handle"`
	Status      string `json:"status"`
	Canceled    bool   `json:"canceled"`
	AlreadyDone bool   `json:"already_done,omitempty"`
}
