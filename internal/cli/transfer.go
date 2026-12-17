package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/discovery"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	transferModeFull     = "full"
	transferModeTemplate = "template"

	transferManifestVersion = "1"
	transferManifestFile    = "manifest.json"
	transferEnvKeysFile     = ".env.keys"
	transferDotEnvFile      = ".env"
	transferDotEnvLocalFile = ".env.local"
	transferConfigYAML      = "config.yaml"
	transferConfigLocalYAML = "config.local.yaml"
	transferConfigLocalYML  = "config.local.yml"
	transferSQLiteFilename  = "xtwin.db"
	transferSQLiteRelPath   = "data/xtwin.db"
	transferFileMemoryMD    = "MEMORY.md"
	transferParentDirSeg    = ".."

	// Archive extraction safety caps to defend against decompression bombs.
	transferMaxFiles      = 4096
	transferMaxFileBytes  = int64(256 * 1024 * 1024) // 256 MiB per entry
	transferMaxTotalBytes = int64(512 * 1024 * 1024) // 512 MiB total uncompressed
)

var (
	transferGOOS        = runtime.GOOS
	transferUserHomeDir = os.UserHomeDir

	reEnvKeyName         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reYAMLEnvRef         = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
	reUnsafeFilenameChar = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

	templateSecretValueKeys = map[string]struct{}{
		"token":          {},
		"access_token":   {},
		"bot_token":      {},
		"secret":         {},
		"app_secret":     {},
		"client_secret":  {},
		"signing_secret": {},
		"webhook_secret": {},
		"api_key":        {},
		"password":       {},
		"dsn":            {},
	}
)

type transferManifest struct {
	SchemaVersion string            `json:"schema_version"`
	Mode          string            `json:"mode"`
	WorkspaceName string            `json:"workspace_name"`
	CreatedAt     string            `json:"created_at"`
	EnvKeys       []string          `json:"env_keys,omitempty"`
	Files         map[string]string `json:"files"`
}

type transferArchiveEntry struct {
	Rel  string
	Mode os.FileMode
	Data []byte
}

func (a *app) newExportCmd() *cobra.Command {
	var (
		mode       string
		outputPath string
	)
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export a secret-safe XTwin workspace archive (full snapshot or shareable template)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runExport(cmd.Context(), mode, outputPath)
		},
	}
	cmd.Flags().StringVar(&mode, "mode", transferModeFull, "Export mode: full (workspace + online SQLite snapshot) | template (sanitized shareable template)")
	cmd.Flags().StringVar(&outputPath, "output", "", "Output .tar.gz archive path (defaults to ./<workspace>-<mode>-<timestamp>.tar.gz)")
	return cmd
}

func (a *app) newImportCmd() *cobra.Command {
	var (
		name           string
		dir            string
		allowTCCSource bool
		force          bool
	)
	cmd := &cobra.Command{
		Use:   "import <archive.tar.gz>",
		Short: "Import a secret-safe XTwin workspace archive into a target directory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runImport(cmd.Context(), args[0], name, dir, allowTCCSource, force)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Workspace name under ~/.xtwin/<name> (defaults to manifest workspace_name)")
	cmd.Flags().StringVar(&dir, "dir", "", "Target directory for the imported workspace (defaults to ~/.xtwin/<name>)")
	cmd.Flags().BoolVar(&allowTCCSource, "allow-tcc-source", false, "Allow importing into a macOS TCC-protected directory as a Git SSOT source for 'xtwin workspace publish'")
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite existing workspace files if present")
	return cmd
}

func (a *app) runExport(ctx context.Context, rawMode, rawOutput string) error {
	mode := strings.ToLower(strings.TrimSpace(rawMode))
	if mode != transferModeFull && mode != transferModeTemplate {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported export --mode %q (expected full or template)", rawMode))
	}

	cfg, err := config.LoadIsolated(a.workspaceDir, a.configPath)
	if err != nil {
		return err
	}
	wsRoot, err := filepath.Abs(cfg.WorkspaceRoot)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	realRoot := resolveRealPathWithFallback(wsRoot)

	wsName := strings.TrimSpace(cfg.Workspace.Name)
	if wsName == "" {
		wsName = filepath.Base(wsRoot)
	}

	absOutput, err := resolveExportOutputPath(rawOutput, wsName, mode)
	if err != nil {
		return err
	}

	envKeys, err := extractWorkspaceEnvKeys(wsRoot, realRoot)
	if err != nil {
		return err
	}

	var (
		entries        []transferArchiveEntry
		sqliteIncluded bool
	)
	if mode == transferModeFull {
		entries, sqliteIncluded, err = collectFullExportEntries(ctx, cfg, wsRoot, realRoot)
	} else {
		entries, err = collectTemplateExportEntries(cfg, wsRoot, realRoot)
	}
	if err != nil {
		return err
	}

	// Always include .env.keys with key names only (zero secret values).
	entries = append(entries, transferArchiveEntry{
		Rel:  transferEnvKeysFile,
		Mode: 0o600,
		Data: renderEnvKeysFile(envKeys),
	})

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Rel < entries[j].Rel
	})

	manifest := transferManifest{
		SchemaVersion: transferManifestVersion,
		Mode:          mode,
		WorkspaceName: wsName,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		EnvKeys:       envKeys,
		Files:         make(map[string]string, len(entries)),
	}
	fileList := make([]string, 0, len(entries))
	for _, ent := range entries {
		if isForbiddenSecretEntry(ent.Rel) {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to archive secret env file %q", ent.Rel))
		}
		manifest.Files[ent.Rel] = sha256HexBytes(ent.Data)
		fileList = append(fileList, ent.Rel)
	}

	manifestBytes, err := marshalIndentedJSON(manifest)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	allEntries := make([]transferArchiveEntry, 0, len(entries)+1)
	allEntries = append(allEntries, transferArchiveEntry{
		Rel:  transferManifestFile,
		Mode: 0o644,
		Data: manifestBytes,
	})
	allEntries = append(allEntries, entries...)

	archiveSize, archiveSHA, err := writeTarGzAtomically(absOutput, allEntries)
	if err != nil {
		return err
	}

	importName := sanitizeArchiveWorkspaceSlug(wsName)
	if envKeys == nil {
		envKeys = []string{}
	}
	payload := map[string]any{
		"mode":                     mode,
		"workspace":                wsRoot,
		"workspace_name":           wsName,
		"output":                   absOutput,
		"size_bytes":               archiveSize,
		"sha256":                   archiveSHA,
		"file_count":               len(fileList),
		"files":                    fileList,
		"env_keys":                 envKeys,
		"sqlite_snapshot_included": sqliteIncluded,
		"next_steps": []string{
			fmt.Sprintf("xtwin import %s --name %s", absOutput, importName),
		},
	}
	if mode == transferModeFull && strings.EqualFold(strings.TrimSpace(cfg.Store.Driver), config.StoreDriverPostgres) {
		payload["store_driver"] = config.StoreDriverPostgres
		payload["store_note"] = "PostgreSQL data is not bundled in local archive; back up with pg_dump separately"
	}
	return response.OK(ctx, payload)
}

