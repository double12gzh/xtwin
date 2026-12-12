package intake

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func TestMergeThreadBatchTextAttachmentsAndStrongestMetadata(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	events := []sdk.Event{
		{
			ID:        "ev-1",
			RequestID: "req-1",
			Channel:   "feishu",
			ActorID:   "ou_owner",
			ActorName: "Alice",
			ThreadID:  "oc_thread_1",
			Kind:      "message",
			Text:      "/ask check 502 error",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:           sdk.ChatTypeGroup,
				sdk.MetaKeyBotAddressed:       guard.MetaFlagFalse,
				sdk.MetaKeyMessageID:          "om_1",
				sdk.MetaKeyRootMessageID:      "om_root",
				guard.MetaTrustedControlPlane: "true",
			},
			Timestamp: t0,
		},
		{
			ID:               "ev-2",
			RequestID:        "req-2",
			Channel:          "feishu",
			ActorID:          "ou_owner",
			ThreadID:         "oc_thread_1",
			Kind:             "message",
			Text:             sdk.PlaceholderImageAttachment,
			UntrustedPayload: "<<<UNTRUSTED_IMAGE_OCR_DATA index=1>>>\nHTTP 502 Bad Gateway\n<<<END_UNTRUSTED_IMAGE_OCR_DATA>>>",
			Attachments: []sdk.AttachmentRef{
				{Kind: sdk.AttachmentKindImage, FileID: "img-1", MimeType: "image/png"},
			},
			Metadata: map[string]string{
				sdk.MetaKeyChatType:       sdk.ChatTypeDirect, // must NOT downgrade group policy
				sdk.MetaKeyBotAddressed:   guard.MetaFlagTrue, // stronger addressed signal wins
				sdk.MetaKeyMentionedNames: "@XTwin @sre",
				sdk.MetaKeyMessageID:      "om_2",
				guard.MetaVisionOCRText:   "HTTP 502 Bad Gateway",
			},
			Timestamp: t0.Add(200 * time.Millisecond),
		},
		{
			ID:        "ev-3",
			RequestID: "req-3",
			Channel:   "feishu",
			ActorID:   "ou_owner",
			ThreadID:  "oc_thread_1",
			Kind:      "message",
			Text:      "on checkout-service",
			Attachments: []sdk.AttachmentRef{
				{Kind: sdk.AttachmentKindImage, FileID: "img-1", MimeType: "image/png"}, // duplicate file_id deduped
				{Kind: sdk.AttachmentKindFile, FileID: "log-1", Name: "trace.log"},
			},
			Metadata: map[string]string{
				sdk.MetaKeyBotAddressed:   guard.MetaFlagFalse,
				sdk.MetaKeyMentionedNames: "@sre @oncall",
				sdk.MetaKeyMessageID:      "om_3",
				guard.MetaKeyReadOnly:     guard.MetaFlagTrue,
			},
			Timestamp: t0.Add(400 * time.Millisecond),
		},
	}

	merged := MergeThreadBatch(events)
	if merged.ID != "ev-1" || merged.RequestID != "req-1" {
		t.Fatalf("unexpected batch ID/RequestID: %+v", merged)
	}
	if merged.Text != "/ask check 502 error\non checkout-service" {
		t.Fatalf("unexpected merged text: %q", merged.Text)
	}
	wantUntrusted := "/ask check 502 error\n\n<<<UNTRUSTED_IMAGE_OCR_DATA index=1>>>\nHTTP 502 Bad Gateway\n<<<END_UNTRUSTED_IMAGE_OCR_DATA>>>\n\non checkout-service"
	if merged.UntrustedPayload != wantUntrusted {
		t.Fatalf("unexpected merged UntrustedPayload:\ngot:  %q\nwant: %q", merged.UntrustedPayload, wantUntrusted)
	}
	if len(merged.Attachments) != 2 || merged.Attachments[0].FileID != "img-1" || merged.Attachments[1].FileID != "log-1" {
		t.Fatalf("unexpected merged attachments: %+v", merged.Attachments)
	}
	if !merged.Timestamp.Equal(t0.Add(400 * time.Millisecond)) {
		t.Fatalf("expected latest timestamp, got %s", merged.Timestamp)
	}
	if merged.Metadata[guard.MetaTrustedControlPlane] != "" {
		t.Fatalf("expected trusted_control_plane stripped, got %q", merged.Metadata[guard.MetaTrustedControlPlane])
	}
	if merged.Metadata[sdk.MetaKeyBotAddressed] != guard.MetaFlagTrue {
		t.Fatalf("expected bot_addressed=true retained, got %q", merged.Metadata[sdk.MetaKeyBotAddressed])
	}
	if merged.Metadata[sdk.MetaKeyChatType] != sdk.ChatTypeGroup {
		t.Fatalf("expected group chat_type retained, got %q", merged.Metadata[sdk.MetaKeyChatType])
	}
	if merged.Metadata[sdk.MetaKeyMentionedNames] != "@XTwin @sre @oncall" {
		t.Fatalf("unexpected merged mentioned_names: %q", merged.Metadata[sdk.MetaKeyMentionedNames])
	}
	if merged.Metadata[guard.MetaKeyReadOnly] != guard.MetaFlagTrue {
		t.Fatalf("expected read_only=true retained, got %q", merged.Metadata[guard.MetaKeyReadOnly])
	}
	if merged.Metadata[metaKeyMessageIDs] != "ev-1,om_1,ev-2,om_2,ev-3,om_3" {
		t.Fatalf("unexpected message_ids: %q", merged.Metadata[metaKeyMessageIDs])
	}
	if merged.Metadata[metaKeyLastMessageID] != "om_3" {
		t.Fatalf("unexpected last_message_id: %q", merged.Metadata[metaKeyLastMessageID])
	}
	if merged.Metadata[MetaKeyBatchCount] != "3" || merged.Metadata[MetaKeyBatchEventIDs] != "ev-1,ev-2,ev-3" {
		t.Fatalf("unexpected batch metadata: %+v", merged.Metadata)
	}
}

