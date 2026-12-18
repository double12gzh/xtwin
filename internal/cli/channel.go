package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/adapters/dingtalk"
	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/config"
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
		bcBodyFile       string
		bcAtUsers        []string
		bcAtAll          bool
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

			trimmedBodyFile := strings.TrimSpace(bcBodyFile)
			if cmd.Flags().Changed("body") && trimmedBodyFile != "" {
				return errcode.ErrParamInvalid.WithMsg("specify either --body or --body-file, not both")
			}
			if trimmedBodyFile != "" {
				var rawBytes []byte
				var readErr error
				if trimmedBodyFile == "-" {
					rawBytes, readErr = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
				} else {
					rawBytes, readErr = os.ReadFile(trimmedBodyFile)
				}
				if readErr != nil {
					return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading --body-file %q: %v", trimmedBodyFile, readErr))
				}
				bcBody = string(rawBytes)
			}
			if strings.TrimSpace(bcBody) == "" {
				return errcode.ErrParamMissing.WithMsg("either --body or --body-file is required")
			}
			cleanAtUsers := normalizeBroadcastAtUsers(bcAtUsers)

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
					"at": map[string]any{
						"is_at_all":   bcAtAll,
						"at_user_ids": cleanAtUsers,
					},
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
					sendErr := sender.SendMarkdownWithOptions(ctx, it.TargetID, bcTitle, bcBody, dingtalk.WebhookMarkdownOptions{
						AtUserIDs: cleanAtUsers,
						IsAtAll:   bcAtAll,
					})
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
	broadcastCmd.Flags().StringVar(&bcBodyFile, "body-file", "", "Path to Markdown file for broadcast body (use '-' for stdin; mutually exclusive with --body)")
	broadcastCmd.Flags().StringSliceVar(&bcAtUsers, "at-user", nil, "Optional DingTalk userId(s) to @mention in webhook broadcasts")
	broadcastCmd.Flags().BoolVar(&bcAtAll, "at-all", false, "Whether to @all (isAtAll=true) in webhook broadcasts")
	broadcastCmd.Flags().StringVar(&bcDeliveryMode, "delivery-mode", broadcastDeliveryWebhook, "Delivery mode: webhook | card")
	broadcastCmd.Flags().StringVar(&bcIdempotencyKey, "idempotency-key", "", "Optional idempotency key for card deliveries")
	broadcastCmd.Flags().BoolVar(&bcDryRun, "dry-run", true, "Preview signed broadcast card without delivering webhooks")
	_ = broadcastCmd.MarkFlagRequired("title")

	channelCmd.AddCommand(syncCmd, broadcastCmd, a.newChannelCardCmd(), a.newChannelTargetCmd())
	return channelCmd
}

func normalizeBroadcastAtUsers(raw []string) []string {
	if len(raw) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		uid := strings.TrimSpace(entry)
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	return out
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
		appendUnique(cfg.MatchTargetsByService(svc))
	}
	for _, tag := range tags {
		appendUnique(cfg.ResolveTargetsByTag(tag))
	}
	return out
}

type dingTalkBroadcastTargetSource interface {
	ResolveTargetsByService(service string) []string
	MatchTargetsByService(service string) []string
	ResolveTargetsByTag(tag string) []string
}

func sanitizeBroadcastTargetView(key string, meta config.DingTalkWebhookTargetConfig, parent *config.DingTalkBroadcastConfig) map[string]any {
	mode := broadcastDeliveryWebhook
	if norm, err := normalizeBroadcastDeliveryMode(meta.DeliveryMode); err == nil && strings.TrimSpace(meta.DeliveryMode) != "" {
		mode = norm
	}
	groupName := strings.TrimSpace(meta.GroupName)
	if groupName == "" {
		groupName = key
	}
	wURL, sec := meta.ResolveEndpoint()
	if parent != nil && (wURL == "" || sec == "") {
		pw, ps, _, _ := parent.ResolveTarget(key)
		if wURL == "" {
			wURL = pw
		}
		if sec == "" {
			sec = ps
		}
	}
	services := append([]string(nil), meta.Services...)
	if services == nil {
		services = []string{}
	}
	tags := append([]string(nil), meta.Tags...)
	if tags == nil {
		tags = []string{}
	}
	return map[string]any{
		"key":             key,
		"group_name":      groupName,
		"conversation_id": strings.TrimSpace(meta.ConversationID),
		"route":           strings.TrimSpace(meta.Route),
		"delivery_mode":   mode,
		"services":        services,
		"tags":            tags,
		"has_webhook":     wURL != "" || strings.TrimSpace(meta.WebhookURLEnv) != "",
		"has_secret":      sec != "" || strings.TrimSpace(meta.SecretEnv) != "",
	}
}

