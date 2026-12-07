package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/double12gzh/xtwin/internal/gitutil"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// ToolNameTaskHandoff is the qualified built-in tool name for guarded multi-agent task handoff.
const (
	ToolNameTaskHandoff = "task__handoff"
	toolActionHandoff   = "handoff"

	handoffRoleImplement = "implement"
	handoffRoleReview    = "review"

	execStatusComplete = "complete"
	execStatusRejected = "rejected"

	// ReviewRiskLow, ReviewRiskHigh, and ReviewRiskXHigh classify changed-file review risk.
	ReviewRiskLow   = "low"
	ReviewRiskHigh  = "high"
	ReviewRiskXHigh = "xhigh"

	defaultBareGitMaxPatchBytes = 256 * 1024
)

var (
	reHighRiskReviewPath = regexp.MustCompile(
		`(?i)(?:^|/)(?:auth|security|secret|credential|rbac|permission|policy_guard|command_guard|` +
			`handoff|outbox|approval|worktree_isolation|deploy|release|rollback|` +
			`migration|migrations/|schema|dockerfile|docker-compose|\.githooks/|\.github/workflows/|daemon/|service/|routes\.json|sync-manifest\.json)` +
			`|\.(?:sql|env)$`,
	)
	reDocsOnlyReviewPath = regexp.MustCompile(`(?i)(?:\.(?:md|txt|rst|adoc)$|(?:^|/)docs/)`)
)

// TaskHandoffToolProvider exposes `task__handoff(task_id, to_agent, summary, commit_sha, role, verdict)`.
type TaskHandoffToolProvider struct {
	tasks   store.TaskStore
	audits  store.AuditStore
	maxHops int
}

// NewTaskHandoffToolProvider constructs a concurrency-safe TaskHandoffToolProvider.
func NewTaskHandoffToolProvider(tasks store.TaskStore, audits store.AuditStore, maxHops int) *TaskHandoffToolProvider {
	if store.IsNil(tasks) {
		return nil
	}
	if maxHops <= 0 {
		maxHops = 8
	}
	return &TaskHandoffToolProvider{
		tasks:   tasks,
		audits:  audits,
		maxHops: maxHops,
	}
}

// ListTools returns the `task__handoff` tool definition.
func (p *TaskHandoffToolProvider) ListTools(_ context.Context) ([]sdk.ToolDefinition, error) {
	if p == nil || p.tasks == nil {
		return nil, nil
	}
	return []sdk.ToolDefinition{
		{
			Server:        toolServerTask,
			Name:          toolActionHandoff,
			QualifiedName: ToolNameTaskHandoff,
			Description:   "Hand off a task to another agent with loop-bounded hop_count, distinct-reviewer commit SHA, and three-state verdict tracking.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "Target task identifier (e.g. T-001).",
					},
					"to_agent": map[string]any{
						"type":        "string",
						"description": "Destination agent name receiving the handoff.",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Concise handoff summary describing changes or review findings.",
					},
					"commit_sha": map[string]any{
						"type":        "string",
						"description": "Git commit SHA implemented or reviewed in this handoff.",
					},
					"role": map[string]any{
						"type":        "string",
						"enum":        []string{handoffRoleImplement, handoffRoleReview},
						"description": "Handoff stage role: 'implement' or 'review'.",
					},
					"verdict": map[string]any{
						"type":        "string",
						"enum":        []string{store.ReviewVerdictApprove, store.ReviewVerdictRequestChanges, store.ReviewVerdictBlocked},
						"description": "Three-state review verdict when role='review': 'APPROVE', 'REQUEST_CHANGES', or 'BLOCKED' (defaults to 'APPROVE').",
					},
				},
				"required": []string{"task_id", "to_agent", "summary", "role"},
			},
		},
	}, nil
}

type taskHandoffArgs struct {
	TaskID    string `json:"task_id"`
	ToAgent   string `json:"to_agent"`
	Summary   string `json:"summary"`
	CommitSHA string `json:"commit_sha"`
	Role      string `json:"role"`
	Verdict   string `json:"verdict"`
}

