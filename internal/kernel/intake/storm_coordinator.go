package intake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const defaultStormCoordinatorPollInterval = 25 * time.Millisecond

// StoreStormCoordinatorOptions tunes a store-backed distributed StormCoordinator.
type StoreStormCoordinatorOptions struct {
	PollInterval time.Duration
	NowFn        func() time.Time
	InstanceID   string
}

// StoreStormCoordinator coordinates storm-coalescing flights across multiple
// daemon replicas via a shared store.StormFlightStore (such as PostgreSQL).
type StoreStormCoordinator struct {
	store        store.StormFlightStore
	pollInterval time.Duration
	nowFn        func() time.Time
	instanceID   string
	seq          atomic.Uint64
}

// NewStoreStormCoordinator constructs a StoreStormCoordinator backed by st.
func NewStoreStormCoordinator(st store.StormFlightStore, opts ...StoreStormCoordinatorOptions) *StoreStormCoordinator {
	var cfg StoreStormCoordinatorOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = defaultStormCoordinatorPollInterval
	}
	nowFn := cfg.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	instID := cfg.InstanceID
	if instID == "" {
		instID = randomHexID(6)
	}
	return &StoreStormCoordinator{
		store:        st,
		pollInterval: poll,
		nowFn:        nowFn,
		instanceID:   instID,
	}
}

// ActiveFollowerCount returns the number of followers attached to active distributed flights.
func (c *StoreStormCoordinator) ActiveFollowerCount(ctx context.Context, now time.Time) int {
	if c == nil || store.IsNil(c.store) {
		return 0
	}
	if now.IsZero() {
		now = c.nowFn()
	}
	flights, err := c.store.ListActiveStormFlights(ctx, "", now)
	if err != nil {
		return 0
	}
	total := 0
	for _, fl := range flights {
		parts := decodeParticipantsJSON(fl.ParticipantsJSON)
		if len(parts) > 1 {
			total += len(parts) - 1
		}
	}
	return total
}

// MatchesActiveFlight reports whether any active distributed flight in bucketKey coalesces with sig.
func (c *StoreStormCoordinator) MatchesActiveFlight(ctx context.Context, bucketKey string, sig IncidentSignature, now time.Time, window time.Duration) bool {
	if c == nil || store.IsNil(c.store) {
		return false
	}
	if now.IsZero() {
		now = c.nowFn()
	}
	flights, err := c.store.ListActiveStormFlights(ctx, bucketKey, now)
	if err != nil {
		return false
	}
	for _, cand := range flights {
		if now.Sub(cand.StartedAt) > window {
			continue
		}
		var candSig IncidentSignature
		if unmErr := json.Unmarshal([]byte(cand.SignatureJSON), &candSig); unmErr != nil {
			continue
		}
		if ShouldCoalesceSignatures(candSig, sig) {
			return true
		}
	}
	return false
}

// AcquireOrCoalesce atomically joins a matching active flight or starts a new distributed leader flight.
// On transient store errors it fails open (nil, false, false) so inbound incidents are never dropped.
func (c *StoreStormCoordinator) AcquireOrCoalesce(ctx context.Context, bucketKey string, part StormParticipant, sig IncidentSignature, now time.Time, window time.Duration) (*StormFlight, bool, bool) {
	if c == nil || store.IsNil(c.store) {
		return nil, false, false
	}
	if now.IsZero() {
		now = c.nowFn()
	}
	partRaw, err := json.Marshal(part)
	if err != nil {
		return nil, false, false
	}
	sigRaw, err := json.Marshal(sig)
	if err != nil {
		return nil, false, false
	}
	partsRaw, err := json.Marshal([]StormParticipant{part})
	if err != nil {
		return nil, false, false
	}

	flightID := fmt.Sprintf("sf-%s-%d-%d", c.instanceID, now.UnixNano(), c.seq.Add(1))
	cand := store.StormFlightRecord{
		FlightID:         flightID,
		BucketKey:        bucketKey,
		LeaderJSON:       string(partRaw),
		SignatureJSON:    string(sigRaw),
		ParticipantsJSON: string(partsRaw),
		StartedAt:        now.UTC(),
		ExpiresAt:        now.UTC().Add(window),
	}

	rec, isLeader, coalesced, err := c.store.AcquireOrJoinStormFlight(
		ctx,
		bucketKey,
		now,
		cand,
		string(partRaw),
		func(existingSigJSON string) bool {
			var existingSig IncidentSignature
			if unmErr := json.Unmarshal([]byte(existingSigJSON), &existingSig); unmErr != nil {
				return false
			}
			return ShouldCoalesceSignatures(existingSig, sig)
		},
	)
	if err != nil {
		logger.Warn(ctx, "distributed storm coordinator acquire failed; falling back to local dispatch", zap.Error(err))
		return nil, false, false
	}

	if isLeader {
		return &StormFlight{
			flightID:     rec.FlightID,
			bucketKey:    bucketKey,
			leader:       part,
			sig:          sig,
			startedAt:    rec.StartedAt,
			done:         make(chan struct{}),
			participants: []StormParticipant{part},
		}, true, false
	}

	if coalesced {
		var leader StormParticipant
		_ = json.Unmarshal([]byte(rec.LeaderJSON), &leader)
		fl := &StormFlight{
			flightID:     rec.FlightID,
			bucketKey:    bucketKey,
			leader:       leader,
			sig:          sig,
			startedAt:    rec.StartedAt,
			participants: decodeParticipantsJSON(rec.ParticipantsJSON),
		}
		fl.waitFn = func(waitCtx context.Context) error {
			return c.waitRemoteFlight(waitCtx, fl, rec.FlightID)
		}
		fl.outcomeFn = func() (sdk.DispatchResult, string, string, error) {
			fl.mu.Lock()
			defer fl.mu.Unlock()
			return fl.result, fl.reply, fl.leader.ThreadID, fl.err
		}
		return fl, false, true
	}

	return nil, false, false
}

