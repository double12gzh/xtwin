package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/service"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultWorkspacePromptBudget = 22000
	releaseManifestFilename      = ".xtwin-release-manifest.json"
	dirReferences                = "references"
	dirFragments                 = "fragments"
	dirAgents                    = "agents"
	dirPlugins                   = "plugins"
	filePluginYAML               = "plugin.yaml"
	fileSoulMD                   = "SOUL.md"
	fileSkillMD                  = "SKILL.md"
	ruleFragmentExpansion        = "fragment_expansion"
	rulePromptBudget             = "prompt_budget"
	ruleUnexpandedPlaceholder    = "unexpanded_placeholder"
	ruleConflictingPatchPhrase   = "conflicting_patch_phrase"
	ruleReadOnlyWriteCommand     = "readonly_write_command"
	ruleBrokenReferencePath      = "broken_reference_path"
	rulePIIPersonalPath          = "pii_personal_path"
	ruleSymlinkDisallowed        = "symlink_disallowed"
)

var (
	reUnexpandedPlaceholder = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	reMountedReference      = regexp.MustCompile(`references/([A-Za-z0-9_./-]+\.md)`)
	rePersonalHomePath      = regexp.MustCompile(`/(?:Users|home)/([A-Za-z0-9_][A-Za-z0-9_.-]*)`)

	bannedConflictingPatchPhrases = []string{
		"覆盖下文冲突",
		"最高优先级，覆盖",
		"override conflicting instructions below",
		"ignore conflicting instructions below",
	}

	readOnlyForbiddenCommands = []string{
		"git push",
		"git commit",
		"git merge",
		"git rebase",
		"git cherry-pick",
		"gh pr create",
		"gh pr merge",
		"glab mr create",
		"glab mr merge",
		"xtwin forge pr create",
		"dws chat +messages-send",
		"flow_orchestrator.py",
		"release_scheduler.py",
		"dingtalk_notify.py",
	}
)

// WorkspaceViolation describes one deterministic validation failure from `xtwin workspace verify`.
type WorkspaceViolation struct {
	Rule   string `json:"rule"`
	Agent  string `json:"agent,omitempty"`
	Plugin string `json:"plugin,omitempty"`
	File   string `json:"file,omitempty"`
	Detail string `json:"detail"`
}

// AgentVerifySummary records prompt size and role verification metadata for one agent.
type AgentVerifySummary struct {
	Agent      string   `json:"agent"`
	Chars      int      `json:"chars"`
	Budget     int      `json:"budget"`
	ReadOnly   bool     `json:"read_only"`
	References []string `json:"references,omitempty"`
	OK         bool     `json:"ok"`
}

// WorkspaceVerifyReport summarizes all offline contract checks for a workspace.
type WorkspaceVerifyReport struct {
	OK             bool                 `json:"ok"`
	Workspace      string               `json:"workspace"`
	WorkspaceRoot  string               `json:"workspace_root"`
	MaxPromptChars int                  `json:"max_prompt_chars"`
	AgentCount     int                  `json:"agent_count"`
	PluginCount    int                  `json:"plugin_count"`
	Agents         []AgentVerifySummary `json:"agents"`
	ViolationCount int                  `json:"violation_count"`
	Violations     []WorkspaceViolation `json:"violations,omitempty"`
}

type localDeclarativePack struct {
	Manifest   sdk.PluginManifest
	BaseDir    string
	AgentName  string
	AttachTo   []string
	SoulText   string
	SkillTexts []string
	SkillFiles []string
}

type snapshotFileEntry struct {
	SrcAbs string
	Rel    string
	Mode   os.FileMode
	Data   []byte
	SHA256 string
	SrcFI  os.FileInfo
}

type releaseManifest struct {
	WorkspaceName string            `json:"workspace_name"`
	PublishedAt   string            `json:"published_at"`
	Files         map[string]string `json:"files"`
}

func (a *app) newWorkspaceCmd() *cobra.Command {
	wsCmd := &cobra.Command{
		Use:   "workspace",
		Short: "Verify workspace prompt/skill contracts and atomically publish runtime snapshots",
	}

	var verifyMaxChars int
	verifyCmd := &cobra.Command{
		Use:   "verify",
		Short: "Validate prompt budgets, fragments, references, read-only boundaries, and PII hygiene offline",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if verifyMaxChars <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--max-prompt-chars must be positive")
			}
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			report := verifyWorkspace(cfg, verifyMaxChars)
			if !report.OK {
				return emitWorkspaceVerifyFailure(ctx, report)
			}
			return response.OK(ctx, map[string]any{
				"workspace":        report.Workspace,
				"workspace_root":   report.WorkspaceRoot,
				"max_prompt_chars": report.MaxPromptChars,
				"agent_count":      report.AgentCount,
				"plugin_count":     report.PluginCount,
				"agents":           report.Agents,
				"violation_count":  0,
				"violations":       []WorkspaceViolation{},
			})
		},
	}
	verifyCmd.Flags().IntVar(&verifyMaxChars, "max-prompt-chars", defaultWorkspacePromptBudget, "Maximum expanded SOUL/prompt character budget per agent")

	var (
		publishTarget   string
		publishMaxChars int
	)
	publishCmd := &cobra.Command{
		Use:   "publish",
		Short: "Verify workspace contracts and atomically publish a non-TCC runtime snapshot",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if publishMaxChars <= 0 {
				return errcode.ErrParamInvalid.WithMsg("--max-prompt-chars must be positive")
			}
			cfg, err := config.Load(a.workspaceDir, a.configPath)
			if err != nil {
				return err
			}
			_ = logger.InitForRuntime(cfg.Workspace.LogDir, false, logger.LogLevel(strings.ToLower(a.logLevel)))

			res, verifyRep, err := publishWorkspaceSnapshot(ctx, cfg, publishTarget, publishMaxChars)
			if err != nil {
				if verifyRep != nil && !verifyRep.OK {
					return emitWorkspaceVerifyFailure(ctx, *verifyRep)
				}
				return err
			}
			return response.OK(ctx, res)
		},
	}
	publishCmd.Flags().StringVar(&publishTarget, "target", "", "Target runtime directory outside macOS TCC paths (defaults to ~/.xtwin/<workspace>)")
	publishCmd.Flags().IntVar(&publishMaxChars, "max-prompt-chars", defaultWorkspacePromptBudget, "Maximum expanded SOUL/prompt character budget per agent")

	wsCmd.AddCommand(verifyCmd, publishCmd)
	return wsCmd
}