func (a *app) runImport(ctx context.Context, archiveArg, rawName, rawDir string, allowTCCSource, force bool) error {
	homeDir, _ := transferUserHomeDir()
	homeDir = strings.TrimSpace(homeDir)

	expandedArchive, err := expandUserPath(archiveArg, homeDir)
	if err != nil {
		return err
	}
	absArchive, err := filepath.Abs(expandedArchive)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}

	parsed, err := readAndVerifyTransferArchive(absArchive)
	if err != nil {
		return err
	}

	explicitName := strings.TrimSpace(rawName)
	if explicitName != "" {
		if err := validateInitWorkspaceName(explicitName); err != nil {
			return err
		}
	}
	effectiveName := deriveImportWorkspaceName(explicitName, parsed.manifest, absArchive)

	targetDir, err := resolveImportTargetDir(rawDir, a.workspaceDir, a.workspaceSource, effectiveName, homeDir)
	if err != nil {
		return err
	}
	absDir, err := filepath.Abs(targetDir)
	if err != nil {
		return errcode.ErrParamInvalid.Wrap(err)
	}

	tccPaths := service.CheckMacOSTCCPathsForOS(transferGOOS, homeDir, absDir)
	if len(tccPaths) > 0 && !allowTCCSource {
		return errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("refusing to import workspace inside macOS TCC-protected path %s (launchd agents fail with EX_NOPERM (126))", absDir)).
			WithHint(fmt.Sprintf("import under ~/.xtwin/%s instead (e.g. 'xtwin import %s --name %s'), or pass --allow-tcc-source if this directory is only a Git SSOT source for 'xtwin workspace publish'", effectiveName, archiveArg, effectiveName))
	}

	if err := validateTargetRoot(absDir); err != nil {
		return err
	}
	cfgFile := filepath.Join(absDir, transferConfigYAML)
	if !force {
		if _, statErr := os.Lstat(cfgFile); statErr == nil {
			return errcode.ErrParamInvalid.
				WithMsg(fmt.Sprintf("workspace already exists at %s", cfgFile)).
				WithHint("pass --force to overwrite, choose another --name, or specify --dir")
		}
	}

	// If the archive carries a SQLite database snapshot, validate it before touching targetDir.
	var stagedDBPath string
	if dbEntry, hasDB := parsed.entries[transferSQLiteRelPath]; hasDB {
		tmpDir, mkErr := os.MkdirTemp("", "xtwin-import-db-*")
		if mkErr != nil {
			return errcode.ErrInternal.Wrap(mkErr)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		stagedDBPath = filepath.Join(tmpDir, transferSQLiteFilename)
		if wErr := os.WriteFile(stagedDBPath, dbEntry.Data, 0o600); wErr != nil {
			return errcode.ErrInternal.Wrap(wErr)
		}
		if vErr := store.ValidateSQLiteBackupFile(ctx, stagedDBPath); vErr != nil {
			return vErr
		}
	}

	// Prepare base workspace directory structure.
	if err := os.MkdirAll(absDir, 0o750); err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	for _, d := range []string{
		filepath.Join(absDir, "data"),
		filepath.Join(absDir, "logs"),
		filepath.Join(absDir, dirPlugins),
	} {
		if err := ensureRealDirTree(absDir, d); err != nil {
			return err
		}
	}

	importedFiles := make([]string, 0, len(parsed.order))
	sqliteRestored := false
	for _, rel := range parsed.order {
		if rel == transferManifestFile {
			continue
		}
		ent := parsed.entries[rel]
		if rel == transferSQLiteRelPath && stagedDBPath != "" {
			if _, rErr := store.RestoreSQLiteDatabaseFile(ctx, filepath.Join(absDir, "data"), stagedDBPath); rErr != nil {
				return rErr
			}
			sqliteRestored = true
			importedFiles = append(importedFiles, rel)
			continue
		}

		data := ent.Data
		if rel == transferConfigYAML && explicitName != "" {
			if rewritten, rwErr := rewriteConfigWorkspaceName(data, explicitName); rwErr == nil {
				data = rewritten
			}
		}

		dstPath := filepath.Join(absDir, filepath.FromSlash(rel))
		if err := verifyDestConfined(absDir, dstPath); err != nil {
			return err
		}
		if err := ensureRealDirTree(absDir, filepath.Dir(dstPath)); err != nil {
			return err
		}
		if err := writeImportedRegularFile(dstPath, data, normalizeImportFileMode(rel, ent.Mode)); err != nil {
			return err
		}
		importedFiles = append(importedFiles, rel)
	}

	envKeys := collectImportedEnvKeys(parsed)
	envPath := filepath.Join(absDir, transferDotEnvFile)
	envPreserved, missingKeys, err := materializeImportedDotEnv(envPath, envKeys)
	if err != nil {
		return err
	}

	defaultSet := false
	if shouldPersistDefaultWorkspace(absDir, homeDir) {
		if written, defErr := discovery.SetDefaultWorkspaceIfUnset(homeDir, absDir); defErr == nil && written {
			defaultSet = true
		}
	}

	nextSteps := make([]string, 0, 2)
	if len(missingKeys) > 0 {
		nextSteps = append(nextSteps, fmt.Sprintf("Populate %d secret(s) in %s: %s", len(missingKeys), envPath, strings.Join(missingKeys, ", ")))
	}
	nextSteps = append(nextSteps, fmt.Sprintf("xtwin doctor --workspace %s", absDir))

	mode := "custom"
	if parsed.manifest != nil && strings.TrimSpace(parsed.manifest.Mode) != "" {
		mode = parsed.manifest.Mode
	}
	payload := map[string]any{
		"workspace":             absDir,
		"workspace_name":        effectiveName,
		"mode":                  mode,
		"archive":               absArchive,
		"file_count":            len(importedFiles),
		"files":                 importedFiles,
		"sqlite_restored":       sqliteRestored,
		"env_file":              envPath,
		"env_preserved":         envPreserved,
		"missing_env_keys":      missingKeys,
		"default_workspace_set": defaultSet,
		"next_steps":            nextSteps,
	}
	if len(tccPaths) > 0 {
		payload["tcc_protected_paths"] = tccPaths
		payload["tcc_warning"] = "workspace imported inside a macOS TCC-protected directory as SSOT source; publish to ~/.xtwin/<name> via 'xtwin workspace publish' before running 'xtwin service install'"
	}
	return response.OK(ctx, payload)
}

