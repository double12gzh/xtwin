package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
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
	gitTerminalPromptEnv   = "GIT_TERMINAL_PROMPT=0"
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

func canonicalGitLockKey(absRoot string) string {
	cleaned := filepath.Clean(absRoot)
	if resolved, err := evalDeepestAncestor(cleaned); err == nil && strings.TrimSpace(resolved) != "" {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func sharedGitVaultMutex(absRoot string) *sync.Mutex {
	key := canonicalGitLockKey(absRoot)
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
	mu                 *sync.Mutex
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
		mu:                 sharedGitVaultMutex(absRoot),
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

func (v *GitVault) mutex() *sync.Mutex {
	if v.mu != nil {
		return v.mu
	}
	return sharedGitVaultMutex(v.absRoot)
}

func (v *GitVault) lockRoot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m := v.mutex()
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
	unlockProc, err := acquireGitVaultProcessLock(ctx, canonicalGitLockKey(v.absRoot))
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

type validatedGitMutation struct {
	kind        string
	cleanRel    string
	cleanNew    string
	content     []byte
	hasContent  bool
	noOverwrite bool
	reason      string
	author      string
}

// ApplyMutations validates muts, rejects readonly vaults, and executes writeback through Outbox EffectExecutor
// inside an isolated temporary git worktree (never using --force, -f, or + refspecs).
func (v *GitVault) ApplyMutations(ctx context.Context, muts []VaultMutation) (WritebackResult, error) {
	if err := ctx.Err(); err != nil {
		return WritebackResult{}, err
	}
	if len(muts) == 0 {
		return WritebackResult{Mode: v.writeStrategy}, nil
	}
	if v.writeStrategy == config.GitWriteReadonly {
		return WritebackResult{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("git vault %q is configured as readonly", v.id))
	}

	validated, err := validateGitMutations(muts)
	if err != nil {
		return WritebackResult{}, err
	}
	if v.outbox == nil {
		return WritebackResult{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("git vault %q requires an EffectExecutor outbox for mutations", v.id))
	}
	if hasNoOverwriteMutation(validated) {
		if preErr := v.preflightNoOverwrite(ctx, validated); preErr != nil {
			return WritebackResult{}, preErr
		}
	}

	idemKey := computeGitMutationIdempotencyKey(v.id, v.defaultBranch, v.writeStrategy, validated)
	payload := buildGitPublishPayload(v.id, v.sanitizedRemoteURL, v.defaultBranch, v.writeStrategy, validated)

	resJSON, cached, err := v.outbox.RunEffect(ctx, gitPublishEffectKind, idemKey, payload, func(runCtx context.Context) (string, error) {
		unlock, lockErr := v.lockRoot(runCtx)
		if lockErr != nil {
			return "", lockErr
		}
		defer unlock()

		if err := v.ensureClonedLocked(runCtx); err != nil {
			return "", err
		}

		wb, execErr := v.executeWritebackLocked(runCtx, idemKey, validated)
		if execErr != nil {
			return "", execErr
		}
		raw, mErr := json.Marshal(wb)
		if mErr != nil {
			return "", errcode.ErrInternal.Wrap(mErr)
		}
		return string(raw), nil
	})
	if err != nil {
		return WritebackResult{}, err
	}

	var wb WritebackResult
	if strings.TrimSpace(resJSON) != "" {
		if uErr := json.Unmarshal([]byte(resJSON), &wb); uErr != nil {
			return WritebackResult{}, errcode.ErrInternal.WithMsg("failed to decode git writeback result").Wrap(uErr)
		}
	}
	if cached && wb.Mode == config.GitWritePRBranch {
		if unlock, lockErr := v.lockRoot(ctx); lockErr == nil {
			_ = v.mirrorLocalPRBranchStateLocked(ctx, validated)
			unlock()
		}
	}
	return wb, nil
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

func (v *GitVault) preflightNoOverwrite(ctx context.Context, muts []validatedGitMutation) error {
	unlock, err := v.lockRoot(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	if err := v.ensureClonedLocked(ctx); err != nil {
		return err
	}
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
		return err
	}
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	return v.checkNoOverwriteAgainstRefLocked(ctx, remoteRef, muts)
}

// CheckTargetAvailable verifies that relPath does not already exist on origin/<defaultBranch>.
func (v *GitVault) CheckTargetAvailable(ctx context.Context, relPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	normRel, err := NormalizeRelPath(relPath)
	if err != nil {
		return err
	}
	return v.preflightNoOverwrite(ctx, []validatedGitMutation{{
		kind:        MutationWrite,
		cleanRel:    normRel,
		noOverwrite: true,
	}})
}

func hasNoOverwriteMutation(muts []validatedGitMutation) bool {
	for _, m := range muts {
		if m.noOverwrite {
			return true
		}
	}
	return false
}

func (v *GitVault) checkNoOverwriteAgainstRefLocked(ctx context.Context, remoteRef string, muts []validatedGitMutation) error {
	seen := make(map[string]struct{}, len(muts))
	paths := make([]string, 0, len(muts))
	for _, m := range muts {
		if !m.noOverwrite {
			continue
		}
		var target string
		switch m.kind {
		case MutationWrite:
			target = m.cleanRel
		case MutationRename:
			if m.cleanRel != m.cleanNew {
				target = m.cleanNew
			}
		}
		if target == "" {
			continue
		}
		if _, ok := seen[target]; !ok {
			seen[target] = struct{}{}
			paths = append(paths, target)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	args := make([]string, 0, 5+len(paths))
	args = append(args, "ls-tree", "-z", "--name-only", remoteRef, "--")
	args = append(args, paths...)
	out, err := v.runGit(ctx, v.absRoot, args...)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		return errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("target note %q already exists on %s", entry, remoteRef))
	}
	return nil
}

func (v *GitVault) executeWritebackLocked(ctx context.Context, idemKey string, muts []validatedGitMutation) (WritebackResult, error) {
	if err := ctx.Err(); err != nil {
		return WritebackResult{}, err
	}
	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
		return WritebackResult{}, err
	}
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	if hasNoOverwriteMutation(muts) {
		if err := v.checkNoOverwriteAgainstRefLocked(ctx, remoteRef, muts); err != nil {
			return WritebackResult{}, err
		}
	}

	if v.writeStrategy == config.GitWriteDirectPush {
		midFlightOverwrite := false
		for attempt := 0; attempt < gitDirectPushAttempts; attempt++ {
			if attempt > 0 {
				if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
					return WritebackResult{}, err
				}
			}
			res, pushed, fallbackToPR, err := v.tryDirectPushAttemptLocked(ctx, muts, attempt)
			if err != nil {
				return WritebackResult{}, err
			}
			if pushed {
				return res, nil
			}
			if fallbackToPR {
				midFlightOverwrite = true
				break
			}
		}
		if !midFlightOverwrite {
			logger.Warn(ctx, "git vault direct_push conflicted after max retries; falling back to pr_branch",
				zap.String("vault_id", v.id),
				zap.String("branch", v.defaultBranch),
				zap.Int("attempts", gitDirectPushAttempts),
			)
		}
		if _, err := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); err != nil {
			return WritebackResult{}, err
		}
	}

	return v.executePRBranchLocked(ctx, idemKey, muts)
}

func (v *GitVault) tryDirectPushAttemptLocked(ctx context.Context, muts []validatedGitMutation, attempt int) (WritebackResult, bool, bool, error) {
	var (
		commitSHA string
		pushed    bool
	)
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	err := v.withTempWorktreeLocked(ctx, remoteRef, func(wtDir string) error {
		sha, hasChanges, err := v.applyAndCommitInWorktreeLocked(ctx, wtDir, muts, true)
		if err != nil {
			return err
		}
		commitSHA = sha
		if !hasChanges {
			pushed = true
			return nil
		}
		pushTarget := "HEAD:refs/heads/" + v.defaultBranch
		if _, pushErr := v.runGit(ctx, wtDir, gitSubcmdPush, gitRemoteOrigin, pushTarget); pushErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isGitPushConflictError(pushErr) {
				logger.Warn(ctx, "git direct_push rejected due to remote conflict",
					zap.String("vault_id", v.id),
					zap.String("branch", v.defaultBranch),
					zap.String("error", v.redactText(pushErr.Error())),
				)
				pushed = false
				return nil
			}
			return pushErr
		}
		pushed = true
		return nil
	})
	if err != nil {
		if errors.Is(err, errGitOverwriteConflict) {
			if attempt == 0 {
				return WritebackResult{}, false, false, errcode.ErrEffectRejected.WithMsg("target note already exists on remote default branch")
			}
			logger.Warn(ctx, "git vault direct_push detected mid-flight overwrite conflict; falling back to pr_branch",
				zap.String("vault_id", v.id),
				zap.String("branch", v.defaultBranch),
				zap.Int("attempt", attempt+1),
			)
			return WritebackResult{}, false, true, nil
		}
		return WritebackResult{}, false, false, err
	}
	if !pushed {
		return WritebackResult{}, false, false, nil
	}

	if _, fetchErr := v.runGit(ctx, v.absRoot, gitSubcmdFetch, gitRemoteOrigin, v.defaultBranch); fetchErr == nil {
		_ = v.syncWorkingTreeLocked(ctx, remoteRef)
	}
	_ = v.cleanupLocalOldPathsLocked(ctx, muts)

	return WritebackResult{
		Ref:    commitSHA,
		Mode:   config.GitWriteDirectPush,
		Branch: v.defaultBranch,
	}, true, false, nil
}

