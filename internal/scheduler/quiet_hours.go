package scheduler

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	defaultQuietBatchMaxItems  = 200
	maxQuietDigestItemBodyRune = 160
)

// QuietHoursEvaluator deterministically evaluates whether a notification at a given instant
// should be deferred until the end of the configured quiet-hours window.
type QuietHoursEvaluator struct {
	enabled        bool
	startHour      int
	startMin       int
	endHour        int
	endMin         int
	location       *time.Location
	bypassHighRisk bool
}

// NewQuietHoursEvaluator constructs a QuietHoursEvaluator from config.
// When cfg.Enabled is false, the returned evaluator is a no-op that never defers.
func NewQuietHoursEvaluator(cfg config.QuietHoursConfig) (*QuietHoursEvaluator, error) {
	if !cfg.Enabled {
		loc, err := cfg.ResolveLocation()
		if err != nil {
			loc = time.Local
		}
		return &QuietHoursEvaluator{
			enabled:        false,
			location:       loc,
			bypassHighRisk: cfg.ShouldBypassHighRisk(),
		}, nil
	}

	sh, sm, okStart := config.ParseClockHHMM(cfg.Start)
	if !okStart {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid quiet_hours.start %q (expected HH:MM)", cfg.Start))
	}
	eh, em, okEnd := config.ParseClockHHMM(cfg.End)
	if !okEnd {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid quiet_hours.end %q (expected HH:MM)", cfg.End))
	}
	if sh == eh && sm == em {
		return nil, errcode.ErrConfigInvalid.WithMsg("quiet_hours start and end must not be equal")
	}
	loc, err := cfg.ResolveLocation()
	if err != nil {
		return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("invalid quiet_hours.timezone %q: %v", cfg.Timezone, err)).Wrap(err)
	}

	return &QuietHoursEvaluator{
		enabled:        true,
		startHour:      sh,
		startMin:       sm,
		endHour:        eh,
		endMin:         em,
		location:       loc,
		bypassHighRisk: cfg.ShouldBypassHighRisk(),
	}, nil
}

// Enabled reports whether quiet-hours evaluation is active.
func (e *QuietHoursEvaluator) Enabled() bool {
	return e != nil && e.enabled
}

// Location returns the timezone location bound to this evaluator.
func (e *QuietHoursEvaluator) Location() *time.Location {
	if e == nil || e.location == nil {
		return time.Local
	}
	return e.location
}

// IsQuiet reports whether now falls inside the active quiet-hours window [start, end),
// regardless of alert risk level.
func (e *QuietHoursEvaluator) IsQuiet(now time.Time) bool {
	inQuiet, _ := e.evalWindow(now)
	return inQuiet
}

// ShouldDefer reports whether a notification with riskLevel arriving at now should be deferred
// until the quiet window ends, returning the exact nextRelease timestamp in the evaluator's timezone.
// High-risk and critical alerts bypass quiet hours when BypassHighRisk is true.
func (e *QuietHoursEvaluator) ShouldDefer(now time.Time, riskLevel string) (shouldDefer bool, nextRelease time.Time) {
	if e == nil || !e.enabled {
		return false, time.Time{}
	}
	if e.bypassHighRisk && isHighRiskLevel(riskLevel) {
		return false, time.Time{}
	}
	return e.evalWindow(now)
}

func (e *QuietHoursEvaluator) evalWindow(now time.Time) (bool, time.Time) {
	if e == nil || !e.enabled {
		return false, time.Time{}
	}
	loc := e.Location()
	local := now.In(loc)
	curTotal := local.Hour()*60 + local.Minute()
	startTotal := e.startHour*60 + e.startMin
	endTotal := e.endHour*60 + e.endMin

	if startTotal < endTotal {
		// Same-day window, e.g. 13:00-14:00.
		if curTotal >= startTotal && curTotal < endTotal {
			release := time.Date(local.Year(), local.Month(), local.Day(), e.endHour, e.endMin, 0, 0, loc)
			return true, release
		}
		return false, time.Time{}
	}

	// Cross-midnight window, e.g. 23:00-08:00.
	if curTotal >= startTotal {
		release := time.Date(local.Year(), local.Month(), local.Day()+1, e.endHour, e.endMin, 0, 0, loc)
		return true, release
	}
	if curTotal < endTotal {
		release := time.Date(local.Year(), local.Month(), local.Day(), e.endHour, e.endMin, 0, 0, loc)
		return true, release
	}
	return false, time.Time{}
}

