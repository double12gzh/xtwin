package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/dingtalk"
	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

func (a *app) newChannelCmd() *cobra.Command {
	channelCmd := &cobra.Command{
		Use:   "channel",
		Short: "Inspect mounted messaging channels and synchronize native slash commands",
	}

	channelCmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List mounted messaging channels and their health status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			channels := deps.host.Channels()
			items := make([]map[string]any, 0, len(channels))
			for _, ch := range channels {
				rep := ch.Health(ctx)
				items = append(items, map[string]any{
					"name":        ch.Name(),
					"state":       rep.State,
					"detail":      rep.Detail,
					"action_hint": rep.ActionHint,
				})
			}
			return response.OK(ctx, map[string]any{
				"count":    len(items),
				"channels": items,
			})
		},
	})

	var (
		channelName string
		dryRun      bool
	)
	syncCmd := &cobra.Command{
		Use:   "sync-commands",
		Short: "Synchronize workspace slash commands to a channel (e.g. Feishu native '/' menu)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			target := strings.ToLower(strings.TrimSpace(channelName))
			for _, ch := range deps.host.Channels() {
				if target != "" && ch.Name() != target {
					continue
				}
				if fc, ok := ch.(*feishu.Channel); ok {
					cmds, syncErr := fc.SyncSlashCommands(ctx, deps.cfg, dryRun)
					if syncErr != nil {
						return syncErr
					}
					return response.OK(ctx, map[string]any{
						"channel":  fc.Name(),
						"dry_run":  dryRun,
						"count":    len(cmds),
						"commands": cmds,
					})
				}
			}
			return errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("no slash-command-capable channel matched %q", channelName))
		},
	}
	syncCmd.Flags().StringVar(&channelName, "channel", "feishu", "Target channel name to sync slash commands to")
	syncCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview slash commands without mutating remote app menu")

	var (
		bcTargets        []string
		bcServices       []string
		bcTags           []string
		bcTitle          string
		bcBody           string
		bcDeliveryMode   string
		bcIdempotencyKey string
		bcDryRun         bool
	)
	broadcastCmd := &cobra.Command{
		Use:   "broadcast",
		Short: "Preview or send a signed DingTalk multi-group broadcast via channels.dingtalk_broadcast",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			bcfg := deps.cfg.Channels.DingTalkBroadcast
			if bcfg == nil || !bcfg.Enabled {
				return errcode.ErrConfigInvalid.WithMsg("channels.dingtalk_broadcast is not enabled in workspace config")
			}
			modeFlagExplicit := cmd.Flags().Changed("delivery-mode")
			defaultMode, err := normalizeBroadcastDeliveryMode(bcDeliveryMode)
			if err != nil {
				return err
			}

			resolvedIDs := resolveBroadcastTargets(*bcfg, bcTargets, bcServices, bcTags)
			if len(resolvedIDs) == 0 {
				return errcode.ErrParamMissing.WithMsg("specify at least one --target, --service, or --tag matching channels.dingtalk_broadcast.targets")
			}

			items := make([]dingtalk.BroadcastTargetSpec, 0, len(resolvedIDs))
			resolvedPlans := make([]map[string]any, 0, len(resolvedIDs))
			for _, tid := range resolvedIDs {
				meta := bcfg.Targets[tid]
				effMode := defaultMode
				if !modeFlagExplicit && strings.TrimSpace(meta.DeliveryMode) != "" {
					if targetMode, mErr := normalizeBroadcastDeliveryMode(meta.DeliveryMode); mErr == nil {
						effMode = targetMode
					}
				}
				groupName := strings.TrimSpace(meta.GroupName)
				if groupName == "" {
					groupName = tid
				}
				items = append(items, dingtalk.BroadcastTargetSpec{
					TargetID:       tid,
					GroupName:      groupName,
					ConversationID: strings.TrimSpace(meta.ConversationID),
					Route:          strings.TrimSpace(meta.Route),
				})
				resolvedPlans = append(resolvedPlans, map[string]any{
					"target":          tid,
					"group_name":      groupName,
					"conversation_id": strings.TrimSpace(meta.ConversationID),
					"delivery_mode":   effMode,
				})
			}

			card, cardErr := dingtalk.NewBroadcastCard(dingtalk.BroadcastCardSpec{
				Title:   bcTitle,
				Summary: bcBody,
				Targets: items,
			})
			if cardErr != nil {
				return cardErr
			}
			if bcDryRun {
				return response.OK(ctx, map[string]any{
					"dry_run":          true,
					"resolved_targets": resolvedPlans,
					"card":             card,
				})
			}

			var sender *dingtalk.WebhookSender
			var cardCh sdk.CardLifecycleChannel
			results := make([]map[string]any, 0, len(items))
			for i, it := range items {
				effMode, _ := resolvedPlans[i]["delivery_mode"].(string)
				rec := map[string]any{
					"target":        it.TargetID,
					"delivery_mode": effMode,
				}
				if effMode == broadcastDeliveryCard {
					if cardCh == nil {
						resolvedCh, chErr := findCardLifecycleChannel(deps, "dingtalk")
						if chErr != nil {
							return chErr
						}
						cardCh = resolvedCh
					}
					chatTarget := strings.TrimSpace(it.ConversationID)
					if chatTarget == "" {
						chatTarget = it.TargetID
					}
					itemKey := ""
					if k := strings.TrimSpace(bcIdempotencyKey); k != "" {
						itemKey = k + ":" + it.TargetID
					}
					cardID, reused, sendErr := createStatusCardWithIdempotency(ctx, deps.store, cardCh, sdk.StatusCardSpec{
						Target:         chatTarget,
						Title:          bcTitle,
						Body:           bcBody,
						Status:         "finish",
						IdempotencyKey: itemKey,
					})
					rec["ok"] = sendErr == nil
					if cardID != "" {
						rec["card_id"] = cardID
					}
					if reused {
						rec["reused"] = true
					}
					if sendErr != nil {
						rec["error"] = sendErr.Error()
					}
				} else {
					if sender == nil {
						sender = dingtalk.NewWebhookSender(*bcfg)
					}
					sendErr := sender.SendMarkdown(ctx, it.TargetID, bcTitle, bcBody, nil)
					rec["ok"] = sendErr == nil
					if sendErr != nil {
						rec["error"] = sendErr.Error()
					}
				}
				results = append(results, rec)
			}
			return response.OK(ctx, map[string]any{
				"dry_run": false,
				"results": results,
			})
		},
	}
	broadcastCmd.Flags().StringSliceVar(&bcTargets, "target", nil, "Broadcast target ID(s) configured under channels.dingtalk_broadcast.targets")
	broadcastCmd.Flags().StringSliceVar(&bcServices, "service", nil, "Service name(s) resolved via targets[].services")
	broadcastCmd.Flags().StringSliceVar(&bcTags, "tag", nil, "Tag name(s) resolved via targets[].tags")
	broadcastCmd.Flags().StringVar(&bcTitle, "title", "", "Broadcast Markdown title")
	broadcastCmd.Flags().StringVar(&bcBody, "body", "", "Broadcast Markdown body")
	broadcastCmd.Flags().StringVar(&bcDeliveryMode, "delivery-mode", broadcastDeliveryWebhook, "Delivery mode: webhook | card")
	broadcastCmd.Flags().StringVar(&bcIdempotencyKey, "idempotency-key", "", "Optional idempotency key for card deliveries")
	broadcastCmd.Flags().BoolVar(&bcDryRun, "dry-run", true, "Preview signed broadcast card without delivering webhooks")
	_ = broadcastCmd.MarkFlagRequired("title")
	_ = broadcastCmd.MarkFlagRequired("body")

	channelCmd.AddCommand(syncCmd, broadcastCmd, a.newChannelCardCmd())
	return channelCmd
}