func (v *GitVault) executePRBranchLocked(ctx context.Context, idemKey string, muts []validatedGitMutation) (WritebackResult, error) {
	branchName := buildGitPRBranchName(muts, idemKey)
	remoteRef := fmt.Sprintf(gitRemoteOriginRefsFmt, v.defaultBranch)
	var (
		commitSHA  string
		hasChanges bool
	)

	err := v.withTempWorktreeLocked(ctx, remoteRef, func(wtDir string) error {
		sha, changed, err := v.applyAndCommitInWorktreeLocked(ctx, wtDir, muts, false)
		if err != nil {
			return err
		}
		commitSHA = sha
		hasChanges = changed
		if !changed {
			return nil
		}
		pushTarget := "HEAD:refs/heads/" + branchName
		if _, pushErr := v.runGit(ctx, wtDir, gitSubcmdPush, gitRemoteOrigin, pushTarget); pushErr != nil {
			return pushErr
		}
		return nil
	})
	if err != nil {
		return WritebackResult{}, err
	}

	if err := v.mirrorLocalPRBranchStateLocked(ctx, muts); err != nil {
		return WritebackResult{}, err
	}

	if !hasChanges {
		return WritebackResult{
			Ref:    commitSHA,
			Mode:   config.GitWritePRBranch,
			Branch: v.defaultBranch,
		}, nil
	}

	ref := commitSHA
	if v.forge != nil {
		pr, prErr := v.createOrReusePR(ctx, branchName, commitSHA, muts)
		if prErr != nil {
			return WritebackResult{}, prErr
		}
		if strings.TrimSpace(pr.HTMLURL) != "" {
			ref = pr.HTMLURL
		}
	}

	return WritebackResult{
		Ref:    ref,
		Mode:   config.GitWritePRBranch,
		Branch: branchName,
	}, nil
}

