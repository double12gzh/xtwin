package kernel

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type inboundDedupClaim struct {
	id           string
	channel      string
	storeClaimed bool
	memClaimed   bool
	ttl          time.Duration
}

func (e *Engine) claimInboundDedup(ctx context.Context, ev sdk.Event, start time.Time) (inboundDedupClaim, *HandleResult, error) {
	evID := strings.TrimSpace(ev.ID)
	if evID == "" {
		return inboundDedupClaim{}, nil, nil
	}
	var (
		claim            = inboundDedupClaim{channel: ev.Channel}
		isDup            bool
		existingDecision string
	)
	if e.store != nil {
		if cfg := e.currentConfig(); cfg != nil {
			claim.ttl = cfg.Outbox.DedupTTLDuration()
		}
		dup, prevDec, dupErr := e.store.ClaimInboundDedup(ctx, ev.Channel, evID, store.InboundDedupInFlight, claim.ttl)
		if dupErr != nil {
			logger.Warn(ctx, "persistent inbound dedup failed; falling back to memory cache", zap.Error(dupErr))
			isDup = e.dedup.HasOrAdd(dedupFallbackKey(ev.Channel, evID))
			if !isDup {
				claim.id = evID
				claim.memClaimed = true
			}
		} else {
			isDup = dup
			existingDecision = prevDec
			if !isDup {
				claim.id = evID
				claim.storeClaimed = true
			}
		}
	} else {
		isDup = e.dedup.HasOrAdd(dedupFallbackKey(ev.Channel, evID))
		if !isDup {
			claim.id = evID
			claim.memClaimed = true
		}
	}
	if !isDup {
		return claim, nil, nil
	}
	if guard.IsDeferredReplayContext(ctx) && existingDecision == store.InboundDedupInFlight {
		return inboundDedupClaim{}, &HandleResult{
			RequestID:  ev.RequestID,
			Status:     metricStatusInFlight,
			DurationMS: time.Since(start).Milliseconds(),
		}, ErrEventInFlight
	}
	return inboundDedupClaim{}, &HandleResult{
		RequestID:  ev.RequestID,
		Status:     metricStatusDuplicate,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (e *Engine) finalizeInboundDedup(ctx context.Context, claim inboundDedupClaim, committed bool) {
	if claim.id == "" {
		return
	}
	if committed {
		if claim.storeClaimed && e.store != nil {
			promCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execrt.OutboxFinalizeTimeout)
			if promErr := e.store.PromoteInboundDedup(promCtx, claim.channel, claim.id, store.InboundDedupAccepted, claim.ttl); promErr != nil {
				logger.Warn(ctx, "failed promoting inbound dedup claim to accepted", zap.Error(promErr))
			}
			cancel()
		}
		return
	}
	if claim.storeClaimed && e.store != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), execrt.OutboxFinalizeTimeout)
		if delErr := e.store.DeleteInboundDedup(delCtx, claim.channel, claim.id); delErr != nil {
			logger.Warn(ctx, "failed releasing inbound dedup claim after error", zap.Error(delErr))
		}
		cancel()
	}
	if claim.memClaimed && e.dedup != nil {
		e.dedup.Delete(dedupFallbackKey(claim.channel, claim.id))
	}
}

// HasSeenEventFor returns true if (channel, id) has already been recorded in persistent inbound_dedup (or fallback cache).
func (e *Engine) HasSeenEventFor(ctx context.Context, channel, id string) bool {
	evID := strings.TrimSpace(id)
	if evID == "" {
		return false
	}
	if e.store != nil {
		chkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		seen, err := e.store.HasInboundDedup(chkCtx, channel, evID)
		if err == nil {
			return seen
		}
		logger.Warn(ctx, "persistent inbound dedup lookup failed; falling back to memory cache", zap.Error(err))
	}
	if strings.TrimSpace(channel) != "" {
		return e.dedup.Has(dedupFallbackKey(channel, evID))
	}
	return e.dedup.Has(evID) || e.dedup.Has(dedupFallbackKey("", evID))
}

// HasSeenEvent returns true if an event ID has already been recorded in persistent inbound_dedup (or fallback cache).
func (e *Engine) HasSeenEvent(id string) bool {
	return e.HasSeenEventFor(context.Background(), "", id)
}