func (a *app) newChannelTargetCmd() *cobra.Command {
	targetCmd := &cobra.Command{
		Use:   "target",
		Short: "Inspect and resolve configured broadcast channel targets without exposing secrets",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List configured DingTalk broadcast targets with sanitized routing metadata",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			bcfg := deps.cfg.Channels.DingTalkBroadcast
			if bcfg == nil {
				return response.OK(ctx, map[string]any{
					"enabled": false,
					"count":   0,
					"targets": []map[string]any{},
				})
			}
			keys := make([]string, 0, len(bcfg.Targets))
			for k := range bcfg.Targets {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			items := make([]map[string]any, 0, len(keys))
			for _, k := range keys {
				items = append(items, sanitizeBroadcastTargetView(k, bcfg.Targets[k], bcfg))
			}
			return response.OK(ctx, map[string]any{
				"enabled": bcfg.Enabled,
				"count":   len(items),
				"targets": items,
			})
		},
	}

	var (
		resTargets  []string
		resServices []string
		resTags     []string
	)
	resolveCmd := &cobra.Command{
		Use:   "resolve",
		Short: "Resolve channel target(s) by --target, --service, or --tag",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			bcfg := deps.cfg.Channels.DingTalkBroadcast
			if bcfg == nil {
				return response.OK(ctx, map[string]any{
					"enabled": false,
					"matched": false,
					"count":   0,
					"targets": []map[string]any{},
				})
			}
			// Filter explicit targets to configured entries first; fallback to default when explicitly requested or missing.
			var validExplicit []string
			for _, t := range resTargets {
				trimmed := strings.TrimSpace(t)
				if trimmed == "" {
					continue
				}
				if _, ok := bcfg.Targets[trimmed]; ok {
					validExplicit = append(validExplicit, trimmed)
					continue
				}
				for key, cand := range bcfg.Targets {
					if strings.EqualFold(strings.TrimSpace(cand.ConversationID), trimmed) {
						validExplicit = append(validExplicit, key)
						break
					}
				}
			}
			matchedIDs := resolveBroadcastTargets(*bcfg, validExplicit, resServices, resTags)
			items := make([]map[string]any, 0, len(matchedIDs))
			for _, k := range matchedIDs {
				if meta, ok := bcfg.Targets[k]; ok {
					items = append(items, sanitizeBroadcastTargetView(k, meta, bcfg))
				}
			}
			return response.OK(ctx, map[string]any{
				"enabled": bcfg.Enabled,
				"matched": len(items) > 0,
				"count":   len(items),
				"targets": items,
			})
		},
	}
	resolveCmd.Flags().StringSliceVar(&resTargets, "target", nil, "Target key or conversation_id")
	resolveCmd.Flags().StringSliceVar(&resServices, "service", nil, "Service name(s) matched against targets[].services")
	resolveCmd.Flags().StringSliceVar(&resTags, "tag", nil, "Tag name(s) matched against targets[].tags")

	targetCmd.AddCommand(listCmd, resolveCmd)
	return targetCmd
}

