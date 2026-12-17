package orchsync

import (
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// PersonaSeparator joins SOUL and MEMORY sections, matching config.ReadAgentSoul.
const PersonaSeparator = "\n\n---\n\n"

// RenderPersona renders an agent persona with config.ReadAgentSoul semantics: trimmed SOUL
// content with `{{fragment:<name>}}` directives expanded, followed by PersonaSeparator and the
// trimmed MEMORY content when memoryPath is set and the file exists with non-empty content.
// Paths must resolve inside wsAbs. Problems are returned as drift items for roleKey.
func RenderPersona(wsAbs, roleKey, soulPath, memoryPath string, fragmentDirs []string) (string, []sdk.DriftItem) {
	var issues []sdk.DriftItem
	var parts []string

	soulRaw, err := readConfinedFile(wsAbs, soulPath)
	if err != nil {
		issues = append(issues, sdk.DriftItem{
			Kind:   "missing_soul",
			Target: roleKey,
			Detail: fmt.Sprintf("Missing or invalid SOUL file %s: %v", soulPath, err),
		})
	} else if soul := strings.TrimSpace(soulRaw); soul != "" {
		expanded, expErr := config.ExpandPromptFragments(soul, fragmentDirs...)
		if expErr != nil {
			issues = append(issues, sdk.DriftItem{
				Kind:   "invalid_soul_fragments",
				Target: roleKey,
				Detail: expErr.Error(),
			})
			expanded = soul
		}
		parts = append(parts, expanded)
	}

	if mem := strings.TrimSpace(memoryPath); mem != "" {
		target, tErr := confinedTarget(wsAbs, mem)
		switch {
		case tErr != nil:
			issues = append(issues, sdk.DriftItem{
				Kind:   "invalid_memory_file",
				Target: roleKey,
				Detail: tErr.Error(),
			})
		case !pathExists(target):
			// Missing MEMORY is optional, mirroring config.ReadAgentSoul.
		default:
			memRaw, rErr := readConfinedFile(wsAbs, mem)
			if rErr != nil {
				issues = append(issues, sdk.DriftItem{
					Kind:   "invalid_memory_file",
					Target: roleKey,
					Detail: rErr.Error(),
				})
			} else if memText := strings.TrimSpace(memRaw); memText != "" {
				parts = append(parts, memText)
			}
		}
	}
	return strings.Join(parts, PersonaSeparator), issues
}
