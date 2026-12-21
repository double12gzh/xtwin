package kernel

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/kernel/intake"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// RadarDigestCooldownKey is the alert_cooldowns key guarding proactive pending-approval digests.
	RadarDigestCooldownKey = "radar:digest"
	// DefaultRadarDigestCooldown is the default 8-hour anti-spam cooldown for proactive digests.
	DefaultRadarDigestCooldown = 8 * time.Hour

	// MetaKeyUnreadFollowupIDs stores comma-separated unconsumed followup message IDs on ApprovalPayload.Metadata.
	MetaKeyUnreadFollowupIDs = "unread_followup_ids"
	// MetaKeyReadFollowupIDs stores comma-separated consumed followup message IDs on ApprovalPayload.Metadata.
	MetaKeyReadFollowupIDs = "read_followup_ids"
	// MetaKeyLastFollowupAt stores the RFC3339 timestamp of the newest recorded followup message.
	MetaKeyLastFollowupAt = "last_followup_at"

	maxDigestPreviewItems = 15
)

// RadarDigestStore combines pending approval queries with alert cooldown persistence.
type RadarDigestStore interface {
	store.ApprovalStore
	store.AlertCooldownStore
}

type sourceChannelContextKey struct{}

// WithSourceChannel attaches the originating sdk.Channel to ctx so RadarService can deliver DM draft
// cards or callbacks even when invoked outside a full ChannelProvider host.
func WithSourceChannel(ctx context.Context, ch sdk.Channel) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ch == nil {
		return ctx
	}
	return context.WithValue(ctx, sourceChannelContextKey{}, ch)
}

func sourceChannelFromContext(ctx context.Context) sdk.Channel {
	if ctx == nil {
		return nil
	}
	ch, _ := ctx.Value(sourceChannelContextKey{}).(sdk.Channel)
	return ch
}

func isRadarInterceptSource(ev sdk.Event) (bool, string) {
	srcMeta := ""
	chatType := ""
	if ev.Metadata != nil {
		srcMeta = strings.ToLower(strings.TrimSpace(ev.Metadata[sdk.MetaKeySourceKind]))
		chatType = strings.ToLower(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]))
	}
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	switch {
	case kind == sdk.SourceKindCommentMention || srcMeta == sdk.SourceKindCommentMention:
		return true, sdk.SourceKindCommentMention
	case kind == sdk.SourceKindDocComment || srcMeta == sdk.SourceKindDocComment:
		return true, sdk.SourceKindDocComment
	case chatType == sdk.ChatTypeGroup:
		return true, sdk.SourceKindIMGroup
	default:
		return false, ""
	}
}

// AppendUnreadFollowupID appends followupID onto meta["unread_followup_ids"] (bounded to 20 entries)
// and updates meta["last_followup_at"] when at is non-zero.
func AppendUnreadFollowupID(meta map[string]string, followupID string, at time.Time) map[string]string {
	out := cloneMap(meta)
	if out == nil {
		out = make(map[string]string)
	}
	fid := strings.TrimSpace(followupID)
	if fid != "" {
		existing := parseCSVList(out[MetaKeyUnreadFollowupIDs])
		updated := intake.AppendBoundedUniqueID(existing, fid, intake.MaxUnreadFollowupIDsCap)
		out[MetaKeyUnreadFollowupIDs] = strings.Join(updated, ",")
	}
	if !at.IsZero() {
		out[MetaKeyLastFollowupAt] = at.UTC().Format(time.RFC3339Nano)
	}
	return out
}

// ConsumeUnreadFollowupIDs advances consumed followup IDs from unread_followup_ids into read_followup_ids.
func ConsumeUnreadFollowupIDs(meta map[string]string, targetMsgID string) map[string]string {
	out := cloneMap(meta)
	if out == nil {
		out = make(map[string]string)
	}
	unread := parseCSVList(out[MetaKeyUnreadFollowupIDs])
	if len(unread) == 0 {
		return out
	}
	rem := intake.ConsumeUnreadIDSlice(unread, targetMsgID)
	consumedCount := len(unread) - len(rem)
	if consumedCount > 0 {
		read := parseCSVList(out[MetaKeyReadFollowupIDs])
		for _, id := range unread[:consumedCount] {
			read = intake.AppendBoundedUniqueID(read, id, intake.MaxUnreadFollowupIDsCap)
		}
		out[MetaKeyReadFollowupIDs] = strings.Join(read, ",")
	}
	out[MetaKeyUnreadFollowupIDs] = strings.Join(rem, ",")
	return out
}

// HasBlockingUnreadFollowups checks meta["unread_followup_ids"] and meta["last_followup_at"]
// to determine whether unconsumed followups must block owner auto-resolution.
func HasBlockingUnreadFollowups(meta map[string]string, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	if len(meta) == 0 {
		return false, nil
	}
	unread := parseCSVList(meta[MetaKeyUnreadFollowupIDs])
	var lastFollowup time.Time
	if rawAt := strings.TrimSpace(meta[MetaKeyLastFollowupAt]); rawAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawAt); err == nil {
			lastFollowup = parsed
		} else if parsed, err := time.Parse(time.RFC3339, rawAt); err == nil {
			lastFollowup = parsed
		}
	}
	return intake.EvaluateUnreadWatermark(unread, lastFollowup, targetMsgID, ownerReplyTime)
}