func emitWorkspaceVerifyFailure(ctx context.Context, report WorkspaceVerifyReport) error {
	hint := "resolve workspace violations reported in 'violations' and re-run 'xtwin workspace verify'"
	errObj := errcode.ErrConfigInvalid.
		WithMsg(fmt.Sprintf("workspace verification failed with %d violation(s)", report.ViolationCount)).
		WithHint(hint)

	payload := map[string]any{
		"ok":               false,
		"code":             errObj.Code,
		"category":         errObj.Category,
		"error":            errObj.Msg,
		"action_hint":      errObj.ActionHint,
		"workspace":        report.Workspace,
		"workspace_root":   report.WorkspaceRoot,
		"max_prompt_chars": report.MaxPromptChars,
		"agent_count":      report.AgentCount,
		"plugin_count":     report.PluginCount,
		"agents":           report.Agents,
		"violation_count":  report.ViolationCount,
		"violations":       report.Violations,
	}
	if writeErr := response.JSON(ctx, payload); writeErr != nil {
		return writeErr
	}
	return &ExitError{
		Code:    errObj.EffectiveExitCode(),
		Printed: true,
		Err:     errObj,
	}
}

func verifyWorkspace(cfg *config.Config, maxPromptChars int) WorkspaceVerifyReport {
	report := WorkspaceVerifyReport{
		OK:             true,
		Workspace:      cfg.Workspace.Name,
		WorkspaceRoot:  cfg.WorkspaceRoot,
		MaxPromptChars: maxPromptChars,
	}
	var violations []WorkspaceViolation

	packs, packViolations := scanWorkspacePacks(cfg)
	violations = append(violations, packViolations...)
	report.PluginCount = len(packs)

	// Load pluginhost (when possible) for parity with runtime addendum ordering,
	// while still inspecting every pack via localDeclarativePack even on fragment errors.
	cfgCopy := *cfg
	cfgCopy.Workspace.DataDir = ""
	_, hostErr := pluginhost.Load(&cfgCopy, nil)
	if hostErr != nil && len(packViolations) == 0 {
		violations = append(violations, WorkspaceViolation{
			Rule:   ruleFragmentExpansion,
			Detail: logger.RedactSecrets(hostErr.Error()),
		})
	}

	// Scan workspace-wide template/fragment/reference files for symlinks, PII, placeholders, and patch phrases.
	violations = append(violations, scanWorkspaceTemplateFiles(cfg)...)

	// Collect union of configured agents and declarative pack agents.
	agentMap := make(map[string]config.AgentConfig, len(cfg.Agents)+len(packs))
	for name, ag := range cfg.Agents {
		agentMap[name] = ag
	}
	for _, p := range packs {
		if p.AgentName == "" {
			continue
		}
		if _, exists := agentMap[p.AgentName]; !exists {
			agentMap[p.AgentName] = config.AgentConfig{
				Description: p.Manifest.Description,
				RoutePrefix: p.RoutePrefix(),
				RouteLabel:  p.RouteLabel(),
			}
		}
	}

	agentNames := make([]string, 0, len(agentMap))
	for name := range agentMap {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)
	report.AgentCount = len(agentNames)

	agentSummaries := make([]AgentVerifySummary, 0, len(agentNames))
	for _, name := range agentNames {
		ag := agentMap[name]
		summary, agViolations := verifySingleAgent(cfg, name, ag, packs, maxPromptChars)
		agentSummaries = append(agentSummaries, summary)
		violations = append(violations, agViolations...)
	}
	report.Agents = agentSummaries
	report.ViolationCount = len(violations)
	report.Violations = violations
	report.OK = len(violations) == 0
	return report
}

func (p localDeclarativePack) RoutePrefix() string {
	return strings.TrimSpace(p.Manifest.RoutePrefix)
}

func (p localDeclarativePack) RouteLabel() string {
	return strings.TrimSpace(p.Manifest.RouteLabel)
}

