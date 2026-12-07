package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// DefaultGraduateMinHits is the Rule-of-Three threshold of distinct request_id hits before graduating a note to L1 SKILL.md.
const DefaultGraduateMinHits = 3

var reValidPackSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)

// GraduateRequest configures Rule-of-Three candidate discovery or explicit note graduation queueing.
type GraduateRequest struct {
	VaultID     string
	NoteRelPath string
	MinHits     int
	ActorID     string
}

// GraduateCandidate describes one published note queued (or eligible) for L1 SKILL.md graduation.
type GraduateCandidate struct {
	VaultID           string `json:"vault_id"`
	NoteID            string `json:"note_id"`
	RelPath           string `json:"rel_path"`
	Title             string `json:"title"`
	ContentSHA256     string `json:"content_sha256"`
	PackSlug          string `json:"pack_slug"`
	DistinctHits      int64  `json:"distinct_hits"`
	ApprovalID        string `json:"approval_id,omitempty"`
	TargetFingerprint string `json:"target_fingerprint,omitempty"`
	AlreadyPending    bool   `json:"already_pending,omitempty"`
}

// GraduatePlan summarizes the graduation candidates queued for human approval.
type GraduatePlan struct {
	VaultID string              `json:"vault_id,omitempty"`
	MinHits int                 `json:"min_hits"`
	Queued  []GraduateCandidate `json:"queued"`
}

// ExecuteGraduateRequest carries verified approval parameters for writing a graduated L1 declarative skill pack.
type ExecuteGraduateRequest struct {
	ApprovalID     string
	VaultID        string
	NoteID         string
	RelPath        string
	NoteSHA256     string
	PackSlug       string
	PluginsDir     string
	PromptFallback string
	ActorID        string
	AllowOverwrite bool
}

// ExecuteGraduateResult captures the generated L1 declarative skill pack paths.
type ExecuteGraduateResult struct {
	VaultID      string `json:"vault_id,omitempty"`
	NoteID       string `json:"note_id"`
	RelPath      string `json:"rel_path,omitempty"`
	PackSlug     string `json:"pack_slug"`
	PackDir      string `json:"pack_dir"`
	ManifestPath string `json:"manifest_path"`
	SkillPath    string `json:"skill_path"`
}

