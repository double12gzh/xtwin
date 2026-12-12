package knowledge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	gitBinaryName          = "git"
	gitDefaultBranchName   = "main"
	gitRemoteOrigin        = "origin"
	gitHooksDisableArg     = "core.hooksPath=/dev/null"
	gitCursorKeyPrefix     = "kb_git:"
	gitCursorTimeLayout    = "2006-01-02T15:04:05.000000000Z"
	gitPublishEffectKind   = "kb.git_publish"
	gitPRBranchPrefix      = "xtwin/kb-"
	gitDirectPushAttempts  = 3
	gitDefaultAuthorName   = "XTwin"
	gitDefaultAuthorEmail  = "xtwin@local"
	gitSubcmdPush          = "push"
	gitSubcmdWorktree      = "worktree"
	gitSubcmdRevParse      = "rev-parse"
	gitSubcmdFetch         = "fetch"
	gitSubcmdCheckout      = "checkout"
	gitPRBodyMaxNoteRunes  = 4000
	gitPRTitleMaxRunes     = 120
	gitForgeStateOpen      = "open"
	gitForgeKindGitLab     = "gitlab"
	gitRemoteOriginRefsFmt = "origin/%s"
	gitForceFlag           = "--force"
)

var errGitOverwriteConflict = errors.New("concurrent overwrite conflict in worktree")

var gitVaultMuRegistry = struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}{
	locks: make(map[string]*sync.Mutex),
}

func canonicalGitLockKey(ctx context.Context, absRoot string) string {
	cleaned := filepath.Clean(absRoot)
	if resolved, err := evalDeepestAncestor(cleaned); err == nil && strings.TrimSpace(resolved) != "" {
		cleaned = filepath.Clean(resolved)
	}
	if mainCheckout := gitutil.ResolveMainCheckout(ctx, cleaned); strings.TrimSpace(mainCheckout) != "" {
		return filepath.Clean(mainCheckout)
	}
	return cleaned
}

func sharedGitVaultMutex(ctx context.Context, absRoot string) *sync.Mutex {
	key := canonicalGitLockKey(ctx, absRoot)
	gitVaultMuRegistry.mu.Lock()
	defer gitVaultMuRegistry.mu.Unlock()
	if m, ok := gitVaultMuRegistry.locks[key]; ok {
		return m
	}
	m := &sync.Mutex{}
	gitVaultMuRegistry.locks[key] = m
	return m
}

// EffectExecutor decouples Outbox-protected side-effect execution in internal/knowledge from internal/kernel.
type EffectExecutor interface {
	RunEffect(ctx context.Context, kind, idempotencyKey string, payload any, fn func(context.Context) (string, error)) (resultJSON string, cached bool, err error)
}

// InboundSyncState carries Git remote commit metadata between PrepareInboundSync and CommitInboundSync.
type InboundSyncState struct {
	VaultID        string   `json:"vault_id"`
	RemoteCommit   string   `json:"remote_commit"`
	PreviousCommit string   `json:"previous_commit,omitempty"`
	ChangedFiles   []string `json:"changed_files,omitempty"`
}

// InboundSyncer is an optional VaultProvider extension for vaults that synchronize remote state before indexing
// and commit sync cursors after SQLite indexing succeeds.
type InboundSyncer interface {
	PrepareInboundSync(ctx context.Context, rebuild bool) (InboundSyncState, error)
	CommitInboundSync(ctx context.Context, state InboundSyncState) error
}

type gitVaultOptions struct {
	store         store.CursorStore
	outbox        EffectExecutor
	forge         sdk.Forge
	forgeOwner    string
	forgeRepo     string
	forgeResolver func(config.VaultConfig) (sdk.Forge, string, string, error)
	dataDir       string
}

// GitVaultOption configures optional dependencies on GitVault.
type GitVaultOption func(*gitVaultOptions)

// WithGitStore attaches the cursor store used for kb_git:<vaultID> sync_cursors tracking.
func WithGitStore(st store.CursorStore) GitVaultOption {
	return func(o *gitVaultOptions) {
		if !store.IsNil(st) {
			o.store = st
		}
	}
}

// WithGitEffectExecutor attaches the Outbox EffectExecutor used for kb.git_publish writebacks.
func WithGitEffectExecutor(exec EffectExecutor) GitVaultOption {
	return func(o *gitVaultOptions) {
		if exec != nil {
			o.outbox = exec
		}
	}
}