func resolveExportOutputPath(rawOutput, wsName, mode string) (string, error) {
	homeDir, _ := transferUserHomeDir()
	homeDir = strings.TrimSpace(homeDir)

	trimmed := strings.TrimSpace(rawOutput)
	if trimmed == "" {
		slug := sanitizeArchiveWorkspaceSlug(wsName)
		ts := time.Now().UTC().Format("20060102-150405")
		trimmed = fmt.Sprintf("%s-%s-%s.tar.gz", slug, mode, ts)
	}
	expanded, err := expandUserPath(trimmed, homeDir)
	if err != nil {
		return "", err
	}
	absOut, err := filepath.Abs(expanded)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	if fi, lErr := os.Lstat(absOut); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
			return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("export --output %s must be a regular file path, not a directory or symlink", absOut))
		}
	}
	return absOut, nil
}

func sanitizeArchiveWorkspaceSlug(wsName string) string {
	slug := strings.ToLower(strings.TrimSpace(wsName))
	slug = reUnsafeFilenameChar.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-.")
	if slug == "" {
		return "xtwin-workspace"
	}
	return slug
}

func extractWorkspaceEnvKeys(wsRoot, realRoot string) ([]string, error) {
	seen := make(map[string]struct{})
	for _, name := range []string{transferDotEnvFile, transferDotEnvLocalFile} {
		p := filepath.Join(wsRoot, name)
		fi, err := os.Lstat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, errcode.ErrInternal.Wrap(err)
		}
		targetPath, err := ensureExportPathConfined(realRoot, p, fi)
		if err != nil {
			return nil, err
		}
		if fi.IsDir() {
			continue
		}
		keys, err := parseEnvFileKeysOnly(targetPath)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			seen[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

func parseEnvFileKeysOnly(path string) ([]string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- workspace-confined .env file, values discarded immediately
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return parseEnvKeysFromBytes(raw), nil
}

func parseEnvKeysFromBytes(raw []byte) []string {
	seen := make(map[string]struct{})
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "export ") || strings.HasPrefix(trimmed, "export\t") {
			trimmed = strings.TrimSpace(trimmed[len("export"):])
		}
		key, _, hasEq := strings.Cut(trimmed, "=")
		if !hasEq {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" || !reEnvKeyName.MatchString(key) {
			continue
		}
		seen[key] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func renderEnvKeysFile(keys []string) []byte {
	var b strings.Builder
	b.WriteString("# XTwin required environment variable keys (secret values intentionally omitted)\n")
	b.WriteString("# Populate values in .env (chmod 0600) after importing this workspace.\n")
	for _, k := range keys {
		b.WriteString(k)
		b.WriteString("=\n")
	}
	return []byte(b.String())
}

func collectFullExportEntries(ctx context.Context, cfg *config.Config, wsRoot, realRoot string) ([]transferArchiveEntry, bool, error) {
	seen := make(map[string]struct{})
	var entries []transferArchiveEntry

	addFile := func(srcPath, relOverride string, forcedMode os.FileMode) error {
		ent, ok, err := readConfinedExportFile(wsRoot, realRoot, srcPath, relOverride, forcedMode)
		if err != nil || !ok {
			return err
		}
		if _, dup := seen[ent.Rel]; dup {
			return nil
		}
		seen[ent.Rel] = struct{}{}
		entries = append(entries, ent)
		return nil
	}

	// 1. config.yaml (raw, unexpanded) + included files + optional config.local.yaml.
	if strings.TrimSpace(cfg.ConfigPath) != "" {
		if err := addFile(cfg.ConfigPath, transferConfigYAML, 0o600); err != nil {
			return nil, false, err
		}
	}
	for _, incPath := range cfg.IncludedFiles {
		if strings.TrimSpace(incPath) == "" {
			continue
		}
		if err := addFile(incPath, "", 0o600); err != nil {
			return nil, false, err
		}
	}
	for _, localCfg := range []string{transferConfigLocalYAML, transferConfigLocalYML} {
		p := filepath.Join(wsRoot, localCfg)
		if _, err := os.Lstat(p); err == nil {
			if err := addFile(p, localCfg, 0o600); err != nil {
				return nil, false, err
			}
		}
	}

	// 2. agents/ and plugins/ recursively with symlink containment.
	walkRoots := []string{filepath.Join(wsRoot, dirAgents)}
	pluginsDir := strings.TrimSpace(cfg.Workspace.PluginsDir)
	if pluginsDir == "" {
		pluginsDir = filepath.Join(wsRoot, dirPlugins)
	}
	walkRoots = append(walkRoots, pluginsDir)

	for _, dir := range walkRoots {
		if err := walkConfinedExportDir(wsRoot, realRoot, dir, func(p string, _ fs.DirEntry) error {
			return addFile(p, "", 0)
		}); err != nil {
			return nil, false, err
		}
	}

	// 3. Online consistent SQLite snapshot (VACUUM INTO temp file) when SQLite DB exists.
	sqliteIncluded := false
	if !strings.EqualFold(strings.TrimSpace(cfg.Store.Driver), config.StoreDriverPostgres) {
		dbPath := filepath.Join(cfg.Workspace.DataDir, transferSQLiteFilename)
		if fi, lErr := os.Lstat(dbPath); lErr == nil {
			if _, cErr := ensureExportPathConfined(realRoot, dbPath, fi); cErr != nil {
				return nil, false, cErr
			}
			snapBytes, sErr := snapshotSQLiteOnline(ctx, cfg)
			if sErr != nil {
				return nil, false, sErr
			}
			entries = append(entries, transferArchiveEntry{
				Rel:  transferSQLiteRelPath,
				Mode: 0o600,
				Data: snapBytes,
			})
			seen[transferSQLiteRelPath] = struct{}{}
			sqliteIncluded = true
		} else if !errors.Is(lErr, os.ErrNotExist) {
			return nil, false, errcode.ErrInternal.Wrap(lErr)
		}
	}

	return entries, sqliteIncluded, nil
}

func collectTemplateExportEntries(cfg *config.Config, wsRoot, realRoot string) ([]transferArchiveEntry, error) {
	seen := make(map[string]struct{})
	var entries []transferArchiveEntry

	addEntry := func(ent transferArchiveEntry) {
		if _, dup := seen[ent.Rel]; dup {
			return
		}
		seen[ent.Rel] = struct{}{}
		entries = append(entries, ent)
	}

	// 1. Sanitized config.yaml (strictly excluding config.local.yaml, data/, logs/, runtime state).
	if strings.TrimSpace(cfg.ConfigPath) != "" {
		ent, ok, err := readConfinedExportFile(wsRoot, realRoot, cfg.ConfigPath, transferConfigYAML, 0o600)
		if err != nil {
			return nil, err
		}
		if ok {
			ent.Data = sanitizeTemplateConfigYAML(ent.Data)
			addEntry(ent)
		}
	}
	for _, incPath := range cfg.IncludedFiles {
		if strings.TrimSpace(incPath) == "" {
			continue
		}
		ent, ok, err := readConfinedExportFile(wsRoot, realRoot, incPath, "", 0o600)
		if err != nil {
			return nil, err
		}
		if ok {
			ent.Data = sanitizeTemplateConfigYAML(ent.Data)
			addEntry(ent)
		}
	}

	// 2. agents/*/SOUL.md and agents/*/MEMORY.md only.
	agentsRoot := filepath.Join(wsRoot, dirAgents)
	if err := walkConfinedExportDir(wsRoot, realRoot, agentsRoot, func(p string, d fs.DirEntry) error {
		rel, rErr := filepath.Rel(agentsRoot, p)
		if rErr != nil {
			return errcode.ErrInternal.Wrap(rErr)
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 2 {
			return nil
		}
		base := d.Name()
		if base != fileSoulMD && base != transferFileMemoryMD {
			return nil
		}
		ent, ok, err := readConfinedExportFile(wsRoot, realRoot, p, "", 0o644)
		if err != nil || !ok {
			return err
		}
		addEntry(ent)
		return nil
	}); err != nil {
		return nil, err
	}

	// 3. L1 plugins/*/plugin.yaml + SOUL.md / SKILL.md only.
	pluginsRoot := strings.TrimSpace(cfg.Workspace.PluginsDir)
	if pluginsRoot == "" {
		pluginsRoot = filepath.Join(wsRoot, dirPlugins)
	}
	if err := collectTemplateL1Plugins(wsRoot, realRoot, pluginsRoot, addEntry); err != nil {
		return nil, err
	}

	return entries, nil
}

func collectTemplateL1Plugins(wsRoot, realRoot, pluginsRoot string, addEntry func(transferArchiveEntry)) error {
	info, err := os.Lstat(pluginsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if _, err := ensureExportPathConfined(realRoot, pluginsRoot, info); err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}

	dirEntries, err := os.ReadDir(pluginsRoot)
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	for _, de := range dirEntries {
		plugDir := filepath.Join(pluginsRoot, de.Name())
		fi, lErr := os.Lstat(plugDir)
		if lErr != nil {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if _, cErr := ensureExportPathConfined(realRoot, plugDir, fi); cErr != nil {
			return cErr
		}
		if !fi.IsDir() {
			continue
		}
		manifestPath := filepath.Join(plugDir, filePluginYAML)
		mFI, mErr := os.Lstat(manifestPath)
		if mErr != nil {
			if errors.Is(mErr, os.ErrNotExist) {
				continue
			}
			return errcode.ErrInternal.Wrap(mErr)
		}
		if _, cErr := ensureExportPathConfined(realRoot, manifestPath, mFI); cErr != nil {
			return cErr
		}
		mEnt, ok, rErr := readConfinedExportFile(wsRoot, realRoot, manifestPath, "", 0o644)
		if rErr != nil {
			return rErr
		}
		if !ok {
			continue
		}
		var pm sdk.PluginManifest
		if uErr := yaml.Unmarshal(mEnt.Data, &pm); uErr != nil {
			continue
		}
		if !isL1DeclarativePlugin(pm) {
			continue
		}
		addEntry(mEnt)

		candFiles := []string{fileSoulMD, fileSkillMD}
		if sf := strings.TrimSpace(pm.SoulFile); sf != "" {
			candFiles = append(candFiles, sf)
		}
		for _, sk := range pm.SkillFiles {
			if s := strings.TrimSpace(sk); s != "" {
				candFiles = append(candFiles, s)
			}
		}
		for _, relFile := range candFiles {
			if filepath.IsAbs(relFile) || strings.Contains(filepath.ToSlash(relFile), transferParentDirSeg) {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("plugin %q references unsafe path %q", pm.Name, relFile))
			}
			full := filepath.Join(plugDir, filepath.FromSlash(relFile))
			cFI, statErr := os.Lstat(full)
			if statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					continue
				}
				return errcode.ErrInternal.Wrap(statErr)
			}
			if _, cErr := ensureExportPathConfined(realRoot, full, cFI); cErr != nil {
				return cErr
			}
			ent, ok, err := readConfinedExportFile(wsRoot, realRoot, full, "", 0o644)
			if err != nil {
				return err
			}
			if ok {
				addEntry(ent)
			}
		}
	}
	return nil
}

func isL1DeclarativePlugin(pm sdk.PluginManifest) bool {
	if pm.Transport == sdk.TransportDeclarative || pm.Kind == sdk.PluginKindPack {
		return true
	}
	return pm.Transport == "" && pm.Kind == ""
}

func sanitizeTemplateConfigYAML(raw []byte) []byte {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return []byte(logger.RedactSecrets(string(raw)))
	}
	sanitizeYAMLNode(&doc, "")
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return []byte(logger.RedactSecrets(string(raw)))
	}
	_ = enc.Close()
	return buf.Bytes()
}

