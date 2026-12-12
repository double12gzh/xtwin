package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// SessionStore persists multi-turn conversation bindings, bounded turn history,
// and rolling compaction summaries for OpenAIExecutor.
type SessionStore interface {
	GetSession(ctx context.Context, sessionKey string) (store.AgentSession, bool, error)
	UpsertSession(ctx context.Context, sess store.AgentSession) error
	DeleteSession(ctx context.Context, sessionKey string) error
	GetSessionMemory(ctx context.Context, sessionKey string, limit int) (store.SessionMemory, error)
	AppendSessionMessages(ctx context.Context, sessionKey string, msgs []store.SessionMessage, maxMessages int) error
	CompactSessionMemory(ctx context.Context, sessionKey, summary string, keepFromID int64, compactedTurns int) error
}

type sessionKeyLock struct {
	mu   sync.Mutex
	refs int
}

type preparedSessionState struct {
	memory        store.SessionMemory
	rotatedFromID string
	expired       bool
}

const (
	defaultSegment               = "default"
	sessionCompactionSystemMsg   = "Compress the conversation history into a concise, factual rolling memory preserving user goals, constraints, decisions, entities, and open items. Merge the prior summary when provided. Output plain text only."
	maxCompactionExcerptRunes    = 240
	defaultMaxSummaryChars       = 2000
	minSummaryChars              = 256
	rollingSummaryHeader         = "[Conversation Memory Summary]"
	compactedPrefixMarker        = "...[earlier context compacted]\n"
	defaultPostCompactStorageCap = 200
)

// BuildOpenAISessionKey derives a deterministic session key from (channel, thread_id, agent_name).
// Returns "" when ThreadID is empty so stateless single-turn invocations skip session storage.
func BuildOpenAISessionKey(req sdk.DispatchRequest) string {
	th := strings.TrimSpace(req.ThreadID)
	if th == "" {
		return ""
	}
	ch := strings.TrimSpace(req.Channel)
	if ch == "" {
		ch = defaultSegment
	}
	ag := strings.TrimSpace(req.AgentName)
	if ag == "" {
		ag = defaultSegment
	}
	return "openai:" + ch + ":" + th + ":" + ag
}

func (o *OpenAIExecutor) getSessionStore() SessionStore {
	if o == nil {
		return nil
	}
	o.sessionsMu.RLock()
	st := o.sessions
	o.sessionsMu.RUnlock()
	return st
}

func (o *OpenAIExecutor) lockSessionKey(key string) func() {
	o.keyLocksMu.Lock()
	entry, ok := o.keyLocks[key]
	if !ok {
		entry = &sessionKeyLock{}
		o.keyLocks[key] = entry
	}
	entry.refs++
	o.keyLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		o.keyLocksMu.Lock()
		entry.refs--
		if entry.refs <= 0 {
			delete(o.keyLocks, key)
		}
		o.keyLocksMu.Unlock()
	}
}

func resolveInstructionsHash(ctx context.Context, req sdk.DispatchRequest) string {
	if strings.TrimSpace(req.SystemPrompt) != "" {
		return sdk.ComputeInstructionsHash(req.SystemPrompt)
	}
	if req.Metadata != nil {
		if h := strings.TrimSpace(req.Metadata[sdk.MetaKeyInstructionsHash]); h != "" {
			return h
		}
	}
	if h := sdk.InstructionsHashFromContext(ctx); h != "" {
		return h
	}
	return sdk.ComputeInstructionsHash("")
}

func shortInstructionsHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

func (o *OpenAIExecutor) recordSessionRotation(ctx context.Context, sessions SessionStore, sessionKey, agentName, requestID, oldSessionID, oldHash, newHash string) {
	logger.Info(ctx, "invalidating stale openai session after instructions hash change",
		zap.String("session_key", sessionKey),
		zap.String("agent", agentName),
		zap.String("old_session_id", oldSessionID),
		zap.String("old_instructions_hash", shortInstructionsHash(oldHash)),
		zap.String("new_instructions_hash", shortInstructionsHash(newHash)),
	)
	if as, ok := sessions.(store.AuditStore); ok && !store.IsNil(as) {
		reqID := logger.RequestIDFromContext(ctx)
		if reqID == "" {
			reqID = strings.TrimSpace(requestID)
		}
		if err := as.RecordAudit(ctx, store.AuditEntry{
			RequestID: reqID,
			Actor:     nonEmptyOr(agentName, "system"),
			Action:    "session.rotate",
			Target:    sessionKey,
			Status:    "rotated",
			Summary: fmt.Sprintf("rotated session_id=%s on instructions_hash change (%s -> %s)",
				oldSessionID, shortInstructionsHash(oldHash), shortInstructionsHash(newHash)),
		}); err != nil {
			logger.Warn(ctx, "failed recording openai session rotation audit entry", zap.Error(err))
		}
	}
}

