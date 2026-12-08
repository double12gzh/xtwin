package dingtalk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	defaultDroppedMessageTTL = 24 * time.Hour
	defaultDroppedMessageMax = 2000
	maxSeenPollMessageIDs    = 200
	defaultOwnerDMMinBackoff = 1 * time.Second
	defaultOwnerDMMaxBackoff = 3 * time.Second
	startupAuthAlignTimeout  = 5 * time.Second
	pollStateFileName        = "dingtalk_poll_state.json"
	menuStateFileName        = "command-menu.json"
	cursorKeyAliasGroups     = "dingtalk:poll_alias_groups"
	cursorKeyOwnerDM         = "dingtalk:poll_owner_dm"
	maxAlertSnippetRunes     = 1000
)

// AliasPollResult summarizes one incremental `poll-alias-groups` pass.
type AliasPollResult struct {
	GroupsChecked     int  `json:"groups_checked"`
	Emitted           int  `json:"emitted"`
	SkippedDedup      int  `json:"skipped_dedup"`
	DroppedRecorded   int  `json:"dropped_recorded"`
	Errors            int  `json:"errors"`
	YieldedMenuActive bool `json:"yielded_menu_active,omitempty"`
}

// OwnerDMScanSummary captures diagnostic counters persisted on every `poll-owner-dm` exit branch.
type OwnerDMScanSummary struct {
	CompleteRead       bool   `json:"complete_read"`
	ReadError          int    `json:"read_error"`
	Routed             int    `json:"routed"`
	SkippedStale       int    `json:"skipped_stale"`
	SkippedInvalidTime int    `json:"skipped_invalid_time"`
	BlockedByEcho      int    `json:"blocked_by_echo"`
	ResolvedCID        bool   `json:"resolved_cid"`
	ErrorDetail        string `json:"error_detail,omitempty"`
}

// OwnerDMPollResult summarizes one `poll-owner-dm` pass.
type OwnerDMPollResult struct {
	Active            bool               `json:"active"`
	Error             bool               `json:"error"`
	Complete          bool               `json:"complete"`
	WatermarkAdvanced bool               `json:"watermark_advanced"`
	SkippedNoTarget   bool               `json:"skipped_no_target,omitempty"`
	OwnerDMCID        string             `json:"owner_dm_cid,omitempty"`
	ScanFrom          string             `json:"scan_from,omitempty"`
	Summary           OwnerDMScanSummary `json:"summary"`
}

type pollPersistentState struct {
	Version         int                `json:"version"`
	OwnerDMCID      string             `json:"owner_dm_cid,omitempty"`
	ScanFrom        string             `json:"scan_from,omitempty"`
	OwnerDMSeenIDs  []string           `json:"owner_dm_seen_ids,omitempty"`
	LastOwnerDMScan OwnerDMScanSummary `json:"last_owner_dm_scan,omitempty"`
	LastOwnerDMAt   string             `json:"last_owner_dm_at,omitempty"`
	AliasSeenIDs    []string           `json:"alias_seen_ids,omitempty"`
	DroppedMessages map[string]int64   `json:"dropped_messages,omitempty"`
}

type recentAlertItem struct {
	MessageID string
	Sender    string
	Text      string
}

type droppedMessageCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	entries    map[string]time.Time
	order      []string
}

func newDroppedMessageCache(ttl time.Duration, maxEntries int) *droppedMessageCache {
	if ttl <= 0 {
		ttl = defaultDroppedMessageTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultDroppedMessageMax
	}
	return &droppedMessageCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[string]time.Time),
	}
}

func (d *droppedMessageCache) pruneExpiredLocked(now time.Time) {
	if len(d.order) == 0 {
		return
	}
	kept := d.order[:0]
	for _, id := range d.order {
		ts, ok := d.entries[id]
		if !ok {
			continue
		}
		if !now.Before(ts.Add(d.ttl)) {
			delete(d.entries, id)
			continue
		}
		kept = append(kept, id)
	}
	d.order = kept
}

func (d *droppedMessageCache) Record(msgID string, now time.Time) {
	id := strings.TrimSpace(msgID)
	if d == nil || id == "" {
		return
	}
	nowUTC := now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneExpiredLocked(nowUTC)
	if _, exists := d.entries[id]; !exists {
		d.order = append(d.order, id)
	}
	d.entries[id] = nowUTC
	for len(d.entries) > d.maxEntries && len(d.order) > 0 {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.entries, oldest)
	}
}

func (d *droppedMessageCache) Has(msgID string, now time.Time) bool {
	id := strings.TrimSpace(msgID)
	if d == nil || id == "" {
		return false
	}
	nowUTC := now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	ts, exists := d.entries[id]
	if !exists {
		return false
	}
	if !nowUTC.Before(ts.Add(d.ttl)) {
		delete(d.entries, id)
		return false
	}
	return true
}

func (d *droppedMessageCache) Len(now time.Time) int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneExpiredLocked(now.UTC())
	return len(d.entries)
}

func (d *droppedMessageCache) Snapshot(now time.Time) map[string]int64 {
	if d == nil {
		return nil
	}
	nowUTC := now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneExpiredLocked(nowUTC)
	if len(d.entries) == 0 {
		return nil
	}
	out := make(map[string]int64, len(d.entries))
	for id, ts := range d.entries {
		out[id] = ts.Unix()
	}
	return out
}

func (d *droppedMessageCache) Load(saved map[string]int64, now time.Time) {
	if d == nil || len(saved) == 0 {
		return
	}
	nowUTC := now.UTC()
	type pair struct {
		id string
		ts time.Time
	}
	items := make([]pair, 0, len(saved))
	for rawID, epochSec := range saved {
		id := strings.TrimSpace(rawID)
		if id == "" || epochSec <= 0 {
			continue
		}
		ts := time.Unix(epochSec, 0).UTC()
		if !nowUTC.Before(ts.Add(d.ttl)) {
			continue
		}
		items = append(items, pair{id: id, ts: ts})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ts.Equal(items[j].ts) {
			return items[i].id < items[j].id
		}
		return items[i].ts.Before(items[j].ts)
	})
	if len(items) > d.maxEntries {
		items = items[len(items)-d.maxEntries:]
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, it := range items {
		if _, exists := d.entries[it.id]; !exists {
			d.order = append(d.order, it.id)
		}
		d.entries[it.id] = it.ts
	}
	for len(d.entries) > d.maxEntries && len(d.order) > 0 {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.entries, oldest)
	}
}

// OwnerDMBackoff implements 1s–3s adaptive polling backoff for `poll-owner-dm`.
type OwnerDMBackoff struct {
	min     time.Duration
	max     time.Duration
	delay   time.Duration
	failed  bool
	started bool
}

