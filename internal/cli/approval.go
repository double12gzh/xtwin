package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	expectedFingerprintFlag = "expected-fingerprint"
	expectedFingerprintMeta = "expected_fingerprint"
	metaValueTrue           = "true"
)

func (a *app) newApprovalCmd() *cobra.Command {
	approvalCmd := &cobra.Command{
		Use:   "approval",
		Short: "Inspect, request, and decide channel-agnostic human-in-the-loop approvals",
	}

	var (
		listStatus string
		listLimit  int
	)
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List persisted approvals (optionally filtered by status)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			items, err := deps.store.ListApprovals(ctx, listStatus, listLimit)
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{
				"count": len(items),
				"items": items,
			})
		},
	}
	listCmd.Flags().StringVar(&listStatus, "status", "", "Filter by status: pending | approved | deferred | rejected | uncertain | resolved_by_owner")
	listCmd.Flags().IntVar(&listLimit, "limit", 50, "Maximum approvals to return")

	var (
		kind            string
		targetAgent     string
		subject         string
		taskID          string
		prompt          string
		channel         string
		threadID        string
		sourceKind      string
		sourceChatID    string
		sourceMessageID string
		fileToken       string
		fileType        string
		commentID       string
		sourceURL       string
		originalText    string
		draftReply      string
		question        string
		options         []string
	)
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a pending approval or draft-reply request (and optionally send an interactive card)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			effectiveDraft := draftReply
			if effectiveDraft == "" && kind == store.ApprovalKindDraftReply {
				effectiveDraft = prompt
			}
			eng := deps.newEngine()
			apr, err := eng.RequestApproval(ctx, kind, targetAgent, subject, kernel.ApprovalPayload{
				TaskID:          taskID,
				Prompt:          prompt,
				SourceKind:      sourceKind,
				SourceChatID:    sourceChatID,
				SourceMessageID: sourceMessageID,
				FileToken:       fileToken,
				FileType:        fileType,
				CommentID:       commentID,
				SourceURL:       sourceURL,
				OriginalText:    originalText,
				DraftReply:      effectiveDraft,
				Question:        question,
				Options:         options,
			}, channel, threadID)
			if err != nil {
				return err
			}
			cardSummary := prompt
			if kind == store.ApprovalKindDraftReply && effectiveDraft != "" {
				cardSummary = effectiveDraft
			}
			cardMeta := map[string]string{}
			if sourceKind != "" {
				cardMeta[sdk.MetaKeySourceKind] = sourceKind
			}
			if sourceURL != "" {
				cardMeta[sdk.MetaKeySourceURL] = sourceURL
			}
			if originalText != "" {
				cardMeta["original_text"] = originalText
			}
			if strings.TrimSpace(question) != "" {
				cardMeta["question"] = strings.TrimSpace(question)
			}
			if confirmURL := eng.MintActionConfirmURL(apr); confirmURL != "" {
				cardMeta[sdk.MetaKeyConfirmURL] = confirmURL
			}
			cardRef := ""
			if channel != "" {
				for _, ch := range deps.host.Channels() {
					if ch.Name() != channel {
						continue
					}
					if ic, ok := ch.(sdk.InteractiveChannel); ok {
						if ref, sendErr := ic.SendApprovalCard(ctx, threadID, sdk.ApprovalCard{
							ApprovalID: apr.ID,
							Kind:       apr.Kind,
							Subject:    apr.Subject,
							AgentName:  apr.TargetAgent,
							Summary:    cardSummary,
							Question:   question,
							Options:    options,
							Metadata:   cardMeta,
						}); sendErr == nil && ref != "" {
							cardRef = ref
							_ = deps.store.SetApprovalExternalRef(ctx, apr.ID, ref)
						}
					}
				}
			}
			return response.OK(ctx, map[string]any{
				"approval":     apr,
				"external_ref": cardRef,
			})
		},
	}
	createCmd.Flags().StringVar(&kind, "kind", store.ApprovalKindTaskDispatch, "Approval kind: task_dispatch | draft_reply | tool_approval | kb_promote")
	createCmd.Flags().StringVar(&targetAgent, "agent", "", "Target agent or coordinator (defaults to roles.coordinator)")
	createCmd.Flags().StringVar(&subject, "subject", "", "Human-readable approval subject")
	createCmd.Flags().StringVar(&taskID, "task-id", "", "Optional linked task ID")
	createCmd.Flags().StringVar(&prompt, "prompt", "", "Work prompt or draft body executed upon approval")
	createCmd.Flags().StringVar(&channel, "channel", "", "Optional interactive channel name to push an approval card (e.g. feishu, telegram)")
	createCmd.Flags().StringVar(&threadID, "thread", "", "Target chat_id or open_id when pushing an approval card")
	createCmd.Flags().StringVar(&sourceKind, "source-kind", "", "Draft reply origin: im_group | doc_comment | comment_mention")
	createCmd.Flags().StringVar(&sourceChatID, "source-chat-id", "", "Origin IM chat ID for draft replies")
	createCmd.Flags().StringVar(&sourceMessageID, "source-message-id", "", "Origin IM message ID to quote-reply")
	createCmd.Flags().StringVar(&fileToken, "file-token", "", "Origin Feishu Drive/Doc/Bitable file token")
	createCmd.Flags().StringVar(&fileType, "file-type", "", "Origin Feishu file type (docx | bitable | sheet)")
	createCmd.Flags().StringVar(&commentID, "comment-id", "", "Origin Feishu comment ID to reply to")
	createCmd.Flags().StringVar(&sourceURL, "source-url", "", "Clickable link to the origin document or thread")
	createCmd.Flags().StringVar(&originalText, "original-text", "", "Original question or mention excerpt")
	createCmd.Flags().StringVar(&draftReply, "draft-reply", "", "Proposed reply body for draft_reply cards")
	createCmd.Flags().StringVar(&question, "question", "", "Optional structured decision question")
	createCmd.Flags().StringSliceVar(&options, "options", nil, "Optional structured decision options")
	_ = createCmd.MarkFlagRequired("subject")

	makeDecisionCmd := func(verb, short string) *cobra.Command {
		var (
			actor      string
			expectedFP string
		)
		c := &cobra.Command{
			Use:   verb + " <APR-NNN>",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				ctx := cmd.Context()
				deps, err := a.loadRuntime(ctx)
				if err != nil {
					return err
				}
				defer deps.close()

				var meta map[string]string
				if fp := strings.TrimSpace(expectedFP); fp != "" {
					meta = map[string]string{expectedFingerprintMeta: fp}
				}
				if !cmd.Flags().Changed("actor") {
					if meta == nil {
						meta = make(map[string]string, 1)
					}
					meta[guard.MetaTrustedControlPlane] = metaValueTrue
					ctx = kernel.WithTrustedControlPlane(ctx)
				}
				eng := deps.newEngine()
				out, err := eng.HandleAction(ctx, sdk.ActionEvent{
					ApprovalID: args[0],
					Action:     verb,
					ActorID:    actor,
					Channel:    "cli",
					Metadata:   meta,
				})
				if err != nil {
					return err
				}
				return response.OK(ctx, map[string]any{"outcome": out})
			},
		}
		c.Flags().StringVar(&actor, "actor", "cli-operator", "Operator ID checked against owner_ids whitelist")
		c.Flags().StringVar(&expectedFP, expectedFingerprintFlag, "", "Optional expected target_fingerprint to guard against target drift")
		return c
	}

	var (
		decideAction     string
		decideActor      string
		decideExpectedFP string
		decideEditReply  string
		decideOption     string
	)
	decideCmd := &cobra.Command{
		Use:   "decide <APR-NNN>",
		Short: "Apply any approval or draft action (approve|defer|reject|send_draft_reply|convert_draft_to_task|ignore_draft)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			deps, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer deps.close()

			var meta map[string]string
			if fp := strings.TrimSpace(decideExpectedFP); fp != "" {
				meta = map[string]string{expectedFingerprintMeta: fp}
			}
			if !cmd.Flags().Changed("actor") {
				if meta == nil {
					meta = make(map[string]string, 1)
				}
				meta[guard.MetaTrustedControlPlane] = metaValueTrue
				ctx = kernel.WithTrustedControlPlane(ctx)
			}
			eng := deps.newEngine()
			out, err := eng.HandleAction(ctx, sdk.ActionEvent{
				ApprovalID:       args[0],
				Action:           decideAction,
				ActorID:          decideActor,
				Channel:          "cli",
				EditedDraftReply: decideEditReply,
				SelectedOption:   decideOption,
				Metadata:         meta,
			})
			if err != nil {
				return err
			}
			return response.OK(ctx, map[string]any{"outcome": out})
		},
	}
	decideCmd.Flags().StringVar(&decideAction, "action", "approve", "Action: approve | defer | reject | send_draft_reply | convert_draft_to_task | ignore_draft")
	decideCmd.Flags().StringVar(&decideActor, "actor", "cli-operator", "Operator ID checked against owner_ids whitelist")
	decideCmd.Flags().StringVar(&decideExpectedFP, expectedFingerprintFlag, "", "Optional expected target_fingerprint to guard against target drift")
	decideCmd.Flags().StringVar(&decideEditReply, "edit-reply", "", "Inline edited reply text (honored ONLY for draft_reply approvals)")
	decideCmd.Flags().StringVar(&decideOption, "selected-option", "", "Selected structured option value when approval defines options")

	approvalCmd.AddCommand(
		listCmd,
		createCmd,
		decideCmd,
		makeDecisionCmd("approve", "Approve a pending request and dispatch execution"),
		makeDecisionCmd("defer", "Defer a pending approval request"),
		makeDecisionCmd("reject", "Reject and close a pending approval request"),
	)
	return approvalCmd
}