func (o *OpenAIExecutor) prepareSessionMemory(
	ctx context.Context,
	sessions SessionStore,
	sessionKey string,
	agentName string,
	requestID string,
	instructionsHash string,
	baseURL string,
	apiKey string,
	model string,
	totalUsage *sdk.UsageMetrics,
) (preparedSessionState, error) {
	if sessions == nil || sessionKey == "" {
		return preparedSessionState{}, nil
	}
	existing, found, err := sessions.GetSession(ctx, sessionKey)
	if err != nil {
		return preparedSessionState{}, err
	}
	if !found {
		return preparedSessionState{}, nil
	}

	ttl := o.cfg.SessionTTLDuration()
	expired := false
	if ttl > 0 && existing.UpdatedAt != "" {
		if ts, parseErr := time.Parse(time.RFC3339, existing.UpdatedAt); parseErr == nil {
			if time.Since(ts) > ttl {
				expired = true
			}
		}
	}
	instructionsChanged := existing.InstructionsHash != "" && instructionsHash != "" && existing.InstructionsHash != instructionsHash
	if expired || instructionsChanged {
		if delErr := sessions.DeleteSession(ctx, sessionKey); delErr != nil {
			return preparedSessionState{}, delErr
		}
		if !expired && instructionsChanged {
			o.recordSessionRotation(ctx, sessions, sessionKey, agentName, requestID, existing.SessionID, existing.InstructionsHash, instructionsHash)
			return preparedSessionState{rotatedFromID: existing.SessionID}, nil
		}
		return preparedSessionState{expired: true}, nil
	}

	loadLimit := o.cfg.EffectiveSessionMaxMessages() * 2
	if loadLimit < defaultPostCompactStorageCap {
		loadLimit = defaultPostCompactStorageCap
	}
	mem, err := sessions.GetSessionMemory(ctx, sessionKey, loadLimit)
	if err != nil {
		return preparedSessionState{}, err
	}
	if compacted, compErr := o.compactSessionIfNeeded(ctx, sessions, sessionKey, mem, baseURL, apiKey, model, totalUsage); compErr != nil {
		return preparedSessionState{}, compErr
	} else if compacted {
		mem, err = sessions.GetSessionMemory(ctx, sessionKey, loadLimit)
		if err != nil {
			return preparedSessionState{}, err
		}
	}
	return preparedSessionState{memory: mem}, nil
}

func (o *OpenAIExecutor) buildMessagesWithSession(req sdk.DispatchRequest, mem store.SessionMemory) []chatMessage {
	msgs := make([]chatMessage, 0, 4+len(mem.Messages))
	sp := strings.TrimSpace(req.SystemPrompt)
	sum := strings.TrimSpace(mem.Summary)
	switch {
	case sp != "" && sum != "":
		msgs = append(msgs, chatMessage{
			Role:    "system",
			Content: sp + "\n\n---\n\n" + rollingSummaryHeader + "\n" + sum,
		})
	case sp != "":
		msgs = append(msgs, chatMessage{Role: "system", Content: sp})
	case sum != "":
		msgs = append(msgs, chatMessage{Role: "system", Content: rollingSummaryHeader + "\n" + sum})
	}

	// Never start replay with orphan tool messages if prior messages were trimmed.
	startIdx := 0
	for startIdx < len(mem.Messages) && strings.EqualFold(strings.TrimSpace(mem.Messages[startIdx].Role), "tool") {
		startIdx++
	}
	for _, m := range mem.Messages[startIdx:] {
		cm := chatMessage{
			Role:       m.Role,
			Content:    m.Content,
			Name:       m.Name,
			ToolCallID: m.ToolCallID,
		}
		if strings.TrimSpace(m.ToolCallsJSON) != "" {
			var tcs []openAIToolCall
			if err := json.Unmarshal([]byte(m.ToolCallsJSON), &tcs); err == nil {
				cm.ToolCalls = tcs
			}
		}
		msgs = append(msgs, cm)
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: req.RenderedPrompt})
	return msgs
}