// NewOwnerDMBackoff constructs an adaptive backoff bounded to [minDelay, maxDelay] (default 1s..3s).
func NewOwnerDMBackoff(minDelay, maxDelay time.Duration) *OwnerDMBackoff {
	if minDelay <= 0 {
		minDelay = defaultOwnerDMMinBackoff
	}
	if maxDelay < minDelay {
		maxDelay = defaultOwnerDMMaxBackoff
		if maxDelay < minDelay {
			maxDelay = minDelay
		}
	}
	return &OwnerDMBackoff{
		min:   minDelay,
		max:   maxDelay,
		delay: minDelay,
	}
}

// NextDelay computes the next wait duration based on whether the latest poll observed activity or an error.
func (b *OwnerDMBackoff) NextDelay(active, hasErr bool) time.Duration {
	if b == nil {
		return defaultOwnerDMMinBackoff
	}
	if !hasErr && (active || b.failed) {
		b.delay = b.min
	} else if hasErr || b.started {
		b.delay *= 2
		if b.delay > b.max {
			b.delay = b.max
		}
		if b.delay < b.min {
			b.delay = b.min
		}
	}
	b.failed = hasErr
	b.started = true
	return b.delay
}

// SetCursorStore configures a monotonic store.CursorStore for polling watermarks.
func (c *Channel) SetCursorStore(cs store.CursorStore) {
	if c == nil {
		return
	}
	c.pollMu.Lock()
	c.cursorStore = cs
	c.pollMu.Unlock()
}

// SetPollStatePath configures the JSON file path used to persist polling watermarks and `dropped_messages`.
func (c *Channel) SetPollStatePath(path string) {
	if c == nil {
		return
	}
	cleaned := strings.TrimSpace(path)
	if cleaned != "" {
		cleaned = filepath.Clean(cleaned)
	}
	c.pollMu.Lock()
	c.pollStatePath = cleaned
	c.pollState = nil
	c.pollMu.Unlock()
	if cleaned != "" {
		c.pollMu.Lock()
		_ = c.ensurePollStateLocked()
		c.pollMu.Unlock()
	}
}

func isUnexpandedEnvPlaceholder(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "${") && strings.HasSuffix(trimmed, "}")
}

// SetOwnerDMConversationID configures an explicit owner self-DM conversation ID for `poll-owner-dm`.
func (c *Channel) SetOwnerDMConversationID(cid string) {
	if c == nil {
		return
	}
	trimmed := strings.TrimSpace(cid)
	if isUnexpandedEnvPlaceholder(trimmed) {
		return
	}
	c.pollMu.Lock()
	st := c.ensurePollStateLocked()
	if trimmed != "" {
		st.OwnerDMCID = trimmed
	}
	c.pollMu.Unlock()
}

// SetAliasGroups configures group -> mention alias mappings for `poll-alias-groups`.
func (c *Channel) SetAliasGroups(groups map[string][]string) {
	if c == nil {
		return
	}
	cloned := make(map[string][]string, len(groups))
	for rawCID, aliases := range groups {
		cid := strings.TrimSpace(rawCID)
		if cid == "" || strings.HasPrefix(cid, "dm:") || isUnexpandedEnvPlaceholder(cid) {
			continue
		}
		norm := normalizeAliasList(aliases)
		if len(norm) > 0 {
			cloned[cid] = norm
		}
	}
	c.aliasMu.Lock()
	c.aliasGroups = cloned
	c.aliasMu.Unlock()
}

// SetAgents extracts `match_threads` + `mention_aliases` bindings from workspace AgentConfigs
// for `poll-alias-groups`.
func (c *Channel) SetAgents(agents map[string]config.AgentConfig) {
	if c == nil {
		return
	}
	c.SetAliasGroups(CollectAliasGroupMap(agents, c.cfg.GlobalMentionAliases))
}