func (v *GitVault) withTempWorktreeLocked(ctx context.Context, baseRef string, fn func(wtDir string) error) error {
	wtParent, err := os.MkdirTemp("", "xtwin-kb-wt-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	wtDir := filepath.Join(wtParent, "wt")
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = v.runGit(cleanCtx, v.absRoot, gitSubcmdWorktree, "remove", gitForceFlag, wtDir)
		_ = os.RemoveAll(wtParent)
		_, _ = v.runGit(cleanCtx, v.absRoot, gitSubcmdWorktree, "prune")
	}()

	if _, err := v.runGit(ctx, v.absRoot, gitSubcmdWorktree, "add", "--detach", wtDir, baseRef); err != nil {
		return err
	}
	return fn(wtDir)
}

func (v *GitVault) applyAndCommitInWorktreeLocked(ctx context.Context, wtDir string, muts []validatedGitMutation, checkNoOverwrite bool) (string, bool, error) {
	wtLocal, err := NewLocalVault(config.VaultConfig{
		ID:       v.id,
		Mode:     config.VaultModeLocal,
		RootPath: wtDir,
	})
	if err != nil {
		return "", false, err
	}
	wtRootReal, err := wtLocal.resolveRootReal()
	if err != nil {
		return "", false, err
	}

	for _, m := range muts {
		switch m.kind {
		case MutationWrite:
			_, dstAbs, err := wtLocal.resolveTargetForWrite(m.cleanRel)
			if err != nil {
				return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if checkNoOverwrite && m.noOverwrite {
				if _, statErr := os.Lstat(dstAbs); statErr == nil {
					return "", false, errGitOverwriteConflict
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return "", false, errcode.ErrInternal.Wrap(statErr)
				}
			}
			if err := atomicWriteFile(dstAbs, m.content); err != nil {
				return "", false, err
			}
		case MutationRename:
			_, dstAbs, err := wtLocal.resolveTargetForWrite(m.cleanNew)
			if err != nil {
				return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if checkNoOverwrite && m.noOverwrite && m.cleanRel != m.cleanNew {
				if _, statErr := os.Lstat(dstAbs); statErr == nil {
					return "", false, errGitOverwriteConflict
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return "", false, errcode.ErrInternal.Wrap(statErr)
				}
			}
			srcCandidate := filepath.Join(wtRootReal, filepath.FromSlash(m.cleanRel))
			if m.hasContent {
				if err := atomicWriteFile(dstAbs, m.content); err != nil {
					return "", false, err
				}
				if m.cleanRel != m.cleanNew {
					if remErr := os.Remove(srcCandidate); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
						return "", false, errcode.ErrInternal.Wrap(remErr)
					}
				}
			} else {
				_, srcAbs, err := wtLocal.resolveExistingForRead(m.cleanRel)
				if err != nil {
					return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
				}
				if err := os.MkdirAll(filepath.Dir(dstAbs), 0o750); err != nil {
					return "", false, errcode.ErrInternal.Wrap(err)
				}
				if err := os.Rename(srcAbs, dstAbs); err != nil {
					return "", false, errcode.ErrInternal.Wrap(err)
				}
			}
		case MutationDelete:
			_, dstAbs, err := wtLocal.resolveTargetForWrite(m.cleanRel)
			if err != nil {
				return "", false, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if remErr := os.Remove(dstAbs); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				return "", false, errcode.ErrInternal.Wrap(remErr)
			}
		}
	}

	statusOut, err := v.runGit(ctx, wtDir, "status", "--porcelain")
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(statusOut) == "" {
		revOut, revErr := v.runGit(ctx, wtDir, gitSubcmdRevParse, "HEAD")
		if revErr != nil {
			return "", false, revErr
		}
		return strings.TrimSpace(revOut), false, nil
	}

	if _, err := v.runGit(ctx, wtDir, "add", "-A"); err != nil {
		return "", false, err
	}

	authorName, authorEmail := resolveGitAuthor(muts)
	commitMsg := buildGitCommitMessage(v.id, muts)
	if _, err := v.runGit(
		ctx,
		wtDir,
		"-c", "commit.gpgsign=false",
		"-c", "user.name="+authorName,
		"-c", "user.email="+authorEmail,
		"commit", "-m", commitMsg,
	); err != nil {
		return "", false, err
	}

	revOut, err := v.runGit(ctx, wtDir, gitSubcmdRevParse, "HEAD")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(revOut), true, nil
}

func (v *GitVault) mirrorLocalPRBranchStateLocked(ctx context.Context, muts []validatedGitMutation) error {
	if v.local == nil {
		return nil
	}
	localMuts := make([]VaultMutation, 0, len(muts))
	for _, m := range muts {
		switch m.kind {
		case MutationWrite:
			if isPathInsideDir(m.cleanRel, v.draftsDir) {
				localMuts = append(localMuts, VaultMutation{
					Kind:    MutationWrite,
					RelPath: m.cleanRel,
					Content: m.content,
					Reason:  m.reason,
					Author:  m.author,
				})
			}
		case MutationRename, MutationDelete:
			localMuts = append(localMuts, VaultMutation{
				Kind:    MutationDelete,
				RelPath: m.cleanRel,
				Reason:  m.reason,
				Author:  m.author,
			})
		}
	}
	if len(localMuts) == 0 {
		return nil
	}
	_, err := v.local.ApplyMutations(ctx, localMuts)
	return err
}

func (v *GitVault) cleanupLocalOldPathsLocked(ctx context.Context, muts []validatedGitMutation) error {
	if v.local == nil {
		return nil
	}
	localMuts := make([]VaultMutation, 0, len(muts))
	for _, m := range muts {
		if m.kind == MutationRename || m.kind == MutationDelete {
			localMuts = append(localMuts, VaultMutation{
				Kind:    MutationDelete,
				RelPath: m.cleanRel,
				Reason:  m.reason,
				Author:  m.author,
			})
		}
	}
	if len(localMuts) == 0 {
		return nil
	}
	_, err := v.local.ApplyMutations(ctx, localMuts)
	return err
}

func (v *GitVault) createOrReusePR(ctx context.Context, branchName, commitSHA string, muts []validatedGitMutation) (sdk.PRSummary, error) {
	owner := strings.TrimSpace(v.forgeOwner)
	repo := strings.TrimSpace(v.forgeRepo)
	if owner == "" || repo == "" {
		return sdk.PRSummary{}, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("git vault %q forge requires owner and repo coordinates", v.id))
	}

	if existing, err := v.forge.ListPRs(ctx, owner, repo, gitForgeStateOpen, 50); err == nil {
		for _, pr := range existing {
			if pr.Head == branchName && pr.Base == v.defaultBranch {
				return pr, nil
			}
		}
	}

	title, body := buildGitPRTitleAndBody(v.id, branchName, v.defaultBranch, commitSHA, muts)
	pr, err := v.forge.CreatePR(ctx, sdk.CreatePRRequest{
		Owner: owner,
		Repo:  repo,
		Head:  branchName,
		Base:  v.defaultBranch,
		Title: title,
		Body:  body,
	})
	if err != nil {
		return sdk.PRSummary{}, errcode.ErrExecutorFailed.WithMsg(v.redactText(err.Error())).Wrap(err)
	}
	return pr, nil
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

func guardGitPushArgs(args []string) error {
	subcmd := firstNonOptionGitSubcmd(args)
	if subcmd != gitSubcmdPush {
		return nil
	}
	seenSubcmd := false
	for _, arg := range args {
		if !seenSubcmd {
			if arg == gitSubcmdPush {
				seenSubcmd = true
			}
			continue
		}
		trimmed := strings.TrimSpace(arg)
		if trimmed == "" {
			continue
		}
		if trimmed == gitForceFlag || trimmed == "-f" || trimmed == "--force-with-lease" || strings.HasPrefix(trimmed, "--force-with-lease=") || strings.HasPrefix(trimmed, "--force-if-includes") {
			return errcode.ErrEffectRejected.WithMsg("force git push flags (--force/-f) are forbidden")
		}
		if strings.HasPrefix(trimmed, "+") {
			return errcode.ErrEffectRejected.WithMsg("force git push '+' refspec is forbidden")
		}
	}
	return nil
}

func firstNonOptionGitSubcmd(args []string) string {
	skipNext := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if arg == "-c" || arg == "-C" || arg == "--git-dir" || arg == "--work-tree" {
			skipNext = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return arg
	}
	return ""
}

func buildHeadlessGitEnv(base []string) []string {
	env := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, gitTerminalPromptEnv)
	return env
}