func (a *app) newChannelCardCmd() *cobra.Command {
	cardCmd := &cobra.Command{
		Use:   "card",
		Short: "Create, query, list, update, or close mutable status cards and sessions",
	}

	var (
		createChannel       string
		createTarget        string
		createTitle         string
		createBody          string
		createStatus        string
		createSurface       string
		createIdemKey       string
		createCorrKey       string
		createMetadataJSON  string
		createReuseExisting bool
		createStateOnly     bool
		createDryRun        bool
		updateChannel       string
		updateCardID        string
		updateCorrKey       string
		updateTitle         string
		updateBody          string
		updateStatus        string
		updateSurface       string
		updateMetadataJSON  string
		updateStateOnly     bool
		updateDryRun        bool
	)

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a mutable in-place status card (or state-only session) and return its card_id (biz_id)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			chName := strings.ToLower(strings.TrimSpace(createChannel))
			corrKey := strings.TrimSpace(createCorrKey)
			if createStateOnly && corrKey == "" {
				return errcode.ErrParamMissing.WithMsg("--correlation-key is required when --state-only is set")
			}
			if strings.TrimSpace(createMetadataJSON) != "" && !json.Valid([]byte(createMetadataJSON)) {
				return errcode.ErrParamInvalid.WithMsg("--metadata-json must be valid JSON")
			}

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
					"dry_run":         true,
					"channel":         chName,
					"correlation_key": corrKey,
					"state_only":      createStateOnly,
					"spec":            spec,
				})
			}

			csStore, hasCS := deps.store.(store.CardSessionStore)
			if createReuseExisting && corrKey != "" && hasCS && !store.IsNil(csStore) {
				if existing, found, gErr := csStore.GetCardSessionByCorrelation(ctx, chName, corrKey); gErr == nil && found && strings.TrimSpace(existing.CardID) != "" {
					return response.OK(ctx, map[string]any{
						"dry_run":         false,
						"channel":         chName,
						"card_id":         existing.CardID,
						"correlation_key": corrKey,
						"reused":          true,
						"session":         existing,
					})
				}
			}

			var (
				cardID string
				reused bool
			)
			if !createStateOnly {
				cardCh, chErr := findCardLifecycleChannel(deps, chName)
				if chErr != nil {
					return chErr
				}
				cardID, reused, err = createStatusCardWithIdempotency(ctx, deps.store, cardCh, spec)
				if err != nil {
					return err
				}
			}

			var savedSession *store.CardSession
			if corrKey != "" && hasCS && !store.IsNil(csStore) {
				up, uErr := csStore.UpsertCardSession(ctx, store.CardSession{
					Channel:        chName,
					CorrelationKey: corrKey,
					CardID:         cardID,
					SurfaceID:      spec.SurfaceID,
					Target:         spec.Target,
					Status:         spec.Status,
					Title:          spec.Title,
					MetadataJSON:   createMetadataJSON,
				})
				if uErr != nil {
					return uErr
				}
				savedSession = &up
			}
			resp := map[string]any{
				"dry_run":    false,
				"channel":    chName,
				"card_id":    cardID,
				"reused":     reused,
				"state_only": createStateOnly,
			}
			if corrKey != "" {
				resp["correlation_key"] = corrKey
			}
			if savedSession != nil {
				resp["session"] = savedSession
			}
			return response.OK(ctx, resp)
		},
	}
	createCmd.Flags().StringVar(&createChannel, "channel", "dingtalk", "Target channel adapter name")
	createCmd.Flags().StringVar(&createTarget, "target", "", "Target conversation ID or dm:<openDingTalkId> (defaults to channel default_chat_id)")
	createCmd.Flags().StringVar(&createTitle, "title", "", "Card title")
	createCmd.Flags().StringVar(&createBody, "body", "", "Card Markdown body")
	createCmd.Flags().StringVar(&createStatus, "status", "processing", "Initial status: processing | inputting | finish | error")
	createCmd.Flags().StringVar(&createSurface, "surface-id", "", "Optional explicit card surface ID")
	createCmd.Flags().StringVar(&createIdemKey, "idempotency-key", "", "Optional idempotency key persisted via XTwin outbox")
	createCmd.Flags().StringVar(&createCorrKey, "correlation-key", "", "Optional stable key persisted in card_sessions ledger")
	createCmd.Flags().StringVar(&createMetadataJSON, "metadata-json", "", "Optional JSON metadata stored alongside card_sessions")
	createCmd.Flags().BoolVar(&createReuseExisting, "reuse-existing", false, "Reuse existing card_id from card_sessions matching --correlation-key")
	createCmd.Flags().BoolVar(&createStateOnly, "state-only", false, "Record session in card_sessions without sending a live channel card")
	createCmd.Flags().BoolVar(&createDryRun, "dry-run", false, "Preview card creation spec without sending")
	_ = createCmd.MarkFlagRequired("title")
	_ = createCmd.MarkFlagRequired("body")

	updateCmd := &cobra.Command{
		Use:   "update",
		Short: "Update an existing mutable status card in place (by --card-id or --correlation-key)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			chName := strings.ToLower(strings.TrimSpace(updateChannel))
			cardID := strings.TrimSpace(updateCardID)
			corrKey := strings.TrimSpace(updateCorrKey)
			if cardID == "" && corrKey == "" {
				return errcode.ErrParamMissing.WithMsg("specify --card-id or --correlation-key")
			}
			if strings.TrimSpace(updateMetadataJSON) != "" && !json.Valid([]byte(updateMetadataJSON)) {
				return errcode.ErrParamInvalid.WithMsg("--metadata-json must be valid JSON")
			}

			surfaceID := strings.TrimSpace(updateSurface)
			csStore, hasCS := deps.store.(store.CardSessionStore)
			var existingSess store.CardSession
			var foundSess bool
			if hasCS && !store.IsNil(csStore) {
				if corrKey != "" {
					existingSess, foundSess, _ = csStore.GetCardSessionByCorrelation(ctx, chName, corrKey)
				} else if cardID != "" {
					existingSess, foundSess, _ = csStore.GetCardSessionByCardID(ctx, chName, cardID)
				}
				if foundSess {
					if cardID == "" {
						cardID = existingSess.CardID
					}
					if surfaceID == "" {
						surfaceID = existingSess.SurfaceID
					}
				}
			}

			spec := sdk.StatusCardSpec{
				CardID:    cardID,
				SurfaceID: surfaceID,
				Title:     strings.TrimSpace(updateTitle),
				Body:      strings.TrimSpace(updateBody),
				Status:    strings.TrimSpace(updateStatus),
			}
			if updateDryRun {
				return response.OK(ctx, map[string]any{
					"dry_run":         true,
					"channel":         chName,
					"correlation_key": corrKey,
					"state_only":      updateStateOnly,
					"spec":            spec,
				})
			}
			if !updateStateOnly {
				if strings.TrimSpace(spec.CardID) == "" {
					return errcode.ErrParamMissing.WithMsg("resolved card_id is empty; pass --card-id or use --state-only")
				}
				cardCh, chErr := findCardLifecycleChannel(deps, chName)
				if chErr != nil {
					return chErr
				}
				if err := cardCh.UpdateStatusCard(ctx, spec.CardID, spec); err != nil {
					return err
				}
			}

			var updatedSess *store.CardSession
			if hasCS && !store.IsNil(csStore) && (corrKey != "" || cardID != "") {
				if corrKey != "" && !foundSess {
					up, uErr := csStore.UpsertCardSession(ctx, store.CardSession{
						Channel:        chName,
						CorrelationKey: corrKey,
						CardID:         spec.CardID,
						SurfaceID:      spec.SurfaceID,
						Status:         spec.Status,
						Title:          spec.Title,
						MetadataJSON:   updateMetadataJSON,
					})
					if uErr != nil {
						return uErr
					}
					updatedSess = &up
				} else {
					lookup := corrKey
					if lookup == "" {
						lookup = spec.CardID
					}
					up, okUp, uErr := csStore.UpdateCardSessionStatus(ctx, chName, lookup, spec.Status, spec.Title, updateMetadataJSON)
					if uErr != nil {
						return uErr
					}
					if okUp {
						updatedSess = &up
					}
				}
			}
			resp := map[string]any{
				"dry_run":    false,
				"channel":    chName,
				"card_id":    spec.CardID,
				"status":     spec.Status,
				"state_only": updateStateOnly,
			}
			if corrKey != "" {
				resp["correlation_key"] = corrKey
			}
			if updatedSess != nil {
				resp["session"] = updatedSess
			}
			return response.OK(ctx, resp)
		},
	}
	updateCmd.Flags().StringVar(&updateChannel, "channel", "dingtalk", "Target channel adapter name")
	updateCmd.Flags().StringVar(&updateCardID, "card-id", "", "Existing card_id (biz_id) returned by card create")
	updateCmd.Flags().StringVar(&updateCorrKey, "correlation-key", "", "Correlation key stored in card_sessions")
	updateCmd.Flags().StringVar(&updateTitle, "title", "", "Updated card title")
	updateCmd.Flags().StringVar(&updateBody, "body", "", "Updated card Markdown body")
	updateCmd.Flags().StringVar(&updateStatus, "status", "finish", "Updated status: processing | inputting | finish | error")
	updateCmd.Flags().StringVar(&updateSurface, "surface-id", "", "Optional explicit card surface ID")
	updateCmd.Flags().StringVar(&updateMetadataJSON, "metadata-json", "", "Optional updated JSON metadata")
	updateCmd.Flags().BoolVar(&updateStateOnly, "state-only", false, "Update card_sessions state only without calling channel")
	updateCmd.Flags().BoolVar(&updateDryRun, "dry-run", false, "Preview card update spec without sending")

	cardCmd.AddCommand(
		createCmd,
		updateCmd,
		a.newChannelCardGetCmd(),
		a.newChannelCardListCmd(),
		a.newChannelCardCloseCmd(),
	)
	return cardCmd
}

