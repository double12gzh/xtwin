package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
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
	ruleInvalidSkillFrontmatter  = "invalid_skill_frontmatter"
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
	SourceRoot    string            `json:"source_root,omitempty"`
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

			report := verifyWorkspaceWithContext(ctx, cfg, verifyMaxChars)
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

	wsCmd.AddCommand(verifyCmd, publishCmd, a.newWorkspaceListCmd(), a.newWorkspaceUpgradeCmd(), a.newWorkspaceUseCmd(), a.newWorkspaceCurrentCmd())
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
