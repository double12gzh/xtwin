package intake

import (
	"strconv"
	"strings"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MetaKeyBatchCount records how many burst messages were coalesced into a single batched Event.
	MetaKeyBatchCount = "batch_count"
	// MetaKeyBatchEventIDs records the comma-separated inbound Event IDs merged into a batched Event.
	MetaKeyBatchEventIDs = "batch_event_ids"

	metaKeyAutoReplyAllowed = "auto_reply_allowed"
	metaKeyLastMessageID    = "last_message_id"
	metaKeyMessageIDs       = "message_ids"
	metaKeyIntent           = "intent"
)

// ThreadBatchMergeOptions configures optional policy vocabularies for MergeThreadBatch.
type ThreadBatchMergeOptions struct {
	ProdEnvKeywords []string
}

var opsEnvMetaKeys = []string{"env", "target_env", "deploy_env", "ops_env", "environment"}

// MergeThreadBatch coalesces an ordered burst of same-thread LaneWork events into a single Event,
// combining text/attachments cleanly and retaining the strongest authorization and policy metadata.
func MergeThreadBatch(events []sdk.Event, opts ...ThreadBatchMergeOptions) sdk.Event {
	var prodEnvKeywords []string
	if len(opts) > 0 {
		prodEnvKeywords = opts[0].ProdEnvKeywords
	}
	if len(events) == 0 {
		return sdk.Event{}
	}
	if len(events) == 1 {
		single := events[0]
		single.Metadata = sanitizeBatchMetadata(single.Metadata)
		return single
	}

	merged := sdk.Event{
		Kind: "message",
	}
	var (
		textParts      = make([]string, 0, len(events))
		untrustedParts = make([]string, 0, len(events))
		hasUntrusted   bool
		attachments    []sdk.AttachmentRef
		seenAttach     = make(map[string]struct{}, len(events))
		meta           = make(map[string]string, 16)
		mentionedSet   = make(map[string]struct{}, 4)
		mentionedOrder = make([]string, 0, 4)
		quotedSet      = make(map[string]struct{}, 2)
		quotedOrder    = make([]string, 0, 2)
		ocrParts       = make([]string, 0, len(events))
		msgIDSet       = make(map[string]struct{}, len(events))
		msgIDOrder     = make([]string, 0, len(events))
		eventIDOrder   = make([]string, 0, len(events))
		lastMsgID      string

		botAddressedTrue  bool
		botAddressedFalse bool
		sawGroupChat      bool
		sawDirectChat     bool
		autoReplyFalse    bool
		autoReplyAllowedF bool
		readOnlyTrue      bool
		strongestIntent   string
	)

	recordMsgID := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		lastMsgID = trimmed
		if _, dup := msgIDSet[trimmed]; !dup {
			msgIDSet[trimmed] = struct{}{}
			msgIDOrder = append(msgIDOrder, trimmed)
		}
	}

	for _, ev := range events {
		if merged.ID == "" && strings.TrimSpace(ev.ID) != "" {
			merged.ID = strings.TrimSpace(ev.ID)
		}
		if merged.RequestID == "" && strings.TrimSpace(ev.RequestID) != "" {
			merged.RequestID = strings.TrimSpace(ev.RequestID)
		}
		if merged.Channel == "" && strings.TrimSpace(ev.Channel) != "" {
			merged.Channel = strings.TrimSpace(ev.Channel)
		}
		if merged.ActorID == "" && strings.TrimSpace(ev.ActorID) != "" {
			merged.ActorID = strings.TrimSpace(ev.ActorID)
		}
		if merged.ActorName == "" && strings.TrimSpace(ev.ActorName) != "" {
			merged.ActorName = strings.TrimSpace(ev.ActorName)
		}
		if merged.ThreadID == "" && strings.TrimSpace(ev.ThreadID) != "" {
			merged.ThreadID = strings.TrimSpace(ev.ThreadID)
		}
		if strings.TrimSpace(ev.Kind) != "" && (merged.Kind == "" || merged.Kind == "message") {
			merged.Kind = strings.TrimSpace(ev.Kind)
		}
		if ev.Timestamp.After(merged.Timestamp) {
			merged.Timestamp = ev.Timestamp
		}

		if evID := strings.TrimSpace(ev.ID); evID != "" {
			eventIDOrder = append(eventIDOrder, evID)
			recordMsgID(evID)
		}

		trimmedText := strings.TrimSpace(ev.Text)
		if trimmedText != "" && trimmedText != sdk.PlaceholderImageAttachment {
			textParts = append(textParts, trimmedText)
		}

		trimmedUntrusted := strings.TrimSpace(ev.UntrustedPayload)
		if trimmedUntrusted != "" {
			hasUntrusted = true
			untrustedParts = append(untrustedParts, trimmedUntrusted)
		} else if trimmedText != "" && trimmedText != sdk.PlaceholderImageAttachment {
			untrustedParts = append(untrustedParts, trimmedText)
		}

		for _, att := range ev.Attachments {
			if key := attachmentDedupeKey(att); key != "" {
				if _, dup := seenAttach[key]; dup {
					continue
				}
				seenAttach[key] = struct{}{}
			}
			attachments = append(attachments, att)
		}

		for k, v := range ev.Metadata {
			if k == guard.MetaTrustedControlPlane {
				continue
			}
			trimmedVal := strings.TrimSpace(v)
			if trimmedVal == "" {
				continue
			}
			switch k {
			case sdk.MetaKeyBotAddressed:
				if strings.EqualFold(trimmedVal, guard.MetaFlagTrue) {
					botAddressedTrue = true
				} else if strings.EqualFold(trimmedVal, guard.MetaFlagFalse) {
					botAddressedFalse = true
				}
			case sdk.MetaKeyMentionedNames:
				for _, tok := range strings.FieldsFunc(trimmedVal, func(r rune) bool {
					return r == ' ' || r == '\t' || r == '\n' || r == ','
				}) {
					if tok == "" {
						continue
					}
					if _, dup := mentionedSet[tok]; !dup {
						mentionedSet[tok] = struct{}{}
						mentionedOrder = append(mentionedOrder, tok)
					}
				}
			case sdk.MetaKeyChatType:
				if strings.EqualFold(trimmedVal, sdk.ChatTypeGroup) {
					sawGroupChat = true
				} else if strings.EqualFold(trimmedVal, sdk.ChatTypeDirect) {
					sawDirectChat = true
				}
			case guard.MetaKeyAutoReply:
				if isMetaFalsy(trimmedVal) {
					autoReplyFalse = true
				}
				meta[k] = trimmedVal
			case metaKeyAutoReplyAllowed:
				if isMetaFalsy(trimmedVal) {
					autoReplyAllowedF = true
				}
				meta[k] = trimmedVal
			case guard.MetaKeyReadOnly:
				if strings.EqualFold(trimmedVal, guard.MetaFlagTrue) {
					readOnlyTrue = true
				}
				meta[k] = trimmedVal
			case metaKeyIntent:
				strongestIntent = strongerIntent(strongestIntent, trimmedVal)
			case guard.MetaVisionOCRText:
				ocrParts = append(ocrParts, trimmedVal)
			case sdk.MetaKeyQuotedText:
				if _, dup := quotedSet[trimmedVal]; !dup {
					quotedSet[trimmedVal] = struct{}{}
					quotedOrder = append(quotedOrder, trimmedVal)
				}
			case sdk.MetaKeyMessageID:
				recordMsgID(trimmedVal)
				if meta[k] == "" {
					meta[k] = trimmedVal
				}
			case metaKeyMessageIDs:
				for _, tok := range strings.Split(trimmedVal, ",") {
					recordMsgID(tok)
				}
			case sdk.MetaKeyRootMessageID, sdk.MetaKeyReplyTo:
				if meta[k] == "" {
					meta[k] = trimmedVal
				}
			default:
				if isOpsEnvMetaKey(k) && config.IsProductionOpsEnvWithKeywords(meta[k], prodEnvKeywords) {
					continue
				}
				meta[k] = trimmedVal
			}
		}
	}

	if merged.Timestamp.IsZero() {
		merged.Timestamp = time.Now().UTC()
	}
	merged.Attachments = attachments
	if len(textParts) > 0 {
		merged.Text = strings.Join(textParts, "\n")
	} else if len(attachments) > 0 {
		merged.Text = sdk.PlaceholderImageAttachment
	}
	if hasUntrusted && len(untrustedParts) > 0 {
		merged.UntrustedPayload = strings.Join(untrustedParts, "\n\n")
	}

	if botAddressedTrue {
		meta[sdk.MetaKeyBotAddressed] = guard.MetaFlagTrue
	} else if botAddressedFalse {
		meta[sdk.MetaKeyBotAddressed] = guard.MetaFlagFalse
	}
	if len(mentionedOrder) > 0 {
		meta[sdk.MetaKeyMentionedNames] = strings.Join(mentionedOrder, " ")
	}
	if sawGroupChat {
		meta[sdk.MetaKeyChatType] = sdk.ChatTypeGroup
	} else if sawDirectChat {
		meta[sdk.MetaKeyChatType] = sdk.ChatTypeDirect
	}
	if autoReplyFalse {
		meta[guard.MetaKeyAutoReply] = guard.MetaFlagFalse
	}
	if autoReplyAllowedF {
		meta[metaKeyAutoReplyAllowed] = guard.MetaFlagFalse
	}
	if readOnlyTrue {
		meta[guard.MetaKeyReadOnly] = guard.MetaFlagTrue
	}
	if strongestIntent != "" {
		meta[metaKeyIntent] = strongestIntent
	}
	if len(ocrParts) > 0 {
		meta[guard.MetaVisionOCRText] = guard.TruncateRunes(strings.Join(ocrParts, "\n"), 4000)
	}
	if len(quotedOrder) > 0 {
		meta[sdk.MetaKeyQuotedText] = strings.Join(quotedOrder, "\n")
	}
	if len(msgIDOrder) > 0 {
		meta[metaKeyMessageIDs] = strings.Join(msgIDOrder, ",")
	}
	if lastMsgID != "" {
		meta[metaKeyLastMessageID] = lastMsgID
	}
	if len(eventIDOrder) > 0 {
		meta[MetaKeyBatchEventIDs] = strings.Join(eventIDOrder, ",")
	}
	meta[MetaKeyBatchCount] = strconv.Itoa(len(events))
	merged.Metadata = sanitizeBatchMetadata(meta)
	return merged
}