func (c *StoreStormCoordinator) waitRemoteFlight(ctx context.Context, fl *StormFlight, flightID string) error {
	for {
		rec, found, err := c.store.GetStormFlight(ctx, flightID)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
		case !found:
			return errcode.ErrExecutorFailed.WithMsg("distributed storm leader flight disappeared before completion")
		case rec.Completed:
			var disp sdk.DispatchResult
			if stringsTrim := rec.ResultJSON; stringsTrim != "" && stringsTrim != "{}" {
				_ = json.Unmarshal([]byte(stringsTrim), &disp)
			}
			var leader StormParticipant
			if rec.LeaderJSON != "" {
				_ = json.Unmarshal([]byte(rec.LeaderJSON), &leader)
			}
			var flightErr error
			if rec.ErrorText != "" {
				flightErr = errors.New(rec.ErrorText)
			}
			fl.mu.Lock()
			fl.result = disp
			fl.reply = rec.Reply
			if leader.ThreadID != "" || leader.ActorID != "" {
				fl.leader = leader
			}
			fl.participants = decodeParticipantsJSON(rec.ParticipantsJSON)
			fl.err = flightErr
			fl.completed = true
			fl.mu.Unlock()
			return nil
		case !rec.ExpiresAt.IsZero() && c.nowFn().After(rec.ExpiresAt):
			return errcode.ErrExecutorFailed.WithMsg("distributed storm leader flight expired before completion")
		}

		timer := time.NewTimer(c.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// CompleteFlight finalizes the distributed storm flight with all attached participants across replicas.
func (c *StoreStormCoordinator) CompleteFlight(ctx context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	if c == nil || flight == nil || store.IsNil(c.store) || flight.flightID == "" {
		return reply, nil
	}

	flight.mu.Lock()
	if flight.completed {
		outReply := flight.reply
		var followers []StormParticipant
		if len(flight.participants) > 1 {
			followers = append([]StormParticipant(nil), flight.participants[1:]...)
		}
		flight.mu.Unlock()
		return outReply, followers
	}
	leader := flight.leader
	flight.mu.Unlock()

	var (
		outDisp      sdk.DispatchResult
		consolidated string
		followers    []StormParticipant
		allParts     []StormParticipant
	)
	rec, compErr := c.store.CompleteStormFlight(ctx, flight.flightID, flight.bucketKey, func(participantsJSON string) (string, string, string, error) {
		allParts = decodeParticipantsJSON(participantsJSON)
		if len(allParts) > 1 {
			followers = append([]StormParticipant(nil), allParts[1:]...)
		}
		outDisp, consolidated = buildConsolidatedStormReply(leader, followers, disp, reply, err)
		rawDisp, mErr := json.Marshal(outDisp)
		if mErr != nil {
			rawDisp = []byte("{}")
		}
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		return string(rawDisp), consolidated, errText, nil
	})
	if compErr != nil {
		logger.Warn(ctx, "distributed storm coordinator complete failed", zap.Error(compErr))
		_, localReply := buildConsolidatedStormReply(leader, nil, disp, reply, err)
		return localReply, nil
	}
	if len(allParts) == 0 && rec.ParticipantsJSON != "" {
		allParts = decodeParticipantsJSON(rec.ParticipantsJSON)
		if len(allParts) > 1 {
			followers = append([]StormParticipant(nil), allParts[1:]...)
		}
	}
	if consolidated == "" && rec.Reply != "" {
		consolidated = rec.Reply
	}

	flight.mu.Lock()
	flight.completed = true
	flight.result = outDisp
	flight.reply = consolidated
	flight.err = err
	if len(allParts) > 0 {
		flight.participants = allParts
	}
	if flight.done != nil {
		close(flight.done)
	}
	flight.mu.Unlock()

	return consolidated, followers
}

func decodeParticipantsJSON(raw string) []StormParticipant {
	if raw == "" || raw == "null" {
		return nil
	}
	var out []StormParticipant
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func randomHexID(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UTC().UnixNano())
	}
	return hex.EncodeToString(b)
}