// WithGitForge attaches an sdk.Forge client and owner/repo coordinates for pr_branch PR/MR creation.
func WithGitForge(fg sdk.Forge, owner, repo string) GitVaultOption {
	return func(o *gitVaultOptions) {
		if fg != nil {
			o.forge = fg
			o.forgeOwner = strings.TrimSpace(owner)
			o.forgeRepo = strings.TrimSpace(repo)
		}
	}
}

// WithGitForgeResolver attaches a lazy per-vault Forge resolver used by BuildVaults and NewGitVault.
func WithGitForgeResolver(fn func(config.VaultConfig) (sdk.Forge, string, string, error)) GitVaultOption {
	return func(o *gitVaultOptions) {
		if fn != nil {
			o.forgeResolver = fn
		}
	}
}

// WithGitDataDir sets the workspace data directory fallback when VaultConfig.RootPath is empty.
func WithGitDataDir(dataDir string) GitVaultOption {
	return func(o *gitVaultOptions) {
		if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
			o.dataDir = trimmed
		}
	}
}

// GitVault implements Mode B Git-backed VaultProvider and InboundSyncer with headless Git safety,
// isolated git worktree mutations, Outbox writebacks, and automatic direct_push conflict fallback.
type GitVault struct {
	id                 string
	absRoot            string
	remoteURL          string
	sanitizedRemoteURL string
	defaultBranch      string
	writeStrategy      string
	draftsDir          string
	local              *LocalVault
	store              store.CursorStore
	outbox             EffectExecutor
	forge              sdk.Forge
	forgeOwner         string
	forgeRepo          string
}

// NewGitVault constructs a Mode B Git-backed VaultProvider from cfg and opts.
func NewGitVault(cfg config.VaultConfig, opts ...GitVaultOption) (*GitVault, error) {
	id := strings.TrimSpace(cfg.ID)
	if id == "" {
		return nil, errcode.ErrParamMissing.WithMsg("vault id is required")
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode != config.VaultModeGit {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("git vault cannot use mode %q", cfg.Mode))
	}
	remoteURL := strings.TrimSpace(cfg.GitRemoteURL)
	if remoteURL == "" {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("git vault %q requires git_remote_url", id))
	}
	defaultBranch := nonEmptyStr(cfg.GitDefaultBranch, gitDefaultBranchName)
	writeStrategy := strings.ToLower(strings.TrimSpace(cfg.GitWriteStrategy))
	if writeStrategy == "" {
		writeStrategy = config.GitWritePRBranch
	}
	switch writeStrategy {
	case config.GitWritePRBranch, config.GitWriteDirectPush, config.GitWriteReadonly:
	default:
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("git vault %q has invalid git_write_strategy %q", id, cfg.GitWriteStrategy))
	}

	var o gitVaultOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	rawRoot := strings.TrimSpace(cfg.RootPath)
	if rawRoot == "" {
		if o.dataDir == "" {
			return nil, errcode.ErrParamMissing.WithMsg(fmt.Sprintf("git vault %q requires root_path or data_dir", id))
		}
		rawRoot = filepath.Join(o.dataDir, "kb-git", id)
	}
	absRoot, err := filepath.Abs(rawRoot)
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("failed to resolve git vault root_path").Wrap(err)
	}

	draftsDir, err := NormalizeRelPath(nonEmptyStr(cfg.DraftsDir, defaultDraftsDir))
	if err != nil || hasHiddenDotSegment(draftsDir, true) {
		return nil, errcode.ErrConfigInvalid.WithMsg("invalid git vault drafts_dir")
	}

	localCfg := config.VaultConfig{
		ID:                id,
		Mode:              config.VaultModeLocal,
		RootPath:          absRoot,
		ObsidianVaultName: cfg.ObsidianVaultName,
		DraftsDir:         draftsDir,
		PublishedDir:      cfg.PublishedDir,
		PublishedDirs:     append([]string(nil), cfg.PublishedDirs...),
	}
	local, err := NewLocalVault(localCfg)
	if err != nil {
		return nil, err
	}

	fg := o.forge
	fgOwner := strings.TrimSpace(o.forgeOwner)
	fgRepo := strings.TrimSpace(o.forgeRepo)
	if fg == nil && o.forgeResolver != nil {
		resolvedFG, rOwner, rRepo, resErr := o.forgeResolver(cfg)
		if resErr != nil {
			return nil, resErr
		}
		fg = resolvedFG
		fgOwner = strings.TrimSpace(rOwner)
		fgRepo = strings.TrimSpace(rRepo)
	}
	if fg != nil && (fgOwner == "" || fgRepo == "") {
		parsedOwner, parsedRepo := parseOwnerRepoFromRemoteURL(remoteURL)
		if fgOwner == "" {
			fgOwner = parsedOwner
		}
		if fgRepo == "" {
			fgRepo = parsedRepo
		}
	}

	return &GitVault{
		id:                 id,
		absRoot:            absRoot,
		remoteURL:          remoteURL,
		sanitizedRemoteURL: sanitizeRemoteURL(remoteURL),
		defaultBranch:      defaultBranch,
		writeStrategy:      writeStrategy,
		draftsDir:          draftsDir,
		local:              local,
		store:              o.store,
		outbox:             o.outbox,
		forge:              fg,
		forgeOwner:         fgOwner,
		forgeRepo:          fgRepo,
	}, nil
}