func validateGitMutations(muts []VaultMutation) ([]validatedGitMutation, error) {
	out := make([]validatedGitMutation, 0, len(muts))
	for _, m := range muts {
		switch m.Kind {
		case MutationWrite:
			cleanRel, err := NormalizeRelPath(m.RelPath)
			if err != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if valErr := validateReadableRelPath(cleanRel, true); valErr != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
			}
			out = append(out, validatedGitMutation{
				kind:        MutationWrite,
				cleanRel:    cleanRel,
				content:     append([]byte(nil), m.Content...),
				hasContent:  true,
				noOverwrite: m.NoOverwrite,
				reason:      strings.TrimSpace(m.Reason),
				author:      strings.TrimSpace(m.Author),
			})
		case MutationRename:
			cleanSrc, err := NormalizeRelPath(m.RelPath)
			if err != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if valErr := validateReadableRelPath(cleanSrc, true); valErr != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
			}
			cleanDst, err := NormalizeRelPath(m.NewRelPath)
			if err != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if valErr := validateReadableRelPath(cleanDst, true); valErr != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
			}
			out = append(out, validatedGitMutation{
				kind:        MutationRename,
				cleanRel:    cleanSrc,
				cleanNew:    cleanDst,
				content:     append([]byte(nil), m.Content...),
				hasContent:  m.Content != nil,
				noOverwrite: m.NoOverwrite,
				reason:      strings.TrimSpace(m.Reason),
				author:      strings.TrimSpace(m.Author),
			})
		case MutationDelete:
			cleanRel, err := NormalizeRelPath(m.RelPath)
			if err != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
			}
			if valErr := validateReadableRelPath(cleanRel, true); valErr != nil {
				return nil, errcode.ErrEffectRejected.WithMsg(valErr.Error()).Wrap(valErr)
			}
			out = append(out, validatedGitMutation{
				kind:     MutationDelete,
				cleanRel: cleanRel,
				reason:   strings.TrimSpace(m.Reason),
				author:   strings.TrimSpace(m.Author),
			})
		default:
			err := errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported vault mutation kind %q", m.Kind))
			return nil, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
		}
	}
	return out, nil
}