type taskHandoffOutput struct {
	TaskID          string `json:"task_id"`
	FromAgent       string `json:"from_agent"`
	ToAgent         string `json:"to_agent"`
	Role            string `json:"role"`
	HopCount        int    `json:"hop_count"`
	MaxHops         int    `json:"max_hops"`
	CoderAgent      string `json:"coder_agent,omitempty"`
	ReviewedBy      string `json:"reviewed_by,omitempty"`
	ReviewSHA       string `json:"review_sha,omitempty"`
	Verdict         string `json:"verdict,omitempty"`
	ReviewRecorded  bool   `json:"review_recorded"`
	VerdictRecorded bool   `json:"verdict_recorded"`
	Approved        bool   `json:"approved"`
	ExecutionStatus string `json:"execution_status,omitempty"`
	Summary         string `json:"summary"`
}

// CallTool executes `task__handoff`, atomically enforcing max_handoff_hops, distinct-agent review,
// and three-state review verdict invariants.
func (p *TaskHandoffToolProvider) CallTool(ctx context.Context, qualifiedName, argsJSON string) (sdk.ToolCallResult, error) {
	if p == nil || p.tasks == nil {
		return sdk.ToolCallResult{}, errcode.ErrConfigInvalid.WithMsg("task store is not configured for task__handoff")
	}
	if qualifiedName != ToolNameTaskHandoff {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unknown task handoff tool %q", qualifiedName))
	}

	var args taskHandoffArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(argsJSON)), &args); err != nil {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("invalid JSON arguments for task__handoff").Wrap(err)
	}
	taskID := strings.TrimSpace(args.TaskID)
	toAgent := strings.TrimSpace(args.ToAgent)
	summary := strings.TrimSpace(args.Summary)
	role := strings.ToLower(strings.TrimSpace(args.Role))
	commitSHA := strings.TrimSpace(args.CommitSHA)

	if taskID == "" || toAgent == "" || summary == "" {
		return sdk.ToolCallResult{}, errcode.ErrParamMissing.WithMsg("task_id, to_agent, and summary are required")
	}
	if role != handoffRoleImplement && role != handoffRoleReview {
		return sdk.ToolCallResult{}, errcode.ErrParamInvalid.WithMsg("role must be 'implement' or 'review'")
	}

	verdict := ""
	if role == handoffRoleReview {
		if strings.TrimSpace(args.Verdict) != "" {
			var vErr error
			verdict, vErr = store.NormalizeReviewVerdict(args.Verdict)
			if vErr != nil {
				return sdk.ToolCallResult{}, vErr
			}
		} else {
			verdict = store.ReviewVerdictApprove
		}
	}

	before, err := p.tasks.GetTask(ctx, taskID)
	if err != nil {
		return sdk.ToolCallResult{}, err
	}
	currentAgent := nonEmpty(sdk.AgentNameFromContext(ctx), before.AgentName)

	updated, err := p.tasks.HandoffTask(ctx, store.TaskHandoffRequest{
		TaskID:     taskID,
		ActorAgent: currentAgent,
		ToAgent:    toAgent,
		Role:       role,
		CommitSHA:  commitSHA,
		Verdict:    verdict,
		Summary:    summary,
		MaxHops:    p.maxHops,
	})
	if err != nil {
		if !store.IsNil(p.audits) {
			_ = p.audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     nonEmpty(currentAgent, "agent"),
				Action:    "task.handoff",
				Target:    taskID,
				Status:    "blocked",
				Summary:   logger.RedactSecrets(err.Error()),
			})
		}
		return sdk.ToolCallResult{}, err
	}

	reviewRecorded := role == handoffRoleReview &&
		updated.ReviewedBy != "" &&
		updated.ReviewSHA != "" &&
		updated.ReviewVerdict != "" &&
		updated.ReviewedBy == currentAgent &&
		updated.ReviewedBy != updated.CoderAgent
	outVerdict := ""
	approved := false
	execStatus := execStatusComplete
	if role == handoffRoleReview {
		if reviewRecorded {
			outVerdict = updated.ReviewVerdict
			approved = updated.ReviewVerdict == store.ReviewVerdictApprove
		} else {
			execStatus = execStatusRejected
		}
	}
	if !store.IsNil(p.audits) {
		_ = p.audits.RecordAudit(ctx, store.AuditEntry{
			RequestID: logger.RequestIDFromContext(ctx),
			Actor:     nonEmpty(currentAgent, "agent"),
			Action:    "task.handoff",
			Target:    updated.ID,
			Status:    "ok",
			Summary:   logger.RedactSecrets(fmt.Sprintf("role=%s from=%s to=%s hop=%d/%d sha=%s verdict=%s: %s", role, currentAgent, toAgent, updated.HopCount, p.maxHops, commitSHA, outVerdict, summary)),
		})
	}

	raw, err := json.Marshal(taskHandoffOutput{
		TaskID:          updated.ID,
		FromAgent:       currentAgent,
		ToAgent:         updated.AgentName,
		Role:            role,
		HopCount:        updated.HopCount,
		MaxHops:         p.maxHops,
		CoderAgent:      updated.CoderAgent,
		ReviewedBy:      updated.ReviewedBy,
		ReviewSHA:       updated.ReviewSHA,
		Verdict:         outVerdict,
		ReviewRecorded:  reviewRecorded,
		VerdictRecorded: reviewRecorded,
		Approved:        approved,
		ExecutionStatus: execStatus,
		Summary:         summary,
	})
	if err != nil {
		return sdk.ToolCallResult{}, errcode.ErrInternal.Wrap(err)
	}
	return sdk.ToolCallResult{Content: string(raw)}, nil
}

