package intake

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Three-state followup gate verdicts.
const (
	FollowupVerdictSameTopic        = "same_topic_followup"
	FollowupVerdictNewTopic         = "new_topic"
	FollowupVerdictResolvedOrIgnore = "resolved_or_ignore"
)

var (
	reFollowupResolved    = regexp.MustCompile(`(?i)(?:已经好了|已好了|好了(?:不用|不需要|没事)|不用看了|不用看啦|不用查了|不用查啦|不用管了|已恢复|已经恢复|恢复了|恢复正常|已解决|已经解决|我自己搞定了|自己搞定了|搞定了|没事了|误报|虚惊一场|算了不用|先不用看|先不用查|不用排查了|\b(?:resolved|fixed\s+now|self[- ]resolved|false\s+alarm|never\s*mind|nevermind|ignore\s+this|no\s+longer\s+(?:an\s+issue|needed)|all\s+good\s+now)\b)`)
	reFollowupStillBroken = regexp.MustCompile(`(?i)(?:没好|还没好|未好|未恢复|没恢复|还没恢复|没有(?:好|恢复|解决)|无法(?:恢复|解决)|不能(?:恢复|解决)|未能(?:恢复|解决)|尚未(?:恢复|解决)|仍未|还是没有|没解决|未解决|又报错|又挂|还是报|还是失败|依然报错|仍然报错|还是不行|还有问题|另一个|顺便问|顺便查|\b(?:still\s+(?:broken|failing|erroring|down)|not\s+(?:fixed|resolved)|another\s+(?:issue|error|bug))\b)`)
	reFollowupInterrog    = regexp.MustCompile(`(?i)(?:[?？]|吗|么|呢|什么时候|啥时候|多久|能否|能不能|是否|有没有|是不是|怎么还没|\b(?:why|when|how|can\s+you|could\s+you)\b)`)
)