func computeGitMutationIdempotencyKey(vaultID, defaultBranch, strategy string, muts []validatedGitMutation) string {
	type mutDigest struct {
		Kind        string `json:"kind"`
		Rel         string `json:"rel"`
		NewRel      string `json:"new_rel,omitempty"`
		SHA         string `json:"sha,omitempty"`
		NoOverwrite bool   `json:"no_overwrite,omitempty"`
		Reason      string `json:"reason,omitempty"`
		Author      string `json:"author,omitempty"`
	}
	items := make([]mutDigest, 0, len(muts))
	for _, m := range muts {
		sha := ""
		if m.hasContent {
			sha = ComputeSHA256Hex(m.content)
		}
		items = append(items, mutDigest{
			Kind:        m.kind,
			Rel:         m.cleanRel,
			NewRel:      m.cleanNew,
			SHA:         sha,
			NoOverwrite: m.noOverwrite,
			Reason:      m.reason,
			Author:      m.author,
		})
	}
	raw, _ := json.Marshal(struct {
		VaultID       string      `json:"vault_id"`
		DefaultBranch string      `json:"default_branch"`
		Strategy      string      `json:"strategy"`
		Mutations     []mutDigest `json:"mutations"`
	}{
		VaultID:       vaultID,
		DefaultBranch: defaultBranch,
		Strategy:      strategy,
		Mutations:     items,
	})
	return "kb-git:" + vaultID + ":" + ComputeSHA256Hex(raw)[:24]
}