// Health reports healthy status for the in-process task handoff tool provider.
func (p *TaskHandoffToolProvider) Health(_ context.Context) []sdk.HealthReport {
	return nil
}

// Close is a no-op for the in-process task handoff tool provider.
func (p *TaskHandoffToolProvider) Close() error {
	return nil
}

// ReviewVerdictOutcome captures the persisted terminal business result of recording a three-state review verdict.
type ReviewVerdictOutcome struct {
	Task            store.Task `json:"task"`
	Verdict         string     `json:"verdict"`
	VerdictRecorded bool       `json:"verdict_recorded"`
	Approved        bool       `json:"approved"`
	ExecutionStatus string     `json:"execution_status"`
}

// RecordReviewVerdictWithOutbox persists a three-state review verdict through the Outbox EffectRunner.
// Recording APPROVE, REQUEST_CHANGES, or BLOCKED is treated as an effective business terminal state
// (Outbox succeeded with VerdictRecorded=true), while deterministic validation/self-review rejections
// finalize as Outbox dropped — never Outbox unknown.
func RecordReviewVerdictWithOutbox(
	ctx context.Context,
	outbox *EffectRunner,
	tasks store.TaskStore,
	idempotencyKey string,
	req store.TaskHandoffRequest,
) (ReviewVerdictOutcome, EffectOutcome, error) {
	if outbox == nil || store.IsNil(tasks) {
		return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrConfigInvalid.WithMsg("outbox and task store are required to record review verdict")
	}
	req.Role = handoffRoleReview
	if strings.TrimSpace(req.TaskID) == "" || strings.TrimSpace(req.ToAgent) == "" {
		return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrParamMissing.WithMsg("task_id and to_agent are required")
	}
	verdict, vErr := store.NormalizeReviewVerdict(req.Verdict)
	if vErr != nil {
		return ReviewVerdictOutcome{}, EffectOutcome{}, vErr
	}
	req.Verdict = verdict

	var outcome ReviewVerdictOutcome
	effOut, err := outbox.Run(ctx, "task.review_verdict", idempotencyKey, map[string]string{
		"task_id":    strings.TrimSpace(req.TaskID),
		"commit_sha": strings.TrimSpace(req.CommitSHA),
		"verdict":    verdict,
	}, func(runCtx context.Context) (string, error) {
		updated, hErr := tasks.HandoffTask(runCtx, req)
		if hErr != nil {
			if errcode.ErrTaskNotFound.Is(hErr) || errcode.ErrGateBlocked.Is(hErr) {
				return "", errcode.ErrEffectRejected.WithMsg(hErr.Error()).Wrap(hErr)
			}
			return "", hErr
		}
		actor := strings.TrimSpace(req.ActorAgent)
		if updated.ReviewedBy == "" || updated.ReviewSHA == "" || updated.ReviewVerdict == "" ||
			(actor != "" && updated.ReviewedBy != actor) || updated.ReviewedBy == updated.CoderAgent {
			return "", errcode.ErrGateBlocked.
				WithMsg(fmt.Sprintf("task %s review verdict %s was not recorded (distinct reviewer and commit_sha required)", updated.ID, verdict)).
				Wrap(errcode.ErrEffectRejected)
		}
		outcome = ReviewVerdictOutcome{
			Task:            updated,
			Verdict:         updated.ReviewVerdict,
			VerdictRecorded: true,
			Approved:        updated.ReviewVerdict == store.ReviewVerdictApprove,
			ExecutionStatus: execStatusComplete,
		}
		raw, mErr := json.Marshal(outcome)
		if mErr != nil {
			return "", errcode.ErrInternal.Wrap(mErr)
		}
		return string(raw), nil
	})
	if err != nil {
		return ReviewVerdictOutcome{}, effOut, err
	}
	if effOut.Cached && effOut.ResultJSON != "" {
		if uErr := json.Unmarshal([]byte(effOut.ResultJSON), &outcome); uErr != nil {
			return ReviewVerdictOutcome{}, effOut, errcode.ErrStoreCorrupt.WithMsg("cached review verdict result is corrupt").Wrap(uErr)
		}
	}
	return outcome, effOut, nil
}