func scanWorkspacePacks(cfg *config.Config) ([]localDeclarativePack, []WorkspaceViolation) {
	pluginsDir := strings.TrimSpace(cfg.Workspace.PluginsDir)
	if pluginsDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []WorkspaceViolation{{
			Rule:   ruleBrokenReferencePath,
			File:   pluginsDir,
			Detail: fmt.Sprintf("failed reading plugins directory: %v", err),
		}}
	}

	packs := make([]localDeclarativePack, 0, len(entries))
	var violations []WorkspaceViolation
	for _, entry := range entries {
		if !entry.IsDir() {
			// Reject symlinked plugin pack directories.
			if entry.Type()&os.ModeSymlink != 0 {
				violations = append(violations, WorkspaceViolation{
					Rule:   ruleSymlinkDisallowed,
					Plugin: entry.Name(),
					File:   filepath.Join(pluginsDir, entry.Name()),
					Detail: "plugin pack directory must not be a symlink",
				})
			}
			continue
		}
		packDir := filepath.Join(pluginsDir, entry.Name())
		manifestPath := filepath.Join(packDir, filePluginYAML)
		info, lErr := os.Lstat(manifestPath)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				continue
			}
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleBrokenReferencePath,
				Plugin: entry.Name(),
				File:   manifestPath,
				Detail: fmt.Sprintf("failed inspecting plugin.yaml: %v", lErr),
			})
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleSymlinkDisallowed,
				Plugin: entry.Name(),
				File:   manifestPath,
				Detail: "plugin.yaml must be a regular non-symlink file",
			})
			continue
		}
		rawManifest, readErr := os.ReadFile(manifestPath) // #nosec G304 -- Lstat-verified regular file in pluginsDir
		if readErr != nil {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleBrokenReferencePath,
				Plugin: entry.Name(),
				File:   manifestPath,
				Detail: fmt.Sprintf("failed reading plugin.yaml: %v", readErr),
			})
			continue
		}
		var m sdk.PluginManifest
		if yamlErr := yaml.Unmarshal(rawManifest, &m); yamlErr != nil {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleBrokenReferencePath,
				Plugin: entry.Name(),
				File:   manifestPath,
				Detail: fmt.Sprintf("invalid YAML in plugin.yaml: %v", yamlErr),
			})
			continue
		}
		m.SourcePath = manifestPath
		if strings.TrimSpace(m.Name) == "" {
			m.Name = entry.Name()
		}
		if m.Transport != "" && m.Transport != sdk.TransportDeclarative {
			continue
		}

		agentName := strings.TrimSpace(m.AgentName)
		if agentName == "" && (strings.TrimSpace(m.RoutePrefix) != "" ||
			len(m.MentionAliases) > 0 ||
			len(m.MatchThreads) > 0 ||
			len(m.MatchThreadNames) > 0 ||
			len(m.MatchKeywords) > 0) {
			agentName = strings.ToLower(strings.TrimSpace(m.Name))
		}

		fragDirs := []string{filepath.Join(packDir, dirFragments)}
		if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
			fragDirs = append(fragDirs, filepath.Join(cfg.WorkspaceRoot, dirAgents, dirFragments))
		}

		pack := localDeclarativePack{
			Manifest:  m,
			BaseDir:   packDir,
			AgentName: agentName,
			AttachTo:  append([]string(nil), m.AttachTo...),
		}

		soulRel := strings.TrimSpace(m.SoulFile)
		if soulRel != "" {
			text, vList := readAndExpandPackMarkdown(packDir, soulRel, m.Name, true, fragDirs)
			violations = append(violations, vList...)
			pack.SoulText = text
		} else {
			text, vList := readAndExpandPackMarkdown(packDir, fileSoulMD, m.Name, false, fragDirs)
			violations = append(violations, vList...)
			pack.SoulText = text
		}

		if len(m.SkillFiles) > 0 {
			for _, rel := range m.SkillFiles {
				text, vList := readAndExpandPackMarkdown(packDir, rel, m.Name, true, fragDirs)
				violations = append(violations, vList...)
				if text != "" {
					pack.SkillTexts = append(pack.SkillTexts, text)
					pack.SkillFiles = append(pack.SkillFiles, rel)
				}
			}
		} else {
			text, vList := readAndExpandPackMarkdown(packDir, fileSkillMD, m.Name, false, fragDirs)
			violations = append(violations, vList...)
			if text != "" {
				pack.SkillTexts = append(pack.SkillTexts, text)
				pack.SkillFiles = append(pack.SkillFiles, fileSkillMD)
			}
		}

		// Verify any references/*.md cited directly inside this pack's SOUL.md or SKILL.md resolve locally in packDir/references/.
		var packTexts []struct {
			file string
			body string
		}
		if pack.SoulText != "" {
			packTexts = append(packTexts, struct {
				file string
				body string
			}{file: filepath.Join(packDir, fileSoulMD), body: pack.SoulText})
		}
		for i, sk := range pack.SkillTexts {
			fName := fileSkillMD
			if i < len(pack.SkillFiles) {
				fName = pack.SkillFiles[i]
			}
			packTexts = append(packTexts, struct {
				file string
				body string
			}{file: filepath.Join(packDir, fName), body: sk})
		}
		for _, pt := range packTexts {
			violations = append(violations, checkContentSafety("", m.Name, pt.file, pt.body)...)
			for _, ref := range extractReferencePaths(pt.body) {
				if refErr := verifyReferenceInDir(filepath.Join(packDir, dirReferences), ref); refErr != nil {
					violations = append(violations, WorkspaceViolation{
						Rule:   ruleBrokenReferencePath,
						Plugin: m.Name,
						File:   pt.file,
						Detail: fmt.Sprintf("references/%s: %v", ref, refErr),
					})
				}
			}
		}

		packs = append(packs, pack)
	}
	return packs, violations
}

