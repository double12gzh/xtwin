package knowledge

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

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
	return gitutil.CleanGitEnv(base)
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
