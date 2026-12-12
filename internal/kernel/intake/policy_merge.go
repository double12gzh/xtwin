package intake

import (
	"context"
	"strings"

	"github.com/double12gzh/xtwin/pkg/sdk"
)

// SetDispatchPolicies attaches optional pluggable DispatchPolicy extensions evaluated during routing.
func (r *Router) SetDispatchPolicies(policies ...sdk.DispatchPolicy) {
	if r == nil {
		return
	}
	clean := make([]sdk.DispatchPolicy, 0, len(policies))
	for _, p := range policies {
		if p != nil {
			clean = append(clean, p)
		}
	}
	r.policyMu.Lock()
	r.dispatchPolicies = clean
	r.policyMu.Unlock()
}

// DispatchPolicies returns a snapshot of the Router's active DispatchPolicy extensions.
func (r *Router) DispatchPolicies() []sdk.DispatchPolicy {
	if r == nil {
		return nil
	}
	r.policyMu.RLock()
	defer r.policyMu.RUnlock()
	if len(r.dispatchPolicies) == 0 {
		return nil
	}
	out := make([]sdk.DispatchPolicy, len(r.dispatchPolicies))
	copy(out, r.dispatchPolicies)
	return out
}

// EvaluateDispatchPolicies evaluates all mounted DispatchPolicy extensions for req and merges
// their verdicts deterministically (stopping immediately on a Block decision).
func (r *Router) EvaluateDispatchPolicies(ctx context.Context, req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, bool) {
	return mergeDispatchPolicyDecisions(r.DispatchPolicies(), func(pol sdk.DispatchPolicy) (sdk.DispatchPolicyDecision, error) {
		return pol.EvaluatePolicy(ctx, req)
	})
}

// EvaluateSyncDispatchPolicies evaluates mounted SyncDispatchPolicy extensions synchronously
// for context-free routing and admission checks.
func (r *Router) EvaluateSyncDispatchPolicies(req sdk.DispatchPolicyRequest) (sdk.DispatchPolicyDecision, bool) {
	return mergeDispatchPolicyDecisions(r.DispatchPolicies(), func(pol sdk.DispatchPolicy) (sdk.DispatchPolicyDecision, error) {
		sp, ok := pol.(sdk.SyncDispatchPolicy)
		if !ok {
			return sdk.DispatchPolicyDecision{}, nil
		}
		return sp.EvaluatePolicySync(req)
	})
}

func mergeDispatchPolicyDecisions(
	policies []sdk.DispatchPolicy,
	eval func(sdk.DispatchPolicy) (sdk.DispatchPolicyDecision, error),
) (sdk.DispatchPolicyDecision, bool) {
	if len(policies) == 0 {
		return sdk.DispatchPolicyDecision{}, false
	}
	var merged sdk.DispatchPolicyDecision
	var anyHandled bool
	for _, pol := range policies {
		dec, err := eval(pol)
		if err != nil {
			continue
		}
		if dec.Handled {
			anyHandled = true
			merged.Handled = true
		}
		if dec.EffectiveIntent != "" {
			merged.EffectiveIntent = dec.EffectiveIntent
		}
		if dec.RouteAction != "" {
			merged.RouteAction = dec.RouteAction
		}
		if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
			merged.StopBoundary = dec.StopBoundary
		}
		if dec.ReadOnly != nil {
			v := *dec.ReadOnly
			merged.ReadOnly = &v
		}
		if dec.PolicyDowngraded != nil {
			v := *dec.PolicyDowngraded
			merged.PolicyDowngraded = &v
		}
		if dec.PolicyReason != "" {
			merged.PolicyReason = dec.PolicyReason
		}
		if dec.AuditAction != "" {
			merged.AuditAction = dec.AuditAction
			merged.AuditStatus = dec.AuditStatus
			merged.AuditReason = dec.AuditReason
		}
		if dec.MutatedText != "" {
			merged.MutatedText = dec.MutatedText
		}
		if len(dec.MetaSet) > 0 {
			if merged.MetaSet == nil {
				merged.MetaSet = make(map[string]string, len(dec.MetaSet))
			}
			for k, v := range dec.MetaSet {
				merged.MetaSet[k] = v
			}
		}
		if len(dec.MetaDelete) > 0 {
			merged.MetaDelete = append(merged.MetaDelete, dec.MetaDelete...)
		}
		if len(dec.DecisionOptions) > 0 {
			merged.DecisionOptions = append([]string(nil), dec.DecisionOptions...)
		}
		if len(dec.DraftOptions) > 0 {
			merged.DraftOptions = append([]string(nil), dec.DraftOptions...)
		}
		if dec.Block {
			merged.Block = true
			merged.BlockCode = dec.BlockCode
			merged.BlockReason = dec.BlockReason
			return merged, true
		}
	}
	return merged, anyHandled
}