// VerifyTaskReviewGate verifies that task has an explicit APPROVE verdict recorded by an agent
// distinct from coder_agent at the exact currentHeadSHA before allowing push, PR creation, or merge.
// All rejections wrap errcode.ErrEffectRejected inside errcode.ErrGateBlocked so Outbox callers never mark effects unknown.
func VerifyTaskReviewGate(task store.Task, currentHeadSHA string) error {
	head := strings.TrimSpace(currentHeadSHA)
	if head == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review gate requires a non-empty current HEAD commit SHA", task.ID)).
			WithHint("pass --head-sha <commit> or run inside the task's Git repository").
			Wrap(errcode.ErrEffectRejected)
	}
	reviewer := strings.TrimSpace(task.ReviewedBy)
	coder := strings.TrimSpace(task.CoderAgent)
	if reviewer == "" {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s requires review by a distinct agent before PR/merge", task.ID)).
			WithHint("hand off task via task__handoff(..., role='review', verdict='APPROVE') from a separate reviewer agent").
			Wrap(errcode.ErrEffectRejected)
	}
	if reviewer == coder {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s reviewer %q must be distinct from coder_agent %q", task.ID, reviewer, coder)).
			WithHint("assign an independent reviewer agent distinct from coder_agent").
			Wrap(errcode.ErrEffectRejected)
	}
	if strings.TrimSpace(task.ReviewSHA) != head {
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review_sha %q does not match current HEAD %q", task.ID, task.ReviewSHA, head)).
			WithHint("re-run reviewer handoff against the latest HEAD commit SHA").
			Wrap(errcode.ErrEffectRejected)
	}
	verdict := strings.ToUpper(strings.TrimSpace(task.ReviewVerdict))
	if verdict != store.ReviewVerdictApprove {
		if verdict == store.ReviewVerdictRequestChanges || verdict == store.ReviewVerdictBlocked {
			return errcode.ErrGateBlocked.
				WithMsg(fmt.Sprintf("task %s review verdict is %s; only APPROVE permits push/PR", task.ID, verdict)).
				WithHint("address review findings and obtain an APPROVE verdict on the latest HEAD commit SHA").
				Wrap(errcode.ErrEffectRejected)
		}
		return errcode.ErrGateBlocked.
			WithMsg(fmt.Sprintf("task %s review verdict %q is not APPROVE", task.ID, task.ReviewVerdict)).
			WithHint("record an explicit APPROVE review verdict via task__handoff(..., role='review', verdict='APPROVE')").
			Wrap(errcode.ErrEffectRejected)
	}
	return nil
}