func buildGitPublishPayload(vaultID, sanitizedRemoteURL, defaultBranch, strategy string, muts []validatedGitMutation) map[string]any {
	summaries := make([]map[string]any, 0, len(muts))
	for _, m := range muts {
		entry := map[string]any{
			"kind":     m.kind,
			"rel_path": m.cleanRel,
		}
		if m.cleanNew != "" {
			entry["new_rel_path"] = m.cleanNew
		}
		if m.hasContent {
			entry["content_sha256"] = ComputeSHA256Hex(m.content)
		}
		if m.noOverwrite {
			entry["no_overwrite"] = true
		}
		if m.reason != "" {
			entry["reason"] = logger.RedactSecrets(m.reason)
		}
		if m.author != "" {
			entry["author"] = logger.RedactSecrets(m.author)
		}
		summaries = append(summaries, entry)
	}
	return map[string]any{
		"vault_id":       vaultID,
		"remote_url":     sanitizedRemoteURL,
		"default_branch": defaultBranch,
		"write_strategy": strategy,
		"mutations":      summaries,
	}
}

func resolveGitAuthor(muts []validatedGitMutation) (name, email string) {
	for _, m := range muts {
		raw := strings.TrimSpace(m.author)
		if raw == "" {
			continue
		}
		if start := strings.IndexByte(raw, '<'); start >= 0 {
			if end := strings.IndexByte(raw[start+1:], '>'); end > 0 {
				candName := sanitizeGitIdentityPart(raw[:start])
				candEmail := sanitizeGitIdentityPart(raw[start+1 : start+1+end])
				if candName == "" {
					candName = gitDefaultAuthorName
				}
				if strings.Contains(candEmail, "@") {
					return candName, candEmail
				}
			}
		}
		cleaned := sanitizeGitIdentityPart(raw)
		if cleaned == "" {
			continue
		}
		if strings.Contains(cleaned, "@") && !strings.Contains(cleaned, " ") {
			return gitDefaultAuthorName, cleaned
		}
		return cleaned, gitDefaultAuthorEmail
	}
	return gitDefaultAuthorName, gitDefaultAuthorEmail
}

func sanitizeGitIdentityPart(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "<", "")
	s = strings.ReplaceAll(s, ">", "")
	return strings.TrimSpace(s)
}

func buildGitCommitMessage(vaultID string, muts []validatedGitMutation) string {
	primary := muts[0]
	target := primary.cleanRel
	if primary.cleanNew != "" {
		target = primary.cleanNew
	}
	reason := nonEmptyStr(primary.reason, "kb.writeback")
	return fmt.Sprintf("docs(kb): %s %s (%s, %d file(s))", reason, target, vaultID, len(muts))
}

func buildGitPRBranchName(muts []validatedGitMutation, idemKey string) string {
	primary := muts[0]
	target := primary.cleanRel
	if primary.cleanNew != "" {
		target = primary.cleanNew
	}
	stem := trimMarkdownExtension(path.Base(target))
	slug := slugifyFilename(stem)
	if len(slug) > 32 {
		slug = strings.TrimRight(slug[:32], "-")
	}
	if slug == "" {
		slug = "update"
	}
	suffix := ComputeSHA256Hex([]byte(idemKey))[:8]
	return gitPRBranchPrefix + slug + "-" + suffix
}