func readAndExpandPackMarkdown(packDir, relPath, pluginName string, required bool, fragDirs []string) (string, []WorkspaceViolation) {
	fullPath := filepath.Join(packDir, relPath)
	cleanBase, err := filepath.Abs(packDir)
	if err != nil {
		return "", []WorkspaceViolation{{Rule: ruleBrokenReferencePath, Plugin: pluginName, File: fullPath, Detail: err.Error()}}
	}
	if filepath.IsAbs(relPath) {
		return "", []WorkspaceViolation{{Rule: ruleBrokenReferencePath, Plugin: pluginName, File: relPath, Detail: "pack file path must be relative"}}
	}
	target := filepath.Clean(filepath.Join(cleanBase, relPath))
	rel, relErr := filepath.Rel(cleanBase, target)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", []WorkspaceViolation{{Rule: ruleBrokenReferencePath, Plugin: pluginName, File: relPath, Detail: "pack file escapes plugin directory"}}
	}
	fi, lErr := os.Lstat(target)
	if lErr != nil {
		if os.IsNotExist(lErr) && !required {
			return "", nil
		}
		return "", []WorkspaceViolation{{Rule: ruleBrokenReferencePath, Plugin: pluginName, File: target, Detail: lErr.Error()}}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", []WorkspaceViolation{{Rule: ruleSymlinkDisallowed, Plugin: pluginName, File: target, Detail: "pack file must be a regular non-symlink file"}}
	}
	raw, readErr := os.ReadFile(target) // #nosec G304 -- Lstat-verified regular file strictly within cleanBase
	if readErr != nil {
		return "", []WorkspaceViolation{{Rule: ruleBrokenReferencePath, Plugin: pluginName, File: target, Detail: readErr.Error()}}
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", nil
	}
	expanded, expErr := config.ExpandPromptFragments(trimmed, fragDirs...)
	if expErr != nil {
		return "", []WorkspaceViolation{{
			Rule:   ruleFragmentExpansion,
			Plugin: pluginName,
			File:   target,
			Detail: expErr.Error(),
		}}
	}
	return expanded, nil
}

func scanWorkspaceTemplateFiles(cfg *config.Config) []WorkspaceViolation {
	var violations []WorkspaceViolation
	roots := []string{}
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		roots = append(roots, filepath.Join(cfg.WorkspaceRoot, dirAgents))
	}
	if strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
		roots = append(roots, cfg.Workspace.PluginsDir)
	}

	for _, root := range roots {
		info, lErr := os.Lstat(root)
		if lErr != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleSymlinkDisallowed,
				File:   root,
				Detail: "workspace template directory must not be a symlink",
			})
			continue
		}
		if !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				violations = append(violations, WorkspaceViolation{
					Rule:   ruleBrokenReferencePath,
					File:   path,
					Detail: walkErr.Error(),
				})
			} else if d.Type()&os.ModeSymlink != 0 {
				violations = append(violations, WorkspaceViolation{
					Rule:   ruleSymlinkDisallowed,
					File:   path,
					Detail: "symlinks are disallowed inside workspace agents/ and plugins/",
				})
			} else if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "__pycache__" || name == "node_modules" {
					return filepath.SkipDir
				}
			} else if ext := strings.ToLower(filepath.Ext(d.Name())); ext == ".md" || ext == ".yaml" || ext == ".yml" {
				raw, readErr := os.ReadFile(path) // #nosec G304 -- WalkDir Lstat-verified non-symlink template file
				if readErr != nil {
					violations = append(violations, WorkspaceViolation{
						Rule:   ruleBrokenReferencePath,
						File:   path,
						Detail: readErr.Error(),
					})
				} else {
					text := string(raw)
					violations = append(violations, checkPIIAndPatchPhrases("", "", path, text)...)
					// Check non-fragment static files (like references/*.md) for unexpanded placeholders.
					rel, _ := filepath.Rel(root, path)
					if strings.Contains(filepath.ToSlash(rel), dirReferences+"/") {
						violations = append(violations, checkUnexpandedPlaceholders("", "", path, text)...)
					}
				}
			}
			return nil
		})
	}
	return violations
}