// CollectAliasGroupMap builds a deterministic `conversation_id -> []aliases` map from agents
// configured with both `match_threads` and `mention_aliases` (for DingTalk or channel-unconstrained agents).
func CollectAliasGroupMap(agents map[string]config.AgentConfig, globalAliases []string) map[string][]string {
	if len(agents) == 0 {
		return nil
	}
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make(map[string][]string)
	for _, name := range names {
		ag := agents[name]
		if !agentAllowsDingTalkChannel(ag.MatchChannels) {
			continue
		}
		if len(ag.MatchThreads) == 0 || len(ag.MentionAliases) == 0 {
			continue
		}
		combined := make([]string, 0, len(ag.MentionAliases)+len(globalAliases))
		combined = append(combined, ag.MentionAliases...)
		combined = append(combined, globalAliases...)
		normAliases := normalizeAliasList(combined)
		if len(normAliases) == 0 {
			continue
		}
		for _, rawThread := range ag.MatchThreads {
			cid := strings.TrimSpace(rawThread)
			if cid == "" || strings.HasPrefix(cid, "dm:") {
				continue
			}
			out[cid] = normalizeAliasList(append(out[cid], normAliases...))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func agentAllowsDingTalkChannel(channels []string) bool {
	if len(channels) == 0 {
		return true
	}
	for _, ch := range channels {
		if strings.EqualFold(strings.TrimSpace(ch), channelName) {
			return true
		}
	}
	return false
}

func normalizeAliasList(aliases []string) []string {
	if len(aliases) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(aliases))
	out := make([]string, 0, len(aliases))
	for _, raw := range aliases {
		cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
		if cleaned == "" {
			continue
		}
		key := strings.ToLower(cleaned)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cleaned)
	}
	return out
}

func (c *Channel) effectiveAliasGroupMap() map[string][]string {
	if c == nil {
		return nil
	}
	out := make(map[string][]string)
	addMap := func(src map[string][]string) {
		for rawCID, aliases := range src {
			cid := strings.TrimSpace(rawCID)
			if cid == "" || strings.HasPrefix(cid, "dm:") || isUnexpandedEnvPlaceholder(cid) {
				continue
			}
			combined := make([]string, 0, len(aliases)+len(c.cfg.GlobalMentionAliases))
			combined = append(combined, aliases...)
			combined = append(combined, c.cfg.GlobalMentionAliases...)
			norm := normalizeAliasList(combined)
			if len(norm) > 0 {
				out[cid] = normalizeAliasList(append(out[cid], norm...))
			}
		}
	}
	addMap(c.cfg.AliasGroups)
	c.aliasMu.RLock()
	addMap(c.aliasGroups)
	c.aliasMu.RUnlock()
	if len(out) == 0 {
		return nil
	}
	return out
}

// AlignOwnerIDs runs an optional startup `dws auth status --readonly --format json` call
// to align the Owner's `userId` (staff/user ID) and `openDingTalkId`.
// It never fails startup if `dws` is unavailable or unauthenticated; all errors are secret-redacted.
func (c *Channel) AlignOwnerIDs(ctx context.Context) (userID, openDingTalkID string) {
	if c == nil || ctx == nil {
		return "", ""
	}
	if c.execFn == nil {
		if _, err := exec.LookPath(c.bin); err != nil {
			logger.Warn(ctx, "skipping dingtalk owner identity alignment because dws binary is unavailable",
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			return "", ""
		}
	}

	alignCtx, cancel := context.WithTimeout(sdk.WithInteractiveExecution(ctx, false), startupAuthAlignTimeout)
	defer cancel()

	args := []string{"auth", "status", "--readonly", "--format", "json"}
	args = appendProfileFlag(args, c.cfg.Profile)

	res, err := c.runJSON(alignCtx, args)
	if err != nil {
		logger.Warn(ctx, "optional dingtalk auth status owner alignment failed",
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
		return "", ""
	}
	if auth, hasAuth := res["authenticated"].(bool); hasAuth && !auth {
		logger.Debug(ctx, "dingtalk cli not authenticated during startup owner alignment")
		return "", ""
	}

	userID, openDingTalkID = extractAuthIdentityIDs(res)
	if userID == "" && openDingTalkID == "" {
		return "", ""
	}

	c.ownerMu.Lock()
	if c.ownerSet == nil {
		c.ownerSet = make(map[string]struct{}, 2)
	}
	if userID != "" {
		c.ownerUserID = userID
		c.ownerSet[userID] = struct{}{}
	}
	if openDingTalkID != "" {
		c.ownerOpenID = openDingTalkID
		c.ownerSet[openDingTalkID] = struct{}{}
	}
	c.ownerMu.Unlock()

	logger.Info(ctx, "aligned dingtalk owner identity from dws auth status",
		zap.Bool("has_user_id", userID != ""),
		zap.Bool("has_open_dingtalk_id", openDingTalkID != ""),
	)
	return userID, openDingTalkID
}

// AlignedOwnerIDs returns the Owner userId and openDingTalkId aligned via `dws auth status`.
func (c *Channel) AlignedOwnerIDs() (userID, openDingTalkID string) {
	if c == nil {
		return "", ""
	}
	c.ownerMu.RLock()
	defer c.ownerMu.RUnlock()
	return c.ownerUserID, c.ownerOpenID
}

func extractAuthIdentityIDs(res map[string]any) (userID, openID string) {
	if len(res) == 0 {
		return "", ""
	}
	containers := []map[string]any{res}
	for _, key := range []string{"data", "user", "account", "profile", "identity"} {
		if sub := asJSONMap(res[key]); len(sub) > 0 {
			containers = append(containers, sub)
			for _, nestedKey := range []string{"user", "account", "profile"} {
				if nested := asJSONMap(sub[nestedKey]); len(nested) > 0 {
					containers = append(containers, nested)
				}
			}
		}
	}
	userID = firstMapString(containers, "userId", "user_id", "staffId", "staff_id", "uid")
	openID = firstMapString(containers, "openDingTalkId", "open_dingtalk_id", "openDingtalkId", "openId", "open_id")
	return userID, openID
}

func (c *Channel) currentOwnerOpenID() string {
	if c == nil {
		return ""
	}
	c.ownerMu.RLock()
	oid := strings.TrimSpace(c.ownerOpenID)
	var fallback string
	for id := range c.ownerSet {
		if looksLikeOpenDingTalkID(id) {
			fallback = id
			break
		}
	}
	c.ownerMu.RUnlock()
	if oid != "" {
		return oid
	}
	if target := strings.TrimSpace(c.cfg.TargetUserID); looksLikeOpenDingTalkID(target) {
		return target
	}
	return fallback
}

func looksLikeOpenDingTalkID(id string) bool {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return false
	}
	return strings.HasPrefix(trimmed, "Dd") || strings.HasPrefix(trimmed, "odt_") || strings.HasPrefix(trimmed, "$:")
}

// RecordMenuInteraction marks the current channel timestamp as an active menu interaction.
func (c *Channel) RecordMenuInteraction() {
	if c == nil {
		return
	}
	c.RecordMenuInteractionAt(c.now())
}

// RecordMenuInteractionAt records a menu interaction timestamp used for cooldown yielding.
func (c *Channel) RecordMenuInteractionAt(at time.Time) {
	if c == nil || at.IsZero() {
		return
	}
	ns := at.UTC().UnixNano()
	for {
		prev := c.lastMenuActiveNano.Load()
		if ns <= prev {
			return
		}
		if c.lastMenuActiveNano.CompareAndSwap(prev, ns) {
			return
		}
	}
}

// IsMenuRecentlyActive reports whether an interactive menu session is currently within its cooldown window.
func (c *Channel) IsMenuRecentlyActive() bool {
	if c == nil {
		return false
	}
	return c.isMenuRecentlyActiveAt(c.now())
}

func (c *Channel) isMenuRecentlyActiveAt(now time.Time) bool {
	cooldown := c.cfg.MenuCooldownDuration()
	if cooldown <= 0 {
		return false
	}
	nowUTC := now.UTC()
	if lastNS := c.lastMenuActiveNano.Load(); lastNS > 0 {
		lastAt := time.Unix(0, lastNS).UTC()
		if !nowUTC.Before(lastAt) && nowUTC.Sub(lastAt) < cooldown {
			return true
		}
	}
	statePath := c.effectivePollStatePath()
	if statePath == "" {
		return false
	}
	menuFile := filepath.Join(filepath.Dir(statePath), menuStateFileName)
	return checkMenuStateFileActive(menuFile, nowUTC, cooldown)
}

func checkMenuStateFileActive(menuFile string, now time.Time, cooldown time.Duration) bool {
	raw, err := readConfinedRegularFile(menuFile, 1024*1024)
	if err != nil || len(raw) == 0 {
		return false
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || len(data) == 0 {
		return false
	}
	var cards []map[string]any
	if card := asJSONMap(data["card"]); len(card) > 0 {
		cards = append(cards, card)
	}
	if cardMap := asJSONMap(data["cards"]); len(cardMap) > 0 {
		for _, v := range cardMap {
			if cm := asJSONMap(v); len(cm) > 0 {
				cards = append(cards, cm)
			}
		}
	}
	for _, card := range cards {
		lastNav := asJSONMap(card["last_nav"])
		if len(lastNav) == 0 {
			continue
		}
		if ts, ok := parseTimestampValue(lastNav["at"]); ok {
			if !now.Before(ts) && now.Sub(ts) < cooldown {
				return true
			}
		}
	}
	return false
}

func isMenuInteractionEvent(ev sdk.Event) bool {
	if ev.Kind == eventKindAction || ev.Kind == eventKindCard {
		return true
	}
	if ev.Metadata != nil {
		if strings.TrimSpace(ev.Metadata["menu_intent_id"]) != "" || strings.TrimSpace(ev.Metadata["intent_id"]) != "" {
			return true
		}
	}
	trimmed := strings.TrimSpace(ev.Text)
	return trimmed == menuCommandPrefix || strings.HasPrefix(trimmed, menuCommandPrefix+" ")
}

// RecordDroppedMessage adds msgID to the bounded 24h/2000-entry `dropped_messages` dedup cache.
func (c *Channel) RecordDroppedMessage(msgID string) {
	if c == nil {
		return
	}
	now := c.now()
	c.recordDroppedMessageAt(msgID, now)
	c.pollMu.Lock()
	st := c.ensurePollStateLocked()
	c.savePollStateLocked(st, now)
	c.pollMu.Unlock()
}

// IsDroppedMessage reports whether msgID is active in the `dropped_messages` dedup cache.
func (c *Channel) IsDroppedMessage(msgID string) bool {
	if c == nil || c.droppedCache == nil {
		return false
	}
	return c.droppedCache.Has(msgID, c.now())
}

func (c *Channel) recordDroppedMessageAt(msgID string, now time.Time) {
	if c == nil || c.droppedCache == nil {
		return
	}
	c.droppedCache.Record(msgID, now)
}

// PollAliasGroupsOnce executes one incremental `poll-alias-groups` pass across configured
// `match_threads` + `mention_aliases` DingTalk groups.
func (c *Channel) PollAliasGroupsOnce(ctx context.Context, onEvent func(context.Context, sdk.Event)) AliasPollResult {
	if c == nil || ctx == nil {
		return AliasPollResult{}
	}
	groupAliases := c.effectiveAliasGroupMap()
	if len(groupAliases) == 0 {
		return AliasPollResult{}
	}
	now := c.now()
	if c.isMenuRecentlyActiveAt(now) {
		logger.Debug(ctx, "yielding dingtalk alias-group poll during active menu window")
		return AliasPollResult{YieldedMenuActive: true}
	}

	c.pollMu.Lock()
	st := c.ensurePollStateLocked()
	seenAliasSet := sliceToSet(st.AliasSeenIDs)
	seenAliasOrder := append([]string(nil), st.AliasSeenIDs...)
	c.pollMu.Unlock()

	cids := make([]string, 0, len(groupAliases))
	for cid := range groupAliases {
		cids = append(cids, cid)
	}
	sort.Strings(cids)

	cutoff := now.Add(-c.cfg.PollAliasWindowDuration())
	limit := c.cfg.EffectivePollAliasLimit()
	senderDenyRe := compileOptionalPattern(c.cfg.BotAlertSenderPattern)

	var (
		res           AliasPollResult
		stateModified bool
		latestTS      time.Time
		latestMsgID   string
	)

	pollCtx := sdk.WithInteractiveExecution(ctx, false)
	for _, cid := range cids {
		if ctx.Err() != nil {
			break
		}
		aliases := groupAliases[cid]
		compiledAliases := compileAliasRegexes(aliases)
		res.GroupsChecked++

		args := []string{
			"chat", "+chat-messages",
			"--open-conversation-id", cid,
			"--no-reactions",
			"--limit", strconv.Itoa(limit),
			"-f", "json",
		}
		args = appendProfileFlag(args, c.cfg.Profile)

		rawRes, err := c.runJSON(pollCtx, args)
		if err != nil {
			res.Errors++
			logger.Warn(ctx, "dingtalk alias-group history poll failed",
				zap.String("conversation_id", cid),
				zap.String("error", logger.RedactSecrets(err.Error())),
			)
			continue
		}

		items := extractHistoryItems(rawRes)
		c.sortHistoryItemsChronologically(items)

		var recentAlerts []recentAlertItem
		for _, item := range items {
			mid := firstNonEmptyString(item[metaKeyMessageID], item["messageId"], item["openMessageId"], item["id"])
			ts, hasTS := parseEventTimestampInLocation(item, c.localLoc())

			if c.isBotAlertMessage(item, senderDenyRe) {
				if (!hasTS || !ts.Before(cutoff)) && (!c.hasSentMessageID(mid)) {
					if snippet := extractAlertCardSnippet(item); snippet != "" {
						recentAlerts = append(recentAlerts, recentAlertItem{
							MessageID: mid,
							Sender:    extractHistorySenderLabel(item),
							Text:      truncateContextRunes(snippet, maxAlertSnippetRunes),
						})
						if len(recentAlerts) > 2 {
							recentAlerts = recentAlerts[len(recentAlerts)-2:]
						}
					}
				}
				continue
			}

			if mid == "" {
				continue
			}
			if c.droppedCache.Has(mid, now) {
				res.SkippedDedup++
				continue
			}
			if _, seen := seenAliasSet[mid]; seen || c.hasStreamSeenMessageID(mid) {
				res.SkippedDedup++
				continue
			}
			if hasTS && ts.Before(cutoff) {
				continue
			}
			if c.hasSentMessageID(mid) {
				c.recordDroppedMessageAt(mid, now)
				stateModified = true
				res.DroppedRecorded++
				continue
			}

			rawText, _, _, richMentions := extractDingTalkMessageAndAttachments(item)
			if strings.TrimSpace(rawText) == "" {
				rawText = extractHistoryItemText(item)
			}
			trimmedRaw := strings.TrimSpace(rawText)
			if trimmedRaw == "" ||
				(c.replyPrefix != "" && strings.HasPrefix(trimmedRaw, c.replyPrefix)) ||
				isCommandReceiptEcho(trimmedRaw, isSelfPayload(item)) {
				c.recordDroppedMessageAt(mid, now)
				stateModified = true
				res.DroppedRecorded++
				continue
			}

			matchedAliases := matchPlainTextAliases(rawText, richMentions, compiledAliases)
			if len(matchedAliases) == 0 {
				c.recordDroppedMessageAt(mid, now)
				stateModified = true
				res.DroppedRecorded++
				continue
			}

			ev, ok := c.buildAliasPollEvent(ctx, cid, mid, item, matchedAliases, recentAlerts, now)
			if !ok {
				c.recordDroppedMessageAt(mid, now)
				stateModified = true
				res.DroppedRecorded++
				continue
			}

			if !c.claimPolledMessageID(mid) {
				res.SkippedDedup++
				continue
			}
			seenAliasSet[mid] = struct{}{}
			seenAliasOrder = appendBoundedUnique(seenAliasOrder, mid, maxSeenPollMessageIDs)
			stateModified = true
			if !hasTS {
				ts = now
			}
			if ts.After(latestTS) || (ts.Equal(latestTS) && mid > latestMsgID) {
				latestTS = ts
				latestMsgID = mid
			}

			if onEvent != nil {
				evCtx, _ := logger.EnsureRequestID(ctx, "dt")
				ev.RequestID = logger.RequestIDFromContext(evCtx)
				onEvent(evCtx, ev)
			}
			res.Emitted++
		}
	}

	if stateModified {
		c.pollMu.Lock()
		st := c.ensurePollStateLocked()
		st.AliasSeenIDs = seenAliasOrder
		c.savePollStateLocked(st, now)
		c.pollMu.Unlock()
	}
	if res.Emitted > 0 {
		if latestTS.IsZero() {
			latestTS = now
		}
		c.advancePollCursor(ctx, cursorKeyAliasGroups, latestTS.UTC().Format(time.RFC3339Nano), latestMsgID)
	}
	return res
}

func (c *Channel) buildAliasPollEvent(
	ctx context.Context,
	cid, mid string,
	item map[string]any,
	matchedAliases []string,
	recentAlerts []recentAlertItem,
	now time.Time,
) (sdk.Event, bool) {
	cp := cloneHistoryEventMap(item, cid, mid, "poll_alias_group", "2")

	ev, ok, hasTS := parseInboundEventMapInLocation(cp, now, c.localLoc())
	if !ok {
		return sdk.Event{}, false
	}
	if !c.checkCommandFreshness(ctx, ev, hasTS, now) {
		return sdk.Event{}, false
	}
	if ev.Metadata == nil {
		ev.Metadata = make(map[string]string, 6)
	}
	ev.ID = nonEmpty(ev.ID, mid)
	ev.ThreadID = nonEmpty(ev.ThreadID, cid)
	ev.Metadata[metaKeyConversationID] = nonEmpty(ev.Metadata[metaKeyConversationID], cid)
	ev.Metadata[metaKeyMessageID] = nonEmpty(ev.Metadata[metaKeyMessageID], mid)
	ev.Metadata[sdk.MetaKeyChatType] = sdk.ChatTypeGroup
	ev.Metadata[sdk.MetaKeyBotAddressed] = strTrue
	ev.Metadata["ingress_source"] = "poll_alias_group"
	ev.Metadata[sdk.MetaKeyMentionedNames] = mergeMentionedNames(ev.Metadata[sdk.MetaKeyMentionedNames], matchedAliases)

	if len(recentAlerts) > 0 && strings.TrimSpace(ev.Metadata[sdk.MetaKeyContextWindow]) == "" {
		lines := make([]string, 0, len(recentAlerts))
		for _, alert := range recentAlerts {
			label := nonEmpty(alert.Sender, "bot")
			lines = append(lines, fmt.Sprintf("[%s]: %s", label, alert.Text))
		}
		ev.Metadata[sdk.MetaKeyContextWindow] = strings.Join(lines, "\n")
		if last := recentAlerts[len(recentAlerts)-1]; last.MessageID != "" {
			ev.Metadata["preceding_alert_message_id"] = last.MessageID
		}
	}
	return ev, true
}

// PollOwnerDMOnce executes one `poll-owner-dm` fallback polling pass.
// It persists polling state/watermarks on every exit branch, filters command-receipt echoes,
// and advances the message watermark ONLY when `complete && !hasMore` with no errors/truncation.
func (c *Channel) PollOwnerDMOnce(ctx context.Context, onEvent func(context.Context, sdk.Event)) OwnerDMPollResult {
	if c == nil || ctx == nil {
		return OwnerDMPollResult{}
	}
	now := c.now()

	c.pollMu.Lock()
	st := c.ensurePollStateLocked()
	ownerDMCID := strings.TrimSpace(c.cfg.OwnerDMConversationID)
	if isUnexpandedEnvPlaceholder(ownerDMCID) {
		ownerDMCID = ""
	}
	if ownerDMCID == "" {
		ownerDMCID = strings.TrimSpace(st.OwnerDMCID)
	}
	prevScanFrom := strings.TrimSpace(st.ScanFrom)
	seenList := append([]string(nil), st.OwnerDMSeenIDs...)
	c.pollMu.Unlock()

	pollCtx := sdk.WithInteractiveExecution(ctx, false)
	if ownerDMCID == "" {
		ownerOpenID := c.currentOwnerOpenID()
		if ownerOpenID == "" {
			summary := OwnerDMScanSummary{CompleteRead: false, ResolvedCID: false}
			c.persistOwnerDMExitState(now, "", prevScanFrom, seenList, summary)
			return OwnerDMPollResult{
				SkippedNoTarget: true,
				ScanFrom:        prevScanFrom,
				Summary:         summary,
			}
		}
		resolvedCID, err := c.resolveOwnerDMConversationID(pollCtx, ownerOpenID)
		if err != nil || resolvedCID == "" {
			errDetail := "owner_dm_cid_unresolved"
			if err != nil {
				errDetail = logger.RedactSecrets(err.Error())
				logger.Warn(ctx, "failed resolving dingtalk owner dm conversation id",
					zap.String("error", errDetail),
				)
			}
			summary := OwnerDMScanSummary{
				CompleteRead: false,
				ReadError:    1,
				ResolvedCID:  false,
				ErrorDetail:  errDetail,
			}
			c.persistOwnerDMExitState(now, "", prevScanFrom, seenList, summary)
			return OwnerDMPollResult{
				Error:    true,
				ScanFrom: prevScanFrom,
				Summary:  summary,
			}
		}
		ownerDMCID = resolvedCID
	}

	window := c.cfg.PollOwnerDMWindowDuration()
	cutoffStr := prevScanFrom
	if cutoffStr == "" {
		cutoffStr = formatPollTime(now.Add(-window), c.localLoc())
	}
	limit := c.cfg.EffectivePollOwnerDMLimit()

	args := []string{
		"chat", "message", "list",
		"--conversation-id", ownerDMCID,
		"--limit", strconv.Itoa(limit),
		"--time", cutoffStr,
		"--direction", "newer",
		"--page-all",
		"--page-limit", "500",
		"--page-delay", "0",
		"-f", "json",
	}
	args = appendProfileFlag(args, c.cfg.Profile)

	rawRes, err := c.runJSON(pollCtx, args)
	if err != nil {
		redacted := logger.RedactSecrets(err.Error())
		logger.Warn(ctx, "dingtalk owner dm fallback poll failed",
			zap.String("conversation_id", ownerDMCID),
			zap.String("error", redacted),
		)
		summary := OwnerDMScanSummary{
			CompleteRead: false,
			ReadError:    1,
			ResolvedCID:  true,
			ErrorDetail:  redacted,
		}
		c.persistOwnerDMExitState(now, ownerDMCID, cutoffStr, seenList, summary)
		return OwnerDMPollResult{
			Error:      true,
			OwnerDMCID: ownerDMCID,
			ScanFrom:   cutoffStr,
			Summary:    summary,
		}
	}

	complete := isOwnerDMPollComplete(rawRes)
	summary := OwnerDMScanSummary{
		CompleteRead: complete,
		ResolvedCID:  true,
	}

	items := extractHistoryItems(rawRes)
	c.sortHistoryItemsChronologically(items)

	seenSet := sliceToSet(seenList)
	var (
		active      bool
		latestMsgTS time.Time
		latestMsgID string
	)
	eventsToEmit := make([]sdk.Event, 0, len(items))

	for _, item := range items {
		mid := firstNonEmptyString(item[metaKeyMessageID], item["messageId"], item["openMessageId"], item["id"])
		if mid == "" {
			continue
		}
		if _, seen := seenSet[mid]; seen || c.hasStreamSeenMessageID(mid) {
			continue
		}
		if isBotPayload(item) || isA2UICardEchoPayload(item) || c.hasSentMessageID(mid) {
			summary.BlockedByEcho++
			continue
		}

		rawText, _, _, _ := extractDingTalkMessageAndAttachments(item)
		if strings.TrimSpace(rawText) == "" {
			rawText = extractHistoryItemText(item)
		}
		trimmedRaw := strings.TrimSpace(rawText)
		if trimmedRaw != "" {
			if c.replyPrefix != "" && strings.HasPrefix(trimmedRaw, c.replyPrefix) {
				summary.BlockedByEcho++
				continue
			}
			if isCommandReceiptEcho(trimmedRaw, true) || c.matchesSentCardTitle(trimmedRaw) {
				summary.BlockedByEcho++
				continue
			}
		}

		cp := cloneHistoryEventMap(item, ownerDMCID, mid, eventTypeReceiveO2OAll, "")

		ev, ok, hasTS := parseInboundEventMapInLocation(cp, now, c.localLoc())
		if !ok {
			continue
		}
		if c.matchesRobotCode(cp, ev.ActorID) {
			summary.BlockedByEcho++
			continue
		}
		if c.hasConfiguredOwners() && !c.isConfiguredOwnerEvent(cp, ev) {
			hasSenderID := ev.ActorID != "" ||
				ev.Metadata[metaKeySenderOpenID] != "" ||
				ev.Metadata[metaKeySenderUserID] != ""
			if hasSenderID {
				continue
			}
		}
		if !c.checkCommandFreshness(ctx, ev, hasTS, now) {
			summary.SkippedStale++
			continue
		}

		if ev.Metadata == nil {
			ev.Metadata = make(map[string]string, 4)
		}
		ev.ID = nonEmpty(ev.ID, mid)
		ev.ThreadID = ownerDMCID
		ev.Metadata[metaKeyConversationID] = ownerDMCID
		ev.Metadata[metaKeyMessageID] = mid
		ev.Metadata[sdk.MetaKeyChatType] = sdk.ChatTypeDirect
		ev.Metadata["ingress_source"] = "poll_owner_dm"

		if !c.claimPolledMessageID(mid) {
			continue
		}
		seenSet[mid] = struct{}{}
		seenList = appendBoundedUnique(seenList, mid, maxSeenPollMessageIDs)
		active = true
		summary.Routed++

		msgTS := ev.Timestamp
		if !hasTS {
			msgTS = now
		}
		if msgTS.After(latestMsgTS) || (msgTS.Equal(latestMsgTS) && mid > latestMsgID) {
			latestMsgTS = msgTS
			latestMsgID = mid
		}
		eventsToEmit = append(eventsToEmit, ev)
	}

	nextScanFrom := cutoffStr
	watermarkAdvanced := false
	if complete {
		candidate := formatPollTime(now.Add(-1*time.Second), c.localLoc())
		if candidate > nextScanFrom {
			nextScanFrom = candidate
			watermarkAdvanced = true
		}
	}

	c.persistOwnerDMExitState(now, ownerDMCID, nextScanFrom, seenList, summary)
	if complete {
		cursorTS := now
		if !latestMsgTS.IsZero() && latestMsgTS.After(cursorTS) {
			cursorTS = latestMsgTS
		}
		c.advancePollCursor(ctx, cursorKeyOwnerDM, cursorTS.UTC().Format(time.RFC3339Nano), latestMsgID)
	}

	for _, ev := range eventsToEmit {
		if onEvent != nil {
			evCtx, _ := logger.EnsureRequestID(ctx, "dt")
			ev.RequestID = logger.RequestIDFromContext(evCtx)
			onEvent(evCtx, ev)
		}
	}

	return OwnerDMPollResult{
		Active:            active,
		Error:             !complete,
		Complete:          complete,
		WatermarkAdvanced: watermarkAdvanced,
		OwnerDMCID:        ownerDMCID,
		ScanFrom:          nextScanFrom,
		Summary:           summary,
	}
}

func (c *Channel) resolveOwnerDMConversationID(ctx context.Context, ownerOpenID string) (string, error) {
	args := []string{"chat", "+conversation-info", "--open-dingtalk-id", ownerOpenID, "-f", "json"}
	args = appendProfileFlag(args, c.cfg.Profile)
	res, err := c.runJSON(ctx, args)
	if err != nil {
		return "", err
	}
	containers := []map[string]any{res}
	for _, key := range []string{"conversationInfo", "data", "result"} {
		if sub := asJSONMap(res[key]); len(sub) > 0 {
			containers = append(containers, sub)
			if nested := asJSONMap(sub["conversationInfo"]); len(nested) > 0 {
				containers = append(containers, nested)
			}
		}
	}
	return firstMapString(containers, "openConversationId", "conversationId", "conversation_id"), nil
}

func isOwnerDMPollComplete(res map[string]any) bool {
	if len(res) == 0 {
		return false
	}
	checkContainer := func(m map[string]any) (hasCompleteFlag bool, ok bool) {
		completeVal, hasComplete := m["complete"].(bool)
		if !hasComplete {
			return false, false
		}
		if !completeVal {
			return true, false
		}
		if isTruthyBool(m["hasMore"]) || isTruthyBool(m["has_more"]) {
			return true, false
		}
		if isTruthyBool(m["partial"]) || isTruthyBool(m["truncated"]) {
			return true, false
		}
		if cnt := anyToInt(m["failedCount"]); cnt > 0 {
			return true, false
		}
		if cnt := anyToInt(m["failed_count"]); cnt > 0 {
			return true, false
		}
		if failures, hasFailures := m["failures"].([]any); hasFailures && len(failures) > 0 {
			return true, false
		}
		return true, true
	}

	if hasFlag, ok := checkContainer(res); hasFlag {
		return ok
	}
	if data := asJSONMap(res["data"]); len(data) > 0 {
		if hasFlag, ok := checkContainer(data); hasFlag {
			return ok
		}
	}
	return false
}

func anyToInt(v any) int {
	switch val := v.(type) {
	case int:
		return val
	case int64:
		return int(val)
	case float64:
		return int(val)
	case json.Number:
		n, err := val.Int64()
		if err == nil {
			return int(n)
		}
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err == nil {
			return n
		}
	}
	return 0
}

func (c *Channel) persistOwnerDMExitState(now time.Time, ownerDMCID, scanFrom string, seenIDs []string, summary OwnerDMScanSummary) {
	c.pollMu.Lock()
	st := c.ensurePollStateLocked()
	if ownerDMCID != "" {
		st.OwnerDMCID = ownerDMCID
	}
	if scanFrom != "" {
		st.ScanFrom = scanFrom
	}
	if len(seenIDs) > maxSeenPollMessageIDs {
		seenIDs = seenIDs[len(seenIDs)-maxSeenPollMessageIDs:]
	}
	st.OwnerDMSeenIDs = append([]string(nil), seenIDs...)
	st.LastOwnerDMScan = summary
	st.LastOwnerDMAt = now.UTC().Format(time.RFC3339Nano)
	c.savePollStateLocked(st, now)
	c.pollMu.Unlock()
}

func (c *Channel) advancePollCursor(ctx context.Context, key, cursorTime, cursorID string) {
	c.pollMu.Lock()
	cs := c.cursorStore
	c.pollMu.Unlock()
	if cs == nil || strings.TrimSpace(cursorTime) == "" {
		return
	}
	if _, err := cs.AdvanceCursor(ctx, key, cursorTime, cursorID); err != nil {
		logger.Warn(ctx, "failed advancing dingtalk poll sync cursor",
			zap.String("cursor_key", key),
			zap.String("error", logger.RedactSecrets(err.Error())),
		)
	}
}

func (c *Channel) effectivePollStatePath() string {
	if c == nil {
		return ""
	}
	c.pollMu.Lock()
	p := c.pollStatePath
	c.pollMu.Unlock()
	if p != "" {
		return p
	}
	c.sentMu.Lock()
	cardPath := c.cardPoolPath
	c.sentMu.Unlock()
	if strings.TrimSpace(cardPath) != "" {
		return filepath.Join(filepath.Dir(cardPath), pollStateFileName)
	}
	return ""
}

func (c *Channel) ensurePollStateLocked() *pollPersistentState {
	if c.pollState != nil {
		return c.pollState
	}
	st := &pollPersistentState{Version: 1}
	targetPath := c.pollStatePath
	if targetPath == "" {
		c.sentMu.Lock()
		cardPath := c.cardPoolPath
		c.sentMu.Unlock()
		if strings.TrimSpace(cardPath) != "" {
			targetPath = filepath.Join(filepath.Dir(cardPath), pollStateFileName)
			c.pollStatePath = targetPath
		}
	}
	if targetPath != "" {
		if raw, err := readConfinedRegularFile(targetPath, 4*1024*1024); err == nil && len(raw) > 0 {
			var loaded pollPersistentState
			if json.Unmarshal(raw, &loaded) == nil {
				st = &loaded
				if st.Version == 0 {
					st.Version = 1
				}
				if c.droppedCache != nil && len(st.DroppedMessages) > 0 {
					c.droppedCache.Load(st.DroppedMessages, c.now())
				}
			}
		}
	}
	c.pollState = st
	return c.pollState
}

func (c *Channel) savePollStateLocked(st *pollPersistentState, now time.Time) {
	if st == nil {
		return
	}
	if c.droppedCache != nil {
		st.DroppedMessages = c.droppedCache.Snapshot(now)
	}
	targetPath := c.pollStatePath
	if targetPath == "" {
		c.sentMu.Lock()
		cardPath := c.cardPoolPath
		c.sentMu.Unlock()
		if strings.TrimSpace(cardPath) != "" {
			targetPath = filepath.Join(filepath.Dir(cardPath), pollStateFileName)
			c.pollStatePath = targetPath
		}
	}
	if targetPath == "" {
		return
	}
	snap := *st
	snap.OwnerDMSeenIDs = append([]string(nil), st.OwnerDMSeenIDs...)
	snap.AliasSeenIDs = append([]string(nil), st.AliasSeenIDs...)
	if len(st.DroppedMessages) > 0 {
		snap.DroppedMessages = make(map[string]int64, len(st.DroppedMessages))
		for k, v := range st.DroppedMessages {
			snap.DroppedMessages[k] = v
		}
	}

	c.pollPersistMu.Lock()
	defer c.pollPersistMu.Unlock()
	writeConfinedJSONAtomic(targetPath, ".dingtalk_poll_state.*.tmp", snap)
}

func readConfinedRegularFile(targetPath string, maxBytes int64) ([]byte, error) {
	dir := filepath.Dir(targetPath)
	if dirInfo, err := os.Lstat(dir); err == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink directory")
	}
	lstatInfo, err := os.Lstat(targetPath)
	if err != nil {
		return nil, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular or symlink file")
	}
	f, err := os.Open(targetPath) // #nosec G304 -- verified regular non-symlink file inside workspace data dir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		return nil, fmt.Errorf("file changed during open")
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func writeConfinedJSONAtomic(targetPath, tmpPattern string, payload any) {
	dir := filepath.Dir(targetPath)
	if dirInfo, err := os.Lstat(dir); err == nil && dirInfo.Mode()&os.ModeSymlink != 0 {
		return
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return
	}
	if fi, err := os.Lstat(targetPath); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
		return
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func (c *Channel) startPollingLoops(ctx context.Context, onEvent func(context.Context, sdk.Event)) *sync.WaitGroup {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.AlignOwnerIDs(ctx)
		if ctx.Err() != nil || !c.cfg.ShouldPollOwnerDM() {
			return
		}
		minDelay, maxDelay := c.cfg.PollOwnerDMBackoffBounds()
		backoff := NewOwnerDMBackoff(minDelay, maxDelay)
		for {
			if ctx.Err() != nil {
				return
			}
			res := c.PollOwnerDMOnce(ctx, onEvent)
			delay := backoff.NextDelay(res.Active, res.Error)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		interval := c.cfg.PollAliasIntervalDuration()
		if interval <= 0 {
			interval = 15 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			c.PollAliasGroupsOnce(ctx, onEvent)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return &wg
}

func (c *Channel) sortHistoryItemsChronologically(items []map[string]any) {
	if len(items) <= 1 {
		return
	}
	loc := c.localLoc()
	sort.SliceStable(items, func(i, j int) bool {
		ti, oki := parseEventTimestampInLocation(items[i], loc)
		tj, okj := parseEventTimestampInLocation(items[j], loc)
		if oki && okj {
			return ti.Before(tj)
		}
		return false
	})
}

func (c *Channel) isBotAlertMessage(item map[string]any, senderDenyRe *regexp.Regexp) bool {
	if len(item) == 0 {
		return false
	}
	if isBotPayload(item) {
		return true
	}
	msgType := strings.ToLower(strings.TrimSpace(firstNonEmptyString(item["msgtype"], item["msgType"], item["type"])))
	switch msgType {
	case "interactivecard", "actioncard", "card", msgFormatMarkdown:
		return true
	}
	if firstNonEmptyString(item["robotCode"], item["robot_code"], item["chatbotUserId"], item["senderChatbotUserId"], item["cardBizId"], item["templateId"]) != "" {
		return true
	}
	if senderDenyRe != nil {
		sender := extractHistorySenderLabel(item)
		if sender != "" && senderDenyRe.MatchString(sender) {
			return true
		}
	}
	return false
}

func extractHistorySenderLabel(item map[string]any) string {
	senderObj := asJSONMap(item["sender"])
	label := firstNonEmptyString(item["senderNick"], senderObj["nick"], senderObj["name"])
	if label == "" {
		if s, ok := item["sender"].(string); ok && strings.TrimSpace(s) != "" {
			label = strings.TrimSpace(s)
		}
	}
	if label == "" {
		label = firstNonEmptyString(item[metaKeySenderOpenID], item["senderOpenDingtalkId"], item["openDingTalkId"], "bot")
	}
	return label
}

func extractAlertCardSnippet(item map[string]any) string {
	if text := extractHistoryItemText(item); text != "" {
		return text
	}
	containers := []map[string]any{item}
	if cm := asJSONMap(item["content"]); len(cm) > 0 {
		containers = append(containers, cm)
	}
	if cd := asJSONMap(item["cardData"]); len(cd) > 0 {
		containers = append(containers, cd)
	}
	if cm := asJSONMap(item["content"]); len(cm) > 0 {
		if cd := asJSONMap(cm["cardData"]); len(cd) > 0 {
			containers = append(containers, cd)
		}
	}
	title := firstMapString(containers, "title", "cardTitle", "header")
	body := firstMapString(containers, msgFormatMarkdown, "summary", "body", "description", "text", "content")
	if title != "" && body != "" && !strings.Contains(body, title) {
		return title + ": " + body
	}
	return nonEmpty(body, title)
}

func compileOptionalPattern(pattern string) *regexp.Regexp {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return nil
	}
	re, err := regexp.Compile(trimmed)
	if err != nil {
		return nil
	}
	return re
}

type compiledAlias struct {
	name string
	re   *regexp.Regexp
}

func compileAliasRegexes(aliases []string) []compiledAlias {
	out := make([]compiledAlias, 0, len(aliases))
	for _, alias := range aliases {
		cleanAlias := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(alias), "@"))
		if cleanAlias == "" {
			continue
		}
		pat := `(?i)(?:^|[\s([{"'，。！？、])@` + regexp.QuoteMeta(cleanAlias) + `(?:$|[\s)\]}"'，。！？、,:;!?])`
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		out = append(out, compiledAlias{name: cleanAlias, re: re})
	}
	return out
}

func matchPlainTextAliases(rawText string, richMentions []string, aliases []compiledAlias) []string {
	var matched []string
	seen := make(map[string]struct{}, len(aliases))
	add := func(alias string) {
		tok := "@" + alias
		key := strings.ToLower(tok)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			matched = append(matched, tok)
		}
	}
	for _, entry := range aliases {
		if entry.re.MatchString(rawText) {
			add(entry.name)
			continue
		}
		for _, rm := range richMentions {
			if entry.re.MatchString(rm) {
				add(entry.name)
				break
			}
		}
	}
	return matched
}

func mergeMentionedNames(existing string, extras []string) string {
	seen := make(map[string]struct{})
	var out []string
	for _, part := range strings.Fields(existing) {
		key := strings.ToLower(part)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, part)
		}
	}
	for _, extra := range extras {
		trimmed := strings.TrimSpace(extra)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, " ")
}

