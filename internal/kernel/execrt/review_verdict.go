package execrt

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

const (
	// ReviewRiskLow classifies docs-only changes as low review risk.
	ReviewRiskLow = "low"
	// ReviewRiskHigh classifies standard code changes as high review risk.
	ReviewRiskHigh = "high"
	// ReviewRiskXHigh classifies sensitive security/infra/kernel changes as extra-high review risk.
	ReviewRiskXHigh = "xhigh"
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
	if tok := CallerTokenFromContext(ctx); tok != "" {
		key := callerHMACKeyFromContext(ctx)
		if len(key) == 0 {
			var kErr error
			key, kErr = ResolveCallerHMACKey("")
			if kErr != nil {
				return ReviewVerdictOutcome{}, EffectOutcome{}, kErr
			}
		}
		claims, vErr := VerifyCallerToken(key, tok, time.Now().UTC())
		if vErr != nil {
			return ReviewVerdictOutcome{}, EffectOutcome{}, vErr
		}
		if claims.TaskID != "" && claims.TaskID != strings.TrimSpace(req.TaskID) {
			return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrUnauthorized.WithMsg("caller_token task_id mismatch")
		}
		if actor := strings.TrimSpace(req.ActorAgent); actor != "" && actor != claims.AgentName {
			return ReviewVerdictOutcome{}, EffectOutcome{}, errcode.ErrUnauthorized.WithMsg("actor_agent does not match signed caller_token")
		}
		if strings.TrimSpace(req.ActorAgent) == "" {
			req.ActorAgent = claims.AgentName
		}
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
			ExecutionStatus: ExecStatusComplete,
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