func sanitizeYAMLNode(node *yaml.Node, parentKey string) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, c := range node.Content {
			sanitizeYAMLNode(c, parentKey)
		}
	case yaml.SequenceNode:
		for _, c := range node.Content {
			sanitizeYAMLNode(c, parentKey)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			kNode := node.Content[i]
			vNode := node.Content[i+1]
			key := strings.ToLower(strings.TrimSpace(kNode.Value))

			if parentKey == "gate" && key == "owner_ids" {
				vNode.Kind = yaml.SequenceNode
				vNode.Tag = "!!seq"
				vNode.Value = ""
				vNode.Content = nil
				continue
			}
			if parentKey == "gate" && key == "owner_dm_thread_id" && vNode.Kind == yaml.ScalarNode {
				vNode.Value = ""
				continue
			}
			if !strings.HasSuffix(key, "_env") {
				if _, isSecret := templateSecretValueKeys[key]; isSecret && vNode.Kind == yaml.ScalarNode {
					trimmed := strings.TrimSpace(vNode.Value)
					if trimmed != "" && !reYAMLEnvRef.MatchString(trimmed) {
						vNode.Value = ""
					}
					continue
				}
			}
			sanitizeYAMLNode(vNode, key)
		}
	case yaml.ScalarNode:
		if (node.Tag == "!!str" || node.Tag == "") && node.Value != "" && !reYAMLEnvRef.MatchString(strings.TrimSpace(node.Value)) {
			redacted := logger.RedactSecrets(node.Value)
			if redacted != node.Value {
				node.Value = redacted
			}
		}
	}
}

