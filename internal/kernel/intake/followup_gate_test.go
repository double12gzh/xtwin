package intake

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestThreeStateFollowupGateJobIDSplittingAndSelfHealClose(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	parent, err := st.CreateTask(ctx, "order-api timeout job_id=job-100", "ops-bot", store.TaskStatusInProgress, "dingtalk", "msg_root_1", "req_p1")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	cand := FollowupCandidateTask{
		TaskID:     parent.ID,
		Title:      parent.Title,
		ActorID:    "u_alice",
		ActorName:  "Alice",
		ThreadID:   "cid_ops",
		MessageIDs: []string{"msg_root_1"},
		Metadata:   map[string]string{"job_id": "job-100"},
	}

	// 1. Same topic followup (same job_id / explicit reply).
	sameDec, err := ApplyFollowupGate(ctx, st, st, "ops-bot", sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_bob",
		ThreadID: "cid_ops",
		Text:     "supplementing stacktrace for job_id=job-100",
	}, cand)
	if err != nil || sameDec.Verdict != FollowupVerdictSameTopic || sameDec.ShouldSplit || sameDec.ShouldCloseZero {
		t.Fatalf("expected same_topic_followup, got dec=%+v err=%v", sameDec, err)
	}

	// 2. Mutually exclusive job_id conflict -> splits into a new ticket (new_topic).
	splitDec, err := ApplyFollowupGate(ctx, st, st, "ops-bot", sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_alice", // even same sender!
		ThreadID: "cid_ops",
		Text:     "order-api also failing for job-200",
	}, cand)
	if err != nil {
		t.Fatalf("ApplyFollowupGate split: %v", err)
	}
	if splitDec.Verdict != FollowupVerdictNewTopic || !splitDec.ShouldSplit || splitDec.SplitTaskID == "" {
		t.Fatalf("expected new_topic split on conflicting job_id, got %+v", splitDec)
	}
	if len(splitDec.ConflictingIDs) != 1 || splitDec.ConflictingIDs[0] != "job_id" {
		t.Fatalf("expected conflicting_ids=[job_id], got %+v", splitDec.ConflictingIDs)
	}
	splitTask, err := st.GetTask(ctx, splitDec.SplitTaskID)
	if err != nil {
		t.Fatalf("GetTask split: %v", err)
	}
	if splitTask.SourceRef != "handback:"+parent.ID || splitTask.ID == parent.ID {
		t.Fatalf("unexpected split task: %+v", splitTask)
	}

	// 3. resolved_or_ignore -> 0-token self-healing close on parent task.
	closeDec, err := ApplyFollowupGate(ctx, st, st, "ops-bot", sdk.Event{
		Channel:  "dingtalk",
		ActorID:  "u_alice",
		ThreadID: "cid_ops",
		Text:     "已经好了不用看了，虚惊一场",
	}, cand)
	if err != nil {
		t.Fatalf("ApplyFollowupGate close: %v", err)
	}
	if closeDec.Verdict != FollowupVerdictResolvedOrIgnore || !closeDec.ShouldCloseZero || closeDec.ClosedTaskID != parent.ID {
		t.Fatalf("expected resolved_or_ignore 0-token close, got %+v", closeDec)
	}
	closedParent, err := st.GetTask(ctx, parent.ID)
	if err != nil {
		t.Fatalf("GetTask closed parent: %v", err)
	}
	if closedParent.Status != store.TaskStatusClosed {
		t.Fatalf("expected parent task closed, got status=%q", closedParent.Status)
	}
}
