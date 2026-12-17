package cli

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/internal/skills"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/version"
)

const (
	defaultUpgradeRepo    = "double12gzh/xtwin"
	defaultUpgradeAPIBase = "https://api.github.com"

	upgradeModeCheck   = "check"
	upgradeModeDryRun  = "dry_run"
	upgradeModeUpgrade = "upgrade"

	upgradeOSWindows     = "windows"
	upgradeOSDarwin      = "darwin"
	upgradeOSLinux       = "linux"
	upgradeSchemeHTTP    = "http"
	upgradeSchemeHTTPS   = "https"
	upgradeExtTarGz      = ".tar.gz"
	upgradeExtZip        = ".zip"
	upgradeBinaryName    = "xtwin"
	upgradeBinaryNameWin = "xtwin.exe"
	upgradeChecksumsFile = "checksums.txt"
	upgradeServicePrefix = "io.xtwin."

	upgradeHTTPTimeout       = 2 * time.Minute
	maxReleaseMetaBytes      = 4 * 1024 * 1024
	maxChecksumsBytes        = 2 * 1024 * 1024
	maxUpgradeArchiveBytes   = 256 * 1024 * 1024
	maxUpgradeBinaryBytes    = 256 * 1024 * 1024
	upgradeDefaultBackupKeep = 14
	upgradeHealthAttempts    = 5
	upgradeHealthInterval    = 200 * time.Millisecond
)

type upgradeOptions struct {
	Version    string
	Check      bool
	DryRun     bool
	Repo       string
	APIBase    string
	SkipSkills bool
	SkipBackup bool
}

type upgradeDeps struct {
	HTTPClient          *http.Client
	GOOS                string
	GOARCH              string
	CurrentVersion      string
	BinaryPath          string
	HomeDir             string
	GitHubToken         string
	ExplicitWorkspace   string
	HealthCheckAttempts int
	HealthCheckInterval time.Duration
	DiscoverFunc        func(ctx context.Context, opts discovery.Options) (*discovery.Report, error)
	ServiceStatusFunc   func(ctx context.Context, spec service.Spec) map[string]any
	ServiceStopFunc     func(ctx context.Context, spec service.Spec) (map[string]any, error)
	ServiceStartFunc    func(ctx context.Context, spec service.Spec) (map[string]any, error)
	BackupWorkspaceFunc func(ctx context.Context, ws discovery.WorkspaceInfo) (*upgradeBackupItem, error)
	RunCommandFunc      func(ctx context.Context, binPath string, args ...string) ([]byte, error)
	SkillsInstalledFunc func(homeDir string) ([]string, error)
	OnProgress          func(stage string)
}

type upgradeBackupItem struct {
	Workspace  string `json:"workspace"`
	RuntimeDir string `json:"runtime_dir"`
	BackupPath string `json:"backup_path"`
	SizeBytes  int64  `json:"size_bytes"`
	CreatedAt  string `json:"created_at"`
}