func (v *GitVault) mutex(ctx context.Context) *sync.Mutex {
	return sharedGitVaultMutex(ctx, v.absRoot)
}

func (v *GitVault) lockRoot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m := v.mutex(ctx)
	for !m.TryLock() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	unlockProc, err := acquireGitVaultProcessLock(ctx, canonicalGitLockKey(ctx, v.absRoot))
	if err != nil {
		m.Unlock()
		return nil, err
	}
	return func() {
		if unlockProc != nil {
			unlockProc()
		}
		m.Unlock()
	}, nil
}

// ID returns the configured vault identifier.
func (v *GitVault) ID() string {
	return v.id
}

// Mode returns config.VaultModeGit ("git").
func (v *GitVault) Mode() string {
	return config.VaultModeGit
}

// MainCheckout returns the canonical main repository root for this GitVault across worktrees.
func (v *GitVault) MainCheckout(ctx context.Context) string {
	if v == nil {
		return ""
	}
	return gitutil.ResolveMainCheckout(ctx, v.absRoot)
}

// ListFiles ensures the local Git working clone is initialized and lists Markdown files via LocalVault's sandbox.
func (v *GitVault) ListFiles(ctx context.Context) ([]VaultFile, error) {
	unlock, err := v.lockRoot(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := v.ensureClonedLocked(ctx); err != nil {
		return nil, err
	}
	return v.local.ListFiles(ctx)
}

// ReadFile ensures the local Git working clone is initialized and reads relPath via LocalVault's sandbox.
func (v *GitVault) ReadFile(ctx context.Context, relPath string) (VaultFile, error) {
	unlock, err := v.lockRoot(ctx)
	if err != nil {
		return VaultFile{}, err
	}
	defer unlock()

	if err := v.ensureClonedLocked(ctx); err != nil {
		return VaultFile{}, err
	}
	return v.local.ReadFile(ctx, relPath)
}

// PrepareInboundSync fetches origin/<defaultBranch>, inspects git diff since the last sync cursor,
// and updates the local working tree while preserving untracked local drafts.
func (v *GitVault) PrepareInboundSync(ctx context.Context, _ bool) (InboundSyncState, error) {
	unlock, err := v.lockRoot(ctx)
	if err != nil {
		return InboundSyncState{}, err
	}
	defer unlock()

	if err := v.ensureClonedLocked(ctx); err != nil {
		return InboundSyncState{}, err
	}
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
		return InboundSyncState{}, err
	}

	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	revOut, err := v.runGit(ctx, v.absRoot, gitSubcmdRevParse, remoteRef)
	if err != nil {
		return InboundSyncState{}, err
	}
	remoteCommit := strings.TrimSpace(revOut)

	prevCommit := ""
	if v.store != nil {
		if cursor, ok, cErr := v.lookupGitCursor(ctx); cErr == nil && ok {
			prevCommit = strings.TrimSpace(cursor.CursorID)
		}
	}

	var changedFiles []string
	if prevCommit != "" && prevCommit != remoteCommit {
		if diffOut, diffErr := v.runGit(ctx, v.absRoot, "diff", "--name-status", prevCommit+".."+remoteRef); diffErr == nil {
			changedFiles = parseGitDiffNameStatus(diffOut)
		}
	}

	if err := v.syncWorkingTreeLocked(ctx, remoteRef); err != nil {
		return InboundSyncState{}, err
	}

	return InboundSyncState{
		VaultID:        v.id,
		RemoteCommit:   remoteCommit,
		PreviousCommit: prevCommit,
		ChangedFiles:   changedFiles,
	}, nil
}