func (o *OpenAIExecutor) persistAndCompactSession(
	ctx context.Context,
	sessions SessionStore,
	sessionKey string,
	req sdk.DispatchRequest,
	assistantContent string,
	responseID string,
	instructionsHash string,
	baseURL string,
	apiKey string,
	model string,
	totalUsage *sdk.UsageMetrics,
) (compacted bool, err error) {
	if sessions == nil || sessionKey == "" {
		return false, nil
	}
	userHistoryText := strings.TrimSpace(req.UntrustedContent)
	if userHistoryText == "" {
		userHistoryText = req.RenderedPrompt
	}
	turnMsgs := []store.SessionMessage{
		{Role: "user", Content: userHistoryText},
		{Role: "assistant", Content: strings.TrimSpace(assistantContent)},
	}
	if err := sessions.AppendSessionMessages(ctx, sessionKey, turnMsgs, 0); err != nil {
		return false, err
	}

	sessID := strings.TrimSpace(responseID)
	if sessID == "" {
		sessID = strings.TrimSpace(req.RequestID)
	}
	if sessID == "" {
		sessID = sessionKey
	}
	if err := sessions.UpsertSession(ctx, store.AgentSession{
		SessionKey:       sessionKey,
		Executor:         o.Name(),
		AgentName:        req.AgentName,
		SessionID:        sessID,
		CWD:              strings.TrimSpace(req.CWD),
		InstructionsHash: instructionsHash,
	}); err != nil {
		return false, err
	}

	maxMsgs := o.cfg.EffectiveSessionMaxMessages()
	loadCap := maxMsgs * 4
	if loadCap < defaultPostCompactStorageCap {
		loadCap = defaultPostCompactStorageCap
	}
	mem, err := sessions.GetSessionMemory(ctx, sessionKey, loadCap)
	if err != nil {
		return false, err
	}
	return o.compactSessionIfNeeded(ctx, sessions, sessionKey, mem, baseURL, apiKey, model, totalUsage)
}

func (o *OpenAIExecutor) compactSessionIfNeeded(
	ctx context.Context,
	sessions SessionStore,
	sessionKey string,
	mem store.SessionMemory,
	baseURL string,
	apiKey string,
	model string,
	totalUsage *sdk.UsageMetrics,
) (bool, error) {
	if len(mem.Messages) <= 2 {
		return false, nil
	}
	maxMsgs := o.cfg.EffectiveSessionMaxMessages()
	keepRecent := o.cfg.EffectiveSessionKeepRecentMessages()
	tokenBudget := o.cfg.EffectiveSessionHistoryTokenBudget()
	charBudget := o.cfg.EffectiveSessionHistoryCharBudget()

	totalChars, totalTokens := measureSessionMemorySize(mem)
	overMsgLimit := maxMsgs > 0 && len(mem.Messages) > maxMsgs
	overTokenLimit := tokenBudget > 0 && totalTokens > tokenBudget
	overCharLimit := charBudget > 0 && totalChars > charBudget
	if !overMsgLimit && !overTokenLimit && !overCharLimit {
		return false, nil
	}

	splitIdx := chooseCompactionSplitIndex(mem.Messages, keepRecent, maxMsgs, tokenBudget, charBudget)
	if splitIdx <= 0 || splitIdx >= len(mem.Messages) {
		return false, nil
	}

	toCompact := mem.Messages[:splitIdx]
	keepFromID := mem.Messages[splitIdx].ID
	newlyCompactedTurns := countUserTurns(toCompact)
	if newlyCompactedTurns == 0 {
		newlyCompactedTurns = 1
	}

	maxSummaryChars := defaultMaxSummaryChars
	if charBudget > 0 && charBudget/2 < maxSummaryChars {
		maxSummaryChars = charBudget / 2
	}
	if maxSummaryChars < minSummaryChars {
		maxSummaryChars = minSummaryChars
	}

	var newSummary string
	mode := o.cfg.EffectiveSessionCompactionMode()
	if mode != "deterministic" {
		llmSummary, usage, llmErr := o.summarizeWithLLM(ctx, baseURL, apiKey, model, mem.Summary, toCompact, maxSummaryChars)
		if llmErr == nil && strings.TrimSpace(llmSummary) != "" {
			newSummary = strings.TrimSpace(llmSummary)
			if totalUsage != nil {
				totalUsage.PromptTokens += usage.PromptTokens
				totalUsage.CompletionTokens += usage.CompletionTokens
				totalUsage.CacheReadTokens += usage.CacheReadTokens
				totalUsage.CacheCreationTokens += usage.CacheCreationTokens
				totalUsage.TotalTokens += usage.TotalTokens
			}
		} else if llmErr != nil {
			logger.Warn(ctx, "openai session compaction llm call failed, using deterministic fallback",
				zap.String("session_key", sessionKey),
				zap.String("error", logger.RedactSecrets(llmErr.Error())),
			)
		}
	}
	if strings.TrimSpace(newSummary) == "" {
		newSummary = deterministicRollingSummary(mem.Summary, toCompact, maxSummaryChars)
	}

	if err := sessions.CompactSessionMemory(ctx, sessionKey, newSummary, keepFromID, mem.CompactedTurns+newlyCompactedTurns); err != nil {
		return false, err
	}
	return true, nil
}