// ReviewRiskAssessment summarizes changed-file path-based review risk grading (`low | high | xhigh`).
type ReviewRiskAssessment struct {
	RiskTier        string   `json:"risk_tier"`
	ReasoningEffort string   `json:"reasoning_effort"`
	MatchedHighRisk []string `json:"matched_high_risk,omitempty"`
	Files           []string `json:"files,omitempty"`
}

// ClassifyReviewRiskTier grades changed file paths into `low`, `high`, or `xhigh` review risk tiers.
func ClassifyReviewRiskTier(paths []string) ReviewRiskAssessment {
	clean := make([]string, 0, len(paths))
	matchedHigh := make([]string, 0)
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		clean = append(clean, p)
		if reHighRiskReviewPath.MatchString(p) {
			matchedHigh = append(matchedHigh, p)
		}
	}
	if len(matchedHigh) > 0 {
		return ReviewRiskAssessment{
			RiskTier:        ReviewRiskXHigh,
			ReasoningEffort: ReviewRiskXHigh,
			MatchedHighRisk: matchedHigh,
			Files:           clean,
		}
	}
	if len(clean) > 0 && allPathsMatch(clean, reDocsOnlyReviewPath) {
		return ReviewRiskAssessment{
			RiskTier:        ReviewRiskLow,
			ReasoningEffort: "medium",
			Files:           clean,
		}
	}
	return ReviewRiskAssessment{
		RiskTier:        ReviewRiskHigh,
		ReasoningEffort: ReviewRiskHigh,
		Files:           clean,
	}
}

func allPathsMatch(paths []string, re *regexp.Regexp) bool {
	for _, p := range paths {
		if !re.MatchString(p) {
			return false
		}
	}
	return true
}

// BareGitDiffReview holds the output of a zero-checkout bare-Git `git log` / `git show <base>..<sha>` review.
type BareGitDiffReview struct {
	RepoPath     string               `json:"repo_path"`
	BaseRef      string               `json:"base_ref"`
	HeadRef      string               `json:"head_ref"`
	Commits      []string             `json:"commits"`
	ChangedFiles []string             `json:"changed_files"`
	DiffPatch    string               `json:"diff_patch"`
	Truncated    bool                 `json:"truncated,omitempty"`
	Risk         ReviewRiskAssessment `json:"risk"`
}