const (
	broadcastDeliveryWebhook = "webhook"
	broadcastDeliveryCard    = "card"
)

func normalizeBroadcastDeliveryMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", broadcastDeliveryWebhook:
		return broadcastDeliveryWebhook, nil
	case broadcastDeliveryCard:
		return broadcastDeliveryCard, nil
	default:
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unsupported delivery mode %q (expected webhook or card)", raw))
	}
}

func resolveBroadcastTargets(cfg dingTalkBroadcastTargetSource, explicitTargets, services, tags []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(explicitTargets)+len(services)+len(tags))
	appendUnique := func(items []string) {
		for _, raw := range items {
			tid := strings.TrimSpace(raw)
			if tid == "" {
				continue
			}
			if _, ok := seen[tid]; ok {
				continue
			}
			seen[tid] = struct{}{}
			out = append(out, tid)
		}
	}
	appendUnique(explicitTargets)
	for _, svc := range services {
		appendUnique(cfg.ResolveTargetsByService(svc))
	}
	for _, tag := range tags {
		appendUnique(cfg.ResolveTargetsByTag(tag))
	}
	return out
}

type dingTalkBroadcastTargetSource interface {
	ResolveTargetsByService(service string) []string
	ResolveTargetsByTag(tag string) []string
}

func (a *app) newChannelCardCmd() *cobra.Command {
	cardCmd := &cobra.Command{
		Use:   "card",
		Short: "Create or update in-place interactive status cards on a capable channel",
	}

	var (
		createChannel string
		createTarget  string
		createTitle   string
		createBody    string
		createStatus  string
		createSurface string
		createIdemKey string
		createDryRun  bool
		updateChannel string
		updateCardID  string
		updateTitle   string
		updateBody    string
		updateStatus  string
		updateSurface string
		updateDryRun  bool
	)

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a mutable in-place status card and return its card_id (biz_id)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			spec := sdk.StatusCardSpec{
				Target:         strings.TrimSpace(createTarget),
				SurfaceID:      strings.TrimSpace(createSurface),
				Title:          strings.TrimSpace(createTitle),
				Body:           strings.TrimSpace(createBody),
				Status:         strings.TrimSpace(createStatus),
				IdempotencyKey: strings.TrimSpace(createIdemKey),
			}
			if createDryRun {
				return response.OK(ctx, map[string]any{
					"dry_run": true,
					"channel": createChannel,
					"spec":    spec,
				})
			}
			cardCh, chErr := findCardLifecycleChannel(deps, createChannel)
			if chErr != nil {
				return chErr
			}
			cardID, reused, err := createStatusCardWithIdempotency(ctx, deps.store, cardCh, spec)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"dry_run": false,
				"channel": createChannel,
				"card_id": cardID,
				"reused":  reused,
			})
		},
	}
	createCmd.Flags().StringVar(&createChannel, "channel", "dingtalk", "Target channel adapter name")
	createCmd.Flags().StringVar(&createTarget, "target", "", "Target conversation ID or dm:<openDingTalkId> (defaults to channel default_chat_id)")
	createCmd.Flags().StringVar(&createTitle, "title", "", "Card title")
	createCmd.Flags().StringVar(&createBody, "body", "", "Card Markdown body")
	createCmd.Flags().StringVar(&createStatus, "status", "processing", "Initial status: processing | inputting | finish | error")
	createCmd.Flags().StringVar(&createSurface, "surface-id", "", "Optional explicit card surface ID")
	createCmd.Flags().StringVar(&createIdemKey, "idempotency-key", "", "Optional idempotency key persisted via XTwin outbox")
	createCmd.Flags().BoolVar(&createDryRun, "dry-run", false, "Preview card creation spec without sending")
	_ = createCmd.MarkFlagRequired("title")
	_ = createCmd.MarkFlagRequired("body")

	updateCmd := &cobra.Command{
		Use:   "update",
		Short: "Update an existing mutable status card in place",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			spec := sdk.StatusCardSpec{
				CardID:    strings.TrimSpace(updateCardID),
				SurfaceID: strings.TrimSpace(updateSurface),
				Title:     strings.TrimSpace(updateTitle),
				Body:      strings.TrimSpace(updateBody),
				Status:    strings.TrimSpace(updateStatus),
			}
			if updateDryRun {
				return response.OK(ctx, map[string]any{
					"dry_run": true,
					"channel": updateChannel,
					"spec":    spec,
				})
			}
			cardCh, chErr := findCardLifecycleChannel(deps, updateChannel)
			if chErr != nil {
				return chErr
			}
			if err := cardCh.UpdateStatusCard(ctx, spec.CardID, spec); err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"dry_run": false,
				"channel": updateChannel,
				"card_id": spec.CardID,
				"status":  spec.Status,
			})
		},
	}
	updateCmd.Flags().StringVar(&updateChannel, "channel", "dingtalk", "Target channel adapter name")
	updateCmd.Flags().StringVar(&updateCardID, "card-id", "", "Existing card_id (biz_id) returned by card create")
	updateCmd.Flags().StringVar(&updateTitle, "title", "", "Updated card title")
	updateCmd.Flags().StringVar(&updateBody, "body", "", "Updated card Markdown body")
	updateCmd.Flags().StringVar(&updateStatus, "status", "finish", "Updated status: processing | inputting | finish | error")
	updateCmd.Flags().StringVar(&updateSurface, "surface-id", "", "Optional explicit card surface ID")
	updateCmd.Flags().BoolVar(&updateDryRun, "dry-run", false, "Preview card update spec without sending")
	_ = updateCmd.MarkFlagRequired("card-id")

	cardCmd.AddCommand(createCmd, updateCmd)
	return cardCmd
}