func parseCSVList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// NotifyAutoResolvedCard updates an interactive DM draft card to resolved_by_owner ("Resolved in Group").
func NotifyAutoResolvedCard(ctx context.Context, ch sdk.Channel, apr store.Approval, actorID string) {
	if ch == nil || strings.TrimSpace(apr.ExternalRef) == "" {
		return
	}
	ic, ok := channelAsInteractive(ch)
	if !ok {
		return
	}
	tok := resolveChannelCallbackToken(ch, apr.ExternalRef, apr.ThreadID)
	outcome := sdk.ActionOutcome{
		ApprovalID: apr.ID,
		Status:     store.ApprovalResolvedByOwner,
		Title:      fmt.Sprintf("Resolved in Group | %s", apr.ID),
		Theme:      "grey",
		Body:       fmt.Sprintf("Draft **%s** auto-resolved because `%s` replied directly in the group.", apr.ID, actorID),
	}
	if err := ic.UpdateCallbackCard(ctx, tok, outcome, actorID); err != nil {
		logger.Warn(ctx, "failed updating auto-resolved draft callback card",
			zap.String("approval_id", apr.ID),
			zap.String("channel", ch.Name()),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func evTimeBeforeCreatedAt(evTime time.Time, createdAtRFC3339 string) bool {
	if evTime.IsZero() || strings.TrimSpace(createdAtRFC3339) == "" {
		return false
	}
	created, err := time.Parse(time.RFC3339, strings.TrimSpace(createdAtRFC3339))
	if err != nil {
		return false
	}
	return evTime.UTC().Truncate(time.Second).Before(created.UTC().Truncate(time.Second))
}

// BuildApprovalDigest formats a deterministic 0-Token summary of currently pending approvals.
func BuildApprovalDigest(ctx context.Context, replyPrefix string, st store.ApprovalStore) (string, int, error) {
	pfx := strings.TrimSpace(replyPrefix)
	if pfx == "" {
		pfx = guard.DefaultReplyPrefix
	}
	if st == nil {
		return fmt.Sprintf("%s digest: 0 pending approvals (draft_reply=0, task_dispatch=0)", pfx), 0, nil
	}
	pending, err := st.ListApprovals(ctx, store.ApprovalPending, approvalListFetchLimit)
	if err != nil {
		return "", 0, err
	}
	if len(pending) == 0 {
		return fmt.Sprintf("%s digest: 0 pending approvals (draft_reply=0, task_dispatch=0)", pfx), 0, nil
	}

	header := fmt.Sprintf("%s digest: %d pending approval(s) (%s)", pfx, len(pending), formatApprovalKindCounts(pending, true))

	lines := make([]string, 0, len(pending)+2)
	lines = append(lines, header)
	shown := 0
	for _, apr := range pending {
		if shown >= maxDigestPreviewItems {
			break
		}
		lines = append(lines, fmt.Sprintf("- [%s] (%s -> %s) %s", apr.ID, apr.Kind, guard.NonEmpty(apr.TargetAgent, "-"), guard.TruncateRunes(apr.Subject, 80)))
		shown++
	}
	if rem := len(pending) - shown; rem > 0 {
		lines = append(lines, fmt.Sprintf("...and %d more pending approval(s)", rem))
	}
	return strings.Join(lines, "\n"), len(pending), nil
}

// BuildApprovalDigestFiltered preserves the default `/digest` summary verbatim when called with
// default filters, and delegates to paginated plain-text listing when status, kind, or page is specified.
func BuildApprovalDigestFiltered(ctx context.Context, replyPrefix string, st store.ApprovalStore, filter ApprovalListFilter) (string, int, error) {
	if isDefaultApprovalFilter(filter) {
		return BuildApprovalDigest(ctx, replyPrefix, st)
	}
	return BuildApprovalListText(ctx, replyPrefix, st, filter, maxDigestPreviewItems)
}

// MaybeSendProactiveDigest delivers a pending-approval digest at most once per cooldown (default 8h)
// guarded by alert_cooldowns key "radar:digest", skipping completely when 0 approvals are pending.
func MaybeSendProactiveDigest(
	ctx context.Context,
	replyPrefix string,
	st RadarDigestStore,
	sendFn func(ctx context.Context, body string) error,
	cooldown time.Duration,
) (bool, string, error) {
	if st == nil || sendFn == nil {
		return false, "", nil
	}
	summary, pendingCount, err := BuildApprovalDigest(ctx, replyPrefix, st)
	if err != nil || pendingCount == 0 {
		return false, summary, err
	}
	if cooldown <= 0 {
		cooldown = DefaultRadarDigestCooldown
	}
	should, err := st.ShouldSendAlert(ctx, RadarDigestCooldownKey, cooldown)
	if err != nil || !should {
		return false, summary, err
	}
	if err := sendFn(ctx, summary); err != nil {
		return false, summary, err
	}
	if markErr := st.MarkAlertSent(ctx, RadarDigestCooldownKey, fmt.Sprintf("pending=%d", pendingCount)); markErr != nil {
		logger.Warn(ctx, "failed recording radar digest alert cooldown",
			zap.String("error", logger.RedactSecrets(markErr.Error())),
		)
	}
	return true, summary, nil
}
