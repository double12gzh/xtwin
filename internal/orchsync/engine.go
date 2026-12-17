package orchsync

import (
	"context"
	"fmt"
	"strings"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	modeDryRun = "dry-run"
	modeApply  = "apply"
)

// ApplyOptions controls Apply behavior.
type ApplyOptions struct {
	// DryRun renders the plan and local preflight without reading or writing remote state.
	DryRun bool
	// SkipUnsupported applies supported fields and lists unsupported declared fields as skipped
	// instead of failing closed.
	SkipUnsupported bool
}

// Plan returns the rendered local plan annotated with declared fields the target cannot write.
func Plan(b *Bundle, caps sdk.SyncCapabilities) sdk.SyncPlan {
	plan := b.Plan
	plan.Unsupported = b.potentialUnsupported(caps)
	return plan
}

func buildSummary(plan sdk.SyncPlan) map[string]int {
	return map[string]int{
		bucketAgents:     len(plan.Agents),
		bucketProjects:   len(plan.Projects),
		bucketSquads:     len(plan.Squads),
		bucketSkills:     len(plan.Skills),
		bucketLabels:     len(plan.Labels),
		bucketAutopilots: len(plan.Autopilots),
	}
}

func (b *Bundle) driftReport(drifts []sdk.DriftItem, unsupported []sdk.SyncUnsupportedField) sdk.DriftReport {
	if drifts == nil {
		drifts = []sdk.DriftItem{}
	}
	return sdk.DriftReport{
		OK:             len(drifts) == 0,
		Workspace:      b.WorkspaceRoot,
		AgentCount:     len(b.Plan.Agents),
		ProjectCount:   len(b.Plan.Projects),
		SquadCount:     len(b.Plan.Squads),
		SkillCount:     len(b.Plan.Skills),
		AutopilotCount: len(b.Plan.Autopilots),
		DriftCount:     len(drifts),
		Drifts:         drifts,
		Unsupported:    unsupported,
	}
}

func (b *Bundle) snapshotRequest() sdk.SyncSnapshotRequest {
	names := make([]string, 0, len(b.skills))
	for _, sk := range b.skills {
		names = append(names, sk.rendered.Name)
	}
	return sdk.SyncSnapshotRequest{DeepSkills: names}
}

// VerifyDrift validates local SSOT invariants and, when live is set or snapshot is supplied,
// compares every declared field against remote state collected from target.
func VerifyDrift(ctx context.Context, b *Bundle, target sdk.SyncTarget, live bool, snapshot *sdk.RemoteSyncSnapshot) (sdk.DriftReport, error) {
	caps := target.SyncCapabilities()
	drifts := b.LocalDrifts()
	snap := snapshot
	if live && snap == nil {
		collected, err := target.CollectSyncSnapshot(ctx, b.snapshotRequest())
		if err != nil {
			return sdk.DriftReport{}, err
		}
		snap = &collected
	}
	if snap == nil {
		return b.driftReport(drifts, b.potentialUnsupported(caps)), nil
	}
	diff := computeDiff(b, *snap, caps)
	drifts = append(drifts, diff.drifts...)
	return b.driftReport(drifts, groupUnsupported(diff.blocking, caps)), nil
}

func unsupportedMessage(target string, fields []sdk.SyncUnsupportedField) string {
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.Field)
	}
	return fmt.Sprintf("declared fields not supported by sync target %s: %s (pass --skip-unsupported to apply the rest)", target, strings.Join(names, ", "))
}

func hasUnreadable(fields []sdk.SyncUnsupportedField) bool {
	for _, f := range fields {
		if !f.Readable {
			return true
		}
	}
	return false
}

// Apply runs local preflight fail-closed and, unless DryRun, reconciles declared fields to
// target. Declared fields the target cannot write fail the run closed unless they are readable
// and already equal remotely, or SkipUnsupported is set.
func Apply(ctx context.Context, b *Bundle, target sdk.SyncTarget, opts ApplyOptions) (sdk.SyncResult, error) {
	if target == nil {
		return sdk.SyncResult{}, errcode.ErrConfigInvalid.WithMsg("sync target is required")
	}
	caps := target.SyncCapabilities()
	mode := modeApply
	if opts.DryRun {
		mode = modeDryRun
	}
	res := sdk.SyncResult{
		Mode:         mode,
		TargetPlugin: b.TargetPlugin(),
		Summary:      buildSummary(b.Plan),
	}
	if local := b.LocalDrifts(); len(local) > 0 {
		rep := b.driftReport(local, nil)
		res.DriftReport = &rep
		res.Errors = []string{"SSOT preflight drift check failed"}
		return res, nil
	}

	potential := b.potentialUnsupported(caps)
	if opts.DryRun {
		plan := Plan(b, caps)
		res.Plan = &plan
		res.Unsupported = potential
		res.OK = true
		if hasUnreadable(potential) && !opts.SkipUnsupported {
			res.OK = false
			res.Errors = []string{unsupportedMessage(target.Name(), potential)}
		}
		return res, nil
	}

	snap, err := target.CollectSyncSnapshot(ctx, b.snapshotRequest())
	if err != nil {
		res.Errors = []string{logger.RedactSecrets(err.Error())}
		return res, nil
	}
	diff := computeDiff(b, snap, caps)
	if blocking := groupUnsupported(diff.blocking, caps); len(blocking) > 0 {
		if !opts.SkipUnsupported {
			res.Unsupported = blocking
			res.Errors = []string{unsupportedMessage(target.Name(), blocking)}
			return res, nil
		}
		res.Skipped = blocking
	}

	res.Changes = map[string]sdk.SyncBucketChanges{}
	for _, bucket := range []string{bucketSkills, bucketAgents, bucketProjects, bucketSquads, bucketLabels, bucketAutopilots} {
		res.Changes[bucket] = sdk.SyncBucketChanges{Created: []string{}, Updated: []string{}, Unchanged: nonNilSlice(diff.unchanged[bucket])}
	}
	var errs []string
	if len(diff.ops) > 0 {
		report, applyErr := target.ApplySyncOps(ctx, sdk.SyncApplyRequest{Ops: diff.ops, Bindings: diff.bindings, Snapshot: snap})
		if applyErr != nil {
			errs = append(errs, logger.RedactSecrets(applyErr.Error()))
		}
		res.Operations = report.Results
		for _, r := range report.Results {
			if r.Error != "" {
				errs = append(errs, fmt.Sprintf("%s %s %s: %s", r.Kind, r.Action, r.Target, logger.RedactSecrets(r.Error)))
				continue
			}
			bucket, ok := bucketByKind[r.Kind]
			if !ok {
				continue
			}
			ch := res.Changes[bucket]
			if r.Action == sdk.SyncActionCreate {
				ch.Created = append(ch.Created, r.Target)
			} else {
				ch.Updated = append(ch.Updated, r.Target)
			}
			res.Changes[bucket] = ch
		}
	}
	errs = append(errs, diff.archived...)
	res.Errors = errs
	res.OK = len(errs) == 0
	res.Applied = len(errs) == 0
	return res, nil
}