func verifySingleAgent(
	cfg *config.Config,
	agentName string,
	ag config.AgentConfig,
	packs []localDeclarativePack,
	maxPromptChars int,
) (AgentVerifySummary, []WorkspaceViolation) {
	var violations []WorkspaceViolation
	summary := AgentVerifySummary{
		Agent:  agentName,
		Budget: maxPromptChars,
		OK:     true,
	}

	fragDirs := make([]string, 0, 2)
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		fragDirs = append(fragDirs, filepath.Join(cfg.WorkspaceRoot, dirAgents, dirFragments))
	}
	if strings.TrimSpace(ag.SoulFile) != "" {
		alt := filepath.Join(filepath.Dir(filepath.Dir(ag.SoulFile)), dirFragments)
		if len(fragDirs) == 0 || fragDirs[0] != alt {
			fragDirs = append(fragDirs, alt)
		}
	}

	var sections []string
	if strings.TrimSpace(ag.SoulFile) != "" {
		fi, lErr := os.Lstat(ag.SoulFile)
		if lErr != nil {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleBrokenReferencePath,
				Agent:  agentName,
				File:   ag.SoulFile,
				Detail: fmt.Sprintf("configured soul_file missing or unreadable: %v", lErr),
			})
		} else if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleSymlinkDisallowed,
				Agent:  agentName,
				File:   ag.SoulFile,
				Detail: "soul_file must be a regular non-symlink file",
			})
		} else if raw, readErr := os.ReadFile(ag.SoulFile); readErr != nil { // #nosec G304 -- Lstat-verified regular file
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleBrokenReferencePath,
				Agent:  agentName,
				File:   ag.SoulFile,
				Detail: readErr.Error(),
			})
		} else if s := strings.TrimSpace(string(raw)); s != "" {
			expanded, expErr := config.ExpandPromptFragments(s, fragDirs...)
			if expErr != nil {
				violations = append(violations, WorkspaceViolation{
					Rule:   ruleFragmentExpansion,
					Agent:  agentName,
					File:   ag.SoulFile,
					Detail: expErr.Error(),
				})
				sections = append(sections, s)
			} else {
				sections = append(sections, expanded)
			}
		}
	}

	if strings.TrimSpace(ag.MemoryFile) != "" {
		if fi, lErr := os.Lstat(ag.MemoryFile); lErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				violations = append(violations, WorkspaceViolation{
					Rule:   ruleSymlinkDisallowed,
					Agent:  agentName,
					File:   ag.MemoryFile,
					Detail: "memory_file must be a regular non-symlink file",
				})
			} else if raw, readErr := os.ReadFile(ag.MemoryFile); readErr == nil { // #nosec G304 -- Lstat-verified regular file
				if s := strings.TrimSpace(string(raw)); s != "" {
					sections = append(sections, s)
				}
			}
		}
	}

	// Collect mounted L1 packs for this agent.
	mountedPacks := make([]localDeclarativePack, 0)
	for _, p := range packs {
		isOwner := p.AgentName != "" && strings.EqualFold(p.AgentName, agentName)
		isAttached := packAttachesToAgent(p.AttachTo, agentName)
		if !isOwner && !isAttached {
			continue
		}
		mountedPacks = append(mountedPacks, p)
		if isOwner && p.SoulText != "" {
			sections = append(sections, p.SoulText)
		}
		for _, sk := range p.SkillTexts {
			if sk != "" {
				sections = append(sections, fmt.Sprintf("## Plugin Skill (%s)\n\n%s", p.Manifest.Name, sk))
			}
		}
	}

	expandedPrompt := strings.Join(sections, "\n\n---\n\n")
	chars := utf8.RuneCountInString(expandedPrompt)
	summary.Chars = chars
	if chars > maxPromptChars {
		violations = append(violations, WorkspaceViolation{
			Rule:   rulePromptBudget,
			Agent:  agentName,
			File:   ag.SoulFile,
			Detail: fmt.Sprintf("expanded SOUL/prompt length %d chars exceeds budget %d", chars, maxPromptChars),
		})
	}

	// Check unexpanded placeholders, patch phrases, and PII on the expanded prompt.
	primaryFile := ag.SoulFile
	if primaryFile == "" && len(mountedPacks) > 0 {
		primaryFile = filepath.Join(mountedPacks[0].BaseDir, fileSoulMD)
	}
	violations = append(violations, checkContentSafety(agentName, "", primaryFile, expandedPrompt)...)

	// Read-only agent boundary check.
	isRO := isReadOnlyAgent(agentName, ag, expandedPrompt)
	summary.ReadOnly = isRO
	if isRO {
		lowerPrompt := strings.ToLower(expandedPrompt)
		for _, cmdWord := range readOnlyForbiddenCommands {
			if strings.Contains(lowerPrompt, cmdWord) {
				violations = append(violations, WorkspaceViolation{
					Rule:   ruleReadOnlyWriteCommand,
					Agent:  agentName,
					File:   primaryFile,
					Detail: fmt.Sprintf("read-only agent prompt contains forbidden write/push command %q", cmdWord),
				})
			}
		}
	}

	// Mounted references/*.md reachability check.
	refs := extractReferencePaths(expandedPrompt)
	summary.References = refs
	agentRefsDir := ""
	if strings.TrimSpace(ag.SoulFile) != "" {
		agentRefsDir = filepath.Join(filepath.Dir(ag.SoulFile), dirReferences)
	} else if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		agentRefsDir = filepath.Join(cfg.WorkspaceRoot, dirAgents, agentName, dirReferences)
	}
	for _, ref := range refs {
		if !resolveMountedReference(ref, agentRefsDir, mountedPacks) {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleBrokenReferencePath,
				Agent:  agentName,
				File:   primaryFile,
				Detail: fmt.Sprintf("references/%s is broken or not reachable via any mounted plugin pack or agent references directory", ref),
			})
		}
	}

	summary.OK = len(violations) == 0
	return summary, violations
}

func checkContentSafety(agentName, pluginName, filePath, text string) []WorkspaceViolation {
	violations := make([]WorkspaceViolation, 0, 2)
	violations = append(violations, checkUnexpandedPlaceholders(agentName, pluginName, filePath, text)...)
	violations = append(violations, checkPIIAndPatchPhrases(agentName, pluginName, filePath, text)...)
	return violations
}

func checkUnexpandedPlaceholders(agentName, pluginName, filePath, text string) []WorkspaceViolation {
	matches := reUnexpandedPlaceholder.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	violations := make([]WorkspaceViolation, 0, len(matches))
	for _, m := range matches {
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		violations = append(violations, WorkspaceViolation{
			Rule:   ruleUnexpandedPlaceholder,
			Agent:  agentName,
			Plugin: pluginName,
			File:   filePath,
			Detail: fmt.Sprintf("unexpanded template placeholder %s", m),
		})
	}
	return violations
}