func walkConfinedExportDir(wsRoot, realRoot, dir string, fn func(path string, d fs.DirEntry) error) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if _, err := ensureExportPathConfined(realRoot, dir, info); err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}

	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			fi, lErr := os.Lstat(p)
			if lErr != nil {
				return errcode.ErrInternal.Wrap(lErr)
			}
			target, cErr := ensureExportPathConfined(realRoot, p, fi)
			if cErr != nil {
				return cErr
			}
			targetInfo, sErr := os.Stat(target)
			if sErr != nil {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("broken symlink in workspace: %s", p))
			}
			if targetInfo.IsDir() {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("symlinked directory disallowed during export: %s", p))
			}
			if isForbiddenSecretFilename(filepath.Base(target)) {
				return nil
			}
			return fn(p, d)
		}
		if d.IsDir() {
			if isTransferSkippedDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if name == ".DS_Store" || isForbiddenSecretFilename(name) {
			return nil
		}
		rel, rErr := filepath.Rel(wsRoot, p)
		if rErr != nil || rel == transferParentDirSeg || strings.HasPrefix(rel, transferParentDirSeg+string(filepath.Separator)) {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("path %s escapes workspace root", p))
		}
		return fn(p, d)
	})
}

func readConfinedExportFile(wsRoot, realRoot, srcPath, relOverride string, forcedMode os.FileMode) (transferArchiveEntry, bool, error) {
	absPath, err := filepath.Abs(srcPath)
	if err != nil {
		return transferArchiveEntry{}, false, errcode.ErrInternal.Wrap(err)
	}
	fi, err := os.Lstat(absPath)
	if err != nil {
		return transferArchiveEntry{}, false, errcode.ErrInternal.Wrap(err)
	}
	targetPath, err := ensureExportPathConfined(realRoot, absPath, fi)
	if err != nil {
		return transferArchiveEntry{}, false, err
	}
	targetInfo, err := os.Stat(targetPath)
	if err != nil {
		return transferArchiveEntry{}, false, errcode.ErrInternal.Wrap(err)
	}
	if !targetInfo.Mode().IsRegular() {
		return transferArchiveEntry{}, false, nil
	}
	if isForbiddenSecretFilename(filepath.Base(absPath)) || isForbiddenSecretFilename(filepath.Base(targetPath)) {
		return transferArchiveEntry{}, false, nil
	}

	relSlash := relOverride
	if relSlash == "" {
		rel, rErr := filepath.Rel(wsRoot, absPath)
		if rErr != nil {
			return transferArchiveEntry{}, false, errcode.ErrInternal.Wrap(rErr)
		}
		if rel == transferParentDirSeg || strings.HasPrefix(rel, transferParentDirSeg+string(filepath.Separator)) {
			return transferArchiveEntry{}, false, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("file %s escapes workspace root", absPath))
		}
		relSlash = filepath.ToSlash(rel)
	}
	if isForbiddenSecretEntry(relSlash) {
		return transferArchiveEntry{}, false, nil
	}

	data, err := os.ReadFile(targetPath) // #nosec G304 -- workspace-confined regular file verified against realRoot
	if err != nil {
		return transferArchiveEntry{}, false, errcode.ErrInternal.Wrap(err)
	}
	mode := forcedMode
	if mode == 0 {
		if targetInfo.Mode().Perm()&0o111 != 0 || strings.HasSuffix(strings.ToLower(relSlash), ".sh") {
			mode = 0o755
		} else {
			mode = 0o644
		}
	}
	return transferArchiveEntry{
		Rel:  relSlash,
		Mode: mode,
		Data: data,
	}, true, nil
}