func buildGitPRTitleAndBody(vaultID, branchName, defaultBranch, commitSHA string, muts []validatedGitMutation) (title, body string) {
	primary := muts[0]
	target := primary.cleanRel
	if primary.cleanNew != "" {
		target = primary.cleanNew
	}
	reason := nonEmptyStr(primary.reason, "kb.writeback")
	title = truncateRunes(fmt.Sprintf("docs(kb): %s (%s)", reason, target), gitPRTitleMaxRunes)

	var b strings.Builder
	fmt.Fprintf(&b, "Automated knowledge vault writeback for `%s`.\n\n", vaultID)
	fmt.Fprintf(&b, "- **Branch**: `%s` -> `%s`\n", branchName, defaultBranch)
	fmt.Fprintf(&b, "- **Commit**: `%s`\n", commitSHA)
	fmt.Fprintf(&b, "- **Reason**: `%s`\n", logger.RedactSecrets(reason))
	if author := nonEmptyStr(primary.author, gitDefaultAuthorName); author != "" {
		fmt.Fprintf(&b, "- **Author**: `%s`\n", logger.RedactSecrets(author))
	}
	b.WriteString("\n### Changes\n")
	for _, m := range muts {
		switch m.kind {
		case MutationRename:
			fmt.Fprintf(&b, "- `%s`: `%s` -> `%s`\n", m.kind, m.cleanRel, m.cleanNew)
		default:
			fmt.Fprintf(&b, "- `%s`: `%s`\n", m.kind, m.cleanRel)
		}
	}

	for _, m := range muts {
		if !m.hasContent || len(m.content) == 0 {
			continue
		}
		notePath := m.cleanRel
		if m.cleanNew != "" {
			notePath = m.cleanNew
		}
		snippet := truncateRunes(strings.TrimSpace(logger.RedactSecrets(string(m.content))), gitPRBodyMaxNoteRunes)
		if snippet != "" {
			fmt.Fprintf(&b, "\n### Content Preview (`%s`)\n\n%s\n", notePath, snippet)
		}
	}

	sanitizedBody := neutralizeDangerousQuickActions(b.String())
	return title, sanitizedBody
}

var dangerousSlashQuickActions = map[string]struct{}{
	"/merge":                {},
	"/approve":              {},
	"/unapprove":            {},
	"/close":                {},
	"/reopen":               {},
	"/assign":               {},
	"/unassign":             {},
	"/reassign":             {},
	"/reviewer":             {},
	"/assign_reviewer":      {},
	"/unassign_reviewer":    {},
	"/target_branch":        {},
	"/wip":                  {},
	"/draft":                {},
	"/ready":                {},
	"/label":                {},
	"/unlabel":              {},
	"/relabel":              {},
	"/milestone":            {},
	"/remove_milestone":     {},
	"/epic":                 {},
	"/remove_epic":          {},
	"/weight":               {},
	"/clear_weight":         {},
	"/due":                  {},
	"/remove_due_date":      {},
	"/estimate":             {},
	"/spend":                {},
	"/remove_estimate":      {},
	"/remove_time_spent":    {},
	"/subscribe":            {},
	"/unsubscribe":          {},
	"/todo":                 {},
	"/done":                 {},
	"/copy_metadata":        {},
	"/duplicate":            {},
	"/move":                 {},
	"/clone":                {},
	"/lock":                 {},
	"/unlock":               {},
	"/promote":              {},
	"/relate":               {},
	"/unlink":               {},
	"/blocks":               {},
	"/blocked_by":           {},
	"/title":                {},
	"/award":                {},
	"/shrug":                {},
	"/tableflip":            {},
	"/cc":                   {},
	"/submit_review":        {},
	"/rebase":               {},
	"/checkin_reminder":     {},
	"/publish":              {},
	"/zoom":                 {},
	"/remove_zoom":          {},
	"/create_merge_request": {},
	"/tag":                  {},
	"/severity":             {},
	"/page":                 {},
	"/escalate":             {},
	"/timeline":             {},
	"/board_move":           {},
	"/lgtm":                 {},
	"/hold":                 {},
}