func isHighRiskLevel(riskLevel string) bool {
	switch strings.ToLower(strings.TrimSpace(riskLevel)) {
	case "high", "critical", "danger", "urgent", "p0", "p1", "high_risk", "high-risk":
		return true
	default:
		return false
	}
}

// DeferredNotification represents one low/normal-priority notification held during quiet hours.
type DeferredNotification struct {
	Key         string            `json:"key,omitempty"`
	Channel     string            `json:"channel,omitempty"`
	Target      string            `json:"target,omitempty"`
	RiskLevel   string            `json:"risk_level,omitempty"`
	Title       string            `json:"title,omitempty"`
	Body        string            `json:"body"`
	ActionHint  string            `json:"action_hint,omitempty"`
	QueuedAt    time.Time         `json:"queued_at"`
	ReleaseAt   time.Time         `json:"release_at"`
	Occurrences int               `json:"occurrences"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

func cloneDeferredNotification(in DeferredNotification) DeferredNotification {
	out := in
	if len(in.Metadata) > 0 {
		out.Metadata = make(map[string]string, len(in.Metadata))
		maps.Copy(out.Metadata, in.Metadata)
	}
	return out
}

// QuietBatchQueue is a bounded, thread-safe queue collecting deferred notifications during
// quiet hours and flushing a concise batched digest once their release window arrives.
type QuietBatchQueue struct {
	mu       sync.Mutex
	maxItems int
	items    []DeferredNotification
	dropped  int
}

// NewQuietBatchQueue constructs a thread-safe QuietBatchQueue bounded to maxItems (default 200).
func NewQuietBatchQueue(maxItems int) *QuietBatchQueue {
	if maxItems <= 0 {
		maxItems = defaultQuietBatchMaxItems
	}
	return &QuietBatchQueue{
		maxItems: maxItems,
		items:    make([]DeferredNotification, 0, 16),
	}
}

// Enqueue appends a deferred notification to the queue, deduplicating non-empty keys within
// the same (channel, target) destination and bounding total queued items.
func (q *QuietBatchQueue) Enqueue(item DeferredNotification) {
	if q == nil {
		return
	}
	clean := cloneDeferredNotification(item)
	clean.Key = strings.TrimSpace(clean.Key)
	clean.Channel = strings.TrimSpace(clean.Channel)
	clean.Target = strings.TrimSpace(clean.Target)
	clean.Title = strings.TrimSpace(clean.Title)
	clean.Body = strings.TrimSpace(clean.Body)
	clean.ActionHint = strings.TrimSpace(clean.ActionHint)
	if clean.QueuedAt.IsZero() {
		clean.QueuedAt = time.Now().UTC()
	}
	if clean.Occurrences <= 0 {
		clean.Occurrences = 1
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	if clean.Key != "" {
		for i := range q.items {
			existing := &q.items[i]
			if existing.Key == clean.Key &&
				strings.EqualFold(existing.Channel, clean.Channel) &&
				existing.Target == clean.Target {
				existing.Occurrences += clean.Occurrences
				if clean.Title != "" {
					existing.Title = clean.Title
				}
				if clean.Body != "" {
					existing.Body = clean.Body
				}
				if clean.ActionHint != "" {
					existing.ActionHint = clean.ActionHint
				}
				if clean.ReleaseAt.After(existing.ReleaseAt) {
					existing.ReleaseAt = clean.ReleaseAt
				}
				return
			}
		}
	}

	if len(q.items) >= q.maxItems {
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = clean
		q.dropped++
		return
	}
	q.items = append(q.items, clean)
}

// Len returns the current number of queued deferred notifications.
func (q *QuietBatchQueue) Len() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Dropped returns the cumulative count of oldest items evicted due to queue capacity.
func (q *QuietBatchQueue) Dropped() int {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// Pending returns a snapshot copy of currently queued notifications.
func (q *QuietBatchQueue) Pending() []DeferredNotification {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]DeferredNotification, len(q.items))
	for i, it := range q.items {
		out[i] = cloneDeferredNotification(it)
	}
	return out
}

// DrainDue atomically removes and returns all queued notifications whose ReleaseAt <= now
// (or whose ReleaseAt is zero). Notifications scheduled for a later release stay queued.
func (q *QuietBatchQueue) DrainDue(now time.Time) []DeferredNotification {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	due := make([]DeferredNotification, 0, len(q.items))
	remaining := make([]DeferredNotification, 0, len(q.items))
	for _, it := range q.items {
		if it.ReleaseAt.IsZero() || !now.Before(it.ReleaseAt) {
			due = append(due, cloneDeferredNotification(it))
		} else {
			remaining = append(remaining, it)
		}
	}
	q.items = remaining
	return due
}

// DrainAll atomically removes and returns all queued notifications.
func (q *QuietBatchQueue) DrainAll() []DeferredNotification {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	out := make([]DeferredNotification, len(q.items))
	for i, it := range q.items {
		out[i] = cloneDeferredNotification(it)
	}
	q.items = q.items[:0]
	return out
}

type quietBatchGroupKey struct {
	channel string
	target  string
}

// FlushDue drains due notifications at now, groups them by (channel, target), formats a concise
// batched digest per destination, and delivers each batch via sendFn. Any group whose delivery
// fails is safely re-enqueued so notifications are never lost.
func (q *QuietBatchQueue) FlushDue(
	ctx context.Context,
	now time.Time,
	sendFn func(ctx context.Context, channel, target, digest string, items []DeferredNotification) error,
) (int, error) {
	if q == nil || sendFn == nil {
		return 0, nil
	}
	due := q.DrainDue(now)
	if len(due) == 0 {
		return 0, nil
	}

	grouped := make(map[quietBatchGroupKey][]DeferredNotification, 4)
	keys := make([]quietBatchGroupKey, 0, 4)
	for _, it := range due {
		gk := quietBatchGroupKey{
			channel: strings.ToLower(strings.TrimSpace(it.Channel)),
			target:  strings.TrimSpace(it.Target),
		}
		if _, ok := grouped[gk]; !ok {
			keys = append(keys, gk)
		}
		grouped[gk] = append(grouped[gk], it)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].channel != keys[j].channel {
			return keys[i].channel < keys[j].channel
		}
		return keys[i].target < keys[j].target
	})

	flushed := 0
	var firstErr error
	for _, gk := range keys {
		items := grouped[gk]
		digest := FormatBatchDigest(items)
		if err := sendFn(ctx, items[0].Channel, items[0].Target, digest, items); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			for _, it := range items {
				q.Enqueue(it)
			}
			continue
		}
		flushed += len(items)
	}
	return flushed, firstErr
}

// FormatBatchDigest renders a concise, secret-redacted summary of deferred notifications.
func FormatBatchDigest(items []DeferredNotification) string {
	if len(items) == 0 {
		return ""
	}
	noun := "notifications"
	if len(items) == 1 {
		noun = "notification"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Quiet Hours Digest (%d deferred %s):", len(items), noun)
	for _, it := range items {
		b.WriteString("\n- ")
		if !it.QueuedAt.IsZero() {
			fmt.Fprintf(&b, "[%s] ", it.QueuedAt.Format("15:04"))
		}
		title := logger.RedactSecrets(strings.TrimSpace(it.Title))
		body := logger.RedactSecrets(truncateQuietSummary(strings.TrimSpace(it.Body), maxQuietDigestItemBodyRune))
		switch {
		case title != "" && body != "":
			fmt.Fprintf(&b, "%s: %s", title, body)
		case title != "":
			b.WriteString(title)
		default:
			b.WriteString(body)
		}
		if it.Occurrences > 1 {
			fmt.Fprintf(&b, " (x%d)", it.Occurrences)
		}
	}
	return b.String()
}

func truncateQuietSummary(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-3]) + "..."
}