func ensureExportPathConfined(realRoot, candidate string, fi os.FileInfo) (string, error) {
	if fi.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to export broken or unresolvable symlink %s", candidate))
		}
		realTarget := filepath.Clean(resolved)
		if !isPathWithinRoot(realRoot, realTarget) {
			return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to export symlink %s escaping workspace root", candidate))
		}
		return realTarget, nil
	}
	realCandidate := resolveRealPathWithFallback(candidate)
	if !isPathWithinRoot(realRoot, realCandidate) {
		return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to export path %s escaping workspace root", candidate))
	}
	return realCandidate, nil
}

func isPathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != transferParentDirSeg && !strings.HasPrefix(rel, transferParentDirSeg+string(filepath.Separator)))
}

func resolveRealPathWithFallback(rawPath string) string {
	abs, err := filepath.Abs(rawPath)
	if err != nil {
		abs = filepath.Clean(rawPath)
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		return filepath.Clean(resolved)
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func isForbiddenSecretFilename(name string) bool {
	base := strings.ToLower(strings.TrimSpace(name))
	if base == transferDotEnvFile || base == transferDotEnvLocalFile {
		return true
	}
	if strings.HasPrefix(base, ".env.") && base != transferEnvKeysFile && base != ".env.example" {
		return true
	}
	return false
}

//nolint:goconst // matches skipped runtime/VCS directories in workspace_publish.go
func isTransferSkippedDir(name string) bool {
	switch name {
	case ".git", "__pycache__", "node_modules", ".plugin-snapshots":
		return true
	default:
		return false
	}
}

func isForbiddenSecretEntry(rel string) bool {
	clean := path.Clean(strings.TrimSpace(rel))
	return isForbiddenSecretFilename(path.Base(clean))
}

func snapshotSQLiteOnline(ctx context.Context, cfg *config.Config) ([]byte, error) {
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	tmpDir, err := os.MkdirTemp("", "xtwin-export-sqlite-*")
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	res, err := st.Backup(ctx, tmpDir, 1)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(res.BackupPath) // #nosec G304 -- temp VACUUM INTO backup created by store.Backup
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	return data, nil
}

func writeTarGzAtomically(absOutput string, entries []transferArchiveEntry) (int64, string, error) {
	outDir := filepath.Dir(absOutput)
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return 0, "", errcode.ErrInternal.Wrap(err)
	}

	tmp, err := os.CreateTemp(outDir, ".xtwin-export-*.tar.gz.tmp")
	if err != nil {
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if chmodErr := tmp.Chmod(0o600); chmodErr != nil {
		_ = tmp.Close()
		return 0, "", errcode.ErrInternal.Wrap(chmodErr)
	}

	hasher := sha256.New()
	mw := io.MultiWriter(tmp, hasher)
	gzw := gzip.NewWriter(mw)
	tw := tar.NewWriter(gzw)

	now := time.Now().UTC()
	for _, ent := range entries {
		hdr := &tar.Header{
			Name:    ent.Rel,
			Mode:    int64(ent.Mode.Perm()),
			Size:    int64(len(ent.Data)),
			ModTime: now,
		}
		if wErr := tw.WriteHeader(hdr); wErr != nil {
			_ = tw.Close()
			_ = gzw.Close()
			_ = tmp.Close()
			return 0, "", errcode.ErrInternal.Wrap(wErr)
		}
		if len(ent.Data) > 0 {
			if _, wErr := tw.Write(ent.Data); wErr != nil {
				_ = tw.Close()
				_ = gzw.Close()
				_ = tmp.Close()
				return 0, "", errcode.ErrInternal.Wrap(wErr)
			}
		}
	}

	if err := tw.Close(); err != nil {
		_ = gzw.Close()
		_ = tmp.Close()
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	if err := gzw.Close(); err != nil {
		_ = tmp.Close()
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	fi, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	if err := os.Rename(tmpPath, absOutput); err != nil {
		return 0, "", errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return fi.Size(), hex.EncodeToString(hasher.Sum(nil)), nil
}

type parsedTransferArchive struct {
	manifest *transferManifest
	entries  map[string]transferArchiveEntry
	order    []string
}

func readAndVerifyTransferArchive(absArchive string) (*parsedTransferArchive, error) {
	return readAndVerifyTransferArchiveWithLimits(absArchive, transferMaxFiles, transferMaxFileBytes, transferMaxTotalBytes)
}

func readAndVerifyTransferArchiveWithLimits(absArchive string, maxFiles int, maxFileBytes, maxTotalBytes int64) (*parsedTransferArchive, error) {
	info, err := os.Stat(absArchive)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("archive file %q does not exist", absArchive))
		}
		return nil, errcode.ErrInternal.Wrap(err)
	}
	if !info.Mode().IsRegular() {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("archive path %q must be a regular file", absArchive))
	}

	f, err := os.Open(absArchive) // #nosec G304 -- user-supplied archive path validated as regular file
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	defer func() { _ = f.Close() }()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg("invalid gzip archive").Wrap(err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	parsed := &parsedTransferArchive{
		entries: make(map[string]transferArchiveEntry),
	}
	var (
		fileCount  int
		totalBytes int64
	)

	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nil, errcode.ErrParamInvalid.WithMsg("invalid tar archive stream").Wrap(nextErr)
		}

		// Strictly reject symlinks, hardlinks, device nodes, FIFOs, and unknown types.
		switch hdr.Typeflag {
		case tar.TypeReg:
		case tar.TypeDir:
			if _, vErr := validateArchiveEntryPath(hdr.Name); vErr != nil {
				return nil, vErr
			}
			continue
		case tar.TypeSymlink, tar.TypeLink:
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive containing symlink or hardlink entry %q", hdr.Name))
		default:
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive containing unsupported entry type %q for %q", string(hdr.Typeflag), hdr.Name))
		}

		cleanRel, vErr := validateArchiveEntryPath(hdr.Name)
		if vErr != nil {
			return nil, vErr
		}
		if isForbiddenSecretEntry(cleanRel) {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive containing raw secret file %q", cleanRel))
		}
		if _, dup := parsed.entries[cleanRel]; dup {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive containing duplicate entry %q", cleanRel))
		}

		fileCount++
		if fileCount > maxFiles {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("archive exceeds maximum entry limit (%d files)", maxFiles))
		}
		if hdr.Size < 0 || hdr.Size > maxFileBytes {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("archive entry %q exceeds maximum file size limit (%d bytes)", cleanRel, maxFileBytes))
		}

		data, rErr := io.ReadAll(io.LimitReader(tr, maxFileBytes+1))
		if rErr != nil {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading archive entry %q", cleanRel)).Wrap(rErr)
		}
		if int64(len(data)) > maxFileBytes {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("archive entry %q exceeds decompressed size limit (%d bytes)", cleanRel, maxFileBytes))
		}
		totalBytes += int64(len(data))
		if totalBytes > maxTotalBytes {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("archive exceeds total decompressed size limit (%d bytes)", maxTotalBytes))
		}

		parsed.entries[cleanRel] = transferArchiveEntry{
			Rel:  cleanRel,
			Mode: os.FileMode(hdr.Mode).Perm(),
			Data: data,
		}
		parsed.order = append(parsed.order, cleanRel)
	}

	if len(parsed.entries) == 0 {
		return nil, errcode.ErrParamInvalid.WithMsg("archive contains no files")
	}

	if mEnt, hasManifest := parsed.entries[transferManifestFile]; hasManifest {
		var m transferManifest
		if err := json.Unmarshal(mEnt.Data, &m); err != nil {
			return nil, errcode.ErrParamInvalid.WithMsg("invalid manifest.json in archive").Wrap(err)
		}
		if err := verifyManifestChecksums(&m, parsed.entries); err != nil {
			return nil, err
		}
		parsed.manifest = &m
	}

	sort.Strings(parsed.order)
	return parsed, nil
}