func measureSessionMemorySize(mem store.SessionMemory) (totalChars, totalTokens int) {
	if s := strings.TrimSpace(mem.Summary); s != "" {
		totalChars += len([]rune(s))
		totalTokens += store.EstimateTextTokens(s)
	}
	for _, m := range mem.Messages {
		c, t := store.MeasureSessionMessage(m)
		totalChars += c
		totalTokens += t
	}
	return totalChars, totalTokens
}

func chooseCompactionSplitIndex(msgs []store.SessionMessage, keepRecent, maxMsgs, tokenBudget, charBudget int) int {
	n := len(msgs)
	if n <= 2 {
		return 0
	}
	targetKeep := keepRecent
	if targetKeep <= 0 {
		targetKeep = 2
	}
	if maxMsgs > 0 && targetKeep > maxMsgs {
		targetKeep = maxMsgs
	}
	if targetKeep >= n {
		targetKeep = n - 2
	}
	if targetKeep < 2 {
		targetKeep = 2
	}

	splitIdx := n - targetKeep
	splitIdx = alignSplitToTurnStart(msgs, splitIdx)

	// If the kept suffix itself still exceeds the char/token budget, shrink it further
	// while keeping at least the most recent 2 messages (latest user+assistant turn).
	for splitIdx < n-2 {
		keptChars, keptTokens := measureMessagesSlice(msgs[splitIdx:])
		overChars := charBudget > 0 && keptChars > charBudget
		overTokens := tokenBudget > 0 && keptTokens > tokenBudget
		if !overChars && !overTokens {
			break
		}
		next := nextTurnBoundary(msgs, splitIdx+1)
		if next <= splitIdx || next > n-2 {
			break
		}
		splitIdx = next
	}
	if splitIdx <= 0 {
		return alignSplitToTurnStart(msgs, 1)
	}
	return splitIdx
}

func alignSplitToTurnStart(msgs []store.SessionMessage, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(msgs) {
		return len(msgs) - 1
	}
	for idx > 0 && !strings.EqualFold(strings.TrimSpace(msgs[idx].Role), "user") {
		idx--
	}
	if idx == 0 {
		return nextTurnBoundary(msgs, 1)
	}
	return idx
}

func nextTurnBoundary(msgs []store.SessionMessage, start int) int {
	for i := start; i < len(msgs); i++ {
		if strings.EqualFold(strings.TrimSpace(msgs[i].Role), "user") {
			return i
		}
	}
	return len(msgs)
}

func measureMessagesSlice(msgs []store.SessionMessage) (chars, tokens int) {
	for _, m := range msgs {
		c, t := store.MeasureSessionMessage(m)
		chars += c
		tokens += t
	}
	return chars, tokens
}