func sanitizeBatchMetadata(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	cp := make(map[string]string, len(raw))
	for k, v := range raw {
		if k == guard.MetaTrustedControlPlane {
			continue
		}
		cp[k] = v
	}
	if len(cp) == 0 {
		return nil
	}
	return cp
}

func attachmentDedupeKey(att sdk.AttachmentRef) string {
	kind := strings.ToLower(strings.TrimSpace(att.Kind))
	if id := strings.TrimSpace(att.FileID); id != "" {
		return kind + "\x00id:" + id
	}
	if u := strings.TrimSpace(att.URL); u != "" {
		return kind + "\x00url:" + u
	}
	return ""
}

func isMetaFalsy(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case guard.MetaFlagFalse, "0", "no":
		return true
	default:
		return false
	}
}

func strongerIntent(cur, cand string) string {
	rank := func(v string) int {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case guard.IntentDecision:
			return 3
		case guard.IntentCodeFix:
			return 2
		case guard.IntentTriage:
			return 1
		default:
			if strings.TrimSpace(v) != "" {
				return 1
			}
			return 0
		}
	}
	if rank(cand) > rank(cur) {
		return cand
	}
	if cur == "" {
		return cand
	}
	return cur
}

func isOpsEnvMetaKey(k string) bool {
	for _, key := range opsEnvMetaKeys {
		if k == key {
			return true
		}
	}
	return false
}
