package intake

import (
	"context"
	"strings"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MatchedLayerThreadSubscription identifies routes resolved via an active/resumable owner ThreadSubscription.
	MatchedLayerThreadSubscription = "thread_subscription"

	// MetaKeySubscribedFollowup marks an event routed directly via an owner ThreadSubscription at 0-token cost.
	MetaKeySubscribedFollowup = "subscribed_followup"
	// MetaKeySubscribedTaskID carries the owning task_id resolved from a ThreadSubscription.
	MetaKeySubscribedTaskID = "subscribed_task_id"
	// MetaKeySubscriptionRole records the matched ThreadSubscription role ("owner" | "context_only").
	MetaKeySubscriptionRole = "subscription_role"
	// MetaKeyHandbackReleased marks an event released back to normal evaluation by executor handback.
	MetaKeyHandbackReleased = "handback_released"
	// MetaKeyContextOnlyTaskID records the active task referenced by a context_only thread subscription.
	MetaKeyContextOnlyTaskID = "context_only_task_id"
)

// SubscriptionMatchKind classifies how an inbound thread event matches persisted thread_subscriptions.
type SubscriptionMatchKind string

// Supported SubscriptionMatchKind values.
const (
	SubscriptionMatchNone        SubscriptionMatchKind = "none"
	SubscriptionMatchOwner       SubscriptionMatchKind = "owner"
	SubscriptionMatchContextOnly SubscriptionMatchKind = "context_only"
	SubscriptionMatchStopped     SubscriptionMatchKind = "stopped"
)

// ThreadSubscriptionResolution describes the 0-token thread subscription lookup result for an inbound Event.
type ThreadSubscriptionResolution struct {
	Kind         SubscriptionMatchKind
	Subscription store.ThreadSubscription
	Task         store.Task
	HasTask      bool
}

// IsActiveSubscriptionTaskStatus reports whether status represents an active (non-terminal) task.
func IsActiveSubscriptionTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.TaskStatusClosed, store.TaskStatusMerged, store.TaskStatusExpired, "done", "cancelled", "canceled", "failed":
		return false
	default:
		return true
	}
}

// IsResumableOwnerTaskStatus reports whether an owner subscription can resume or continue a task in status.
// Completed/closed tasks remain resumable for owner threads unless stopped_by_human=true;
// explicitly cancelled, failed, or expired tasks are not auto-resumed.
func IsResumableOwnerTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "cancelled", "canceled", "failed", store.TaskStatusExpired:
		return false
	default:
		return true
	}
}