// CommitInboundSync advances sync_cursors["kb_git:<vaultID>"] using a monotonic nanosecond UTC timestamp.
func (v *GitVault) CommitInboundSync(ctx context.Context, state InboundSyncState) error {
	if v.store == nil || strings.TrimSpace(state.RemoteCommit) == "" {
		return nil
	}
	cursorKey := gitCursorKeyPrefix + v.id
	prevTime := ""
	if cursor, ok, err := v.lookupGitCursor(ctx); err == nil && ok {
		prevTime = cursor.CursorTime
	} else if err != nil {
		return err
	}
	nextTime := nextMonotonicCursorTime(prevTime, time.Now().UTC())
	_, err := v.store.AdvanceCursor(ctx, cursorKey, nextTime, state.RemoteCommit)
	return err
}

// DeepLink formats an obsidian:// link (when configured) or a sanitized web blob URL without leaking credentials.
func (v *GitVault) DeepLink(relPath string) string {
	if v.local != nil && v.local.obsidianVaultName != "" {
		return v.local.DeepLink(relPath)
	}
	cleanRel, err := NormalizeRelPath(relPath)
	if err != nil {
		cleanRel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(relPath))), "./")
	}
	blobURL, ok := buildSanitizedGitBlobURL(v.sanitizedRemoteURL, v.defaultBranch, cleanRel, v.isGitLabRemote())
	if ok {
		return logger.RedactSecrets(blobURL)
	}
	return cleanRel
}

// Health verifies git availability, remote configuration, and local clone status without exposing credentials.
func (v *GitVault) Health(ctx context.Context) sdk.HealthReport {
	reportName := "kb_vault_" + v.id
	if err := ctx.Err(); err != nil {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthUnknown,
			Detail: logger.RedactSecrets(err.Error()),
		}
	}
	if v.remoteURL == "" {
		return sdk.HealthReport{
			Name:       reportName,
			Kind:       "knowledge",
			State:      sdk.HealthDanger,
			Detail:     "git_remote_url is empty",
			ActionHint: "configure git_remote_url in config.yaml",
		}
	}
	if _, err := exec.LookPath(gitBinaryName); err != nil {
		return sdk.HealthReport{
			Name:       reportName,
			Kind:       "knowledge",
			State:      sdk.HealthDanger,
			Detail:     "git executable not found in PATH",
			ActionHint: "install git and ensure it is available in PATH",
		}
	}

	info, err := os.Stat(v.absRoot)
	if errors.Is(err, os.ErrNotExist) {
		return sdk.HealthReport{
			Name:       reportName,
			Kind:       "knowledge",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("git vault %q (%s) is not cloned yet", v.absRoot, v.sanitizedRemoteURL),
			ActionHint: "run 'xtwin kb sync' to clone and index the git vault",
		}
	}
	if err != nil {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthDanger,
			Detail: v.redactText(err.Error()),
		}
	}
	if !info.IsDir() {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthDanger,
			Detail: fmt.Sprintf("git vault root_path %q is not a directory", v.absRoot),
		}
	}

	unlock, lockErr := v.lockRoot(ctx)
	if lockErr != nil {
		return sdk.HealthReport{
			Name:   reportName,
			Kind:   "knowledge",
			State:  sdk.HealthUnknown,
			Detail: v.redactText(lockErr.Error()),
		}
	}
	defer unlock()

	gitMeta := filepath.Join(v.absRoot, ".git")
	if _, err := os.Stat(gitMeta); errors.Is(err, os.ErrNotExist) {
		return sdk.HealthReport{
			Name:       reportName,
			Kind:       "knowledge",
			State:      sdk.HealthWarning,
			Detail:     fmt.Sprintf("git vault directory %q is not initialized yet (%s)", v.absRoot, v.sanitizedRemoteURL),
			ActionHint: "run 'xtwin kb sync' to initialize the git repository",
		}
	}

	_, revErr := v.runGit(ctx, v.absRoot, gitSubcmdRevParse, "--is-inside-work-tree")
	if revErr != nil {
		return sdk.HealthReport{
			Name:       reportName,
			Kind:       "knowledge",
			State:      sdk.HealthDanger,
			Detail:     v.redactText(revErr.Error()),
			ActionHint: "inspect the git vault clone directory and remote connectivity",
		}
	}

	return sdk.HealthReport{
		Name:   reportName,
		Kind:   "knowledge",
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("git vault %q (%s @ %s, strategy=%s) is ready", v.absRoot, v.sanitizedRemoteURL, v.defaultBranch, v.writeStrategy),
	}
}