func TestMergeThreadBatchImageOnlyFallbackPlaceholder(t *testing.T) {
	merged := MergeThreadBatch([]sdk.Event{
		{
			ID:          "i1",
			Channel:     "telegram",
			ThreadID:    "th-img",
			Attachments: []sdk.AttachmentRef{{Kind: sdk.AttachmentKindImage, FileID: "f1"}},
		},
		{
			ID:          "i2",
			Channel:     "telegram",
			ThreadID:    "th-img",
			Attachments: []sdk.AttachmentRef{{Kind: sdk.AttachmentKindImage, FileID: "f2"}},
		},
	})
	if merged.Text != sdk.PlaceholderImageAttachment {
		t.Fatalf("expected PlaceholderImageAttachment for image-only batch, got %q", merged.Text)
	}
	if len(merged.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %d", len(merged.Attachments))
	}
}

func TestMergeThreadBatchProdEnvDefaultsAndRDTeamKeywords(t *testing.T) {
	// Default (no ops_policy keywords): ASCII prod tokens stay protected; Chinese env words are not hardcoded.
	asciiProtected := MergeThreadBatch([]sdk.Event{
		{ID: "e1", Channel: "feishu", ThreadID: "th-1", Metadata: map[string]string{"env": "prod"}},
		{ID: "e2", Channel: "feishu", ThreadID: "th-1", Metadata: map[string]string{"env": "staging"}},
	})
	if asciiProtected.Metadata["env"] != "prod" {
		t.Fatalf("expected ASCII prod to stay protected by default, got %q", asciiProtected.Metadata["env"])
	}

	withoutPreset := MergeThreadBatch([]sdk.Event{
		{ID: "e1", Channel: "feishu", ThreadID: "th-2", Metadata: map[string]string{"env": "线上"}},
		{ID: "e2", Channel: "feishu", ThreadID: "th-2", Metadata: map[string]string{"env": "staging"}},
	})
	if withoutPreset.Metadata["env"] != "staging" {
		t.Fatalf("expected kernel defaults not to hardcode Chinese env words, got %q", withoutPreset.Metadata["env"])
	}

	// rd-team preset ops_policy keywords: any Chinese production env word in the batch keeps production.
	rdCfg, err := config.Load(t.TempDir(), filepath.Join("..", "..", "..", "presets", "rd-team", "config.yaml"))
	if err != nil {
		t.Fatalf("load rd-team preset: %v", err)
	}
	opts := ThreadBatchMergeOptions{ProdEnvKeywords: rdCfg.EffectiveProdEnvKeywords()}

	firstProd := MergeThreadBatch([]sdk.Event{
		{ID: "e1", Channel: "feishu", ThreadID: "th-3", Metadata: map[string]string{"env": "线上"}},
		{ID: "e2", Channel: "feishu", ThreadID: "th-3", Metadata: map[string]string{"env": "staging"}},
	}, opts)
	if firstProd.Metadata["env"] != "线上" {
		t.Fatalf("expected rd-team preset to retain 线上 over later staging, got %q", firstProd.Metadata["env"])
	}

	laterProd := MergeThreadBatch([]sdk.Event{
		{ID: "e1", Channel: "feishu", ThreadID: "th-4", Metadata: map[string]string{"target_env": "staging"}},
		{ID: "e2", Channel: "feishu", ThreadID: "th-4", Metadata: map[string]string{"target_env": "生产环境"}},
		{ID: "e3", Channel: "feishu", ThreadID: "th-4", Metadata: map[string]string{"target_env": "dev"}},
	}, opts)
	if laterProd.Metadata["target_env"] != "生产环境" {
		t.Fatalf("expected rd-team preset to retain 生产环境 regardless of position, got %q", laterProd.Metadata["target_env"])
	}
}
