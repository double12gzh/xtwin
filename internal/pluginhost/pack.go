package pluginhost

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// DeclarativePack represents a loaded L1 zero-code persona/route/skill pack.
type DeclarativePack struct {
	Manifest      sdk.PluginManifest
	BaseDir       string
	AgentName     string
	RoutePrefix   string
	RouteLabel    string
	SoulContent   string
	SkillContents []string
	AttachTo      []string
	SHA256        string
	AuditStatus   string
}

func loadDeclarativePack(m sdk.PluginManifest, wsRoot string) (DeclarativePack, error) {
	baseDir := ""
	if m.SourcePath != "" {
		baseDir = filepath.Dir(m.SourcePath)
	}
	pack := DeclarativePack{
		Manifest:    m,
		BaseDir:     baseDir,
		AgentName:   strings.TrimSpace(m.AgentName),
		RoutePrefix: strings.TrimSpace(m.RoutePrefix),
		RouteLabel:  strings.TrimSpace(m.RouteLabel),
		AttachTo:    append([]string(nil), m.AttachTo...),
	}
	hasMatchers := pack.RoutePrefix != "" ||
		len(m.MentionAliases) > 0 ||
		len(m.MatchThreads) > 0 ||
		len(m.MatchThreadNames) > 0 ||
		len(m.MatchKeywords) > 0
	if hasMatchers && pack.AgentName == "" {
		pack.AgentName = m.Name
	}
	for i, kw := range m.MatchKeywords {
		if _, err := regexp.Compile(kw); err != nil {
			return DeclarativePack{}, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("plugin %q match_keywords[%d] invalid RE2 regex %q: %v", m.Name, i, kw, err)).Wrap(err)
		}
	}

	if baseDir != "" {
		fragDirs := make([]string, 0, 2)
		fragDirs = append(fragDirs, filepath.Join(baseDir, "fragments"))
		if strings.TrimSpace(wsRoot) != "" {
			fragDirs = append(fragDirs, filepath.Join(wsRoot, "agents", "fragments"))
		} else {
			fragDirs = append(fragDirs, filepath.Join(filepath.Dir(filepath.Dir(baseDir)), "agents", "fragments"))
		}

		// Load explicit soul_file or auto-discover SOUL.md in the pack directory.
		soulRel := strings.TrimSpace(m.SoulFile)
		if soulRel != "" {
			content, err := readPackFile(baseDir, soulRel, true)
			if err != nil {
				return DeclarativePack{}, err
			}
			expanded, err := config.ExpandPromptFragments(content, fragDirs...)
			if err != nil {
				return DeclarativePack{}, err
			}
			pack.SoulContent = expanded
		} else {
			content, err := readPackFile(baseDir, "SOUL.md", false)
			if err != nil {
				return DeclarativePack{}, err
			}
			if content != "" {
				expanded, expErr := config.ExpandPromptFragments(content, fragDirs...)
				if expErr != nil {
					return DeclarativePack{}, expErr
				}
				pack.SoulContent = expanded
			}
		}

		// Load explicit skill_files or auto-discover SKILL.md in the pack directory.
		if len(m.SkillFiles) > 0 {
			for _, rel := range m.SkillFiles {
				content, err := readPackFile(baseDir, rel, true)
				if err != nil {
					return DeclarativePack{}, err
				}
				if content != "" {
					expanded, expErr := config.ExpandPromptFragments(content, fragDirs...)
					if expErr != nil {
						return DeclarativePack{}, expErr
					}
					pack.SkillContents = append(pack.SkillContents, expanded)
				}
			}
		} else {
			content, err := readPackFile(baseDir, "SKILL.md", false)
			if err != nil {
				return DeclarativePack{}, err
			}
			if content != "" {
				expanded, expErr := config.ExpandPromptFragments(content, fragDirs...)
				if expErr != nil {
					return DeclarativePack{}, expErr
				}
				pack.SkillContents = append(pack.SkillContents, expanded)
			}
		}
	}
	return pack, nil
}

// readPackFile reads a relative file strictly contained within baseDir (blocking path traversal).
func readPackFile(baseDir, relPath string, required bool) (string, error) {
	cleanBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", errcode.ErrPluginInvalid.Wrap(err)
	}
	if filepath.IsAbs(relPath) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("declarative pack file %q must be relative to plugin directory", relPath))
	}
	target := filepath.Clean(filepath.Join(cleanBase, relPath))
	rel, err := filepath.Rel(cleanBase, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("declarative pack file %q escapes plugin directory", relPath))
	}
	info, lErr := os.Lstat(target)
	if lErr != nil {
		if os.IsNotExist(lErr) && !required {
			return "", nil
		}
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed reading pack file %q: %v", relPath, lErr)).Wrap(lErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("declarative pack file %q must be a regular non-symlink file", relPath))
	}
	raw, err := os.ReadFile(target) // #nosec G304 -- Lstat-verified regular file strictly within cleanBase
	if err != nil {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("failed reading pack file %q: %v", relPath, err)).Wrap(err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// DeclarativePacks returns copies of all mounted L1 declarative packs.
func (h *Host) DeclarativePacks() []DeclarativePack {
	out := make([]DeclarativePack, len(h.packs))
	copy(out, h.packs)
	return out
}

// DeclarativeAgents exposes agents and routes contributed by loaded L1 declarative packs.
func (h *Host) DeclarativeAgents() map[string]config.AgentConfig {
	out := make(map[string]config.AgentConfig, len(h.packs))
	for _, p := range h.packs {
		if p.AgentName == "" {
			continue
		}
		label := p.RouteLabel
		if label == "" {
			label = p.AgentName
		}
		out[p.AgentName] = config.AgentConfig{
			Description:      p.Manifest.Description,
			RoutePrefix:      p.RoutePrefix,
			RouteLabel:       label,
			MentionAliases:   append([]string(nil), p.Manifest.MentionAliases...),
			MatchChannels:    append([]string(nil), p.Manifest.MatchChannels...),
			MatchThreads:     append([]string(nil), p.Manifest.MatchThreads...),
			MatchThreadNames: append([]string(nil), p.Manifest.MatchThreadNames...),
			MatchKeywords:    append([]string(nil), p.Manifest.MatchKeywords...),
			ExclusiveThread:  p.Manifest.ExclusiveThread,
		}
	}
	return out
}

// SystemPromptAddendum returns SOUL.md and SKILL.md snippets contributed by L1 declarative packs for agentName.
func (h *Host) SystemPromptAddendum(agentName string) string {
	needle := strings.TrimSpace(agentName)
	var sections []string
	for _, p := range h.packs {
		isOwner := p.AgentName != "" && strings.EqualFold(p.AgentName, needle)
		isAttached := packAttachesTo(p.AttachTo, needle)
		if !isOwner && !isAttached {
			continue
		}
		if isOwner && p.SoulContent != "" {
			sections = append(sections, p.SoulContent)
		}
		for _, sk := range p.SkillContents {
			if sk != "" {
				sections = append(sections, fmt.Sprintf("## Plugin Skill (%s)\n\n%s", p.Manifest.Name, sk))
			}
		}
	}
	return strings.Join(sections, "\n\n---\n\n")
}

func packAttachesTo(targets []string, agentName string) bool {
	for _, t := range targets {
		trimmed := strings.TrimSpace(t)
		if trimmed == "*" || strings.EqualFold(trimmed, agentName) {
			return true
		}
	}
	return false
}
