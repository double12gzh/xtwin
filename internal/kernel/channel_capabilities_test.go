package kernel

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type capabilityControlledChannel struct {
	name             string
	caps             sdk.ChannelCapabilities
	streamConnected  bool
	sentTexts        []string
	sentCards        []sdk.ApprovalCard
	updatedTokens    []string
	resolvedCardRefs int
}

func (c *capabilityControlledChannel) Name() string { return c.name }

func (c *capabilityControlledChannel) Health(_ context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: c.name, Kind: string(sdk.PluginKindChannel), State: sdk.HealthHealthy}
}

func (c *capabilityControlledChannel) Send(_ context.Context, _, text string, _ map[string]string) error {
	c.sentTexts = append(c.sentTexts, text)
	return nil
}

func (c *capabilityControlledChannel) SendApprovalCard(_ context.Context, _ string, card sdk.ApprovalCard) (string, error) {
	c.sentCards = append(c.sentCards, card)
	return "raw-ref-1", nil
}

func (c *capabilityControlledChannel) UpdateCallbackCard(_ context.Context, callbackToken string, _ sdk.ActionOutcome, _ string) error {
	c.updatedTokens = append(c.updatedTokens, callbackToken)
	return nil
}

func (c *capabilityControlledChannel) ResolveCallbackRef(externalRef, threadID string) string {
	c.resolvedCardRefs++
	return threadID + ":" + strings.TrimSpace(externalRef)
}

func (c *capabilityControlledChannel) OwnerDMThreadID(ownerID string) (string, bool) {
	if strings.TrimSpace(ownerID) == "" {
		return "", false
	}
	return "dm:" + strings.TrimSpace(ownerID), true
}

func (c *capabilityControlledChannel) DefaultThreadID() string { return "default-thread" }

func (c *capabilityControlledChannel) IsStreamConnected() bool { return c.streamConnected }

func (c *capabilityControlledChannel) ChannelCapabilities() sdk.ChannelCapabilities {
	return c.caps
}