type upgradeHealthCheckItem struct {
	Target string `json:"target"`
	Probe  string `json:"probe"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

type upgradeResult struct {
	Mode                string                   `json:"mode"`
	DryRun              bool                     `json:"dry_run,omitempty"`
	Repo                string                   `json:"repo"`
	CurrentVersion      string                   `json:"current_version"`
	TargetVersion       string                   `json:"target_version"`
	UpdateAvailable     bool                     `json:"update_available"`
	UpToDate            bool                     `json:"up_to_date"`
	Upgraded            bool                     `json:"upgraded"`
	BinaryPath          string                   `json:"binary_path,omitempty"`
	AssetName           string                   `json:"asset_name,omitempty"`
	AssetURL            string                   `json:"asset_url,omitempty"`
	ChecksumsURL        string                   `json:"checksums_url,omitempty"`
	ReleaseURL          string                   `json:"release_url,omitempty"`
	SHA256              string                   `json:"sha256,omitempty"`
	VerifiedVersion     string                   `json:"verified_version,omitempty"`
	Backups             []upgradeBackupItem      `json:"backups"`
	ServicesStopped     []string                 `json:"services_stopped"`
	ServicesRestarted   []string                 `json:"services_restarted"`
	SkillsRefreshed     []string                 `json:"skills_refreshed,omitempty"`
	HealthChecks        []upgradeHealthCheckItem `json:"health_checks,omitempty"`
	PlannedBackups      []string                 `json:"planned_backups,omitempty"`
	PlannedServices     []string                 `json:"planned_services,omitempty"`
	PlannedSkillTargets []string                 `json:"planned_skill_targets,omitempty"`
	Steps               []string                 `json:"steps,omitempty"`
	RolledBack          bool                     `json:"rolled_back"`
	RollbackSucceeded   bool                     `json:"rollback_succeeded,omitempty"`
	RollbackError       string                   `json:"rollback_error,omitempty"`
	FailedStep          string                   `json:"failed_step,omitempty"`
}

type githubRelease struct {
	TagName     string               `json:"tag_name"`
	Name        string               `json:"name"`
	HTMLURL     string               `json:"html_url"`
	Draft       bool                 `json:"draft"`
	Prerelease  bool                 `json:"prerelease"`
	PublishedAt string               `json:"published_at"`
	Assets      []githubReleaseAsset `json:"assets"`
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

type upgradeServiceTarget struct {
	Alias      string
	RuntimeDir string
	IsHub      bool
	Spec       service.Spec
}

func (a *app) newUpgradeCmd() *cobra.Command {
	return a.newUpgradeCmdWithDeps(upgradeDeps{})
}

func (a *app) newUpgradeCmdWithDeps(injected upgradeDeps) *cobra.Command {
	var opts upgradeOptions
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Check for or transactionally upgrade the XTwin binary with SQLite backup and auto-rollback",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps := injected
			if a.workspaceSource == workspaceSourceFlag && strings.TrimSpace(a.workspaceDir) != "" && deps.ExplicitWorkspace == "" {
				deps.ExplicitWorkspace = a.workspaceDir
			}
			title := "Upgrading XTwin"
			if opts.Check {
				title = "Checking XTwin release"
			}
			prog := a.startProgress(title)
			defer prog.Stop()
			if deps.OnProgress == nil {
				deps.OnProgress = prog.SetStage
			}
			return executeUpgradeCommandWithStop(ctx, opts, deps, prog.Stop)
		},
	}

	cmd.Flags().StringVar(&opts.Version, "version", "", "Target release version (e.g. v1.2.3; defaults to latest GitHub Release)")
	cmd.Flags().BoolVar(&opts.Check, "check", false, "Check for available updates without downloading or mutating anything")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Preview the transactional upgrade plan without mutating disk or services")
	cmd.Flags().StringVar(&opts.Repo, "repo", defaultUpgradeRepo, "GitHub repository slug (owner/repo)")
	cmd.Flags().StringVar(&opts.APIBase, "api-base", defaultUpgradeAPIBase, "GitHub API base URL (override for mirrors or testing)")
	cmd.Flags().BoolVar(&opts.SkipSkills, "skip-skills", false, "Skip refreshing previously installed XTwin agent skills after upgrade")
	cmd.Flags().BoolVar(&opts.SkipBackup, "skip-backup", false, "Skip pre-upgrade SQLite backups for discovered workspaces")
	return cmd
}

func executeUpgradeCommand(ctx context.Context, opts upgradeOptions, deps upgradeDeps) error {
	return executeUpgradeCommandWithStop(ctx, opts, deps, nil)
}

func executeUpgradeCommandWithStop(ctx context.Context, opts upgradeOptions, deps upgradeDeps, stopProgress func()) error {
	res, err := runUpgrade(ctx, opts, deps)
	if stopProgress != nil {
		stopProgress()
	}
	if err != nil {
		if res != nil && (res.RolledBack || res.FailedStep != "") {
			return emitUpgradeFailureWithRollback(ctx, res, err)
		}
		return err
	}
	return response.OK(ctx, upgradeResultToMap(res))
}

func reportUpgradeProgress(deps upgradeDeps, stage string) {
	if deps.OnProgress != nil {
		deps.OnProgress(stage)
	}
}

func emitUpgradeFailureWithRollback(ctx context.Context, res *upgradeResult, cause error) error {
	code := errcode.ErrInternal.Code
	category := errcode.ErrInternal.Category
	msg := logger.RedactSecrets(cause.Error())
	hint := ""
	exitCode := 1

	var ec *errcode.ErrCode
	if errors.As(cause, &ec) && ec != nil {
		code = ec.Code
		if ec.Category != "" {
			category = ec.Category
		}
		if ec.Msg != "" {
			msg = logger.RedactSecrets(ec.Msg)
		}
		hint = logger.RedactSecrets(ec.ActionHint)
		exitCode = ec.EffectiveExitCode()
	}

	payload := upgradeResultToMap(res)
	payload["ok"] = false
	payload["code"] = code
	payload["category"] = category
	payload["error"] = msg
	if hint != "" {
		payload["action_hint"] = hint
	}
	_ = response.JSON(ctx, payload)
	return &ExitError{Code: exitCode, Printed: true, Err: cause}
}

func upgradeResultToMap(res *upgradeResult) map[string]any {
	if res == nil {
		return map[string]any{}
	}
	out := map[string]any{
		"mode":               res.Mode,
		"repo":               res.Repo,
		"current_version":    res.CurrentVersion,
		"target_version":     res.TargetVersion,
		"update_available":   res.UpdateAvailable,
		"up_to_date":         res.UpToDate,
		"upgraded":           res.Upgraded,
		"backups":            res.Backups,
		"services_stopped":   res.ServicesStopped,
		"services_restarted": res.ServicesRestarted,
		"rolled_back":        res.RolledBack,
	}
	if res.DryRun {
		out["dry_run"] = true
	}
	if res.BinaryPath != "" {
		out["binary_path"] = res.BinaryPath
	}
	if res.AssetName != "" {
		out["asset_name"] = res.AssetName
	}
	if res.AssetURL != "" {
		out["asset_url"] = res.AssetURL
	}
	if res.ChecksumsURL != "" {
		out["checksums_url"] = res.ChecksumsURL
	}
	if res.ReleaseURL != "" {
		out["release_url"] = res.ReleaseURL
	}
	if res.SHA256 != "" {
		out["sha256"] = res.SHA256
	}
	if res.VerifiedVersion != "" {
		out["verified_version"] = res.VerifiedVersion
	}
	if len(res.SkillsRefreshed) > 0 {
		out["skills_refreshed"] = res.SkillsRefreshed
	}
	if len(res.HealthChecks) > 0 {
		out["health_checks"] = res.HealthChecks
	}
	if len(res.PlannedBackups) > 0 {
		out["planned_backups"] = res.PlannedBackups
	}
	if len(res.PlannedServices) > 0 {
		out["planned_services"] = res.PlannedServices
	}
	if len(res.PlannedSkillTargets) > 0 {
		out["planned_skill_targets"] = res.PlannedSkillTargets
	}
	if len(res.Steps) > 0 {
		out["steps"] = res.Steps
	}
	if res.RolledBack || res.RollbackError != "" {
		out["rollback_succeeded"] = res.RollbackSucceeded
	}
	if res.RollbackError != "" {
		out["rollback_error"] = res.RollbackError
	}
	if res.FailedStep != "" {
		out["failed_step"] = res.FailedStep
	}
	return out
}

func resolveUpgradeDeps(deps upgradeDeps) (upgradeDeps, error) {
	if deps.HTTPClient == nil {
		deps.HTTPClient = &http.Client{Timeout: upgradeHTTPTimeout}
	}
	if strings.TrimSpace(deps.GOOS) == "" {
		deps.GOOS = runtime.GOOS
	}
	if strings.TrimSpace(deps.GOARCH) == "" {
		deps.GOARCH = runtime.GOARCH
	}
	if strings.TrimSpace(deps.CurrentVersion) == "" {
		deps.CurrentVersion = version.Get().Version
	}
	if strings.TrimSpace(deps.BinaryPath) == "" {
		exe, err := os.Executable()
		if err != nil {
			return deps, errcode.ErrInternal.WithMsg("failed to resolve current xtwin executable path").Wrap(err)
		}
		if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && strings.TrimSpace(resolved) != "" {
			deps.BinaryPath = resolved
		} else {
			deps.BinaryPath = exe
		}
	}
	if strings.TrimSpace(deps.HomeDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return deps, errcode.ErrInternal.WithMsg("failed to resolve home directory").Wrap(err)
		}
		deps.HomeDir = home
	}
	if deps.GitHubToken == "" {
		deps.GitHubToken = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if deps.HealthCheckAttempts <= 0 {
		deps.HealthCheckAttempts = upgradeHealthAttempts
	}
	if deps.HealthCheckInterval <= 0 {
		deps.HealthCheckInterval = upgradeHealthInterval
	}
	if deps.DiscoverFunc == nil {
		deps.DiscoverFunc = discovery.Discover
	}
	if deps.ServiceStatusFunc == nil {
		deps.ServiceStatusFunc = service.Status
	}
	if deps.ServiceStopFunc == nil {
		deps.ServiceStopFunc = service.Stop
	}
	if deps.ServiceStartFunc == nil {
		deps.ServiceStartFunc = service.Start
	}
	if deps.BackupWorkspaceFunc == nil {
		deps.BackupWorkspaceFunc = defaultBackupWorkspaceSQLite
	}
	if deps.RunCommandFunc == nil {
		deps.RunCommandFunc = defaultRunUpgradeCommand
	}
	if deps.SkillsInstalledFunc == nil {
		deps.SkillsInstalledFunc = defaultDetectInstalledSkillTargets
	}
	return deps, nil
}

func runUpgrade(ctx context.Context, opts upgradeOptions, rawDeps upgradeDeps) (*upgradeResult, error) {
	deps, err := resolveUpgradeDeps(rawDeps)
	if err != nil {
		return nil, err
	}

	repo, err := validateUpgradeRepo(opts.Repo)
	if err != nil {
		return nil, err
	}
	apiBaseURL, err := parseUpgradeBaseURL(opts.APIBase)
	if err != nil {
		return nil, err
	}
	requestedTag, err := normalizeRequestedVersion(opts.Version)
	if err != nil {
		return nil, err
	}

	mode := upgradeModeUpgrade
	if opts.Check {
		mode = upgradeModeCheck
	} else if opts.DryRun {
		mode = upgradeModeDryRun
	}

	logger.Info(ctx, "starting xtwin upgrade release lookup",
		zap.String("mode", mode),
		zap.String("repo", repo),
		zap.String("requested_version", requestedTag),
		zap.String("current_version", deps.CurrentVersion),
	)

	reportUpgradeProgress(deps, "resolving release metadata")
	rel, err := fetchReleaseMetadata(ctx, deps, apiBaseURL, repo, requestedTag)
	if err != nil {
		return nil, err
	}
	targetTag := strings.TrimSpace(rel.TagName)
	if targetTag == "" {
		return nil, errcode.ErrInternal.WithMsg("release metadata missing tag_name")
	}

	archiveAsset, checksumsAsset, err := resolveReleaseAssets(rel, targetTag, deps.GOOS, deps.GOARCH)
	if err != nil {
		return nil, err
	}

	upToDate := versionsEqual(deps.CurrentVersion, targetTag)
	updateAvail := isUpdateAvailable(deps.CurrentVersion, targetTag)

	res := &upgradeResult{
		Mode:              mode,
		DryRun:            opts.DryRun,
		Repo:              repo,
		CurrentVersion:    deps.CurrentVersion,
		TargetVersion:     targetTag,
		UpdateAvailable:   updateAvail,
		UpToDate:          upToDate,
		Upgraded:          false,
		BinaryPath:        deps.BinaryPath,
		AssetName:         archiveAsset.Name,
		AssetURL:          archiveAsset.BrowserDownloadURL,
		ChecksumsURL:      checksumsAsset.BrowserDownloadURL,
		ReleaseURL:        rel.HTMLURL,
		Backups:           make([]upgradeBackupItem, 0),
		ServicesStopped:   make([]string, 0),
		ServicesRestarted: make([]string, 0),
		RolledBack:        false,
	}

	if opts.Check {
		return res, nil
	}

	reportUpgradeProgress(deps, "discovering workspaces & running services")
	discoveredWS, runningServices, err := discoverUpgradeTargets(ctx, deps)
	if err != nil {
		return nil, err
	}

	var installedSkillTargets []string
	if !opts.SkipSkills {
		installedSkillTargets, err = deps.SkillsInstalledFunc(deps.HomeDir)
		if err != nil {
			return nil, err
		}
	}

	if opts.DryRun {
		populateDryRunPlan(res, opts, discoveredWS, runningServices, installedSkillTargets)
		return res, nil
	}

	if upToDate {
		return res, nil
	}

	// Step 2: Download archive + checksums.txt into isolated temp dir and verify SHA256 before any mutation.
	reportUpgradeProgress(deps, "downloading release archive "+targetTag)
	tmpDir, err := os.MkdirTemp("", "xtwin-upgrade-*")
	if err != nil {
		return nil, errcode.ErrInternal.WithMsg("failed to create temporary upgrade directory").Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	checksumsPath := filepath.Join(tmpDir, upgradeChecksumsFile)
	if err := downloadReleaseFile(ctx, deps, apiBaseURL, checksumsAsset.BrowserDownloadURL, checksumsPath, maxChecksumsBytes); err != nil {
		return nil, err
	}
	archivePath := filepath.Join(tmpDir, filepath.Base(archiveAsset.Name))
	if err := downloadReleaseFile(ctx, deps, apiBaseURL, archiveAsset.BrowserDownloadURL, archivePath, maxUpgradeArchiveBytes); err != nil {
		return nil, err
	}

	verifiedSHA, err := verifyArchiveChecksum(checksumsPath, archivePath, archiveAsset.Name)
	if err != nil {
		return nil, err
	}
	res.SHA256 = verifiedSHA
	logger.Info(ctx, "verified release archive sha256 checksum",
		zap.String("asset", archiveAsset.Name),
		zap.String("sha256", verifiedSHA),
	)

	extractedBinPath, err := extractBinaryFromArchive(archivePath, tmpDir, deps.GOOS)
	if err != nil {
		return nil, err
	}

	if err := ensureBinaryTargetWritable(deps.BinaryPath); err != nil {
		return nil, err
	}

	// Step 3: Back up discovered SQLite workspaces (unless --skip-backup).
	if !opts.SkipBackup {
		reportUpgradeProgress(deps, "backing up workspace SQLite stores")
		for _, ws := range discoveredWS {
			bkp, bErr := deps.BackupWorkspaceFunc(ctx, ws)
			if bErr != nil {
				return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("pre-upgrade SQLite backup failed for workspace %q: %s", ws.Alias, logger.RedactSecrets(bErr.Error()))).Wrap(bErr)
			}
			if bkp != nil {
				res.Backups = append(res.Backups, *bkp)
			}
		}
	}

	// Step 4: Gracefully stop currently running io.xtwin.* OS services before binary swap.
	if len(runningServices) > 0 {
		reportUpgradeProgress(deps, "stopping running XTwin services")
	}
	stoppedServices := make([]upgradeServiceTarget, 0, len(runningServices))
	for _, svc := range runningServices {
		if _, stopErr := deps.ServiceStopFunc(ctx, svc.Spec); stopErr != nil {
			// Best-effort restart any services already stopped before aborting pre-swap.
			for _, prev := range stoppedServices {
				_, _ = deps.ServiceStartFunc(ctx, prev.Spec)
			}
			return nil, errcode.ErrInternal.WithMsg(fmt.Sprintf("failed stopping service %s before upgrade: %s", svc.Spec.Label, logger.RedactSecrets(stopErr.Error()))).Wrap(stopErr)
		}
		stoppedServices = append(stoppedServices, svc)
		res.ServicesStopped = append(res.ServicesStopped, svc.Spec.Label)
	}

	// Step 5: Back up current executable (<bin>.bak) and atomically swap in new binary (0755).
	reportUpgradeProgress(deps, "swapping xtwin binary")
	backupBinPath := deps.BinaryPath + ".bak"
	if err := backupExecutableAtomically(deps.BinaryPath, backupBinPath); err != nil {
		for _, prev := range stoppedServices {
			_, _ = deps.ServiceStartFunc(ctx, prev.Spec)
		}
		return nil, err
	}
	if err := installExecutableAtomically(extractedBinPath, deps.BinaryPath); err != nil {
		_ = os.Remove(backupBinPath)
		for _, prev := range stoppedServices {
			_, _ = deps.ServiceStartFunc(ctx, prev.Spec)
		}
		return nil, err
	}

	// From this point onward, any failure triggers automatic rollback!
	rollbackAndFail := func(failedStep string, cause error) (*upgradeResult, error) {
		res.FailedStep = failedStep
		res.Upgraded = false
		rbErr := performUpgradeRollback(ctx, deps, backupBinPath, stoppedServices, res)
		if rbErr != nil {
			res.RollbackError = logger.RedactSecrets(rbErr.Error())
		}
		msg := fmt.Sprintf("upgrade failed during %s: %s", failedStep, logger.RedactSecrets(cause.Error()))
		hint := "original binary restored and previously running services restarted"
		if !res.RollbackSucceeded {
			hint = fmt.Sprintf("automatic rollback encountered errors (%s); inspect %s and service status manually", res.RollbackError, backupBinPath)
		}
		return res, errcode.ErrInternal.WithMsg(msg).WithHint(hint).Wrap(cause)
	}

	// Step 5b: Run `<new-bin> version` smoke verification.
	verOut, verErr := deps.RunCommandFunc(ctx, deps.BinaryPath, "version")
	if verErr != nil {
		return rollbackAndFail("verify_version", fmt.Errorf("new binary version check failed: %w (%s)", verErr, truncateUpgradeOutput(verOut)))
	}
	parsedVer, okVerErr := parseVersionSmokeOutput(verOut)
	if okVerErr != nil {
		return rollbackAndFail("verify_version", okVerErr)
	}
	res.VerifiedVersion = parsedVer
	res.HealthChecks = append(res.HealthChecks, upgradeHealthCheckItem{
		Target: deps.BinaryPath,
		Probe:  "version",
		OK:     true,
		Detail: parsedVer,
	})

	// Step 5c: Refresh previously installed skills (unless --skip-skills).
	if !opts.SkipSkills && len(installedSkillTargets) > 0 {
		reportUpgradeProgress(deps, "refreshing built-in XTwin skills")
		skillOut, skillErr := deps.RunCommandFunc(ctx, deps.BinaryPath, "skill", "install", "--target", strings.Join(installedSkillTargets, ","))
		if skillErr != nil {
			return rollbackAndFail("refresh_skills", fmt.Errorf("skill install failed: %w (%s)", skillErr, truncateUpgradeOutput(skillOut)))
		}
		res.SkillsRefreshed = append(res.SkillsRefreshed, installedSkillTargets...)
	}

	// Step 6: Restart previously running services and verify post-restart health.
	if len(stoppedServices) > 0 {
		reportUpgradeProgress(deps, "restarting XTwin services")
	}
	for _, svc := range stoppedServices {
		if _, startErr := deps.ServiceStartFunc(ctx, svc.Spec); startErr != nil {
			return rollbackAndFail("restart_services", fmt.Errorf("failed starting service %s: %w", svc.Spec.Label, startErr))
		}
		if err := waitForServiceRunning(ctx, deps, svc.Spec); err != nil {
			return rollbackAndFail("verify_services", err)
		}
		res.ServicesRestarted = append(res.ServicesRestarted, svc.Spec.Label)
		res.HealthChecks = append(res.HealthChecks, upgradeHealthCheckItem{
			Target: svc.Spec.Label,
			Probe:  "service_status",
			OK:     true,
			Detail: "running",
		})
	}

	// Step 6b: Post-restart health check (`doctor` for discovered healthy workspaces, or `version` probe).
	reportUpgradeProgress(deps, "verifying post-upgrade health")
	if err := runPostUpgradeHealthProbes(ctx, deps, discoveredWS, res); err != nil {
		return rollbackAndFail("health_check", err)
	}

	// Clean up temporary binary backup once upgrade & health checks succeed.
	_ = os.Remove(backupBinPath)
	res.Upgraded = true
	logger.Info(ctx, "completed xtwin transactional upgrade",
		zap.String("from_version", deps.CurrentVersion),
		zap.String("to_version", targetTag),
		zap.Int("backups", len(res.Backups)),
		zap.Int("services_restarted", len(res.ServicesRestarted)),
	)
	return res, nil
}

func performUpgradeRollback(
	ctx context.Context,
	deps upgradeDeps,
	backupBinPath string,
	stoppedServices []upgradeServiceTarget,
	res *upgradeResult,
) error {
	logger.Warn(ctx, "triggering automatic upgrade rollback",
		zap.String("failed_step", res.FailedStep),
		zap.String("binary_path", deps.BinaryPath),
	)

	var rbErrs []string

	// Stop any services that may have been started with the failing binary before restoring the old binary.
	for _, label := range res.ServicesRestarted {
		for _, svc := range stoppedServices {
			if svc.Spec.Label == label {
				_, _ = deps.ServiceStopFunc(ctx, svc.Spec)
				break
			}
		}
	}
	res.ServicesRestarted = make([]string, 0, len(stoppedServices))

	// Atomically restore <bin>.bak -> <bin>.
	if restoreErr := installExecutableAtomically(backupBinPath, deps.BinaryPath); restoreErr != nil {
		rbErrs = append(rbErrs, fmt.Sprintf("binary restore failed: %v", restoreErr))
	} else {
		res.RolledBack = true
		_ = os.Remove(backupBinPath)
	}

	// Restart all previously running services against the restored binary.
	for _, svc := range stoppedServices {
		if _, startErr := deps.ServiceStartFunc(ctx, svc.Spec); startErr != nil {
			rbErrs = append(rbErrs, fmt.Sprintf("service %s restart failed: %v", svc.Spec.Label, startErr))
			continue
		}
		res.ServicesRestarted = append(res.ServicesRestarted, svc.Spec.Label)
	}

	if len(rbErrs) > 0 {
		res.RollbackSucceeded = false
		return errors.New(strings.Join(rbErrs, "; "))
	}
	res.RollbackSucceeded = res.RolledBack
	return nil
}

func runPostUpgradeHealthProbes(
	ctx context.Context,
	deps upgradeDeps,
	workspaces []discovery.WorkspaceInfo,
	res *upgradeResult,
) error {
	probedAny := false
	for _, ws := range workspaces {
		if ws.LoadError != "" || strings.TrimSpace(ws.RuntimeDir) == "" {
			continue
		}
		probedAny = true
		out, err := deps.RunCommandFunc(ctx, deps.BinaryPath, "doctor", "--workspace", ws.RuntimeDir)
		if err != nil {
			res.HealthChecks = append(res.HealthChecks, upgradeHealthCheckItem{
				Target: ws.Alias,
				Probe:  "doctor",
				OK:     false,
				Detail: truncateUpgradeOutput(out),
			})
			return fmt.Errorf("post-upgrade doctor probe failed for workspace %q: %w (%s)", ws.Alias, err, truncateUpgradeOutput(out))
		}
		res.HealthChecks = append(res.HealthChecks, upgradeHealthCheckItem{
			Target: ws.Alias,
			Probe:  "doctor",
			OK:     true,
			Detail: "healthy",
		})
	}
	if !probedAny {
		out, err := deps.RunCommandFunc(ctx, deps.BinaryPath, "version")
		if err != nil {
			return fmt.Errorf("post-upgrade version probe failed: %w (%s)", err, truncateUpgradeOutput(out))
		}
	}
	return nil
}

func waitForServiceRunning(ctx context.Context, deps upgradeDeps, spec service.Spec) error {
	attempts := deps.HealthCheckAttempts
	if attempts < 1 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		st := deps.ServiceStatusFunc(ctx, spec)
		if running, _ := st["running"].(bool); running {
			return nil
		}
		if i == attempts-1 {
			detail, _ := st["detail"].(string)
			if strings.TrimSpace(detail) == "" {
				detail = "service not running after start"
			}
			return fmt.Errorf("service %s failed health check after restart: %s", spec.Label, logger.RedactSecrets(detail))
		}
		timer := time.NewTimer(deps.HealthCheckInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

func populateDryRunPlan(
	res *upgradeResult,
	opts upgradeOptions,
	workspaces []discovery.WorkspaceInfo,
	runningServices []upgradeServiceTarget,
	skillTargets []string,
) {
	if !opts.SkipBackup {
		for _, ws := range workspaces {
			if workspaceHasSQLiteDB(ws) {
				res.PlannedBackups = append(res.PlannedBackups, ws.Alias)
			}
		}
	}
	for _, svc := range runningServices {
		res.PlannedServices = append(res.PlannedServices, svc.Spec.Label)
	}
	if !opts.SkipSkills && len(skillTargets) > 0 {
		res.PlannedSkillTargets = append(res.PlannedSkillTargets, skillTargets...)
	}

	steps := []string{
		fmt.Sprintf("download %s and %s into temporary directory", res.AssetName, upgradeChecksumsFile),
		fmt.Sprintf("verify SHA256 digest of %s against %s (fail closed on mismatch)", res.AssetName, upgradeChecksumsFile),
	}
	if !opts.SkipBackup && len(res.PlannedBackups) > 0 {
		steps = append(steps, fmt.Sprintf("create verified SQLite backups for %d workspace(s): %s", len(res.PlannedBackups), strings.Join(res.PlannedBackups, ", ")))
	}
	if len(res.PlannedServices) > 0 {
		steps = append(steps, fmt.Sprintf("stop %d running OS service(s): %s", len(res.PlannedServices), strings.Join(res.PlannedServices, ", ")))
	}
	steps = append(steps,
		fmt.Sprintf("backup %s to %s.bak and atomically install new binary (0755)", res.BinaryPath, res.BinaryPath),
		fmt.Sprintf("verify new binary via '%s version'", res.BinaryPath),
	)
	if !opts.SkipSkills && len(res.PlannedSkillTargets) > 0 {
		steps = append(steps, fmt.Sprintf("refresh installed skills via '%s skill install --target %s'", res.BinaryPath, strings.Join(res.PlannedSkillTargets, ",")))
	}
	if len(res.PlannedServices) > 0 {
		steps = append(steps, fmt.Sprintf("restart %d OS service(s) and verify health (auto-rollback on any failure)", len(res.PlannedServices)))
	} else {
		steps = append(steps, "run post-upgrade health probe (auto-rollback on any failure)")
	}
	res.Steps = steps
}

func discoverUpgradeTargets(ctx context.Context, deps upgradeDeps) ([]discovery.WorkspaceInfo, []upgradeServiceTarget, error) {
	rep, err := deps.DiscoverFunc(ctx, discovery.Options{
		HomeDir:       deps.HomeDir,
		GOOS:          deps.GOOS,
		CurrentBinary: deps.BinaryPath,
		ProbeWeb:      false,
		StatusFunc:    deps.ServiceStatusFunc,
	})
	if err != nil {
		return nil, nil, err
	}

	workspaces := make([]discovery.WorkspaceInfo, 0, len(rep.Workspaces))
	seenDirs := make(map[string]struct{}, len(rep.Workspaces))
	for _, ws := range rep.Workspaces {
		workspaces = append(workspaces, ws)
		seenDirs[filepath.Clean(ws.RuntimeDir)] = struct{}{}
	}

	if explicit := strings.TrimSpace(deps.ExplicitWorkspace); explicit != "" {
		if absWS, absErr := filepath.Abs(explicit); absErr == nil {
			cleanWS := filepath.Clean(absWS)
			if _, ok := seenDirs[cleanWS]; !ok {
				if cfg, cfgErr := config.LoadIsolated(cleanWS, ""); cfgErr == nil {
					workspaces = append(workspaces, discovery.WorkspaceInfo{
						Alias:        cfg.Workspace.Name,
						Name:         cfg.Workspace.Name,
						ServiceLabel: cfg.Workspace.ServiceLabel,
						RuntimeDir:   cleanWS,
					})
				}
			}
		}
	}

	runningServices := make([]upgradeServiceTarget, 0)
	seenLabels := make(map[string]struct{})
	for _, ws := range workspaces {
		if !ws.Service.Installed || !ws.Service.Running {
			continue
		}
		label := strings.TrimSpace(ws.ServiceLabel)
		if !strings.HasPrefix(label, upgradeServicePrefix) {
			continue
		}
		if _, dup := seenLabels[label]; dup {
			continue
		}
		logDir := filepath.Join(ws.RuntimeDir, "logs")
		if cfg, cfgErr := config.LoadIsolated(ws.RuntimeDir, ""); cfgErr == nil && strings.TrimSpace(cfg.Workspace.LogDir) != "" {
			logDir = cfg.Workspace.LogDir
		}
		spec, specErr := service.BuildSpecWithHome(deps.GOOS, label, deps.BinaryPath, ws.RuntimeDir, logDir, deps.HomeDir)
		if specErr != nil {
			continue
		}
		if ws.Service.ServiceFile != "" {
			spec.ServiceFile = ws.Service.ServiceFile
		}
		seenLabels[label] = struct{}{}
		runningServices = append(runningServices, upgradeServiceTarget{
			Alias:      ws.Alias,
			RuntimeDir: ws.RuntimeDir,
			Spec:       spec,
		})
	}

	if deps.GOOS == upgradeOSDarwin || deps.GOOS == upgradeOSLinux {
		if hubSpec, hubErr := service.BuildHubSpecWithHome(deps.GOOS, deps.BinaryPath, "", false, deps.HomeDir); hubErr == nil {
			if _, dup := seenLabels[hubSpec.Label]; !dup {
				st := deps.ServiceStatusFunc(ctx, hubSpec)
				installed, _ := st["installed"].(bool)
				running, _ := st["running"].(bool)
				if installed && running {
					runningServices = append(runningServices, upgradeServiceTarget{
						Alias:      "hub",
						RuntimeDir: hubSpec.WorkspaceDir,
						IsHub:      true,
						Spec:       hubSpec,
					})
				}
			}
		}
	}

	return workspaces, runningServices, nil
}

func validateUpgradeRepo(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = defaultUpgradeRepo
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || !isValidGitHubSlugPart(parts[0]) || !isValidGitHubSlugPart(parts[1]) {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid --repo %q (expected owner/repo)", raw))
	}
	return parts[0] + "/" + parts[1], nil
}

func isValidGitHubSlugPart(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '-' && r != '_' && r != '.' {
			return false
		}
	}
	return true
}

func parseUpgradeBaseURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = defaultUpgradeAPIBase
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != upgradeSchemeHTTP && u.Scheme != upgradeSchemeHTTPS) || strings.TrimSpace(u.Host) == "" {
		return nil, errcode.ErrParamInvalid.WithMsg("invalid --api-base URL (expected http(s)://host[:port])")
	}
	return u, nil
}

func normalizeRequestedVersion(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "latest") {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "/\\ \t\r\n?#") || strings.Contains(trimmed, "..") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid --version %q", raw))
	}
	if !strings.HasPrefix(trimmed, "v") {
		trimmed = "v" + trimmed
	}
	return trimmed, nil
}

func fetchReleaseMetadata(ctx context.Context, deps upgradeDeps, apiBaseURL *url.URL, repo, requestedTag string) (*githubRelease, error) {
	endpoint := *apiBaseURL
	basePath := strings.TrimRight(apiBaseURL.Path, "/")
	if requestedTag == "" {
		endpoint.Path = fmt.Sprintf("%s/repos/%s/releases/latest", basePath, repo)
	} else {
		endpoint.Path = fmt.Sprintf("%s/repos/%s/releases/tags/%s", basePath, repo, url.PathEscape(requestedTag))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), http.NoBody)
	if err != nil {
		return nil, errcode.ErrParamInvalid.Wrap(err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "xtwin-upgrade/"+strings.TrimSpace(deps.CurrentVersion))
	if deps.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+deps.GitHubToken)
	}

	resp, err := deps.HTTPClient.Do(req)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed to query release metadata: %s", logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseMetaBytes))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg("failed reading release metadata response").Wrap(err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("release metadata query returned HTTP %d: %s", resp.StatusCode, logger.RedactSecrets(truncateUpgradeOutput(body)))).
			WithHint("check --version / --repo or set GITHUB_TOKEN if hitting GitHub API rate limits")
	}

	var rel githubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, errcode.ErrInternal.WithMsg("invalid release metadata JSON").Wrap(err)
	}
	return &rel, nil
}

func resolveReleaseAssets(rel *githubRelease, tag, goos, goarch string) (archiveAsset, checksumsAsset githubReleaseAsset, err error) {
	verNoV := strings.TrimPrefix(strings.TrimSpace(tag), "v")
	ext := upgradeExtTarGz
	if goos == upgradeOSWindows {
		ext = upgradeExtZip
	}
	canonicalName := fmt.Sprintf("xtwin_%s_%s_%s%s", verNoV, goos, goarch, ext)
	altName := fmt.Sprintf("xtwin_%s_%s_%s%s", strings.TrimSpace(tag), goos, goarch, ext)

	var foundArchive, foundChecksums bool
	for _, asset := range rel.Assets {
		switch asset.Name {
		case canonicalName:
			archiveAsset = asset
			foundArchive = true
		case altName:
			if !foundArchive {
				archiveAsset = asset
				foundArchive = true
			}
		case upgradeChecksumsFile:
			checksumsAsset = asset
			foundChecksums = true
		}
	}

	if !foundArchive || strings.TrimSpace(archiveAsset.BrowserDownloadURL) == "" {
		return githubReleaseAsset{}, githubReleaseAsset{}, errcode.ErrConfigNotFound.
			WithMsg(fmt.Sprintf("release %s does not contain asset %q for %s/%s", tag, canonicalName, goos, goarch))
	}
	if !foundChecksums || strings.TrimSpace(checksumsAsset.BrowserDownloadURL) == "" {
		return githubReleaseAsset{}, githubReleaseAsset{}, errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("release %s is missing required %s asset; refusing unverified upgrade", tag, upgradeChecksumsFile))
	}
	return archiveAsset, checksumsAsset, nil
}

func downloadReleaseFile(ctx context.Context, deps upgradeDeps, apiBaseURL *url.URL, rawURL, destPath string, maxBytes int64) error {
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsedURL.Scheme != upgradeSchemeHTTP && parsedURL.Scheme != upgradeSchemeHTTPS) || parsedURL.Host == "" {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid release asset URL %q", logger.RedactSecrets(rawURL)))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), http.NoBody)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}
	req.Header.Set("User-Agent", "xtwin-upgrade/"+strings.TrimSpace(deps.CurrentVersion))
	// Only attach GITHUB_TOKEN when requesting the same host as the API base to avoid leaking credentials.
	if deps.GitHubToken != "" && strings.EqualFold(parsedURL.Host, apiBaseURL.Host) {
		req.Header.Set("Authorization", "Bearer "+deps.GitHubToken)
	}

	resp, err := deps.HTTPClient.Do(req)
	if err != nil {
		return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed downloading %s: %s", filepath.Base(destPath), logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("download of %s returned HTTP %d", filepath.Base(destPath), resp.StatusCode))
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- isolated temp directory file
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	written, cpErr := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := f.Close()
	if cpErr != nil {
		_ = os.Remove(destPath)
		return errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed saving %s", filepath.Base(destPath))).Wrap(cpErr)
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return errcode.ErrInternal.Wrap(closeErr)
	}
	if written > maxBytes {
		_ = os.Remove(destPath)
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("downloaded file %s exceeds maximum allowed size (%d bytes)", filepath.Base(destPath), maxBytes))
	}
	return nil
}

func verifyArchiveChecksum(checksumsPath, archivePath, assetName string) (string, error) {
	rawChecksums, err := os.ReadFile(checksumsPath) // #nosec G304 -- isolated temp directory checksums file
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	expectedHex, err := lookupChecksumEntry(string(rawChecksums), assetName)
	if err != nil {
		return "", err
	}
	expectedBytes, err := hex.DecodeString(expectedHex)
	if err != nil || len(expectedBytes) != sha256.Size {
		return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("invalid SHA256 digest in %s for %s", upgradeChecksumsFile, assetName))
	}

	f, err := os.Open(archivePath) // #nosec G304 -- isolated temp directory archive
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	actualBytes := h.Sum(nil)
	actualHex := hex.EncodeToString(actualBytes)

	if subtle.ConstantTimeCompare(expectedBytes, actualBytes) != 1 {
		return "", errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("SHA256 checksum mismatch for %s (expected %s, got %s)", assetName, strings.ToLower(expectedHex), actualHex)).
			WithHint("aborting upgrade without modifying binaries or services; retry or verify release integrity")
	}
	return actualHex, nil
}

func lookupChecksumEntry(content, assetName string) (string, error) {
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == assetName {
			return strings.TrimSpace(fields[0]), nil
		}
	}
	return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("checksum entry for %q not found in %s", assetName, upgradeChecksumsFile))
}

func extractBinaryFromArchive(archivePath, tmpDir, goos string) (string, error) {
	wantBin := upgradeBinaryName
	if goos == upgradeOSWindows {
		wantBin = upgradeBinaryNameWin
	}
	outPath := filepath.Join(tmpDir, "extracted-"+wantBin)
	if strings.HasSuffix(strings.ToLower(archivePath), upgradeExtZip) {
		if err := extractBinaryFromZip(archivePath, outPath, wantBin); err != nil {
			return "", err
		}
		return outPath, nil
	}
	if err := extractBinaryFromTarGz(archivePath, outPath, wantBin); err != nil {
		return "", err
	}
	return outPath, nil
}

func extractBinaryFromTarGz(archivePath, outPath, wantBin string) error {
	f, err := os.Open(archivePath) // #nosec G304 -- verified temp archive path
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = f.Close() }()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return errcode.ErrParamInvalid.WithMsg("failed to decompress release tar.gz archive").Wrap(err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errcode.ErrParamInvalid.WithMsg("corrupted tar.gz release archive").Wrap(err)
		}
		if !isSafeArchiveEntryPath(hdr.Name) {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(filepath.Clean(hdr.Name)) != wantBin {
			continue
		}
		return writeBoundedExecutable(outPath, tr)
	}
	return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("release archive does not contain regular executable %q", wantBin))
}

func extractBinaryFromZip(archivePath, outPath, wantBin string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return errcode.ErrParamInvalid.WithMsg("failed to open release zip archive").Wrap(err)
	}
	defer func() { _ = zr.Close() }()

	for _, f := range zr.File {
		if !isSafeArchiveEntryPath(f.Name) || f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() {
			continue
		}
		if filepath.Base(filepath.Clean(f.Name)) != wantBin {
			continue
		}
		rc, openErr := f.Open()
		if openErr != nil {
			return errcode.ErrInternal.Wrap(openErr)
		}
		writeErr := writeBoundedExecutable(outPath, rc)
		_ = rc.Close()
		return writeErr
	}
	return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("release zip archive does not contain regular executable %q", wantBin))
}

func isSafeArchiveEntryPath(name string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(name)))
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") || cleaned == ".." {
		return false
	}
	return true
}

func writeBoundedExecutable(outPath string, r io.Reader) error {
	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755) // #nosec G302,G304 -- extracted binary must be executable
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	written, cpErr := io.Copy(out, io.LimitReader(r, maxUpgradeBinaryBytes+1))
	if cpErr != nil {
		_ = out.Close()
		_ = os.Remove(outPath)
		return errcode.ErrInternal.Wrap(cpErr)
	}
	if syncErr := out.Sync(); syncErr != nil {
		_ = out.Close()
		_ = os.Remove(outPath)
		return errcode.ErrInternal.Wrap(syncErr)
	}
	if closeErr := out.Close(); closeErr != nil {
		_ = os.Remove(outPath)
		return errcode.ErrInternal.Wrap(closeErr)
	}
	if written == 0 {
		_ = os.Remove(outPath)
		return errcode.ErrConfigInvalid.WithMsg("extracted binary is empty")
	}
	if written > maxUpgradeBinaryBytes {
		_ = os.Remove(outPath)
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("extracted binary exceeds maximum allowed size (%d bytes)", maxUpgradeBinaryBytes))
	}
	return nil
}

func ensureBinaryTargetWritable(binaryPath string) error {
	info, err := os.Lstat(binaryPath)
	if err != nil {
		return errcode.ErrConfigNotFound.WithMsg(fmt.Sprintf("current binary not found at %s", binaryPath)).Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("refusing to overwrite non-regular binary target %s", binaryPath))
	}
	dir := filepath.Dir(binaryPath)
	probe, err := os.CreateTemp(dir, ".xtwin-upgrade-probe-*")
	if err != nil {
		return errcode.ErrUnauthorized.
			WithMsg(fmt.Sprintf("target binary directory %s is not writable", dir)).
			WithHint("re-run with appropriate permissions or install xtwin into a user-writable directory like ~/.local/bin").
			Wrap(err)
	}
	probeName := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probeName)
	return nil
}

func backupExecutableAtomically(srcBin, backupBin string) error {
	return copyExecutableAtomically(srcBin, backupBin, 0o755)
}

func installExecutableAtomically(srcBin, destBin string) error {
	return copyExecutableAtomically(srcBin, destBin, 0o755)
}

func copyExecutableAtomically(srcPath, destPath string, mode os.FileMode) error {
	src, err := os.Open(srcPath) // #nosec G304 -- validated executable path
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = src.Close() }()

	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".xtwin-bin-stage-*")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, cpErr := io.Copy(tmp, src); cpErr != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(cpErr)
	}
	if chmodErr := tmp.Chmod(mode); chmodErr != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(chmodErr)
	}
	if syncErr := tmp.Sync(); syncErr != nil {
		_ = tmp.Close()
		return errcode.ErrInternal.Wrap(syncErr)
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return errcode.ErrInternal.Wrap(closeErr)
	}
	if renameErr := os.Rename(tmpName, destPath); renameErr != nil {
		return errcode.ErrInternal.Wrap(renameErr)
	}
	cleanup = false
	return nil
}

func workspaceHasSQLiteDB(ws discovery.WorkspaceInfo) bool {
	if ws.LoadError != "" || strings.TrimSpace(ws.RuntimeDir) == "" {
		return false
	}
	cfg, err := config.LoadIsolated(ws.RuntimeDir, "")
	if err != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Store.Driver), config.StoreDriverPostgres) {
		return false
	}
	dbPath := filepath.Join(cfg.Workspace.DataDir, "xtwin.db")
	fi, statErr := os.Stat(dbPath)
	return statErr == nil && !fi.IsDir()
}

func defaultBackupWorkspaceSQLite(ctx context.Context, ws discovery.WorkspaceInfo) (*upgradeBackupItem, error) {
	if ws.LoadError != "" || strings.TrimSpace(ws.RuntimeDir) == "" {
		return nil, nil
	}
	cfg, err := config.LoadIsolated(ws.RuntimeDir, "")
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Store.Driver), config.StoreDriverPostgres) {
		return nil, nil
	}
	dbPath := filepath.Join(cfg.Workspace.DataDir, "xtwin.db")
	if _, statErr := os.Stat(dbPath); statErr != nil {
		if os.IsNotExist(statErr) {
			return nil, nil
		}
		return nil, errcode.ErrInternal.Wrap(statErr)
	}

	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	res, err := st.Backup(ctx, "", upgradeDefaultBackupKeep)
	if err != nil {
		return nil, err
	}
	_ = st.RecordAudit(ctx, store.AuditEntry{
		RequestID: logger.RequestIDFromContext(ctx),
		Actor:     "cli-upgrade",
		Action:    "upgrade.backup",
		Target:    res.BackupPath,
		Status:    "ok",
		Summary:   fmt.Sprintf("pre-upgrade verified sqlite backup (%d bytes, kept=%d)", res.SizeBytes, res.Kept),
	})
	return &upgradeBackupItem{
		Workspace:  ws.Alias,
		RuntimeDir: ws.RuntimeDir,
		BackupPath: res.BackupPath,
		SizeBytes:  res.SizeBytes,
		CreatedAt:  res.CreatedAt,
	}, nil
}

func defaultRunUpgradeCommand(ctx context.Context, binPath string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, binPath, args...).CombinedOutput() // #nosec G204 -- invoking verified xtwin binary
}

func defaultDetectInstalledSkillTargets(homeDir string) ([]string, error) {
	targetPaths := map[string]string{
		skills.DefaultTarget: filepath.Join(homeDir, ".agents", "skills"),
		"claude":             filepath.Join(homeDir, ".claude", "skills"),
		"pi":                 filepath.Join(homeDir, ".pi", "agent", "skills"),
		"codex":              filepath.Join(homeDir, ".codex", "skills"),
		"cursor":             filepath.Join(homeDir, ".cursor", "skills"),
	}
	var installed []string
	for _, targetName := range skills.AllTargetNames {
		dir := targetPaths[targetName]
		if dir == "" {
			continue
		}
		rep, err := skills.Status(dir, nil)
		if err != nil {
			continue
		}
		for _, item := range rep.Items {
			if item.Status == "up_to_date" || item.Status == "outdated" {
				installed = append(installed, targetName)
				break
			}
		}
	}
	return installed, nil
}

func parseVersionSmokeOutput(raw []byte) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", errors.New("new binary version check produced empty output")
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err == nil && payload != nil {
		if okVal, hasOK := payload["ok"].(bool); hasOK && !okVal {
			return "", fmt.Errorf("new binary version check reported ok=false: %s", logger.RedactSecrets(truncateUpgradeOutput(raw)))
		}
		if verObj, ok := payload["version"].(map[string]any); ok {
			if v, ok := verObj["version"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v), nil
			}
		}
		if v, ok := payload["version"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), nil
		}
	}
	return truncateUpgradeOutput(raw), nil
}

func truncateUpgradeOutput(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	const maxLen = 240
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}

func versionsEqual(a, b string) bool {
	na := strings.TrimPrefix(strings.TrimSpace(a), "v")
	nb := strings.TrimPrefix(strings.TrimSpace(b), "v")
	return na != "" && na == nb
}

func isUpdateAvailable(current, target string) bool {
	if versionsEqual(current, target) {
		return false
	}
	curSem, curOK := parseSimpleSemver(current)
	tgtSem, tgtOK := parseSimpleSemver(target)
	if curOK && tgtOK {
		for i := 0; i < 3; i++ {
			if tgtSem[i] != curSem[i] {
				return tgtSem[i] > curSem[i]
			}
		}
		// Target without pre-release suffix is newer than current with pre-release suffix (e.g. v1.0.0 > v1.0.0-dev).
		return strings.Contains(current, "-") && !strings.Contains(target, "-")
	}
	return true
}

func parseSimpleSemver(raw string) ([3]int, bool) {
	var out [3]int
	clean := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if idx := strings.IndexAny(clean, "-+"); idx >= 0 {
		clean = clean[:idx]
	}
	parts := strings.Split(clean, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