func (a *app) newChannelCardGetCmd() *cobra.Command {
	var channel, corrKey, cardID string
	cmd := &cobra.Command{
		Use:   "get",
		Short: "Fetch a persisted card session by --correlation-key or --card-id",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			csStore, ok := deps.store.(store.CardSessionStore)
			if !ok || store.IsNil(csStore) {
				return errcode.ErrInternal.WithMsg("store does not support card_sessions")
			}
			chName := strings.ToLower(strings.TrimSpace(channel))
			ck := strings.TrimSpace(corrKey)
			cid := strings.TrimSpace(cardID)
			if ck == "" && cid == "" {
				return errcode.ErrParamMissing.WithMsg("specify --correlation-key or --card-id")
			}
			var (
				sess  store.CardSession
				found bool
			)
			if ck != "" {
				sess, found, err = csStore.GetCardSessionByCorrelation(ctx, chName, ck)
			} else {
				sess, found, err = csStore.GetCardSessionByCardID(ctx, chName, cid)
			}
			if err != nil {
				return err
			}
			if !found {
				return errcode.ErrTaskNotFound.WithMsg("card session not found")
			}
			return response.OK(ctx, map[string]any{"found": true, "session": sess})
		},
	}
	cmd.Flags().StringVar(&channel, "channel", "dingtalk", "Channel name")
	cmd.Flags().StringVar(&corrKey, "correlation-key", "", "Correlation key")
	cmd.Flags().StringVar(&cardID, "card-id", "", "Channel card_id (biz_id)")
	return cmd
}

