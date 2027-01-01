package autoselect

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	A "github.com/sagernet/sing-box/adapter"

	"github.com/getlantern/lantern-box/internal/probe"
)

// probeNeed is ordered: a request never lowers a member's pending need.
type probeNeed uint8

const (
	probeNotNeeded probeNeed = iota
	// probeIfStale skips a member whose latest outcome, success or failure, is
	// within dataplane.FreshnessWindow for its current URL and, unless it is a last
	// resort, the current generation.
	probeIfStale
	probeForced
)

type probeOutcome struct {
	sequence   uint64
	success    bool
	delayMs    uint32
	started    time.Time
	completed  time.Time
	generation uint64
	url        string
	lastResort bool
}

type probeAttempt struct {
	sequence     uint64
	tag          string
	outbound     A.Outbound
	membershipID uint64
	generation   uint64
	url          string
	started      time.Time
	deadline     time.Time
	lastResort   bool
	// finalized is set once the attempt records an outcome or is canceled; it
	// records nothing afterwards.
	finalized bool
	// stuck is set when the watchdog fires before the operation returns.
	stuck bool
	// holdsSlot reports whether the attempt still holds a concurrency slot.
	holdsSlot bool
	cancel    context.CancelFunc
	watchdog  *time.Timer
}

type probeWaitMember struct {
	membershipID uint64
	// fresh is the outcome a filtered waiter accepted at creation instead of
	// waiting for a new one.
	fresh *probeOutcome
}

// probeWaiter tracks the ordinary members present when a periodic cycle, ladder,
// or URLTest began. It finishes once each remaining, unstuck member has a
// current outcome sequenced after it, when its deadline passes, or, unless it
// is a URLTest waiter, when the generation or pause epoch changes.
type probeWaiter struct {
	source    string
	evaluated bool
	// counted is set when evaluation counted reachability rather than
	// skipping it because the group closed, paused or changed network.
	counted bool
	// successes is non-nil only for a URLTest waiter, which collects
	// successes and waits across network and pause changes.
	successes  map[string]*probeOutcome
	sequence   uint64
	generation uint64
	pauseEpoch uint64
	members    map[string]probeWaitMember
	// deadline is the ladder budget, set once a slot is available; other
	// waiters have none.
	deadline time.Time
	timer    *time.Timer
}

// The selector lock guards scheduling. Cancellation keeps a slot until return
// or watchdog expiry, and the outbound remains busy until return.
type probeScheduler struct {
	// scratchDispatch is dispatchProbesLocked's, which never runs inside
	// itself.
	scratchDispatch []string
	// Guarded by access: forceQueue orders the forced probes
	// forceProbesLocked requested, for dispatch.
	forceQueue []string

	inFlightProbes map[A.Outbound]*probeAttempt
	probeSlotsUsed int
	probeSequence  uint64

	probeChanged   chan struct{}
	periodicWaiter *probeWaiter
	urlWaiters     map[*probeWaiter]struct{}
	ladderWaiter   *probeWaiter
	periodicTimer  *time.Timer
	idleTimer      *time.Timer
	lastLadderAt   atomic.Int64
	// lastNetworkAdvanceAt is guarded by access.
	lastNetworkAdvanceAt time.Time
	// Guarded by access. probing is set while the background loop runs.
	lastActive time.Time
	probing    bool
	// Unix-nano of the most recent non-empty data-plane Read or Write.
	lastDataAt    atomic.Int64
	outageRecheck *time.Timer
}

func (s *probeScheduler) init() {
	s.inFlightProbes = make(map[A.Outbound]*probeAttempt)
	s.probeChanged = make(chan struct{})
	s.urlWaiters = make(map[*probeWaiter]struct{})
}

func (s *probeScheduler) notifyProbesLocked() {
	if s.probeChanged != nil {
		close(s.probeChanged)
	}
	s.probeChanged = make(chan struct{})
}

// cancelProbeLocked ends attempt without recording an outcome. It keeps its
// slot until the operation returns or the watchdog fires.
func (s *probeScheduler) cancelProbeLocked(attempt *probeAttempt) {
	attempt.finalized = true
	attempt.cancel()
}

func (s *probeScheduler) cancelProbesLocked(ordinaryOnly bool) {
	for _, attempt := range s.inFlightProbes {
		if attempt.finalized || (ordinaryOnly && attempt.lastResort) {
			continue
		}
		s.cancelProbeLocked(attempt)
	}
	s.notifyProbesLocked()
}

func (s *probeScheduler) stuckProbeLocked(out A.Outbound) bool {
	attempt := s.inFlightProbes[out]
	return attempt != nil && attempt.stuck
}

