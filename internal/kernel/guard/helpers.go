// Package guard provides deterministic command guards, policy gates, prompt fences, and shared stateless helpers.
package guard

import (
	"context"
	"crypto/subtle"
	"strings"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

// Shared Stage-2 intent constants, control channel identifiers, metadata flags, and prompt fence markers.
const (
	// IntentTriage identifies the Stage-2 triage intent classification.
	IntentTriage = "triage"
	// IntentCodeFix identifies the Stage-2 code_fix intent classification.
	IntentCodeFix = "code_fix"
	// IntentDecision identifies the Stage-2 decision intent classification.
	IntentDecision = "decision"

	// ControlChannelCLI identifies the local CLI control-plane channel.
	ControlChannelCLI = "cli"
	// ControlChannelWeb identifies the embedded Web Console control-plane channel.
	ControlChannelWeb = "web"

	// MetaTrustedControlPlane marks an internal authenticated control-plane action (Web/CLI)
	// when paired with an unforgeable trustedControlPlaneKey in context.Context.
	MetaTrustedControlPlane = "trusted_control_plane"
	// MetaVisionOCRText stores extracted image OCR text in event metadata.
	MetaVisionOCRText = "vision_ocr_text"
	// MetaFlagTrue is the canonical string representation for boolean true metadata flags.
	MetaFlagTrue = "true"
	// MetaFlagFalse is the canonical string representation for boolean false metadata flags.
	MetaFlagFalse = "false"

	// DefaultReplyPrefix is the default fallback reply prefix when config omits Identity.ReplyPrefix.
	DefaultReplyPrefix = "[XTwin]"
	// ToolServerTask identifies the internal task MCP/tool server name.
	ToolServerTask = "task"

	// CompactFenceOpen marks the opening boundary of an untrusted compact prompt fence.
	CompactFenceOpen = "<<<XTWIN_UNTRUSTED_DATA"
	// CompactFenceClose marks the closing boundary of an untrusted compact prompt fence.
	CompactFenceClose = "XTWIN_UNTRUSTED_DATA>>>"
)

type deferredReplayContextKey struct{}

// WithDeferredReplay marks ctx as originating from DeferredReplayerJob so in-flight
// dedup collisions return ErrEventInFlight instead of a silent "duplicate" status.
func WithDeferredReplay(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, deferredReplayContextKey{}, true)
}

// IsDeferredReplayContext reports whether ctx carries the deferred-replay marker.
func IsDeferredReplayContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(deferredReplayContextKey{}).(bool)
	return v
}

// NonEmpty returns v when it contains non-whitespace characters, or fallback otherwise.
func NonEmpty(v, fallback string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fallback
}

// TruncateRunes trims s and truncates it to at most maxLen runes, appending "..." when truncated.
func TruncateRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxLen {
		return string(r)
	}
	return string(r[:maxLen]) + "..."
}

// ConstantTimeEqualHex compares two trimmed hex strings in constant time.
func ConstantTimeEqualHex(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if len(ta) != len(tb) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(ta), []byte(tb)) == 1
}

// SplitQuotedUtterance separates the user's new utterance from any quoted reply context
// carried in ev.Metadata["quoted_text"] or leading Markdown `> ` quote lines.
func SplitQuotedUtterance(ev sdk.Event) (utterance, quoted string) {
	if ev.Metadata != nil {
		quoted = strings.TrimSpace(ev.Metadata[sdk.MetaKeyQuotedText])
	}
	raw := ev.Text
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return raw, quoted
	}

	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var quoteLines []string
	idx := 0
	for idx < len(lines) {
		lt := strings.TrimSpace(lines[idx])
		if lt == "" && len(quoteLines) > 0 {
			idx++
			break
		}
		if strings.HasPrefix(lt, ">") {
			quoteLines = append(quoteLines, strings.TrimSpace(strings.TrimPrefix(lt, ">")))
			idx++
			continue
		}
		break
	}
	if len(quoteLines) > 0 && idx < len(lines) {
		rest := strings.TrimSpace(strings.Join(lines[idx:], "\n"))
		if rest != "" {
			extractedQuote := strings.Join(quoteLines, "\n")
			if quoted == "" {
				quoted = extractedQuote
			}
			return rest, quoted
		}
	}
	return raw, quoted
}

// IsGroupEvent reports whether ev originates from a group chat thread.
func IsGroupEvent(ev sdk.Event) bool {
	if ev.Metadata == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(ev.Metadata[sdk.MetaKeyChatType]), sdk.ChatTypeGroup)
}

// ExtractEventThreadTitle extracts an explicit thread or conversation title from ev.Metadata.
func ExtractEventThreadTitle(ev sdk.Event) string {
	if len(ev.Metadata) == 0 {
		return ""
	}
	for _, k := range []string{sdk.MetaKeyThreadName, "chat_name", "conversation_title"} {
		if v := strings.TrimSpace(ev.Metadata[k]); v != "" {
			return v
		}
	}
	return ""
}

// IsTerminalStage2TaskStatus reports whether status represents a terminal Stage-2 task state.
func IsTerminalStage2TaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case store.TaskStatusClosed, store.TaskStatusMerged, "done", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

// HasConfiguredOwnerIDs reports whether ids contains at least one non-empty owner ID.
func HasConfiguredOwnerIDs(ids []string) bool {
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}