// FollowupCandidateTask represents an active in-progress candidate task/issue evaluated by the followup gate.
type FollowupCandidateTask struct {
	TaskID      string            `json:"task_id"`
	ExternalID  string            `json:"external_id,omitempty"`
	Title       string            `json:"title"`
	Description string            `json:"description,omitempty"`
	ActorID     string            `json:"actor_id,omitempty"`
	ActorName   string            `json:"actor_name,omitempty"`
	ThreadID    string            `json:"thread_id,omitempty"`
	MessageIDs  []string          `json:"message_ids,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// FollowupGateDecision captures the three-state deterministic followup classification verdict
// and any split or 0-token self-healing close side effect.
type FollowupGateDecision struct {
	Verdict           string            `json:"verdict"` // same_topic_followup | new_topic | resolved_or_ignore
	Reason            string            `json:"reason"`
	Source            string            `json:"source"`
	ShouldSplit       bool              `json:"should_split,omitempty"`
	ShouldCloseZero   bool              `json:"should_close_zero,omitempty"`
	ConflictingIDs    []string          `json:"conflicting_ids,omitempty"`
	SharedInstanceIDs map[string]string `json:"shared_instance_ids,omitempty"`
	SplitTaskID       string            `json:"split_task_id,omitempty"`
	ClosedTaskID      string            `json:"closed_task_id,omitempty"`
}

// EvaluateFollowupGate evaluates an inbound followup event against an active candidate task across
// three deterministic states: same_topic_followup, new_topic, or resolved_or_ignore.
func EvaluateFollowupGate(ev sdk.Event, candidate FollowupCandidateTask) FollowupGateDecision {
	utterance, _ := guard.SplitQuotedUtterance(ev)
	msgText := strings.TrimSpace(utterance)
	if msgText == "" {
		msgText = strings.TrimSpace(ev.Text)
	}
	hasMedia := len(ev.Attachments) > 0
	evSig := ExtractIncidentSignature(msgText, ev.Metadata)

	if isDeterministicFollowupResolvedOrIgnore(msgText, evSig.InstanceIDs, hasMedia) {
		return FollowupGateDecision{
			Verdict:         FollowupVerdictResolvedOrIgnore,
			Reason:          "message signals self-resolved, false alarm, or pure ack; closing with 0 tokens",
			Source:          "deterministic",
			ShouldCloseZero: true,
		}
	}

	candBlob := strings.TrimSpace(strings.Join([]string{
		candidate.TaskID,
		candidate.ExternalID,
		candidate.Title,
		candidate.Description,
	}, " "))
	candSig := ExtractIncidentSignature(candBlob, candidate.Metadata)

	if conflicts := ConflictingInstanceIDFamilies(evSig.InstanceIDs, candSig.InstanceIDs); len(conflicts) > 0 {
		return FollowupGateDecision{
			Verdict:        FollowupVerdictNewTopic,
			Reason:         fmt.Sprintf("mutually exclusive instance/job ID conflict on %s; splitting into new ticket", strings.Join(conflicts, ", ")),
			Source:         "deterministic",
			ShouldSplit:    true,
			ConflictingIDs: conflicts,
		}
	}

	if isExplicitReplyToCandidate(ev, candidate) {
		return FollowupGateDecision{
			Verdict: FollowupVerdictSameTopic,
			Reason:  "explicit reply to candidate task message",
			Source:  "deterministic",
		}
	}

	if shared := sharedInstanceIDMap(evSig.InstanceIDs, candSig.InstanceIDs); len(shared) > 0 {
		return FollowupGateDecision{
			Verdict:           FollowupVerdictSameTopic,
			Reason:            "shared unique instance/job identifier without conflict",
			Source:            "deterministic",
			SharedInstanceIDs: shared,
		}
	}

	if ShouldCoalesceSignatures(evSig, candSig) {
		return FollowupGateDecision{
			Verdict: FollowupVerdictSameTopic,
			Reason:  "matching incident symptom tokens without instance conflict",
			Source:  "deterministic",
		}
	}

	if isSameFollowupSender(ev, candidate) {
		return FollowupGateDecision{
			Verdict: FollowupVerdictSameTopic,
			Reason:  "same sender continuation inside active followup window",
			Source:  "deterministic",
		}
	}

	return FollowupGateDecision{
		Verdict:     FollowupVerdictNewTopic,
		Reason:      "distinct sender without reply reference or shared incident/instance clues",
		Source:      "deterministic",
		ShouldSplit: true,
	}
}

// ApplyFollowupGate evaluates the three-state followup gate and applies deterministic store actions:
// - new_topic (e.g. mutually exclusive job/instance ID conflict): idempotently splits a new task via handback.
// - resolved_or_ignore: executes a 0-token self-healing close on the candidate task.
func ApplyFollowupGate(
	ctx context.Context,
	tasks store.TaskStore,
	audits store.AuditStore,
	defaultAgent string,
	ev sdk.Event,
	candidate FollowupCandidateTask,
) (FollowupGateDecision, error) {
	dec := EvaluateFollowupGate(ev, candidate)
	parentID := strings.TrimSpace(candidate.TaskID)
	if store.IsNil(tasks) || parentID == "" {
		return dec, nil
	}

	switch dec.Verdict {
	case FollowupVerdictNewTopic:
		if !dec.ShouldSplit {
			return dec, nil
		}
		followupText := strings.TrimSpace(ev.Text)
		if followupText == "" {
			followupText, _ = guard.SplitQuotedUtterance(ev)
		}
		if followupText == "" {
			followupText = "Split followup"
		}
		res, _, err := splitHandbackFollowupTask(ctx, tasks, audits, defaultAgent, parentID, followupText, dec.Reason, nil)
		if err != nil {
			return dec, err
		}
		dec.SplitTaskID = res.ID
		return dec, nil

	case FollowupVerdictResolvedOrIgnore:
		if !dec.ShouldCloseZero {
			return dec, nil
		}
		if err := tasks.UpdateTaskStatus(ctx, parentID, store.TaskStatusClosed, "", 0, "", ""); err != nil {
			return dec, err
		}
		dec.ClosedTaskID = parentID
		if audits != nil && !store.IsNil(audits) {
			_ = audits.RecordAudit(ctx, store.AuditEntry{
				RequestID: logger.RequestIDFromContext(ctx),
				Actor:     guard.NonEmpty(strings.TrimSpace(ev.ActorID), "system"),
				Action:    "task.followup_self_heal_close",
				Target:    parentID,
				Status:    store.TaskStatusClosed,
				Summary:   dec.Reason,
			})
		}
		return dec, nil

	default:
		return dec, nil
	}
}

func isDeterministicFollowupResolvedOrIgnore(text string, instances map[string]string, hasMedia bool) bool {
	bare := strings.TrimSpace(reAnyAtMention.ReplaceAllString(text, " "))
	if bare == "" {
		return !hasMedia
	}
	if len(instances) == 0 && !hasMedia {
		if _, isAck := PureAckSet[NormalizeAckText(bare)]; isAck {
			return true
		}
		if IsDeferredProvideAck(bare) {
			return true
		}
	}
	if reFollowupResolved.MatchString(bare) &&
		!reFollowupStillBroken.MatchString(bare) &&
		!reFollowupInterrog.MatchString(bare) {
		return true
	}
	return false
}

func isExplicitReplyToCandidate(ev sdk.Event, candidate FollowupCandidateTask) bool {
	if ev.Metadata == nil {
		return false
	}
	replyTo := strings.TrimSpace(guard.NonEmpty(ev.Metadata[sdk.MetaKeyReplyTo], ev.Metadata["reply_to_message_id"]))
	if replyTo == "" {
		return false
	}
	for _, mid := range candidate.MessageIDs {
		if strings.TrimSpace(mid) == replyTo {
			return true
		}
	}
	if candidate.Metadata != nil {
		for _, k := range []string{sdk.MetaKeyMessageID, "last_message_id"} {
			if strings.TrimSpace(candidate.Metadata[k]) == replyTo {
				return true
			}
		}
		for _, tok := range strings.Split(candidate.Metadata["message_ids"], ",") {
			if strings.TrimSpace(tok) == replyTo {
				return true
			}
		}
	}
	return false
}

func isSameFollowupSender(ev sdk.Event, candidate FollowupCandidateTask) bool {
	evActor := strings.TrimSpace(ev.ActorID)
	candActor := strings.TrimSpace(candidate.ActorID)
	if candActor == "" && candidate.Metadata != nil {
		candActor = strings.TrimSpace(guard.NonEmpty(candidate.Metadata["sender_user_id"], candidate.Metadata["requested_by_user_id"]))
	}
	if evActor != "" && candActor != "" {
		return evActor == candActor
	}
	evName := strings.TrimSpace(ev.ActorName)
	candName := strings.TrimSpace(candidate.ActorName)
	if candName == "" && candidate.Metadata != nil {
		candName = strings.TrimSpace(candidate.Metadata["sender"])
	}
	return evName != "" && candName != "" && evName == candName
}

func sharedInstanceIDMap(a, b map[string]string) map[string]string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	var shared map[string]string
	for fam, valA := range a {
		if valB, ok := b[fam]; ok && valA != "" && valA == valB {
			if shared == nil {
				shared = make(map[string]string)
			}
			shared[fam] = valA
		}
	}
	return shared
}