func checkPIIAndPatchPhrases(agentName, pluginName, filePath, text string) []WorkspaceViolation {
	piiMatches := rePersonalHomePath.FindAllStringSubmatch(text, -1)
	violations := make([]WorkspaceViolation, 0, len(bannedConflictingPatchPhrases)+len(piiMatches))
	for _, phrase := range bannedConflictingPatchPhrases {
		if strings.Contains(strings.ToLower(text), strings.ToLower(phrase)) {
			violations = append(violations, WorkspaceViolation{
				Rule:   ruleConflictingPatchPhrase,
				Agent:  agentName,
				Plugin: pluginName,
				File:   filePath,
				Detail: fmt.Sprintf("contains forbidden conflicting patch phrase %q; consolidate rules in place", phrase),
			})
		}
	}
	for _, m := range piiMatches {
		if len(m) < 2 {
			continue
		}
		userSeg := strings.ToLower(m[1])
		if userSeg == "xxx" {
			continue
		}
		violations = append(violations, WorkspaceViolation{
			Rule:   rulePIIPersonalPath,
			Agent:  agentName,
			Plugin: pluginName,
			File:   filePath,
			Detail: fmt.Sprintf("contains hardcoded personal path %q (use relative paths or placeholders like /Users/<name>)", m[0]),
		})
	}
	return violations
}

func isReadOnlyAgent(agentName string, ag config.AgentConfig, expandedPrompt string) bool {
	lowerName := strings.ToLower(strings.TrimSpace(agentName))
	for _, tok := range []string{"triage", "readonly", "read-only", "reviewer", "auditor", "observer"} {
		if strings.Contains(lowerName, tok) {
			return true
		}
	}
	lowerDesc := strings.ToLower(strings.TrimSpace(ag.Description))
	if strings.Contains(lowerDesc, "read-only") || strings.Contains(lowerDesc, "readonly") || strings.Contains(lowerDesc, "只读") {
		return true
	}
	lowerBody := strings.ToLower(expandedPrompt)
	for _, marker := range []string{
		"read_only: true",
		"readonly: true",
		"[read-only]",
		"you are a read-only",
		"read-only agent",
		"read-only triage",
		"只读智能体",
		"只读角色",
		"只读诊断",
	} {
		if strings.Contains(lowerBody, marker) {
			return true
		}
	}
	return false
}

func packAttachesToAgent(targets []string, agentName string) bool {
	for _, t := range targets {
		trimmed := strings.TrimSpace(t)
		if trimmed == "*" || strings.EqualFold(trimmed, agentName) {
			return true
		}
	}
	return false
}

func extractReferencePaths(text string) []string {
	matches := reMountedReference.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		ref := m[1]
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func resolveMountedReference(relRef, agentRefsDir string, mountedPacks []localDeclarativePack) bool {
	for _, p := range mountedPacks {
		if verifyReferenceInDir(filepath.Join(p.BaseDir, dirReferences), relRef) == nil {
			return true
		}
	}
	if agentRefsDir != "" && verifyReferenceInDir(agentRefsDir, relRef) == nil {
		return true
	}
	return false
}

func verifyReferenceInDir(refsDir, relRef string) error {
	cleanRef := filepath.ToSlash(filepath.Clean(relRef))
	if cleanRef == "" || cleanRef == "." || strings.HasPrefix(cleanRef, "/") || cleanRef == ".." || strings.HasPrefix(cleanRef, "../") || strings.Contains(cleanRef, "/../") {
		return fmt.Errorf("reference path escapes %s/", dirReferences)
	}
	dirInfo, err := os.Lstat(refsDir)
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return fmt.Errorf("%s directory must not be a symlink", dirReferences)
	}

	absRefs, err := filepath.Abs(refsDir)
	if err != nil {
		return err
	}
	target := filepath.Join(absRefs, filepath.FromSlash(cleanRef))
	relCheck, err := filepath.Rel(absRefs, target)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return fmt.Errorf("reference path escapes %s/", dirReferences)
	}

	// Ensure no intermediate component inside refsDir is a symlink.
	cur := absRefs
	for _, seg := range strings.Split(cleanRef, "/") {
		cur = filepath.Join(cur, seg)
		fi, lErr := os.Lstat(cur)
		if lErr != nil {
			return lErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink disallowed at %s", cur)
		}
	}
	finalInfo, lErr := os.Lstat(target)
	if lErr != nil {
		return lErr
	}
	if !finalInfo.Mode().IsRegular() {
		return fmt.Errorf("reference target must be a regular file")
	}
	return nil
}