// GenerateIndex writes or updates the compact `_index.md` catalog at the root of vaultID
// listing active published notes as deterministic 1-line entries (`- [[<rel_path>]] — <title>: <1-sentence summary> [tags]`).
func (g *Governor) GenerateIndex(ctx context.Context, vaultID, actor string) (IndexResult, error) {
	if g == nil {
		return IndexResult{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	vault, vCfg, err := g.resolveVault(vaultID)
	if err != nil {
		return IndexResult{}, err
	}
	draftsDir, publishedDir, err := resolveVaultDirs(vCfg)
	if err != nil {
		return IndexResult{}, err
	}
	if g.syncer != nil {
		if _, syncErr := g.syncer.SyncVault(ctx, vault, false); syncErr != nil {
			logger.Warn(ctx, "fail-open kb sync before index generation failed",
				zap.String("vault_id", vault.ID()),
				zap.String("error", logger.RedactSecrets(syncErr.Error())),
			)
		}
	}

	files, err := vault.ListFiles(ctx)
	if err != nil {
		return IndexResult{}, err
	}

	type catalogRow struct {
		relPath string
		line    string
	}
	today := time.Now().UTC().Format(dateLayoutISO)
	rows := make([]catalogRow, 0, len(files))

	for _, f := range files {
		if IsCatalogIndexPath(f.RelPath) {
			continue
		}
		if draftsDir != publishedDir && isPathInsideDir(f.RelPath, draftsDir) {
			continue
		}
		vf := f
		if len(vf.Content) == 0 {
			loaded, readErr := vault.ReadFile(ctx, f.RelPath)
			if readErr != nil {
				continue
			}
			vf = loaded
		}
		doc, parseErr := ParseDocument(vf.Content)
		if parseErr != nil {
			continue
		}
		status := strings.TrimSpace(doc.Frontmatter.Status)
		if status == "" {
			status = store.KBStatusPublished
		}
		if status != store.KBStatusPublished {
			continue
		}
		tier := strings.TrimSpace(doc.Frontmatter.CurationTier)
		if tier == store.KBTierRawCandidate || tier == store.KBTierSuperseded {
			continue
		}
		if vu := strings.TrimSpace(doc.Frontmatter.ValidUntil); vu != "" && vu < today {
			continue
		}

		title := strings.TrimSpace(doc.Frontmatter.Title)
		if title == "" {
			title = extractFirstMarkdownHeading(doc.Body)
		}
		if title == "" {
			title = filenameStem(vf.RelPath)
		}
		summary := firstSentence(doc.Frontmatter.Summary, 120)
		if summary == "" {
			summary = firstSentence(stripMarkdownHeadings(doc.Body), 120)
		}

		var line strings.Builder
		fmt.Fprintf(&line, "- [[%s]] — %s", vf.RelPath, title)
		if summary != "" {
			fmt.Fprintf(&line, ": %s", summary)
		}
		if len(doc.Frontmatter.Tags) > 0 {
			cleanedTags := make([]string, 0, len(doc.Frontmatter.Tags))
			for _, t := range doc.Frontmatter.Tags {
				if trimmed := strings.TrimSpace(t); trimmed != "" {
					cleanedTags = append(cleanedTags, trimmed)
				}
			}
			if len(cleanedTags) > 0 {
				fmt.Fprintf(&line, " [%s]", strings.Join(cleanedTags, ", "))
			}
		}
		rows = append(rows, catalogRow{relPath: vf.RelPath, line: line.String()})
	}

	sort.Slice(rows, func(i, j int) bool {
		return rows[i].relPath < rows[j].relPath
	})

	var body strings.Builder
	fmt.Fprintf(&body, "\n# Knowledge Index (%s)\n\n", vault.ID())
	if len(rows) == 0 {
		body.WriteString("_No published notes indexed yet._\n")
	} else {
		for _, r := range rows {
			body.WriteString(r.line)
			body.WriteByte('\n')
		}
	}

	indexDoc := Document{
		Body:       body.String(),
		LineEnding: defaultLineEnding,
	}
	if err := indexDoc.SetFields(map[string]any{
		FMKeyTitle:   fmt.Sprintf("Knowledge Index (%s)", vault.ID()),
		FMKeyStatus:  store.KBStatusPublished,
		FMKeySummary: "Compact first-hop catalog of published knowledge vault notes.",
	}); err != nil {
		return IndexResult{}, err
	}
	rendered, err := indexDoc.Render()
	if err != nil {
		return IndexResult{}, err
	}

	effActor := nonEmptyStr(actor, defaultActorOperator)
	wb, err := vault.ApplyMutations(ctx, []VaultMutation{
		{
			Kind:    MutationWrite,
			RelPath: CatalogIndexRelPath,
			Content: rendered,
			Reason:  "kb.index",
			Author:  effActor,
		},
	})
	if err != nil {
		return IndexResult{}, err
	}

	return IndexResult{
		VaultID:      vault.ID(),
		IndexRelPath: CatalogIndexRelPath,
		EntryCount:   len(rows),
		Ref:          wb.Ref,
		Mode:         wb.Mode,
		Writeback:    wb,
	}, nil
}

// QueueGraduations identifies published notes meeting the Rule-of-Three distinct request_id hit threshold
// (or an explicitly targeted --note) and queues human-in-the-loop ApprovalKindKBGraduate approvals.
func (g *Governor) QueueGraduations(ctx context.Context, req GraduateRequest) (GraduatePlan, error) {
	if g == nil || g.store == nil {
		return GraduatePlan{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor requires initialized store")
	}
	ks := g.resolveKnowledgeStore()
	if ks == nil {
		return GraduatePlan{}, errcode.ErrConfigInvalid.WithMsg("knowledge store is required for skill graduation")
	}

	minHits := req.MinHits
	if minHits <= 0 {
		minHits = DefaultGraduateMinHits
	}

	var selectedVaults []VaultProvider
	trimmedVault := strings.TrimSpace(req.VaultID)
	if trimmedVault != "" || strings.TrimSpace(req.NoteRelPath) != "" {
		v, _, err := g.resolveVault(trimmedVault)
		if err != nil {
			return GraduatePlan{}, err
		}
		selectedVaults = []VaultProvider{v}
		trimmedVault = v.ID()
	} else {
		for _, id := range g.vaultOrder {
			if v := g.vaults[id]; v != nil {
				selectedVaults = append(selectedVaults, v)
			}
		}
	}

	existingPending, _ := g.store.ListApprovals(ctx, store.ApprovalPending, 200)
	pendingByFP := make(map[string]store.Approval, len(existingPending))
	for _, apr := range existingPending {
		if strings.EqualFold(apr.Kind, store.ApprovalKindKBGraduate) && apr.TargetFingerprint != "" {
			pendingByFP[apr.TargetFingerprint] = apr
		}
	}

	plan := GraduatePlan{
		VaultID: trimmedVault,
		MinHits: minHits,
		Queued:  []GraduateCandidate{},
	}
	explicitNote := strings.TrimSpace(req.NoteRelPath)
	if explicitNote != "" {
		normRel, err := NormalizeRelPath(explicitNote)
		if err != nil {
			return GraduatePlan{}, err
		}
		explicitNote = normRel
	}

	actor := nonEmptyStr(req.ActorID, defaultActorOperator)
	reqID := logger.RequestIDFromContext(ctx)

	for _, vault := range selectedVaults {
		if g.syncer != nil {
			_, _ = g.syncer.SyncVault(ctx, vault, false)
		}
		hitMap, err := ks.ListKBNoteDistinctRequestHits(ctx, vault.ID())
		if err != nil {
			return GraduatePlan{}, err
		}

		var notes []store.KBNote
		if explicitNote != "" {
			note, found, getErr := ks.GetKBNote(ctx, vault.ID(), explicitNote)
			if getErr != nil {
				return GraduatePlan{}, getErr
			}
			if !found {
				return GraduatePlan{}, errcode.ErrTaskNotFound.WithMsg(fmt.Sprintf("knowledge note %q not found in vault %q", explicitNote, vault.ID()))
			}
			if note.Status != store.KBStatusPublished {
				return GraduatePlan{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("only published notes can graduate to L1 skills (status=%q)", note.Status))
			}
			notes = []store.KBNote{note}
		} else {
			allNotes, listErr := ks.ListKBNotes(ctx, vault.ID())
			if listErr != nil {
				return GraduatePlan{}, listErr
			}
			for _, n := range allNotes {
				if n.Status != store.KBStatusPublished || IsCatalogIndexPath(n.RelPath) {
					continue
				}
				if hitMap[n.ID] >= int64(minHits) {
					notes = append(notes, n)
				}
			}
			sort.Slice(notes, func(i, j int) bool {
				hi, hj := hitMap[notes[i].ID], hitMap[notes[j].ID]
				if hi != hj {
					return hi > hj
				}
				return notes[i].RelPath < notes[j].RelPath
			})
		}

		for _, n := range notes {
			vf, readErr := vault.ReadFile(ctx, n.RelPath)
			if readErr != nil {
				if explicitNote != "" {
					return GraduatePlan{}, readErr
				}
				continue
			}
			sha := ComputeSHA256Hex(vf.Content)
			packSlug := DeriveSkillPackSlug(n.RelPath, n.ID)

			payload := store.ApprovalPayload{
				Repo:   vault.ID(),
				Prompt: string(vf.Content),
				Metadata: map[string]string{
					store.ApprovalMetaVaultID:     vault.ID(),
					store.ApprovalMetaNoteID:      n.ID,
					store.ApprovalMetaNoteRelPath: n.RelPath,
					store.ApprovalMetaNoteSHA256:  sha,
					store.ApprovalMetaPackSlug:    packSlug,
				},
			}
			fp := store.ComputeApprovalTargetFingerprint(store.ApprovalKindKBGraduate, vault.ID(), payload)
			if existing, dup := pendingByFP[fp]; dup {
				plan.Queued = append(plan.Queued, GraduateCandidate{
					VaultID:           vault.ID(),
					NoteID:            n.ID,
					RelPath:           n.RelPath,
					Title:             n.Title,
					ContentSHA256:     sha,
					PackSlug:          packSlug,
					DistinctHits:      hitMap[n.ID],
					ApprovalID:        existing.ID,
					TargetFingerprint: fp,
					AlreadyPending:    true,
				})
				continue
			}

			rawPayload, mErr := json.Marshal(payload)
			if mErr != nil {
				return GraduatePlan{}, errcode.ErrInternal.Wrap(mErr)
			}
			subject := fmt.Sprintf("Graduate KB note %s -> L1 skill pack %s", n.RelPath, packSlug)
			apr, createErr := g.store.CreateApproval(ctx, store.Approval{
				Kind:              store.ApprovalKindKBGraduate,
				TargetAgent:       vault.ID(),
				Subject:           subject,
				PayloadJSON:       string(rawPayload),
				TargetFingerprint: fp,
				RequestID:         reqID,
			})
			if createErr != nil {
				return GraduatePlan{}, createErr
			}
			_ = g.store.RecordAudit(ctx, store.AuditEntry{
				RequestID: reqID,
				Actor:     actor,
				Action:    "approval.request",
				Target:    apr.ID,
				Status:    store.ApprovalPending,
				Summary:   subject,
			})
			plan.Queued = append(plan.Queued, GraduateCandidate{
				VaultID:           vault.ID(),
				NoteID:            n.ID,
				RelPath:           n.RelPath,
				Title:             n.Title,
				ContentSHA256:     sha,
				PackSlug:          packSlug,
				DistinctHits:      hitMap[n.ID],
				ApprovalID:        apr.ID,
				TargetFingerprint: fp,
			})
		}
	}
	return plan, nil
}

// VerifyGraduation validates the source note's on-disk SHA-256 and target pluginsDir/packSlug confinement before approval transition.
func (g *Governor) VerifyGraduation(ctx context.Context, req ExecuteGraduateRequest) error {
	_, _, err := g.prepareGraduationContent(ctx, req)
	if err != nil {
		return err
	}
	_, err = ValidateConfinedSkillPackTarget(req.PluginsDir, req.PackSlug, req.AllowOverwrite, false)
	return err
}

// ExecuteGraduation verifies source integrity and writes a confined L1 declarative plugin pack (`plugin.yaml` + `SKILL.md`).
func (g *Governor) ExecuteGraduation(ctx context.Context, req ExecuteGraduateRequest) (ExecuteGraduateResult, error) {
	rawContent, doc, err := g.prepareGraduationContent(ctx, req)
	if err != nil {
		return ExecuteGraduateResult{}, err
	}
	title := strings.TrimSpace(doc.Frontmatter.Title)
	if title == "" {
		title = extractFirstMarkdownHeading(doc.Body)
	}
	if title == "" {
		title = req.PackSlug
	}
	summary := firstSentence(doc.Frontmatter.Summary, 160)
	if summary == "" {
		summary = fmt.Sprintf("Graduated L1 operational skill from knowledge note %s.", nonEmptyStr(req.RelPath, req.NoteID))
	}
	skillBody := strings.TrimSpace(doc.Body)
	if skillBody == "" {
		skillBody = strings.TrimSpace(string(rawContent))
	}

	packDir, manifestPath, skillPath, err := WriteConfinedSkillPack(
		req.PluginsDir,
		req.PackSlug,
		title,
		summary,
		req.VaultID,
		req.RelPath,
		skillBody,
		req.AllowOverwrite,
	)
	if err != nil {
		return ExecuteGraduateResult{}, err
	}
	return ExecuteGraduateResult{
		VaultID:      strings.TrimSpace(req.VaultID),
		NoteID:       strings.TrimSpace(req.NoteID),
		RelPath:      strings.TrimSpace(req.RelPath),
		PackSlug:     strings.TrimSpace(req.PackSlug),
		PackDir:      packDir,
		ManifestPath: manifestPath,
		SkillPath:    skillPath,
	}, nil
}

func (g *Governor) prepareGraduationContent(ctx context.Context, req ExecuteGraduateRequest) ([]byte, Document, error) {
	if g == nil {
		return nil, Document{}, errcode.ErrConfigInvalid.WithMsg("knowledge governor is not configured")
	}
	packSlug := strings.TrimSpace(req.PackSlug)
	if !IsValidSkillPackSlug(packSlug) {
		return nil, Document{}, errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid skill pack slug %q", packSlug))
	}

	var rawContent []byte
	switch {
	case strings.TrimSpace(req.RelPath) != "":
		vault, _, err := g.resolveVault(req.VaultID)
		if err != nil {
			return nil, Document{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
		}
		cleanRel, err := NormalizeRelPath(req.RelPath)
		if err != nil {
			return nil, Document{}, errcode.ErrEffectRejected.WithMsg(err.Error()).Wrap(err)
		}
		vf, err := vault.ReadFile(ctx, cleanRel)
		if err != nil {
			return nil, Document{}, errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("source note %q is missing or unreadable", cleanRel)).Wrap(err)
		}
		rawContent = vf.Content
	case strings.TrimSpace(req.PromptFallback) != "":
		rawContent = []byte(req.PromptFallback)
	default:
		return nil, Document{}, errcode.ErrParamMissing.WithMsg("note rel_path or content is required for graduation")
	}

	if expectedSHA := strings.TrimSpace(req.NoteSHA256); expectedSHA != "" {
		actualSHA := ComputeSHA256Hex(rawContent)
		if !strings.EqualFold(expectedSHA, actualSHA) {
			return nil, Document{}, errcode.ErrFingerprintMismatch.WithMsg(
				fmt.Sprintf("source note %q changed on disk after approval was queued (expected sha256 %s, got %s)", req.RelPath, expectedSHA, actualSHA),
			)
		}
	}

	doc, err := ParseDocument(rawContent)
	if err != nil {
		doc = Document{Body: string(rawContent)}
	}
	return rawContent, doc, nil
}

func (g *Governor) resolveKnowledgeStore() store.KnowledgeStore {
	if g == nil {
		return nil
	}
	if ks, ok := g.store.(store.KnowledgeStore); ok && !store.IsNil(ks) {
		return ks
	}
	if g.searcher != nil && !store.IsNil(g.searcher.store) {
		return g.searcher.store
	}
	return nil
}

// DeriveSkillPackSlug builds a deterministic confined L1 pack slug from a note path and ID.
func DeriveSkillPackSlug(relPath, noteID string) string {
	stem := slugifyFilename(filenameStem(relPath))
	shortID := strings.ToLower(strings.TrimSpace(noteID))
	if len(shortID) > 6 {
		shortID = shortID[:6]
	}
	var slug string
	if shortID != "" {
		slug = fmt.Sprintf("kb-skill-%s-%s", stem, shortID)
	} else {
		slug = fmt.Sprintf("kb-skill-%s", stem)
	}
	if len(slug) > 62 {
		slug = strings.TrimRight(slug[:62], "-_")
	}
	return slug
}

// IsValidSkillPackSlug reports whether slug is a safe confined single-segment plugin directory name.
func IsValidSkillPackSlug(slug string) bool {
	return reValidPackSlug.MatchString(strings.TrimSpace(slug))
}

// ValidateConfinedSkillPackTarget verifies pluginsDir and packSlug contain no symlinks or .. escapes via os.Lstat.
func ValidateConfinedSkillPackTarget(pluginsDir, packSlug string, allowOverwrite, createDirs bool) (string, error) {
	slug := strings.TrimSpace(packSlug)
	if !IsValidSkillPackSlug(slug) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("invalid L1 skill pack slug %q", slug))
	}
	rawPlugins := strings.TrimSpace(pluginsDir)
	if rawPlugins == "" {
		return "", errcode.ErrConfigInvalid.WithMsg("workspace.plugins_dir is required for L1 skill graduation")
	}
	absPlugins, err := filepath.Abs(rawPlugins)
	if err != nil {
		return "", errcode.ErrConfigInvalid.Wrap(err)
	}

	if info, lstatErr := os.Lstat(absPlugins); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir must not be a symlink")
		}
		if !info.IsDir() {
			return "", errcode.ErrConfigInvalid.WithMsg("workspace plugins_dir is not a directory")
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if parentInfo, pErr := os.Lstat(filepath.Dir(absPlugins)); pErr == nil && parentInfo.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir parent must not be a symlink")
		}
		if createDirs {
			if mkErr := os.MkdirAll(absPlugins, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
			chk, chkErr := os.Lstat(absPlugins)
			if chkErr != nil || chk.Mode()&os.ModeSymlink != 0 || !chk.IsDir() {
				return "", errcode.ErrPluginInvalid.WithMsg("workspace plugins_dir failed post-create lstat confinement check")
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	packDir := filepath.Clean(filepath.Join(absPlugins, slug))
	rel, relErr := filepath.Rel(absPlugins, packDir)
	if relErr != nil || rel != slug || strings.Contains(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack_slug %q escapes plugins_dir", slug))
	}

	if pInfo, lstatErr := os.Lstat(packDir); lstatErr == nil {
		if pInfo.Mode()&os.ModeSymlink != 0 {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target pack directory %q must not be a symlink", slug))
		}
		if !pInfo.IsDir() {
			return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("target pack path %q is not a directory", slug))
		}
	} else if errors.Is(lstatErr, os.ErrNotExist) {
		if createDirs {
			if mkErr := os.Mkdir(packDir, 0o750); mkErr != nil {
				return "", errcode.ErrInternal.Wrap(mkErr)
			}
		}
	} else {
		return "", errcode.ErrInternal.Wrap(lstatErr)
	}

	for _, fileName := range []string{"plugin.yaml", "SKILL.md"} {
		fp := filepath.Join(packDir, fileName)
		if fInfo, fErr := os.Lstat(fp); fErr == nil {
			if fInfo.Mode()&os.ModeSymlink != 0 || fInfo.IsDir() {
				return "", errcode.ErrPluginInvalid.WithMsg(fmt.Sprintf("pack file %q must be a regular file, not a symlink or directory", fileName))
			}
			if !allowOverwrite {
				return "", errcode.ErrEffectRejected.WithMsg(fmt.Sprintf("L1 skill pack %q already exists (%s); pass --overwrite to replace", slug, fileName))
			}
		} else if !errors.Is(fErr, os.ErrNotExist) {
			return "", errcode.ErrInternal.Wrap(fErr)
		}
	}
	return packDir, nil
}

// WriteConfinedSkillPack atomically writes plugin.yaml and SKILL.md inside `<pluginsDir>/<packSlug>/` after os.Lstat confinement validation.
func WriteConfinedSkillPack(
	pluginsDir, packSlug, title, description, vaultID, sourceRelPath, skillBody string,
	allowOverwrite bool,
) (packDir, manifestPath, skillPath string, err error) {
	packDir, err = ValidateConfinedSkillPackTarget(pluginsDir, packSlug, allowOverwrite, true)
	if err != nil {
		return "", "", "", err
	}

	manifest := sdk.PluginManifest{
		APIVersion:  "xtwin.io/v1alpha1",
		Name:        strings.TrimSpace(packSlug),
		Version:     "0.1.0",
		Kind:        sdk.PluginKindPack,
		Transport:   sdk.TransportDeclarative,
		Description: sanitizeDraftText(description),
		SkillFiles:  []string{"SKILL.md"},
		AttachTo:    []string{"*"},
	}
	var mfBuf bytes.Buffer
	enc := yaml.NewEncoder(&mfBuf)
	enc.SetIndent(2)
	if encErr := enc.Encode(manifest); encErr != nil {
		_ = enc.Close()
		return "", "", "", errcode.ErrInternal.Wrap(encErr)
	}
	if closeErr := enc.Close(); closeErr != nil {
		return "", "", "", errcode.ErrInternal.Wrap(closeErr)
	}

	var skBuf strings.Builder
	fmt.Fprintf(&skBuf, "# %s\n\n", strings.TrimSpace(sanitizeDraftText(title)))
	if strings.TrimSpace(sourceRelPath) != "" {
		if strings.TrimSpace(vaultID) != "" {
			fmt.Fprintf(&skBuf, "> Graduated from knowledge vault `%s` note `%s`.\n\n", sanitizeDraftText(vaultID), sanitizeDraftText(sourceRelPath))
		} else {
			fmt.Fprintf(&skBuf, "> Graduated from knowledge note `%s`.\n\n", sanitizeDraftText(sourceRelPath))
		}
	}
	skBuf.WriteString(strings.TrimSpace(sanitizeDraftText(skillBody)))
	skBuf.WriteByte('\n')

	manifestPath = filepath.Join(packDir, "plugin.yaml")
	skillPath = filepath.Join(packDir, "SKILL.md")
	if err := atomicWriteRegularFile(packDir, manifestPath, mfBuf.Bytes()); err != nil {
		return "", "", "", err
	}
	if err := atomicWriteRegularFile(packDir, skillPath, []byte(skBuf.String())); err != nil {
		return "", "", "", err
	}
	return packDir, manifestPath, skillPath, nil
}

func atomicWriteRegularFile(dir, destPath string, data []byte) error {
	if info, err := os.Lstat(destPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			return errcode.ErrPluginInvalid.WithMsg("refusing to overwrite symlink or directory")
		}
	}
	tmpFile, err := os.CreateTemp(dir, ".xtwin-pack-*.tmp")
	if err != nil {
		return errcode.ErrInternal.Wrap(err)
	}
	tmpName := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if chmodErr := tmpFile.Chmod(0o600); chmodErr != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.Wrap(chmodErr)
	}
	if _, writeErr := tmpFile.Write(data); writeErr != nil {
		_ = tmpFile.Close()
		return errcode.ErrInternal.Wrap(writeErr)
	}
	if closeErr := tmpFile.Close(); closeErr != nil {
		return errcode.ErrInternal.Wrap(closeErr)
	}
	if renameErr := os.Rename(tmpName, destPath); renameErr != nil {
		return errcode.ErrInternal.Wrap(renameErr)
	}
	cleanup = false
	return nil
}

func firstSentence(raw string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if collapsed == "" {
		return ""
	}
	for i, r := range collapsed {
		if r == '.' || r == '!' || r == '?' || r == '。' || r == '！' || r == '？' {
			nextIdx := i + len(string(r))
			if nextIdx == len(collapsed) || collapsed[nextIdx] == ' ' {
				return truncateRunes(strings.TrimSpace(collapsed[:nextIdx]), maxRunes)
			}
		}
	}
	return truncateRunes(collapsed, maxRunes)
}

func stripMarkdownHeadings(body string) string {
	lines := make([]string, 0, 3)
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") || strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			continue
		}
		lines = append(lines, trim)
		if len(lines) >= 3 {
			break
		}
	}
	return strings.Join(lines, " ")
}