func validateArchiveEntryPath(rawName string) (string, error) {
	if rawName == "" || strings.ContainsRune(rawName, '\x00') {
		return "", errcode.ErrSecurityHighRisk.WithMsg("refusing archive entry with empty or NUL path")
	}
	if strings.Contains(rawName, `\`) {
		return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive entry with backslash path %q", rawName))
	}
	trimmed := strings.TrimSuffix(rawName, "/")
	if strings.HasPrefix(trimmed, "/") || filepath.IsAbs(trimmed) {
		return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive entry with absolute path %q", rawName))
	}
	if len(trimmed) >= 2 && trimmed[1] == ':' {
		return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive entry with drive-prefixed path %q", rawName))
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == transferParentDirSeg {
			return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive entry with path traversal %q", rawName))
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == "" || clean == transferParentDirSeg || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing archive entry with unsafe normalized path %q", rawName))
	}
	return clean, nil
}

func verifyManifestChecksums(m *transferManifest, entries map[string]transferArchiveEntry) error {
	for rel, wantHash := range m.Files {
		cleanRel, err := validateArchiveEntryPath(rel)
		if err != nil {
			return err
		}
		ent, ok := entries[cleanRel]
		if !ok {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("manifest file %q is missing from archive", cleanRel))
		}
		gotHash := sha256HexBytes(ent.Data)
		if !strings.EqualFold(strings.TrimSpace(wantHash), gotHash) {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("checksum mismatch for %q (expected %s, got %s)", cleanRel, wantHash, gotHash))
		}
	}
	if len(m.Files) > 0 {
		for rel := range entries {
			if rel == transferManifestFile {
				continue
			}
			if _, listed := m.Files[rel]; !listed {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("archive entry %q is not listed in manifest.json", rel))
			}
		}
	}
	return nil
}

func deriveImportWorkspaceName(explicitName string, m *transferManifest, absArchive string) string {
	if explicitName != "" {
		return explicitName
	}
	if m != nil {
		cand := sanitizeArchiveWorkspaceSlug(m.WorkspaceName)
		if cand != "" && validateInitWorkspaceName(cand) == nil {
			return cand
		}
	}
	base := filepath.Base(absArchive)
	base = strings.TrimSuffix(base, ".tar.gz")
	base = strings.TrimSuffix(base, ".tgz")
	cand := sanitizeArchiveWorkspaceSlug(base)
	if cand != "" && validateInitWorkspaceName(cand) == nil {
		return cand
	}
	return "imported"
}

func resolveImportTargetDir(rawDir, rawWorkspace, workspaceSource, effectiveName, homeDir string) (string, error) {
	targetDir := strings.TrimSpace(rawDir)
	if targetDir == "" && workspaceSource == workspaceSourceFlag {
		targetDir = strings.TrimSpace(rawWorkspace)
	}
	if targetDir != "" {
		return expandUserPath(targetDir, homeDir)
	}
	if homeDir != "" {
		return filepath.Join(homeDir, ".xtwin", effectiveName), nil
	}
	return filepath.Join(".", effectiveName), nil
}

func verifyDestConfined(absRoot, dstPath string) error {
	rel, err := filepath.Rel(absRoot, dstPath)
	if err != nil || rel == "." || rel == transferParentDirSeg || strings.HasPrefix(rel, transferParentDirSeg+string(filepath.Separator)) {
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("destination path %s escapes target workspace %s", dstPath, absRoot))
	}
	return nil
}

func normalizeImportFileMode(rel string, archiveMode os.FileMode) os.FileMode {
	if rel == transferConfigYAML || rel == transferConfigLocalYAML || rel == transferConfigLocalYML || rel == transferEnvKeysFile {
		return 0o600
	}
	if archiveMode&0o111 != 0 || strings.HasSuffix(strings.ToLower(rel), ".sh") {
		return 0o755
	}
	return 0o644
}

func writeImportedRegularFile(dstPath string, data []byte, mode os.FileMode) error {
	if fi, err := os.Lstat(dstPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to overwrite symlink or directory at %s", dstPath))
		}
	}
	tmpPath, err := stageTempFileFsync(filepath.Dir(dstPath), data, mode)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return errcode.ErrInternal.Wrap(err)
	}
	return nil
}

func rewriteConfigWorkspaceName(raw []byte, newName string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return raw, err
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return raw, nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "workspace" {
			continue
		}
		wsNode := root.Content[i+1]
		if wsNode.Kind != yaml.MappingNode {
			break
		}
		updated := false
		for j := 0; j+1 < len(wsNode.Content); j += 2 {
			if wsNode.Content[j].Value == "name" {
				wsNode.Content[j+1].Value = newName
				updated = true
				break
			}
		}
		if !updated {
			wsNode.Content = append(wsNode.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: newName},
			)
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&doc); err != nil {
			return raw, err
		}
		_ = enc.Close()
		return buf.Bytes(), nil
	}
	return raw, nil
}

func collectImportedEnvKeys(parsed *parsedTransferArchive) []string {
	seen := make(map[string]struct{})
	if ent, ok := parsed.entries[transferEnvKeysFile]; ok {
		for _, k := range parseEnvKeysFromBytes(ent.Data) {
			seen[k] = struct{}{}
		}
	}
	if parsed.manifest != nil {
		for _, k := range parsed.manifest.EnvKeys {
			k = strings.TrimSpace(k)
			if k != "" && reEnvKeyName.MatchString(k) {
				seen[k] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func materializeImportedDotEnv(envPath string, requiredKeys []string) (preserved bool, missingKeys []string, err error) {
	missingKeys = make([]string, 0, len(requiredKeys))
	if fi, statErr := os.Lstat(envPath); statErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() {
			return false, nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("existing %s must be a regular non-symlink file", envPath))
		}
		existing, readErr := readExistingDotEnvMap(envPath)
		if readErr != nil {
			return false, nil, readErr
		}
		for _, k := range requiredKeys {
			if strings.TrimSpace(existing[k]) == "" {
				missingKeys = append(missingKeys, k)
			}
		}
		return true, missingKeys, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, nil, errcode.ErrInternal.Wrap(statErr)
	}

	var b strings.Builder
	b.WriteString("# XTwin workspace secrets (generated by xtwin import; chmod 0600; never commit to git)\n")
	for _, k := range requiredKeys {
		b.WriteString(k)
		b.WriteString("=\n")
		missingKeys = append(missingKeys, k)
	}
	if wErr := writeImportedRegularFile(envPath, []byte(b.String()), 0o600); wErr != nil {
		return false, nil, wErr
	}
	return false, missingKeys, nil
}

func readExistingDotEnvMap(envPath string) (map[string]string, error) {
	raw, err := os.ReadFile(envPath) // #nosec G304 -- Lstat-verified workspace .env file
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	vals := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "export ") || strings.HasPrefix(trimmed, "export\t") {
			trimmed = strings.TrimSpace(trimmed[len("export"):])
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			vals[k] = v
		}
	}
	return vals, nil
}