func cloneHistoryEventMap(item map[string]any, convID, mid, defaultType, defaultConvType string) map[string]any {
	cp := make(map[string]any, len(item)+5)
	for k, v := range item {
		cp[k] = v
	}
	if firstNonEmptyString(cp[metaKeyConversationID], cp["conversationId"], cp["openConversationId"]) == "" && convID != "" {
		cp[metaKeyConversationID] = convID
	}
	if defaultConvType != "" && firstNonEmptyString(cp["conversation_type"], cp["conversationType"]) == "" {
		cp["conversation_type"] = defaultConvType
	}
	if firstNonEmptyString(cp["type"], cp[metaKeyEventType], cp["eventType"]) == "" && defaultType != "" {
		cp["type"] = defaultType
	}
	if firstNonEmptyString(cp[metaKeyMessageID], cp["messageId"]) == "" && mid != "" {
		cp[metaKeyMessageID] = mid
	}
	if cp["content"] == nil {
		if fallbackText := firstNonEmptyString(cp["text"], cp["msgText"]); fallbackText != "" {
			cp["content"] = fallbackText
		}
	}
	for _, key := range []string{"quotedMessage", "quoted_message"} {
		qm := asJSONMap(cp[key])
		if len(qm) == 0 {
			continue
		}
		if firstNonEmptyString(cp["reply_to_message_id"], cp["replyToMessageId"]) == "" {
			if qmid := firstNonEmptyString(qm["messageId"], qm["message_id"]); qmid != "" {
				cp["reply_to_message_id"] = qmid
			}
		}
		if firstNonEmptyString(cp["quoteContent"], cp["quote_content"]) == "" {
			if qtxt := firstNonEmptyString(qm["text"], qm["content"]); qtxt != "" {
				cp["quoteContent"] = qtxt
			}
		}
	}
	return cp
}

func formatPollTime(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	return t.In(loc).Format("2006-01-02 15:04:05")
}

func sliceToSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, it := range items {
		if trimmed := strings.TrimSpace(it); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	return set
}

func appendBoundedUnique(items []string, val string, maxLen int) []string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return items
	}
	for _, existing := range items {
		if existing == trimmed {
			return items
		}
	}
	items = append(items, trimmed)
	if maxLen > 0 && len(items) > maxLen {
		items = items[len(items)-maxLen:]
	}
	return items
}