// ApplyDispatchPolicies evaluates mounted DispatchPolicy extensions for route/meta at stage
// and applies any returned route/metadata mutations.
func (r *Router) ApplyDispatchPolicies(
	ctx context.Context,
	ev sdk.Event,
	route *RouteResult,
	meta map[string]string,
	stage sdk.DispatchPolicyStage,
	utterance string,
	requestedIntent string,
) (sdk.DispatchPolicyDecision, bool) {
	if r == nil {
		return sdk.DispatchPolicyDecision{}, false
	}
	dec, handled := r.EvaluateDispatchPolicies(ctx, buildDispatchPolicyRequest(ev, route, meta, stage, utterance, requestedIntent))
	if !handled {
		return dec, false
	}
	applyDispatchPolicyDecision(route, meta, dec)
	return dec, true
}

// ApplySyncDispatchPolicies evaluates mounted SyncDispatchPolicy extensions synchronously
// without requiring a Context and applies any returned route/metadata mutations.
func (r *Router) ApplySyncDispatchPolicies(
	ev sdk.Event,
	route *RouteResult,
	meta map[string]string,
	stage sdk.DispatchPolicyStage,
	utterance string,
	requestedIntent string,
) (sdk.DispatchPolicyDecision, bool) {
	if r == nil {
		return sdk.DispatchPolicyDecision{}, false
	}
	dec, handled := r.EvaluateSyncDispatchPolicies(buildDispatchPolicyRequest(ev, route, meta, stage, utterance, requestedIntent))
	if !handled {
		return dec, false
	}
	applyDispatchPolicyDecision(route, meta, dec)
	return dec, true
}

func buildDispatchPolicyRequest(
	ev sdk.Event,
	route *RouteResult,
	meta map[string]string,
	stage sdk.DispatchPolicyStage,
	utterance string,
	requestedIntent string,
) sdk.DispatchPolicyRequest {
	agentName := ""
	routeIntent := ""
	routeAction := ""
	wasDowngraded := false
	if route != nil {
		agentName = route.AgentName
		routeIntent = route.Intent
		routeAction = route.Action
		wasDowngraded = route.PolicyDowngraded
	}
	return sdk.DispatchPolicyRequest{
		Stage:            stage,
		Event:            ev,
		Text:             utterance,
		AgentName:        agentName,
		RouteIntent:      routeIntent,
		RouteAction:      routeAction,
		RequestedIntent:  requestedIntent,
		PolicyDowngraded: wasDowngraded,
		Metadata:         meta,
	}
}

func applyDispatchPolicyDecision(route *RouteResult, meta map[string]string, dec sdk.DispatchPolicyDecision) {
	if route != nil {
		if dec.EffectiveIntent != "" {
			route.Intent = dec.EffectiveIntent
		}
		if dec.StopBoundary != "" || (dec.PolicyDowngraded != nil && *dec.PolicyDowngraded) {
			route.StopBoundary = dec.StopBoundary
		}
		if dec.ReadOnly != nil {
			route.ReadOnly = *dec.ReadOnly
		}
		if dec.PolicyDowngraded != nil {
			route.PolicyDowngraded = *dec.PolicyDowngraded
		}
		if dec.PolicyReason != "" {
			route.PolicyReason = dec.PolicyReason
		}
		if dec.RouteAction != "" && strings.TrimSpace(route.Action) == "" {
			route.Action = dec.RouteAction
		}
	}
	if meta != nil {
		for k, v := range dec.MetaSet {
			meta[k] = v
		}
		for _, k := range dec.MetaDelete {
			delete(meta, k)
		}
	}
}