func (a *app) newChannelCardListCmd() *cobra.Command {
	var (
		channel   string
		status    string
		prefix    string
		metaFlags []string
		openOnly  bool
		latest    bool
		limit     int
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List persisted card sessions with optional metadata and open-state filtering",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			metaEquals, err := parseKeyValueFlags(metaFlags, "--meta")
			if err != nil {
				return err
			}

			csStore, ok := deps.store.(store.CardSessionStore)
			if !ok || store.IsNil(csStore) {
				return errcode.ErrInternal.WithMsg("store does not support card_sessions")
			}
			effLimit := limit
			if latest {
				effLimit = 1
			}
			items, err := csStore.QueryCardSessions(ctx, store.CardSessionFilter{
				Channel:    channel,
				Status:     status,
				Prefix:     prefix,
				OpenOnly:   openOnly,
				MetaEquals: metaEquals,
				Limit:      effLimit,
			})
			if err != nil {
				return err
			}
			resp := map[string]any{
				"count": len(items),
				"items": items,
			}
			if latest {
				if len(items) > 0 {
					resp["latest"] = items[0]
				} else {
					resp["latest"] = nil
				}
			}
			return response.OK(ctx, resp)
		},
	}
	cmd.Flags().StringVar(&channel, "channel", "dingtalk", "Filter by channel name")
	cmd.Flags().StringVar(&status, "status", "", "Filter by session status")
	cmd.Flags().StringVar(&prefix, "prefix", "", "Filter by correlation_key prefix")
	cmd.Flags().StringArrayVar(&metaFlags, "meta", nil, "Repeatable metadata filter in key=value form (AND-matched against top-level metadata_json)")
	cmd.Flags().BoolVar(&openOnly, "open-only", false, "Exclude terminal card sessions (finish, error, cancelled)")
	cmd.Flags().BoolVar(&latest, "latest", false, "Return at most the single most-recently-updated matching session")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum number of sessions to return")
	return cmd
}

