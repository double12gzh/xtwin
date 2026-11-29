package forge

import "strings"

var dangerousQuickActions = map[string]struct{}{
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

// SanitizeForgeMarkdown scans each line start (after optional horizontal whitespace) for
// dangerous GitLab/GitHub slash quick actions and neutralizes them with a leading backslash.
// It preserves mid-line slash tokens and filesystem paths, is idempotent, and returns the
// sanitized markdown along with the deduplicated list of neutralized command names.
func SanitizeForgeMarkdown(text string) (string, []string) {
	if text == "" {
		return "", nil
	}

	lines := strings.Split(text, "\n")
	var blocked []string
	seen := make(map[string]struct{})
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
		if _, dangerous := dangerousQuickActions[cmd]; !dangerous {
			continue
		}
		lines[i] = line[:wsEnd] + `\` + rest
		changed = true
		if _, ok := seen[cmd]; !ok {
			seen[cmd] = struct{}{}
			blocked = append(blocked, cmd)
		}
	}

	if !changed {
		return text, nil
	}
	return strings.Join(lines, "\n"), blocked
}