// ShouldTrackThreadSubscription reports whether ev is eligible for group/thread subscription auto-tracking.
// Direct messages, control channels (cli/web), and automated triggers never create thread subscriptions.
func ShouldTrackThreadSubscription(ev sdk.Event) bool {
	ch := strings.ToLower(strings.TrimSpace(ev.Channel))
	th := strings.TrimSpace(ev.ThreadID)
	if ch == "" || th == "" {
		return false
	}
	if ch == guard.ControlChannelCLI || ch == guard.ControlChannelWeb {
		return false
	}
	if IsDirectMessageEvent(ev) {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	if kind == sdk.EventKindTrackerReport || kind == "trigger" || kind == "reaction" {
		return false
	}
	if ev.Metadata != nil {
		if strings.EqualFold(strings.TrimSpace(ev.Metadata[MetaKeyHandbackReleased]), guard.MetaFlagTrue) {
			return false
		}
		if strings.TrimSpace(ev.Metadata["webhook_source"]) != "" {
			return false
		}
	}
	return true
}

// ResolveThreadSubscription performs a deterministic, 0-token lookup of persisted thread_subscriptions
// for ev. Never auto-enables on unsubscribed threads, direct messages, control commands, or stopped threads.
func ResolveThreadSubscription(
	ctx context.Context,
	subStore store.ThreadSubscriptionStore,
	taskStore store.TaskStore,
	router *Router,
	ev sdk.Event,
) ThreadSubscriptionResolution {
	if store.IsNil(subStore) || !ShouldTrackThreadSubscription(ev) {
		return ThreadSubscriptionResolution{Kind: SubscriptionMatchNone}
	}
	if ev.Metadata != nil {
		if strings.EqualFold(strings.TrimSpace(ev.Metadata[MetaKeyHandbackReleased]), guard.MetaFlagTrue) ||
			strings.EqualFold(strings.TrimSpace(ev.Metadata["force_new_task"]), guard.MetaFlagTrue) ||
			strings.TrimSpace(ev.Metadata["menu_intent_id"]) != "" ||
			strings.TrimSpace(ev.Metadata["intent_id"]) != "" {
			return ThreadSubscriptionResolution{Kind: SubscriptionMatchNone}
		}
	}

	r := router
	if r == nil {
		r = &Router{}
	}
	preRoute := r.RouteEventReadOnly(ev)
	if preRoute.Mode == RouteModeControl {
		return ThreadSubscriptionResolution{Kind: SubscriptionMatchNone}
	}
	utterance, _ := guard.SplitQuotedUtterance(ev)
	if strings.TrimSpace(utterance) == "" && strings.TrimSpace(ev.Text) == "" && len(ev.Attachments) == 0 {
		return ThreadSubscriptionResolution{Kind: SubscriptionMatchNone}
	}

	subs, err := subStore.ListThreadSubscriptions(ctx, strings.TrimSpace(ev.Channel), strings.TrimSpace(ev.ThreadID))
	if err != nil || len(subs) == 0 {
		return ThreadSubscriptionResolution{Kind: SubscriptionMatchNone}
	}

	explicitOtherAgent := preRoute.Mode == RouteModeDirect &&
		(preRoute.Prefix != "" || preRoute.MatchedLayer == MatchedLayerMentionAlias) &&
		strings.TrimSpace(preRoute.AgentName) != ""

	var (
		sawStopped     bool
		ctxOnlySub     *store.ThreadSubscription
		ctxOnlyTask    store.Task
		ctxOnlyHasTask bool
	)

	for _, sub := range subs {
		if sub.StoppedByHuman {
			sawStopped = true
			continue
		}
		var (
			task    store.Task
			hasTask bool
		)
		if !store.IsNil(taskStore) && strings.TrimSpace(sub.TaskID) != "" {
			t, tErr := taskStore.GetTask(ctx, sub.TaskID)
			if tErr != nil {
				continue
			}
			task = t
			hasTask = true
		}

		switch sub.Role {
		case store.ThreadSubscriptionRoleOwner:
			if hasTask && !IsResumableOwnerTaskStatus(task.Status) {
				continue
			}
			if explicitOtherAgent {
				ownerAgent := strings.TrimSpace(guard.NonEmpty(sub.AgentName, task.AgentName))
				if ownerAgent != "" && !strings.EqualFold(preRoute.AgentName, ownerAgent) {
					continue
				}
			}
			return ThreadSubscriptionResolution{
				Kind:         SubscriptionMatchOwner,
				Subscription: sub,
				Task:         task,
				HasTask:      hasTask,
			}

		case store.ThreadSubscriptionRoleContextOnly:
			if ctxOnlySub == nil {
				if hasTask && !IsActiveSubscriptionTaskStatus(task.Status) {
					// context_only subscriptions never resume ended tasks.
					continue
				}
				if !hasTask && store.IsNil(taskStore) {
					copySub := sub
					ctxOnlySub = &copySub
				} else if hasTask {
					copySub := sub
					ctxOnlySub = &copySub
					ctxOnlyTask = task
					ctxOnlyHasTask = true
				}
			}
		}
	}

	if ctxOnlySub != nil {
		return ThreadSubscriptionResolution{
			Kind:         SubscriptionMatchContextOnly,
			Subscription: *ctxOnlySub,
			Task:         ctxOnlyTask,
			HasTask:      ctxOnlyHasTask,
		}
	}
	if sawStopped {
		return ThreadSubscriptionResolution{Kind: SubscriptionMatchStopped}
	}
	return ThreadSubscriptionResolution{Kind: SubscriptionMatchNone}
}