func (v *GitVault) ensureClonedLocked(ctx context.Context) error {
	gitDir := filepath.Join(v.absRoot, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return errcode.ErrInternal.Wrap(err)
	}

	if err := os.MkdirAll(filepath.Dir(v.absRoot), 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}

	dirNonEmpty := false
	if entries, err := os.ReadDir(v.absRoot); err == nil && len(entries) > 0 {
		dirNonEmpty = true
	}

	if !dirNonEmpty {
		if _, err := v.runGit(ctx, "", "clone", "--branch", v.defaultBranch, "--single-branch", v.remoteURL, v.absRoot); err == nil {
			return nil
		} else if !isDirExistsNonEmpty(v.absRoot) {
			return err
		}
	}

	if err := os.MkdirAll(v.absRoot, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	if _, err := v.runGit(ctx, v.absRoot, "init"); err != nil {
		return err
	}
	if _, err := v.runGit(ctx, v.absRoot, "remote", "add", gitRemoteOrigin, v.remoteURL); err != nil {
		if _, setErr := v.runGit(ctx, v.absRoot, "remote", "set-url", gitRemoteOrigin, v.remoteURL); setErr != nil {
			return err
		}
	}
	fetchRefspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", v.defaultBranch, v.defaultBranch)
	_, _ = v.runGit(ctx, v.absRoot, "config", "remote.origin.fetch", fetchRefspec)
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
		return err
	}
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdCheckout, "-B", v.defaultBranch, remoteRef); err != nil {
		return err
	}
	return nil
}

func (v *GitVault) syncWorkingTreeLocked(ctx context.Context, remoteRef string) error {
	headBranch, revErr := v.runGit(ctx, v.absRoot, gitSubcmdRevParse, "--abbrev-ref", "HEAD")
	if revErr != nil || strings.TrimSpace(headBranch) != v.defaultBranch {
		if _, err := v.runGit(ctx, v.absRoot, gitSubcmdCheckout, "-B", v.defaultBranch, remoteRef); err != nil {
			return err
		}
		return nil
	}
	if _, err := v.runGit(ctx, v.absRoot, "reset", "--hard", remoteRef); err != nil {
		return err
	}
	return nil
}

func (v *GitVault) lookupGitCursor(ctx context.Context) (store.SyncCursor, bool, error) {
	if v.store == nil {
		return store.SyncCursor{}, false, nil
	}
	cursors, err := v.store.ListCursors(ctx)
	if err != nil {
		return store.SyncCursor{}, false, err
	}
	targetKey := gitCursorKeyPrefix + v.id
	for _, c := range cursors {
		if c.Key == targetKey {
			return c, true, nil
		}
	}
	return store.SyncCursor{}, false, nil
}

func (v *GitVault) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := guardGitPushArgs(args); err != nil {
		return "", err
	}

	release, acqErr := sdk.AcquireSubprocess(ctx)
	if acqErr != nil {
		return "", acqErr
	}
	defer release()

	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-c", gitHooksDisableArg)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, gitBinaryName, fullArgs...) // #nosec G204 -- fixed git binary with validated args, hooks disabled, and terminal prompt disabled
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdin = nil
	cmd.Env = buildHeadlessGitEnv(os.Environ())

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if errMsg == "" {
			errMsg = err.Error()
		}
		redacted := v.redactText(errMsg)
		return "", errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("git %s failed: %s", firstNonOptionGitSubcmd(args), redacted))
	}
	return stdout.String(), nil
}

func (v *GitVault) redactText(raw string) string {
	if raw == "" {
		return ""
	}
	out := raw
	if v.remoteURL != "" && v.sanitizedRemoteURL != "" && v.remoteURL != v.sanitizedRemoteURL {
		out = strings.ReplaceAll(out, v.remoteURL, v.sanitizedRemoteURL)
	}
	out = reURLUserInfoSecret.ReplaceAllString(out, "${1}:***@")
	return logger.RedactSecrets(out)
}

func (v *GitVault) isGitLabRemote() bool {
	if v.forge != nil && strings.EqualFold(strings.TrimSpace(v.forge.Name()), gitForgeKindGitLab) {
		return true
	}
	u, err := url.Parse(v.sanitizedRemoteURL)
	if err == nil && strings.Contains(strings.ToLower(u.Host), gitForgeKindGitLab) {
		return true
	}
	return strings.Contains(strings.ToLower(v.sanitizedRemoteURL), gitForgeKindGitLab)
}