func (s *probeScheduler) closeProbesLocked() {
	s.cancelProbesLocked(false)
	for _, attempt := range s.inFlightProbes {
		attempt.watchdog.Stop()
	}
	if s.periodicTimer != nil {
		s.periodicTimer.Stop()
	}
	if s.outageRecheck != nil {
		s.outageRecheck.Stop()
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	if s.ladderWaiter != nil && s.ladderWaiter.timer != nil {
		s.ladderWaiter.timer.Stop()
	}
	s.notifyProbesLocked()
}

// noteDataActivity records data-plane traffic, which keeps background probing
// running but does not restart it.
func (s *probeScheduler) noteDataActivity(now time.Time) {
	// The idle check needs only coarse precision, so skip most writes to a
	// field every connection's Read and Write would otherwise contend on.
	if n := now.UnixNano(); n-s.lastDataAt.Load() >= int64(dataActivityInterval) {
		s.lastDataAt.Store(n)
	}
}

// dispatchOrderLocked returns the members in the order their pending probes
// take free slots: forced ones in forceQueue, then the other forced ones,
// then the rest, each in member order. The result aliases s.scratchDispatch
// or tags and must not be modified.
func (s *probeScheduler) dispatchOrderLocked(tags []string, members map[string]*memberState) []string {
	s.forceQueue = slices.DeleteFunc(s.forceQueue, func(tag string) bool {
		state := members[tag]
		if state == nil || state.need != probeForced {
			return true
		}
		state.inForceQueue = true
		return false
	})
	order := append(s.scratchDispatch[:0], s.forceQueue...)
	for _, tag := range tags {
		if state := members[tag]; state != nil && state.need == probeForced && !state.inForceQueue {
			order = append(order, tag)
		}
	}
	for _, tag := range s.forceQueue {
		members[tag].inForceQueue = false
	}
	if len(order) == 0 {
		return tags
	}
	for _, tag := range tags {
		if state := members[tag]; state == nil || state.need != probeForced {
			order = append(order, tag)
		}
	}
	s.scratchDispatch = order
	return order
}

// queueForcedLocked adds tags' forced probes to forceQueue. One new to the
// queue goes ahead of the first tag after it in tags that is queued, or else
// last; then the queued tags in tags take the places they hold in tags'
// order, leaving the others where they are. It takes time quadratic in the
// members.
func (s *probeScheduler) queueForcedLocked(tags []string, members map[string]*memberState) {
	// Nothing changes when the queue already holds them in this order, as
	// for dials repeating a waiting release's request.
	if s.forceQueueHoldsLocked(tags, members) {
		return
	}
	var named []string
	for _, tag := range tags {
		if state := members[tag]; state != nil && state.need == probeForced && !slices.Contains(named, tag) {
			named = append(named, tag)
		}
	}
	queued := func(tag string) bool { return slices.Contains(s.forceQueue, tag) }
	// newBefore returns the tags new to the queue that go just ahead of
	// named[j], or of the queue's end when j is len(named).
	newBefore := func(j int) []string {
		k := j
		for k > 0 && !queued(named[k-1]) {
			k--
		}
		return named[k:j]
	}
	merged := make([]string, 0, len(s.forceQueue)+len(named))
	for _, tag := range s.forceQueue {
		if j := slices.Index(named, tag); j >= 0 {
			merged = append(merged, newBefore(j)...)
		}
		merged = append(merged, tag)
	}
	merged = append(merged, newBefore(len(named))...)
	next := 0
	for i, tag := range merged {
		if slices.Contains(named, tag) {
			merged[i] = named[next]
			next++
		}
	}
	s.forceQueue = merged
}

// forceQueueHoldsLocked reports whether forceQueue holds tags' forced
// probes in tags' order.
func (s *probeScheduler) forceQueueHoldsLocked(tags []string, members map[string]*memberState) bool {
	q := 0
	for _, tag := range tags {
		if state := members[tag]; state == nil || state.need != probeForced {
			continue
		}
		for q < len(s.forceQueue) && s.forceQueue[q] != tag {
			q++
		}
		if q == len(s.forceQueue) {
			return false
		}
		q++
	}
	return true
}

func (s *probeScheduler) releaseProbeSlotLocked(attempt *probeAttempt) {
	if attempt.holdsSlot {
		attempt.holdsSlot = false
		s.probeSlotsUsed--
	}
}

func (s *probeScheduler) nextSequenceLocked() uint64 {
	s.probeSequence++
	return s.probeSequence
}

func (s *probeScheduler) canStartLocked(out A.Outbound, needsSlot bool, limit int) bool {
	return s.inFlightProbes[out] == nil && (!needsSlot || s.probeSlotsUsed < limit)
}

func (s *probeScheduler) returnedLocked(attempt *probeAttempt) {
	attempt.watchdog.Stop()
	delete(s.inFlightProbes, attempt.outbound)
	s.notifyProbesLocked()
}

func (s *probeScheduler) startProbeLocked(parent context.Context, attempt *probeAttempt, beh protocolBehavior, timeout func(*probeAttempt), complete func(*probeAttempt, error, uint32)) {
	out := attempt.outbound
	ctx, cancel := context.WithCancel(parent)
	attempt.sequence = s.nextSequenceLocked()
	attempt.started = time.Now()
	attempt.deadline = time.Now().Add(probeBound(beh))
	attempt.cancel = cancel
	s.inFlightProbes[out] = attempt
	if attempt.holdsSlot {
		s.probeSlotsUsed++
	}
	attempt.watchdog = time.AfterFunc(time.Until(attempt.deadline), func() { timeout(attempt) })
	go func() {
		delay, err := probe.Run(ctx, out, attempt.url, beh.probeTimeout)
		complete(attempt, err, uint32(max(1, delay/time.Millisecond)))
	}()
}

func (s *probeScheduler) requestLocked(tags []string, members map[string]*memberState, need probeNeed, ordinaryOnly bool, behavior func(A.Outbound) protocolBehavior) {
	for _, tag := range tags {
		state := members[tag]
		if state == nil {
			continue
		}
		beh := behavior(state.outbound)
		if beh.excludeFromPool || (ordinaryOnly && beh.lastResort) {
			continue
		}
		if need == probeForced && state.need < probeForced {
			s.forceQueue = slices.DeleteFunc(s.forceQueue, func(t string) bool { return t == tag })
		}
		if need > state.need {
			state.need = need
		}
	}
}