func TestKernelOutboundAndMenuHonorChannelCapabilities(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfg := &config.Config{
		Workspace: config.WorkspaceConfig{DataDir: filepath.Join(ws, "data"), TaskIDPrefix: "T"},
		Identity:  config.IdentityConfig{DisplayName: "XTwin", ReplyPrefix: "[XTwin]"},
		Gate:      config.GateConfig{Mode: config.GateAllManual, OwnerIDs: []string{"owner-1"}},
		Roles:     config.RolesConfig{Default: "assistant"},
		Agents:    map[string]config.AgentConfig{"assistant": {RoutePrefix: "/ask"}},
		Executor:  config.ExecutorConfig{Type: "echo"},
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, "T", config.GateAllManual, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngine(cfg, st, nil)

	// 1. Channel implements InteractiveChannel in Go, but declares SupportsInteractiveCards=false:
	//    deliverApprovalCard must fall back to plain-text Send, and updateExternalApprovalCard must be skipped.
	plainDeclared := &capabilityControlledChannel{
		name: "custom-plain",
		caps: sdk.ChannelCapabilities{SupportsOwnerDM: true},
	}
	apr1, err := eng.RequestApproval(ctx, sdk.ApprovalKindTaskDispatch, "assistant", "Check logs", ApprovalPayload{Prompt: "check"}, "custom-plain", "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	eng.deliverApprovalCard(WithSourceChannel(ctx, plainDeclared), apr1, sdk.Event{Channel: "custom-plain", ThreadID: "thread-1"}, "summary")
	if len(plainDeclared.sentCards) != 0 || len(plainDeclared.sentTexts) != 1 {
		t.Fatalf("expected plain-text fallback when SupportsInteractiveCards=false, cards=%d texts=%d", len(plainDeclared.sentCards), len(plainDeclared.sentTexts))
	}
	apr1.ExternalRef = "ref-1"
	eng.updateExternalApprovalCard(WithSourceChannel(ctx, plainDeclared), apr1, "custom-plain", sdk.ActionOutcome{Status: "approved"}, "owner-1")
	if len(plainDeclared.updatedTokens) != 0 {
		t.Fatalf("expected no callback card update when SupportsInteractiveCards=false, got %v", plainDeclared.updatedTokens)
	}

	// 2. Channel declares SupportsInteractiveCards=true and SupportsCardRef=false:
	//    card is delivered and updated using raw external ref without invoking ResolveCallbackRef.
	interactiveNoRef := &capabilityControlledChannel{
		name: "custom-interactive",
		caps: sdk.ChannelCapabilities{SupportsOwnerDM: true, SupportsInteractiveCards: true, SupportsCardRef: false},
	}
	apr2, err := eng.RequestApproval(ctx, sdk.ApprovalKindTaskDispatch, "assistant", "Deploy", ApprovalPayload{Prompt: "deploy"}, "custom-interactive", "thread-2")
	if err != nil {
		t.Fatal(err)
	}
	eng.deliverApprovalCard(WithSourceChannel(ctx, interactiveNoRef), apr2, sdk.Event{Channel: "custom-interactive", ThreadID: "thread-2"}, "summary")
	if len(interactiveNoRef.sentCards) != 1 || len(interactiveNoRef.sentTexts) != 0 {
		t.Fatalf("expected interactive card delivery, cards=%d texts=%d", len(interactiveNoRef.sentCards), len(interactiveNoRef.sentTexts))
	}
	apr2.ExternalRef = "raw-ref-1"
	eng.updateExternalApprovalCard(WithSourceChannel(ctx, interactiveNoRef), apr2, "custom-interactive", sdk.ActionOutcome{Status: "approved"}, "owner-1")
	if interactiveNoRef.resolvedCardRefs != 0 {
		t.Fatalf("expected ResolveCallbackRef skipped when SupportsCardRef=false, calls=%d", interactiveNoRef.resolvedCardRefs)
	}
	if len(interactiveNoRef.updatedTokens) != 1 || interactiveNoRef.updatedTokens[0] != "raw-ref-1" {
		t.Fatalf("expected raw external ref token, got %v", interactiveNoRef.updatedTokens)
	}

	// 3. SupportsCardRef=true normalizes callback ref before UpdateCallbackCard.
	interactiveWithRef := &capabilityControlledChannel{
		name: "custom-ref",
		caps: sdk.ChannelCapabilities{SupportsInteractiveCards: true, SupportsCardRef: true},
	}
	apr2.Channel = "custom-ref"
	eng.updateExternalApprovalCard(WithSourceChannel(ctx, interactiveWithRef), apr2, "custom-ref", sdk.ActionOutcome{Status: "approved"}, "owner-1")
	if interactiveWithRef.resolvedCardRefs != 1 || len(interactiveWithRef.updatedTokens) != 1 || interactiveWithRef.updatedTokens[0] != "thread-2:raw-ref-1" {
		t.Fatalf("expected normalized callback ref when SupportsCardRef=true, calls=%d tokens=%v", interactiveWithRef.resolvedCardRefs, interactiveWithRef.updatedTokens)
	}

	// 4. MenuService honors SupportsStreamStatus in probeMenuChannelNotice.
	noStreamNoticeCh := &capabilityControlledChannel{
		name:            "custom-no-stream",
		streamConnected: false,
		caps:            sdk.ChannelCapabilities{SupportsStreamStatus: false},
	}
	if notice := eng.Menu().probeMenuChannelNotice(WithSourceChannel(ctx, noStreamNoticeCh), "custom-no-stream"); notice != "" {
		t.Fatalf("expected no stream disconnected notice when SupportsStreamStatus=false, got %q", notice)
	}
	withStreamNoticeCh := &capabilityControlledChannel{
		name:            "custom-with-stream",
		streamConnected: false,
		caps:            sdk.ChannelCapabilities{SupportsStreamStatus: true},
	}
	if notice := eng.Menu().probeMenuChannelNotice(WithSourceChannel(ctx, withStreamNoticeCh), "custom-with-stream"); !strings.Contains(notice, "stream disconnected") {
		t.Fatalf("expected stream disconnected notice when SupportsStreamStatus=true, got %q", notice)
	}
}