func countUserTurns(msgs []store.SessionMessage) int {
	turns := 0
	for _, m := range msgs {
		if strings.EqualFold(strings.TrimSpace(m.Role), "user") {
			turns++
		}
	}
	return turns
}

func (o *OpenAIExecutor) summarizeWithLLM(
	ctx context.Context,
	baseURL string,
	apiKey string,
	model string,
	prevSummary string,
	toCompact []store.SessionMessage,
	maxSummaryChars int,
) (string, sdk.UsageMetrics, error) {
	var transcript strings.Builder
	if ps := strings.TrimSpace(prevSummary); ps != "" {
		transcript.WriteString("Prior summary:\n")
		transcript.WriteString(ps)
		transcript.WriteString("\n\n")
	}
	transcript.WriteString("Messages to compact:\n")
	for _, m := range toCompact {
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		transcript.WriteString(strings.ToUpper(strings.TrimSpace(m.Role)))
		transcript.WriteString(": ")
		transcript.WriteString(content)
		transcript.WriteByte('\n')
	}

	parsed, err := o.callCompletion(ctx, baseURL, apiKey, chatCompletionReq{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: sessionCompactionSystemMsg},
			{Role: "user", Content: transcript.String()},
		},
	})
	if err != nil {
		return "", sdk.UsageMetrics{}, err
	}
	cacheRead := parsed.Usage.PromptTokensDetails.CachedTokens
	if cacheRead == 0 {
		cacheRead = parsed.Usage.CacheReadInputTokens
	}
	usage := sdk.UsageMetrics{
		PromptTokens:        parsed.Usage.PromptTokens,
		CompletionTokens:    parsed.Usage.CompletionTokens,
		CacheReadTokens:     cacheRead,
		CacheCreationTokens: parsed.Usage.CacheCreationInputTokens,
		TotalTokens:         parsed.Usage.TotalTokens,
	}
	if len(parsed.Choices) == 0 {
		return "", usage, fmt.Errorf("compaction returned zero choices")
	}
	out := parsed.Choices[0].Message.Content
	if o.cfg.ShouldStripThinkTags() {
		out = StripThinkBlocks(out)
	}
	out = strings.TrimSpace(out)
	if len(out) > maxSummaryChars {
		out = truncateUTF8Bytes(out, maxSummaryChars, "...")
	}
	return out, usage, nil
}

func deterministicRollingSummary(prevSummary string, toCompact []store.SessionMessage, maxChars int) string {
	if maxChars <= 0 {
		maxChars = defaultMaxSummaryChars
	}
	lines := make([]string, 0, len(toCompact)+4)
	if ps := strings.TrimSpace(prevSummary); ps != "" {
		for _, line := range strings.Split(ps, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || trimmed == strings.TrimSpace(compactedPrefixMarker) {
				continue
			}
			lines = append(lines, trimmed)
		}
	}
	for _, m := range toCompact {
		cleaned := collapseWhitespace(m.Content)
		if cleaned == "" {
			continue
		}
		if len([]rune(cleaned)) > maxCompactionExcerptRunes {
			cleaned = truncateRunes(cleaned, maxCompactionExcerptRunes) + "..."
		}
		roleLabel := strings.ToUpper(strings.TrimSpace(m.Role))
		if roleLabel == "" {
			roleLabel = "MSG"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", roleLabel, cleaned))
	}
	if len(lines) == 0 {
		return ""
	}

	joined := strings.Join(lines, "\n")
	if len(joined) <= maxChars {
		return joined
	}

	// Keep the newest summary lines within maxChars so rolling summaries remain strictly bounded.
	budget := maxChars - len(compactedPrefixMarker)
	if budget < 64 {
		return truncateUTF8Bytes(joined, maxChars, "...")
	}
	kept := make([]string, 0, len(lines))
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		add := len(line)
		if len(kept) > 0 {
			add++
		}
		if used+add > budget {
			if len(kept) == 0 {
				kept = append(kept, truncateUTF8Bytes(line, budget, "..."))
			}
			break
		}
		kept = append(kept, line)
		used += add
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return compactedPrefixMarker + strings.Join(kept, "\n")
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func nonEmptyOr(val, fallback string) string {
	if s := strings.TrimSpace(val); s != "" {
		return s
	}
	return fallback
}