func findCardLifecycleChannel(deps *runtimeDeps, channelName string) (sdk.CardLifecycleChannel, error) {
	if deps == nil || deps.host == nil {
		return nil, errcode.ErrConfigInvalid.WithMsg("runtime host is unavailable")
	}
	target := strings.ToLower(strings.TrimSpace(channelName))
	for _, ch := range deps.host.Channels() {
		if ch == nil {
			continue
		}
		if target != "" && !strings.EqualFold(ch.Name(), target) {
			continue
		}
		if cardCh, ok := ch.(sdk.CardLifecycleChannel); ok {
			return cardCh, nil
		}
	}
	return nil, errcode.ErrConfigInvalid.WithMsg(fmt.Sprintf("no card-lifecycle-capable channel matched %q", channelName))
}

type statusCardEffectResult struct {
	CardID string `json:"card_id"`
}

func createStatusCardWithIdempotency(
	ctx context.Context,
	st store.Repository,
	cardCh sdk.CardLifecycleChannel,
	spec sdk.StatusCardSpec,
) (cardID string, reused bool, err error) {
	idemKey := strings.TrimSpace(spec.IdempotencyKey)
	if idemKey == "" || store.IsNil(st) {
		id, createErr := cardCh.CreateStatusCard(ctx, spec)
		return id, false, createErr
	}
	outboxKey := "channel.status_card:" + idemKey
	payloadRaw, _ := json.Marshal(map[string]string{"target": spec.Target, "title": spec.Title})
	eff, alreadyCommitted, resErr := st.ReserveEffect(ctx, "channel.status_card", outboxKey, string(payloadRaw), 1, false)
	if resErr != nil {
		return "", false, resErr
	}
	if alreadyCommitted {
		var cached statusCardEffectResult
		if eff.ResultJSON != "" {
			_ = json.Unmarshal([]byte(eff.ResultJSON), &cached)
		}
		return cached.CardID, true, nil
	}
	id, createErr := cardCh.CreateStatusCard(ctx, spec)
	if createErr != nil {
		_, _ = st.FinalizeEffect(ctx, eff.ID, store.EffectStatusUnknown, "{}")
		return "", false, createErr
	}
	resBytes, _ := json.Marshal(statusCardEffectResult{CardID: id})
	_, _ = st.FinalizeEffect(ctx, eff.ID, store.EffectStatusSucceeded, string(resBytes))
	return id, false, nil
}