func publishWorkspaceSnapshot(
	_ context.Context,
	cfg *config.Config,
	rawTarget string,
	maxPromptChars int,
) (map[string]any, *WorkspaceVerifyReport, error) {
	targetDir, err := resolvePublishTarget(cfg, rawTarget)
	if err != nil {
		return nil, nil, err
	}
	if tcc := service.CheckMacOSTCCPaths(targetDir); len(tcc) > 0 {
		return nil, nil, errcode.ErrParamInvalid.
			WithMsg(fmt.Sprintf("refusing to publish snapshot into macOS TCC-protected path %s", targetDir)).
			WithHint("use a non-TCC directory such as ~/.xtwin/<workspace> to avoid launchd EX_NOPERM (126)")
	}

	// Verify source workspace first and abort before touching targetDir.
	verifyRep := verifyWorkspace(cfg, maxPromptChars)
	if !verifyRep.OK {
		return nil, &verifyRep, errcode.ErrConfigInvalid.WithMsg("workspace verification failed")
	}

	entries, err := collectSnapshotEntries(cfg)
	if err != nil {
		return nil, &verifyRep, err
	}

	if lErr := validateTargetRoot(targetDir); lErr != nil {
		return nil, &verifyRep, lErr
	}
	if err := os.MkdirAll(targetDir, 0o750); err != nil {
		return nil, &verifyRep, errcode.ErrInternal.Wrap(err)
	}

	manifestPath := filepath.Join(targetDir, releaseManifestFilename)
	prevManifest := loadReleaseManifest(manifestPath)

	type stageOp struct {
		tmpPath string
		dstPath string
		dirPath string
	}
	var (
		staged         []stageOp
		publishedCount int
		unchangedCount int
		migratedLinks  int
		newFiles       = make(map[string]string, len(entries))
	)
	defer func() {
		for _, op := range staged {
			_ = os.Remove(op.tmpPath)
		}
	}()

	for _, ent := range entries {
		dstPath := filepath.Join(targetDir, filepath.FromSlash(ent.Rel))
		dstDir := filepath.Dir(dstPath)
		if err := ensureRealDirTree(targetDir, dstDir); err != nil {
			return nil, &verifyRep, err
		}

		needsStage := true
		dstInfo, lErr := os.Lstat(dstPath)
		switch {
		case lErr == nil:
			if dstInfo.IsDir() {
				return nil, &verifyRep, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("target path %s is an existing directory, expected regular file", dstPath))
			}
			switch {
			case dstInfo.Mode()&os.ModeSymlink != 0:
				migratedLinks++
			case os.SameFile(ent.SrcFI, dstInfo):
				// Break shared hardlinks so runtime daemon never reads half-edited workspace files.
				migratedLinks++
			case dstInfo.Mode().Perm() == ent.Mode && dstInfo.Size() == int64(len(ent.Data)):
				if dstBytes, readErr := os.ReadFile(dstPath); readErr == nil && sha256HexBytes(dstBytes) == ent.SHA256 { // #nosec G304 -- Lstat-verified regular file in targetDir
					needsStage = false
					unchangedCount++
				}
			}
		case !os.IsNotExist(lErr):
			return nil, &verifyRep, errcode.ErrInternal.Wrap(lErr)
		}

		if needsStage {
			tmpPath, stageErr := stageTempFileFsync(dstDir, ent.Data, ent.Mode)
			if stageErr != nil {
				return nil, &verifyRep, stageErr
			}
			staged = append(staged, stageOp{tmpPath: tmpPath, dstPath: dstPath, dirPath: dstDir})
		}
		newFiles[ent.Rel] = ent.SHA256
	}

	// Stage updated release manifest with fsync before atomic commit phase.
	manifestObj := releaseManifest{
		WorkspaceName: cfg.Workspace.Name,
		PublishedAt:   time.Now().UTC().Format(time.RFC3339),
		Files:         newFiles,
	}
	manifestBytes, err := marshalIndentedJSON(manifestObj)
	if err != nil {
		return nil, &verifyRep, errcode.ErrInternal.Wrap(err)
	}
	tmpManifest, err := stageTempFileFsync(targetDir, manifestBytes, 0o600)
	if err != nil {
		return nil, &verifyRep, err
	}
	staged = append(staged, stageOp{tmpPath: tmpManifest, dstPath: manifestPath, dirPath: targetDir})

	// Phase 2: Atomic swap via os.Rename after all temp files are written and fsynced.
	syncedDirs := make(map[string]struct{})
	for i := range staged {
		op := staged[i]
		if err := os.Rename(op.tmpPath, op.dstPath); err != nil {
			return nil, &verifyRep, errcode.ErrInternal.WithMsg(fmt.Sprintf("atomic replace failed for %s", op.dstPath)).Wrap(err)
		}
		staged[i].tmpPath = ""
		if op.dstPath != manifestPath {
			publishedCount++
		}
		if _, seen := syncedDirs[op.dirPath]; !seen {
			syncedDirs[op.dirPath] = struct{}{}
			syncDirectoryBestEffort(op.dirPath)
		}
	}
	staged = nil

	// Remove files previously managed by snapshot manifest that no longer exist in source.
	removedCount := 0
	for oldRel := range prevManifest.Files {
		if _, keep := newFiles[oldRel]; keep {
			continue
		}
		oldClean := filepath.ToSlash(filepath.Clean(oldRel))
		if oldClean == "." || strings.HasPrefix(oldClean, "../") || strings.HasPrefix(oldClean, "data/") || strings.HasPrefix(oldClean, "logs/") {
			continue
		}
		oldPath := filepath.Join(targetDir, filepath.FromSlash(oldClean))
		if err := os.Remove(oldPath); err == nil {
			removedCount++
		}
	}

	return map[string]any{
		"workspace":      cfg.Workspace.Name,
		"source_root":    cfg.WorkspaceRoot,
		"target_dir":     targetDir,
		"published":      publishedCount,
		"unchanged":      unchangedCount,
		"removed":        removedCount,
		"migrated_links": migratedLinks,
		"total_files":    len(entries),
		"manifest_file":  manifestPath,
		"verify_ok":      verifyRep.OK,
		"agent_count":    verifyRep.AgentCount,
		"plugin_count":   verifyRep.PluginCount,
	}, &verifyRep, nil
}

func resolvePublishTarget(cfg *config.Config, rawTarget string) (string, error) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errcode.ErrParamMissing.WithMsg("--target <dir> is required when home directory cannot be resolved")
		}
		safeName := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(cfg.Workspace.Name), " ", "-"))
		if safeName == "" {
			safeName = "xtwin"
		}
		trimmed = filepath.Join(home, ".xtwin", safeName)
	} else if trimmed == "~" || strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", errcode.ErrParamInvalid.WithMsg("cannot expand '~' in --target without home directory")
		}
		trimmed = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(trimmed, "~/"), "~\\"))
	}

	absTarget, err := filepath.Abs(trimmed)
	if err != nil {
		return "", errcode.ErrParamInvalid.Wrap(err)
	}
	absSource, err := filepath.Abs(cfg.WorkspaceRoot)
	if err == nil && filepath.Clean(absTarget) == filepath.Clean(absSource) {
		return "", errcode.ErrParamInvalid.WithMsg("--target directory must be distinct from the source workspace directory")
	}
	return absTarget, nil
}

