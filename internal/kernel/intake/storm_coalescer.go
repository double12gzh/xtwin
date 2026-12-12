package intake

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/double12gzh/xtwin/internal/kernel/guard"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	// MetricStatusCoalesced is the dispatch/audit status recorded for coalesced storm followers.
	MetricStatusCoalesced = "coalesced"
	minSharedStormTokens  = 2
	minStormJaccard       = 0.5
)

// StormParticipant identifies an actor/message attached to an active StormFlight.
type StormParticipant struct {
	ActorID   string `json:"actor_id"`
	ActorName string `json:"actor_name,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// StormFlight tracks an active in-flight leader incident execution and its coalesced followers.
type StormFlight struct {
	bucketKey string
	leader    StormParticipant
	sig       IncidentSignature
	startedAt time.Time
	done      chan struct{}

	mu           sync.Mutex
	completed    bool
	participants []StormParticipant
	result       sdk.DispatchResult
	reply        string
	err          error

	flightID  string
	waitFn    func(context.Context) error
	outcomeFn func() (sdk.DispatchResult, string, string, error)
}

// Wait blocks until the leader flight completes or ctx is canceled.
func (f *StormFlight) Wait(ctx context.Context) error {
	if f == nil {
		return nil
	}
	if f.waitFn != nil {
		return f.waitFn(ctx)
	}
	select {
	case <-f.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Outcome returns the completed leader dispatch result, consolidated reply, leader threadID, and error.
func (f *StormFlight) Outcome() (sdk.DispatchResult, string, string, error) {
	if f == nil {
		return sdk.DispatchResult{}, "", "", nil
	}
	if f.outcomeFn != nil {
		return f.outcomeFn()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result, f.reply, f.leader.ThreadID, f.err
}

// StormCoordinator abstracts active storm flight tracking and follower coalescing
// between zero-overhead single-node in-memory state and distributed multi-replica backends.
type StormCoordinator interface {
	ActiveFollowerCount(ctx context.Context, now time.Time) int
	MatchesActiveFlight(ctx context.Context, bucketKey string, sig IncidentSignature, now time.Time, window time.Duration) bool
	AcquireOrCoalesce(ctx context.Context, bucketKey string, part StormParticipant, sig IncidentSignature, now time.Time, window time.Duration) (flight *StormFlight, isLeader, coalesced bool)
	CompleteFlight(ctx context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant)
}

type inMemoryStormCoordinator struct {
	mu      sync.Mutex
	flights map[string][]*StormFlight
}

func newInMemoryStormCoordinator() *inMemoryStormCoordinator {
	return &inMemoryStormCoordinator{
		flights: make(map[string][]*StormFlight),
	}
}

func (m *inMemoryStormCoordinator) ActiveFollowerCount(_ context.Context, _ time.Time) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	total := 0
	for _, list := range m.flights {
		for _, fl := range list {
			fl.mu.Lock()
			if !fl.completed && len(fl.participants) > 1 {
				total += len(fl.participants) - 1
			}
			fl.mu.Unlock()
		}
	}
	return total
}

func (m *inMemoryStormCoordinator) MatchesActiveFlight(_ context.Context, bucketKey string, sig IncidentSignature, now time.Time, window time.Duration) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cand := range m.flights[bucketKey] {
		cand.mu.Lock()
		matched := !cand.completed && now.Sub(cand.startedAt) <= window && ShouldCoalesceSignatures(cand.sig, sig)
		cand.mu.Unlock()
		if matched {
			return true
		}
	}
	return false
}

func (m *inMemoryStormCoordinator) AcquireOrCoalesce(_ context.Context, bucketKey string, part StormParticipant, sig IncidentSignature, now time.Time, window time.Duration) (flight *StormFlight, isLeader, coalesced bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	active := m.flights[bucketKey]
	kept := active[:0]
	for _, cand := range active {
		cand.mu.Lock()
		alive := !cand.completed && now.Sub(cand.startedAt) <= window
		if alive {
			kept = append(kept, cand)
			if ShouldCoalesceSignatures(cand.sig, sig) {
				cand.participants = append(cand.participants, part)
				cand.mu.Unlock()
				m.flights[bucketKey] = kept
				return cand, false, true
			}
		}
		cand.mu.Unlock()
	}

	leaderFlight := &StormFlight{
		bucketKey:    bucketKey,
		leader:       part,
		sig:          sig,
		startedAt:    now,
		done:         make(chan struct{}),
		participants: []StormParticipant{part},
	}
	m.flights[bucketKey] = append(kept, leaderFlight)
	return leaderFlight, true, false
}

func (m *inMemoryStormCoordinator) CompleteFlight(_ context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	if m == nil || flight == nil {
		return reply, nil
	}
	m.mu.Lock()
	flight.mu.Lock()
	if flight.completed {
		outReply := flight.reply
		var followers []StormParticipant
		if len(flight.participants) > 1 {
			followers = append([]StormParticipant(nil), flight.participants[1:]...)
		}
		flight.mu.Unlock()
		m.mu.Unlock()
		return outReply, followers
	}

	var followers []StormParticipant
	if len(flight.participants) > 1 {
		followers = append([]StormParticipant(nil), flight.participants[1:]...)
	}

	disp, consolidated := buildConsolidatedStormReply(flight.leader, followers, disp, reply, err)

	flight.completed = true
	flight.result = disp
	flight.reply = consolidated
	flight.err = err
	close(flight.done)

	list := m.flights[flight.bucketKey]
	rem := list[:0]
	for _, item := range list {
		if item != flight {
			rem = append(rem, item)
		}
	}
	if len(rem) == 0 {
		delete(m.flights, flight.bucketKey)
	} else {
		m.flights[flight.bucketKey] = rem
	}

	flight.mu.Unlock()
	m.mu.Unlock()
	return consolidated, followers
}

func buildConsolidatedStormReply(leader StormParticipant, followers []StormParticipant, disp sdk.DispatchResult, reply string, err error) (sdk.DispatchResult, string) {
	consolidated := reply
	if err == nil && len(followers) > 0 {
		mentions := formatSameThreadFollowerMentions(leader, followers)
		if len(mentions) > 0 {
			consolidated = strings.TrimSpace(reply) + "\n\n(Coalesced identical incident reports: " + strings.Join(mentions, ", ") + ")"
		}
		if disp.Metadata == nil {
			disp.Metadata = make(map[string]string, 2)
		}
		disp.Metadata["storm_coalesced_count"] = strconv.Itoa(len(followers))
		disp.Output = consolidated
	}
	return disp, consolidated
}

// StormCoalescer deduplicates concurrent identical group alert bursts onto a single active leader execution.
type StormCoalescer struct {
	window time.Duration
	nowFn  func() time.Time

	coordMu sync.RWMutex
	coord   StormCoordinator
}

// NewStormCoalescer creates a StormCoalescer with the given time window (disabled when window <= 0).
func NewStormCoalescer(window time.Duration) *StormCoalescer {
	return NewStormCoalescerWithCoordinator(window, nil)
}

// NewStormCoalescerWithCoordinator creates a StormCoalescer backed by coord (defaulting to
// the zero-overhead in-memory coordinator when coord is nil).
func NewStormCoalescerWithCoordinator(window time.Duration, coord StormCoordinator) *StormCoalescer {
	if coord == nil {
		coord = newInMemoryStormCoordinator()
	}
	return &StormCoalescer{
		window: window,
		nowFn:  func() time.Time { return time.Now().UTC() },
		coord:  coord,
	}
}

// SetCoordinator replaces the active StormCoordinator backend at runtime.
func (c *StormCoalescer) SetCoordinator(coord StormCoordinator) {
	if c == nil {
		return
	}
	if coord == nil {
		coord = newInMemoryStormCoordinator()
	}
	c.coordMu.Lock()
	c.coord = coord
	c.coordMu.Unlock()
}

// Coordinator returns the active StormCoordinator backend.
func (c *StormCoalescer) Coordinator() StormCoordinator {
	if c == nil {
		return nil
	}
	c.coordMu.RLock()
	coord := c.coord
	c.coordMu.RUnlock()
	if coord == nil {
		return newInMemoryStormCoordinator()
	}
	return coord
}

// Enabled reports whether storm coalescing is active.
func (c *StormCoalescer) Enabled() bool {
	return c != nil && c.window > 0
}

// EvaluateFollowupGate exposes the three-state deterministic followup gate on StormCoalescer.
func (c *StormCoalescer) EvaluateFollowupGate(ev sdk.Event, candidate FollowupCandidateTask) FollowupGateDecision {
	return EvaluateFollowupGate(ev, candidate)
}

// ActiveFollowerCount returns the number of followers currently attached across in-flight leaders.
func (c *StormCoalescer) ActiveFollowerCount() int {
	if c == nil {
		return 0
	}
	now := time.Now().UTC()
	if c.nowFn != nil {
		now = c.nowFn()
	}
	return c.Coordinator().ActiveFollowerCount(context.Background(), now)
}

// MatchesActiveFlight reports whether ev would coalesce onto a currently active leader flight without mutating state.
func (c *StormCoalescer) MatchesActiveFlight(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) bool {
	return c.MatchesActiveFlightWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, nil)
}

// MatchesActiveFlightContext reports whether ev would coalesce onto an active leader flight, propagating ctx.
func (c *StormCoalescer) MatchesActiveFlightContext(ctx context.Context, ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) bool {
	return c.MatchesActiveFlightWithHintsContext(ctx, ev, agentName, symptomText, rawMeta, nil)
}

// MatchesActiveFlightWithHints reports whether ev matches an active leader flight using optional route keyword hints.
func (c *StormCoalescer) MatchesActiveFlightWithHints(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) bool {
	return c.MatchesActiveFlightWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, hints)
}

// MatchesActiveFlightWithHintsContext reports whether ev matches an active leader flight, propagating ctx.
func (c *StormCoalescer) MatchesActiveFlightWithHintsContext(ctx context.Context, ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) bool {
	if !c.Enabled() {
		return false
	}
	sig := ExtractIncidentSignatureWithHints(symptomText, rawMeta, hints)
	if !sig.HasErrorSignal || len(sig.Tokens) < minSharedStormTokens {
		return false
	}
	now := c.nowFn()
	bucketKey := strings.ToLower(strings.TrimSpace(ev.Channel)) + "\x00" + strings.ToLower(strings.TrimSpace(agentName))
	return c.Coordinator().MatchesActiveFlight(ctx, bucketKey, sig, now, c.window)
}

// AcquireOrCoalesce checks if ev matches an active in-flight incident on (channel, agentName).
// Returns (flight, true, false) when ev becomes an active leader, (flight, false, true) when coalesced
// into an existing leader, or (nil, false, false) when ev is not an eligible incident signal.
func (c *StormCoalescer) AcquireOrCoalesce(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string) (flight *StormFlight, isLeader, coalesced bool) {
	return c.AcquireOrCoalesceWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, nil)
}

// AcquireOrCoalesceWithHints behaves like AcquireOrCoalesce and incorporates optional route keyword hints
// when extracting the incident signature.
func (c *StormCoalescer) AcquireOrCoalesceWithHints(ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) (flight *StormFlight, isLeader, coalesced bool) {
	return c.AcquireOrCoalesceWithHintsContext(context.Background(), ev, agentName, symptomText, rawMeta, hints)
}

// AcquireOrCoalesceWithHintsContext behaves like AcquireOrCoalesceWithHints while propagating ctx.
func (c *StormCoalescer) AcquireOrCoalesceWithHintsContext(ctx context.Context, ev sdk.Event, agentName, symptomText string, rawMeta map[string]string, hints []string) (flight *StormFlight, isLeader, coalesced bool) {
	if !c.Enabled() {
		return nil, false, false
	}
	sig := ExtractIncidentSignatureWithHints(symptomText, rawMeta, hints)
	if !sig.HasErrorSignal || len(sig.Tokens) < minSharedStormTokens {
		return nil, false, false
	}

	now := c.nowFn()
	bucketKey := strings.ToLower(strings.TrimSpace(ev.Channel)) + "\x00" + strings.ToLower(strings.TrimSpace(agentName))
	part := StormParticipant{
		ActorID:   strings.TrimSpace(ev.ActorID),
		ActorName: strings.TrimSpace(ev.ActorName),
		ThreadID:  strings.TrimSpace(ev.ThreadID),
		MessageID: strings.TrimSpace(rawMeta[sdk.MetaKeyMessageID]),
		RequestID: strings.TrimSpace(ev.RequestID),
	}

	return c.Coordinator().AcquireOrCoalesce(ctx, bucketKey, part, sig, now, c.window)
}

// CompleteFlight finalizes leaderFlight, removes it from active buckets, formats same-thread participant
// mentions onto reply, and wakes all waiting follower goroutines.
func (c *StormCoalescer) CompleteFlight(flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	return c.CompleteFlightContext(context.Background(), flight, disp, reply, err)
}

// CompleteFlightContext finalizes leaderFlight while propagating ctx to the coordinator backend.
func (c *StormCoalescer) CompleteFlightContext(ctx context.Context, flight *StormFlight, disp sdk.DispatchResult, reply string, err error) (string, []StormParticipant) {
	if c == nil || flight == nil {
		return reply, nil
	}
	return c.Coordinator().CompleteFlight(ctx, flight, disp, reply, err)
}

func formatSameThreadFollowerMentions(leader StormParticipant, followers []StormParticipant) []string {
	seen := make(map[string]struct{}, len(followers))
	out := make([]string, 0, len(followers))
	for _, f := range followers {
		if f.ThreadID != leader.ThreadID {
			continue
		}
		handle := participantMentionHandle(f)
		if handle == "" {
			continue
		}
		low := strings.ToLower(handle)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, handle)
	}
	return out
}

// FormatCrossThreadFollowerReply prefixes baseOutput with the follower's @mention handle when available.
func FormatCrossThreadFollowerReply(baseOutput string, ev sdk.Event) string {
	handle := participantMentionHandle(StormParticipant{
		ActorID:   ev.ActorID,
		ActorName: ev.ActorName,
	})
	body := strings.TrimSpace(baseOutput)
	if handle == "" {
		return body
	}
	return handle + " " + body
}

func participantMentionHandle(p StormParticipant) string {
	label := guard.NonEmpty(p.ActorName, p.ActorID)
	if label == "" {
		return ""
	}
	if strings.HasPrefix(label, "@") {
		return label
	}
	return "@" + label
}