// InspectBareGitDiffReview runs zero-checkout `git log`, `git diff --name-only`, and `git show <base>..<sha>`
// against repoPath (bare or normal repository) without checking out any branch or mutating working-tree files.
func InspectBareGitDiffReview(ctx context.Context, repoPath, baseRef, headRef string, maxPatchBytes int) (BareGitDiffReview, error) {
	trimmedRepo := strings.TrimSpace(repoPath)
	if trimmedRepo == "" {
		return BareGitDiffReview{}, errcode.ErrParamMissing.WithMsg("repository path is required")
	}
	base, err := validateGitReviewRef(baseRef, "base_ref")
	if err != nil {
		return BareGitDiffReview{}, err
	}
	head, err := validateGitReviewRef(headRef, "head_ref")
	if err != nil {
		return BareGitDiffReview{}, err
	}
	absRepo, err := filepath.Abs(trimmedRepo)
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrParamInvalid.WithMsg("failed resolving repository path").Wrap(err)
	}
	absRepo = filepath.Clean(absRepo)

	if err := gitutil.ScanDangerousRepoConfig(absRepo); err != nil {
		return BareGitDiffReview{}, err
	}
	if err := scanBareRepoConfigIfPresent(absRepo); err != nil {
		return BareGitDiffReview{}, err
	}

	if maxPatchBytes <= 0 {
		maxPatchBytes = defaultBareGitMaxPatchBytes
	}
	cleanEnv := gitutil.CleanGitEnv(os.Environ())
	revRange := base + ".." + head

	logOut, err := runReviewGit(ctx, cleanEnv, absRepo, "log", "--oneline", "--no-decorate", revRange, "--")
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git log failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(logOut))))).
			Wrap(err)
	}
	filesOut, err := runReviewGit(ctx, cleanEnv, absRepo, "diff", "--name-only", revRange, "--")
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git diff --name-only failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(filesOut))))).
			Wrap(err)
	}
	showOut, err := runReviewGit(ctx, cleanEnv, absRepo, "show", "--no-color", revRange)
	if err != nil {
		return BareGitDiffReview{}, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("bare-git show failed for %s: %s", revRange, logger.RedactSecrets(strings.TrimSpace(string(showOut))))).
			Wrap(err)
	}

	commits := splitNonEmptyLines(string(logOut))
	changedFiles := splitNonEmptyLines(string(filesOut))
	patch := string(showOut)
	truncated := false
	if len(patch) > maxPatchBytes {
		patch = patch[:maxPatchBytes]
		truncated = true
	}

	return BareGitDiffReview{
		RepoPath:     absRepo,
		BaseRef:      base,
		HeadRef:      head,
		Commits:      commits,
		ChangedFiles: changedFiles,
		DiffPatch:    patch,
		Truncated:    truncated,
		Risk:         ClassifyReviewRiskTier(changedFiles),
	}, nil
}

func validateGitReviewRef(raw, field string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", errcode.ErrParamMissing.WithMsg(fmt.Sprintf("%s is required", field))
	}
	if strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid git ref for %s: %q", field, raw))
	}
	return ref, nil
}

func scanBareRepoConfigIfPresent(absRepo string) error {
	if _, err := os.Lstat(filepath.Join(absRepo, ".git")); err == nil {
		return nil
	}
	cfgPath := filepath.Join(absRepo, "config")
	fi, err := os.Lstat(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errcode.ErrSecurityHighRisk.WithMsg("failed inspecting bare repository config").Wrap(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errcode.ErrSecurityHighRisk.WithMsg("bare repository config must be a regular non-symlink file")
	}
	raw, readErr := os.ReadFile(cfgPath) // #nosec G304 -- Lstat-verified local repository config file
	if readErr != nil {
		return errcode.ErrSecurityHighRisk.WithMsg("failed reading bare repository config").Wrap(readErr)
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
			continue
		}
		key, val, hasEq := strings.Cut(trimmed, "=")
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.ToLower(strings.TrimSpace(val))
		switch k {
		case "fsmonitor":
			if !hasEq || (v != "" && v != "false" && v != "0" && v != "no" && v != "off") {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous bare repository config directive rejected: core.fsmonitor")
			}
		case "sshcommand", "askpass", "editor", "pager", "extraheader":
			if !hasEq || v != "" {
				return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("dangerous bare repository config directive rejected: %s", k))
			}
		case "allow":
			if !hasEq || v == "always" {
				return errcode.ErrSecurityHighRisk.WithMsg("dangerous bare repository config directive rejected: protocol.ext.allow=always")
			}
		}
	}
	return nil
}

func runReviewGit(ctx context.Context, cleanEnv []string, absRepo string, args ...string) ([]byte, error) {
	release, err := sdk.AcquireSubprocess(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	fullArgs := append([]string{"-C", absRepo}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...) // #nosec G204 -- validated local repository and safe ref range arguments
	cmd.Env = cleanEnv
	return cmd.CombinedOutput()
}

func splitNonEmptyLines(raw string) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
