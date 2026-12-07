package forge

import (
	"os"
	"strings"

	"github.com/double12gzh/xtwin/internal/config"
)

const (
	coAuthorTrailerPrefix     = "Co-Authored-By:"
	coWorkTreeInTrailerPrefix = "Co-WorkTree-In:"
)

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

// SanitizeForgeMarkdown normalizes CRLF, bare CR, and Unicode line/paragraph separators
// (\u2028/\u2029) to LF, then scans each line start (after optional horizontal whitespace
// and markdown blockquote '>' markers) for dangerous GitLab/GitHub slash quick actions,
// neutralizing them with a leading backslash. It preserves mid-line slash tokens and
// filesystem paths, is idempotent, and returns the sanitized markdown along with the
// deduplicated list of neutralized command names.
func SanitizeForgeMarkdown(text string) (string, []string) {
	if text == "" {
		return "", nil
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	normalized = strings.ReplaceAll(normalized, "\u2028", "\n")
	normalized = strings.ReplaceAll(normalized, "\u2029", "\n")
	changed := normalized != text

	lines := strings.Split(normalized, "\n")
	var blocked []string
	seen := make(map[string]struct{})

	for i, line := range lines {
		prefixEnd := 0
		for prefixEnd < len(line) && (line[prefixEnd] == ' ' || line[prefixEnd] == '\t' || line[prefixEnd] == '>') {
			prefixEnd++
		}
		rest := line[prefixEnd:]
		if rest == "" || rest[0] != '/' {
			continue
		}
		cmdEnd := 1
		for cmdEnd < len(rest) && rest[cmdEnd] != ' ' && rest[cmdEnd] != '\t' {
			cmdEnd++
		}
		cmd := strings.ToLower(rest[:cmdEnd])
		if _, dangerous := dangerousQuickActions[cmd]; !dangerous {
			continue
		}
		lines[i] = line[:prefixEnd] + `\` + rest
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

// NormalizeCoAuthorTrailer canonicalizes a Co-Authored-By trailer value.
func NormalizeCoAuthorTrailer(raw string) string {
	return normalizeTrailerLine(raw, coAuthorTrailerPrefix)
}

// NormalizeCoWorkTreeInTrailer canonicalizes a Co-WorkTree-In trailer value.
func NormalizeCoWorkTreeInTrailer(raw string) string {
	return normalizeTrailerLine(raw, coWorkTreeInTrailerPrefix)
}

func normalizeTrailerLine(raw, prefix string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return ""
	}
	val = strings.NewReplacer("\r", " ", "\n", " ", "\u2028", " ", "\u2029", " ").Replace(val)
	val = strings.TrimSpace(val)
	if strings.HasPrefix(strings.ToLower(val), strings.ToLower(prefix)) {
		rest := strings.TrimSpace(val[len(prefix):])
		if rest == "" {
			return ""
		}
		return prefix + " " + rest
	}
	return prefix + " " + val
}

// ResolveTrailers resolves canonical Co-Authored-By and Co-WorkTree-In trailers from
// explicit values, RepoConfig, supplied env map, RepoConfig.Env, and process env.
func ResolveTrailers(repoCfg config.RepoConfig, explicitWorktree, explicitCoAuthor string, env map[string]string) (coAuthor, coWorkTreeIn string) {
	rawAuthor := firstNonEmpty(
		explicitCoAuthor,
		repoCfg.CoAuthoredBy,
		lookupEnvValue(env, repoCfg.Env, "XTWIN_CO_AUTHORED_BY", "CO_AUTHORED_BY"),
	)
	rawWT := firstNonEmpty(
		explicitWorktree,
		repoCfg.CoWorkTreeIn,
		lookupEnvValue(env, repoCfg.Env, "XTWIN_CO_WORKTREE_IN", "CO_WORKTREE_IN"),
	)
	return NormalizeCoAuthorTrailer(rawAuthor), NormalizeCoWorkTreeInTrailer(rawWT)
}

// EnsureMRTrailers idempotently appends configured Co-WorkTree-In and Co-Authored-By trailers
// to a pull/merge request description when non-empty and not already present.
func EnsureMRTrailers(body string, repoCfg config.RepoConfig, explicitWorktree, explicitCoAuthor string, env map[string]string) string {
	coAuthor, coWorkTreeIn := ResolveTrailers(repoCfg, explicitWorktree, explicitCoAuthor, env)
	return appendMissingTrailers(body, coWorkTreeIn, coAuthor)
}

// EnsureCommitTrailers idempotently appends configured Co-WorkTree-In and Co-Authored-By trailers
// to a Git commit message when non-empty and not already present.
func EnsureCommitTrailers(msg string, repoCfg config.RepoConfig, explicitWorktree, explicitCoAuthor string, env map[string]string) string {
	coAuthor, coWorkTreeIn := ResolveTrailers(repoCfg, explicitWorktree, explicitCoAuthor, env)
	normalized := strings.ReplaceAll(strings.ReplaceAll(msg, "\r\n", "\n"), "\r", "\n")
	subject, rest, _ := strings.Cut(normalized, "\n")
	subject = strings.TrimSpace(subject)
	if subject == "" {
		subject = "chore(runtime): controlled candidate"
	}
	body := appendMissingTrailers(strings.TrimSpace(rest), coWorkTreeIn, coAuthor)
	if body == "" {
		return subject
	}
	return subject + "\n\n" + body
}

func appendMissingTrailers(text, coWorkTreeIn, coAuthor string) string {
	trimmed := strings.TrimRight(text, " \t\r\n")
	lower := strings.ToLower(trimmed)
	var trailers []string
	if coWorkTreeIn != "" && !strings.Contains(lower, strings.ToLower(coWorkTreeInTrailerPrefix)) {
		trailers = append(trailers, coWorkTreeIn)
	}
	if coAuthor != "" && !strings.Contains(lower, strings.ToLower(coAuthor)) {
		trailers = append(trailers, coAuthor)
	}
	if len(trailers) == 0 {
		return text
	}
	if strings.TrimSpace(trimmed) == "" {
		return strings.Join(trailers, "\n")
	}
	return trimmed + "\n\n" + strings.Join(trailers, "\n")
}

func lookupEnvValue(overrideEnv, repoEnv map[string]string, keys ...string) string {
	for _, key := range keys {
		if overrideEnv != nil {
			if v := strings.TrimSpace(overrideEnv[key]); v != "" {
				return v
			}
		}
		if repoEnv != nil {
			if v := strings.TrimSpace(repoEnv[key]); v != "" {
				return v
			}
		}
		if overrideEnv == nil {
			if v := strings.TrimSpace(os.Getenv(key)); v != "" {
				return v
			}
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