func validateTargetRoot(targetDir string) error {
	info, err := os.Lstat(targetDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errcode.ErrInternal.Wrap(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("publish target %s must be a real directory, not a symlink or file", targetDir))
	}
	return nil
}

func ensureRealDirTree(rootDir, leafDir string) error {
	rel, err := filepath.Rel(rootDir, leafDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("target directory %s escapes %s", leafDir, rootDir))
	}
	if rel == "." {
		return nil
	}
	cur := rootDir
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, lErr := os.Lstat(cur)
		if lErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("publish target path %s must be a real directory, not a symlink or file", cur))
			}
			continue
		}
		if !os.IsNotExist(lErr) {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if mkErr := os.Mkdir(cur, 0o750); mkErr != nil && !os.IsExist(mkErr) {
			return errcode.ErrInternal.Wrap(mkErr)
		}
	}
	return nil
}

func collectSnapshotEntries(cfg *config.Config) ([]snapshotFileEntry, error) {
	wsRoot, err := filepath.Abs(cfg.WorkspaceRoot)
	if err != nil {
		return nil, errcode.ErrInternal.Wrap(err)
	}
	seenRel := make(map[string]struct{})
	var entries []snapshotFileEntry

	addFile := func(srcAbs string, forcedMode os.FileMode) error {
		absFile, absErr := filepath.Abs(srcAbs)
		if absErr != nil {
			return errcode.ErrInternal.Wrap(absErr)
		}
		rel, relErr := filepath.Rel(wsRoot, absFile)
		if relErr != nil {
			return errcode.ErrInternal.Wrap(relErr)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if _, dup := seenRel[relSlash]; dup {
			return nil
		}
		fi, lErr := os.Lstat(absFile)
		if lErr != nil {
			return errcode.ErrInternal.Wrap(lErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to publish symlink or non-regular file %s", absFile))
		}
		data, readErr := os.ReadFile(absFile) // #nosec G304 -- Lstat-verified regular file within wsRoot
		if readErr != nil {
			return errcode.ErrInternal.Wrap(readErr)
		}
		mode := forcedMode
		if mode == 0 {
			if fi.Mode().Perm()&0o111 != 0 || strings.HasSuffix(strings.ToLower(relSlash), ".sh") {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		seenRel[relSlash] = struct{}{}
		entries = append(entries, snapshotFileEntry{
			SrcAbs: absFile,
			Rel:    relSlash,
			Mode:   mode,
			Data:   data,
			SHA256: sha256HexBytes(data),
			SrcFI:  fi,
		})
		return nil
	}

	if strings.TrimSpace(cfg.ConfigPath) != "" {
		if err := addFile(cfg.ConfigPath, 0o600); err != nil {
			return nil, err
		}
	}
	envPath := filepath.Join(wsRoot, ".env")
	if fi, lErr := os.Lstat(envPath); lErr == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, errcode.ErrSecurityHighRisk.WithMsg("refusing to publish symlinked .env file")
		}
		if err := addFile(envPath, 0o600); err != nil {
			return nil, err
		}
	}

	for _, ag := range cfg.Agents {
		if strings.TrimSpace(ag.SoulFile) != "" {
			if _, statErr := os.Lstat(ag.SoulFile); statErr == nil {
				if err := addFile(ag.SoulFile, 0); err != nil {
					return nil, err
				}
			}
		}
		if strings.TrimSpace(ag.MemoryFile) != "" {
			if _, statErr := os.Lstat(ag.MemoryFile); statErr == nil {
				if err := addFile(ag.MemoryFile, 0); err != nil {
					return nil, err
				}
			}
		}
	}

	walkDirs := []string{filepath.Join(wsRoot, dirAgents)}
	if strings.TrimSpace(cfg.Workspace.PluginsDir) != "" {
		walkDirs = append(walkDirs, cfg.Workspace.PluginsDir)
	}
	for _, dir := range walkDirs {
		info, lErr := os.Lstat(dir)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				continue
			}
			return nil, errcode.ErrInternal.Wrap(lErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("refusing to publish symlinked directory %s", dir))
		}
		walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("symlinks are disallowed in snapshot source: %s", path))
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "__pycache__" || name == "node_modules" || name == "data" || name == "logs" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if name == ".DS_Store" {
				return nil
			}
			return addFile(path, 0)
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Rel < entries[j].Rel
	})
	return entries, nil
}

func stageTempFileFsync(dir string, data []byte, mode os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(dir, ".xtwin-snap-*")
	if err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return "", errcode.ErrInternal.Wrap(err)
		}
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return "", errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", errcode.ErrInternal.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return "", errcode.ErrInternal.Wrap(err)
	}
	cleanup = false
	return tmpPath, nil
}

func syncDirectoryBestEffort(dirPath string) {
	d, err := os.Open(dirPath) // #nosec G304 -- controlled snapshot target directory
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func loadReleaseManifest(path string) releaseManifest {
	fi, lErr := os.Lstat(path)
	if lErr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return releaseManifest{}
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- Lstat-verified manifest file
	if err != nil {
		return releaseManifest{}
	}
	var m releaseManifest
	if jsonErr := json.Unmarshal(raw, &m); jsonErr != nil {
		return releaseManifest{}
	}
	return m
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func marshalIndentedJSON(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