func neutralizeDangerousQuickActions(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	changed := false
	for i, line := range lines {
		wsEnd := 0
		for wsEnd < len(line) && (line[wsEnd] == ' ' || line[wsEnd] == '\t') {
			wsEnd++
		}
		rest := line[wsEnd:]
		if rest == "" || rest[0] != '/' {
			continue
		}
		cmdEnd := 1
		for cmdEnd < len(rest) && rest[cmdEnd] != ' ' && rest[cmdEnd] != '\t' && rest[cmdEnd] != '\r' {
			cmdEnd++
		}
		cmd := strings.ToLower(rest[:cmdEnd])
		if _, dangerous := dangerousSlashQuickActions[cmd]; !dangerous {
			continue
		}
		lines[i] = line[:wsEnd] + `\` + rest
		changed = true
	}
	if !changed {
		return text
	}
	return strings.Join(lines, "\n")
}

func nextMonotonicCursorTime(prevTime string, now time.Time) string {
	candidate := now.UTC()
	if prevTime != "" {
		if prevTS, err := time.Parse(time.RFC3339Nano, prevTime); err == nil {
			prevUTC := prevTS.UTC()
			if !candidate.After(prevUTC) {
				candidate = prevUTC.Add(time.Nanosecond)
			}
		}
	}
	formatted := candidate.Format(gitCursorTimeLayout)
	for prevTime != "" && formatted <= prevTime {
		candidate = candidate.Add(time.Nanosecond)
		formatted = candidate.Format(gitCursorTimeLayout)
	}
	return formatted
}

func parseGitDiffNameStatus(out string) []string {
	if strings.TrimSpace(out) == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	changed := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) >= 2 {
			changed = append(changed, fields[len(fields)-1])
		}
	}
	return changed
}

func isGitPushConflictError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{
		"non-fast-forward",
		"fetch first",
		"failed to push some refs",
		"updates were rejected",
		"cannot lock ref",
		"already exists",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isDirExistsNonEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

func sanitizeRemoteURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		u.User = nil
		return logger.RedactSecrets(u.String())
	}
	if atIdx := strings.IndexByte(trimmed, '@'); atIdx >= 0 && strings.Contains(trimmed[atIdx:], ":") {
		if colonIdx := strings.IndexByte(trimmed[:atIdx], ':'); colonIdx >= 0 {
			return logger.RedactSecrets(trimmed[:colonIdx] + "@" + trimmed[atIdx+1:])
		}
	}
	return logger.RedactSecrets(reURLUserInfoSecret.ReplaceAllString(trimmed, "${1}:***@"))
}

func parseOwnerRepoFromRemoteURL(raw string) (owner, repo string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	var cleanPath string
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" {
		if strings.EqualFold(u.Scheme, "file") || u.Host == "" {
			return "", ""
		}
		cleanPath = u.Path
	} else if atIdx := strings.IndexByte(trimmed, '@'); atIdx >= 0 {
		if colonIdx := strings.IndexByte(trimmed[atIdx+1:], ':'); colonIdx >= 0 {
			cleanPath = trimmed[atIdx+1+colonIdx+1:]
		}
	}
	cleanPath = strings.Trim(strings.TrimSuffix(strings.TrimSpace(cleanPath), ".git"), "/")
	if cleanPath == "" {
		return "", ""
	}
	slashIdx := strings.LastIndexByte(cleanPath, '/')
	if slashIdx <= 0 || slashIdx == len(cleanPath)-1 {
		return "", ""
	}
	return cleanPath[:slashIdx], cleanPath[slashIdx+1:]
}

func buildSanitizedGitBlobURL(sanitizedRemote, branch, cleanRel string, isGitLab bool) (string, bool) {
	if sanitizedRemote == "" || cleanRel == "" {
		return "", false
	}
	var webBase string
	if u, err := url.Parse(sanitizedRemote); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
		webBase = strings.TrimRight(u.String(), "/")
	} else if u, err := url.Parse(sanitizedRemote); err == nil && u.Scheme == "ssh" && u.Host != "" {
		cleanPath := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
		webBase = "https://" + u.Host + cleanPath
	} else if atIdx := strings.IndexByte(sanitizedRemote, '@'); atIdx >= 0 {
		hostAndPath := sanitizedRemote[atIdx+1:]
		if colonIdx := strings.IndexByte(hostAndPath, ':'); colonIdx > 0 {
			host := hostAndPath[:colonIdx]
			repoPath := strings.TrimSuffix(strings.Trim(hostAndPath[colonIdx+1:], "/"), ".git")
			if host != "" && repoPath != "" {
				webBase = "https://" + host + "/" + repoPath
			}
		}
	}
	if webBase == "" {
		return "", false
	}

	escBranch := escapePathSegments(nonEmptyStr(branch, gitDefaultBranchName))
	escRel := escapePathSegments(cleanRel)
	if isGitLab {
		return webBase + "/-/blob/" + escBranch + "/" + escRel, true
	}
	return webBase + "/blob/" + escBranch + "/" + escRel, true
}

func escapePathSegments(slashPath string) string {
	parts := strings.Split(strings.TrimLeft(slashPath, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}