func parseKeyValueFlags(raw []string, flagName string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		idx := strings.IndexByte(entry, '=')
		if idx <= 0 {
			return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("%s entry %q must be in key=value format", flagName, entry))
		}
		k, err := store.ValidateCardMetaKey(entry[:idx])
		if err != nil {
			return nil, err
		}
		out[k] = entry[idx+1:]
	}
	return out, nil
}

func (a *app) newChannelCardCloseCmd() *cobra.Command {
	var (
		channel, corrKey, cardID, status, title, body, metadataJSON string
		stateOnly, dryRun                                           bool
	)
	cmd := &cobra.Command{
		Use:   "close",
		Short: "Close a tracked card session (and optionally update the live card in place)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			chName := strings.ToLower(strings.TrimSpace(channel))
			ck := strings.TrimSpace(corrKey)
			cid := strings.TrimSpace(cardID)
			if ck == "" && cid == "" {
				return errcode.ErrParamMissing.WithMsg("specify --correlation-key or --card-id")
			}
			if strings.TrimSpace(metadataJSON) != "" && !json.Valid([]byte(metadataJSON)) {
				return errcode.ErrParamInvalid.WithMsg("--metadata-json must be valid JSON")
			}
			targetStatus := strings.ToLower(strings.TrimSpace(status))
			if targetStatus == "" {
				targetStatus = "finish"
			}
			csStore, ok := deps.store.(store.CardSessionStore)
			if !ok || store.IsNil(csStore) {
				return errcode.ErrInternal.WithMsg("store does not support card_sessions")
			}
			lookup := ck
			if lookup == "" {
				lookup = cid
			}
			var existing store.CardSession
			var found bool
			if ck != "" {
				existing, found, err = csStore.GetCardSessionByCorrelation(ctx, chName, ck)
			} else {
				existing, found, err = csStore.GetCardSessionByCardID(ctx, chName, cid)
			}
			if err != nil {
				return err
			}
			if !found {
				return errcode.ErrTaskNotFound.WithMsg("card session not found")
			}
			if cid == "" {
				cid = existing.CardID
			}
			if dryRun {
				return response.OK(ctx, map[string]any{
					"dry_run":    true,
					"channel":    chName,
					"card_id":    cid,
					"status":     targetStatus,
					"state_only": stateOnly,
					"session":    existing,
				})
			}
			if !stateOnly && cid != "" && strings.TrimSpace(body) != "" {
				cardCh, chErr := findCardLifecycleChannel(deps, chName)
				if chErr != nil {
					return chErr
				}
				cardStatus := targetStatus
				if cardStatus == "cancelled" || cardStatus == "aborted" {
					cardStatus = "error"
				}
				if updErr := cardCh.UpdateStatusCard(ctx, cid, sdk.StatusCardSpec{
					CardID:    cid,
					SurfaceID: existing.SurfaceID,
					Title:     nonEmptyCardStr(title, existing.Title),
					Body:      body,
					Status:    cardStatus,
				}); updErr != nil {
					return updErr
				}
			}
			updated, _, updErr := csStore.UpdateCardSessionStatus(ctx, chName, lookup, targetStatus, title, metadataJSON)
			if updErr != nil {
				return updErr
			}
			return response.OK(ctx, map[string]any{
				"dry_run": false,
				"channel": chName,
				"card_id": updated.CardID,
				"status":  updated.Status,
				"session": updated,
			})
		},
	}
	cmd.Flags().StringVar(&channel, "channel", "dingtalk", "Channel name")
	cmd.Flags().StringVar(&corrKey, "correlation-key", "", "Correlation key")
	cmd.Flags().StringVar(&cardID, "card-id", "", "Channel card_id (biz_id)")
	cmd.Flags().StringVar(&status, "status", "finish", "Terminal status: finish | error | cancelled")
	cmd.Flags().StringVar(&title, "title", "", "Optional updated title")
	cmd.Flags().StringVar(&body, "body", "", "Optional updated Markdown body when updating live card")
	cmd.Flags().StringVar(&metadataJSON, "metadata-json", "", "Optional updated JSON metadata")
	cmd.Flags().BoolVar(&stateOnly, "state-only", false, "Update card_sessions only without updating live card")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview close without mutating state")
	return cmd
}

func nonEmptyCardStr(val, fallback string) string {
	if trimmed := strings.TrimSpace(val); trimmed != "" {
		return trimmed
	}
	return fallback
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
