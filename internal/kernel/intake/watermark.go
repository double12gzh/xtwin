package intake

import (
	"strings"
	"sync"
	"time"
)

// MaxUnreadFollowupIDsCap is the maximum number of unread or read followup message IDs retained per item.
const MaxUnreadFollowupIDsCap = 20

// FollowupWatermarkTracker tracks per-thread unread followup message IDs and timestamps so
// owner replies in a group do not prematurely auto-resolve pending items when new followups arrive.
type FollowupWatermarkTracker struct {
	mu      sync.Mutex
	threads map[string]*threadFollowupWatermark
}

type threadFollowupWatermark struct {
	unreadIDs    []string
	lastFollowup time.Time
}

// NewFollowupWatermarkTracker constructs an empty FollowupWatermarkTracker.
func NewFollowupWatermarkTracker() *FollowupWatermarkTracker {
	return &FollowupWatermarkTracker{
		threads: make(map[string]*threadFollowupWatermark),
	}
}

// RecordFollowup appends followupMsgID to threadID's unread_followup_ids watermark.
func (t *FollowupWatermarkTracker) RecordFollowup(threadID, followupMsgID string, at time.Time) {
	if t == nil {
		return
	}
	tid := strings.TrimSpace(threadID)
	fid := strings.TrimSpace(followupMsgID)
	if tid == "" || fid == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.threads[tid]
	if w == nil {
		w = &threadFollowupWatermark{}
		t.threads[tid] = w
	}
	w.unreadIDs = AppendBoundedUniqueID(w.unreadIDs, fid, MaxUnreadFollowupIDsCap)
	if !at.IsZero() && (w.lastFollowup.IsZero() || at.After(w.lastFollowup)) {
		w.lastFollowup = at.UTC()
	}
}

// ConsumeFollowup marks unread followups up to targetMsgID as consumed (or all when targetMsgID is empty).
func (t *FollowupWatermarkTracker) ConsumeFollowup(threadID, targetMsgID string) {
	if t == nil {
		return
	}
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.threads[tid]
	if w == nil {
		return
	}
	rem := ConsumeUnreadIDSlice(w.unreadIDs, targetMsgID)
	if len(rem) == 0 {
		delete(t.threads, tid)
		return
	}
	w.unreadIDs = rem
}

// HasBlockingUnread reports whether threadID has unread followups not addressed by targetMsgID
// or newer than replyTime.
func (t *FollowupWatermarkTracker) HasBlockingUnread(threadID, targetMsgID string, replyTime time.Time) (bool, []string) {
	if t == nil {
		return false, nil
	}
	tid := strings.TrimSpace(threadID)
	if tid == "" {
		return false, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.threads[tid]
	if w == nil {
		return false, nil
	}
	return EvaluateUnreadWatermark(w.unreadIDs, w.lastFollowup, targetMsgID, replyTime)
}

// EvaluateUnreadWatermark determines whether unread followup IDs or lastFollowup timestamp
// block owner auto-resolution for targetMsgID at ownerReplyTime.
func EvaluateUnreadWatermark(unread []string, lastFollowup time.Time, targetMsgID string, ownerReplyTime time.Time) (bool, []string) {
	if !ownerReplyTime.IsZero() && !lastFollowup.IsZero() && lastFollowup.After(ownerReplyTime) {
		return true, append([]string(nil), unread...)
	}
	if len(unread) == 0 {
		return false, nil
	}
	target := strings.TrimSpace(targetMsgID)
	if target == "" {
		return true, append([]string(nil), unread...)
	}
	for _, fid := range unread {
		if fid != target {
			return true, append([]string(nil), unread...)
		}
	}
	return false, nil
}

// AppendBoundedUniqueID appends id to ids without duplicates and bounds the resulting slice to capLen.
func AppendBoundedUniqueID(ids []string, id string, capLen int) []string {
	out := make([]string, 0, len(ids)+1)
	for _, existing := range ids {
		if existing != id {
			out = append(out, existing)
		}
	}
	out = append(out, id)
	if capLen > 0 && len(out) > capLen {
		out = out[len(out)-capLen:]
	}
	return out
}

// ConsumeUnreadIDSlice removes unread IDs up to and including targetMsgID (or all IDs when targetMsgID is empty).
func ConsumeUnreadIDSlice(unread []string, targetMsgID string) []string {
	target := strings.TrimSpace(targetMsgID)
	if target == "" {
		return nil
	}
	idx := -1
	for i, id := range unread {
		if id == target {
			idx = i
		}
	}
	if idx < 0 {
		return append([]string(nil), unread...)
	}
	if idx == len(unread)-1 {
		return nil
	}
	return append([]string(nil), unread[idx+1:]...)
}
