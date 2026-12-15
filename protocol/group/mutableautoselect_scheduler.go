package group

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

	"github.com/getlantern/lantern-box/internal/probe"
)

// Probe scheduling, all under s.access:
//
//   - Callers raise a member's need; dispatchProbesLocked starts at most one
//     attempt per outbound object. Ordinary attempts share probeConcurrency
//     slots; last-resort and failure-confirmation attempts take none. A slot
//     is held until the operation returns or the watchdog fires, even after
//     cancellation, so canceled dials still count against the cap.
//   - An attempt ends by completing, by its watchdog firing at probeBound, or by
//     cancellation (pause, network change for ordinary members, removal, close).
//   - Completion and the watchdog record an outcome only while the attempt is
//     still valid: same membershipID, object, and URL, the same generation for
//     ordinary members, and not paused. A recorded outcome clears the need
//     unless a confirmation requested after the attempt started is pending.
//     Cancellation records nothing and keeps the need.
//   - The object stays busy until the operation returns. Past the watchdog it
//     is stuck and ranks hard-demoted; its return dispatches only a need that
//     is still pending.
//   - probeSequence orders dispatches and outcomes: waiters accept only
//     outcomes, and confirmations only attempts, sequenced after them.

// probeNeed is ordered: a request never lowers a member's pending need.
type probeNeed uint8

const (
	probeNotNeeded probeNeed = iota
	// probeIfStale skips a member whose latest outcome, success or failure, is
	// within probeFreshnessWindow for its current URL and, unless it is a last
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

func (s *MutableAutoSelect) initProbeState() {
	s.members = make(map[string]*memberState)
	s.inFlightProbes = make(map[A.Outbound]*probeAttempt)
	s.probeChanged = make(chan struct{})
	s.urlWaiters = make(map[*probeWaiter]struct{})
}

func (s *MutableAutoSelect) notifyProbesLocked() {
	if s.probeChanged != nil {
		close(s.probeChanged)
	}
	s.probeChanged = make(chan struct{})
}

func (s *MutableAutoSelect) requestProbesLocked(tags []string, need probeNeed, ordinaryOnly bool) {
	if tags == nil {
		tags = s.tags
	}
	for _, tag := range tags {
		state := s.members[tag]
		if state == nil {
			continue
		}
		beh := s.behaviorOf(state.outbound)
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

// dispatchOrderLocked returns the members in the order their pending probes
// take free slots: forced ones in forceQueue, then the other forced ones,
// then the rest, each in member order. The result aliases s.scratchDispatch
// or s.tags and must not be modified.
func (s *MutableAutoSelect) dispatchOrderLocked() []string {
	s.forceQueue = slices.DeleteFunc(s.forceQueue, func(tag string) bool {
		state := s.members[tag]
		if state == nil || state.need != probeForced {
			return true
		}
		state.inForceQueue = true
		return false
	})
	order := append(s.scratchDispatch[:0], s.forceQueue...)
	for _, tag := range s.tags {
		if state := s.members[tag]; state != nil && state.need == probeForced && !state.inForceQueue {
			order = append(order, tag)
		}
	}
	for _, tag := range s.forceQueue {
		s.members[tag].inForceQueue = false
	}
	if len(order) == 0 {
		return s.tags
	}
	for _, tag := range s.tags {
		if state := s.members[tag]; state == nil || state.need != probeForced {
			order = append(order, tag)
		}
	}
	s.scratchDispatch = order
	return order
}

func (s *MutableAutoSelect) hasFreshProbeOutcomeLocked(tag string, now time.Time) bool {
	o := s.currentOutcomeLocked(tag)
	return o != nil && now.Sub(o.completed) < probeFreshnessWindow
}

// scopeCurrentLocked reports whether a probe of tag against url in generation
// still applies: the member's URL is unchanged and, for an ordinary member,
// so is the network generation. Last-resort results span networks.
func (s *MutableAutoSelect) scopeCurrentLocked(tag, url string, generation uint64, lastResort bool) bool {
	return url == s.probeURLForLocked(tag) && (lastResort || s.matchesGenerationLocked(generation))
}

func (s *MutableAutoSelect) outcomeCurrentLocked(tag string, outcome *probeOutcome) bool {
	return s.scopeCurrentLocked(tag, outcome.url, outcome.generation, outcome.lastResort)
}

// currentOutcomeLocked returns tag's latest probe outcome if it is current
// (outcomeCurrentLocked), or else nil.
func (s *MutableAutoSelect) currentOutcomeLocked(tag string) *probeOutcome {
	if state := s.members[tag]; state != nil && state.outcome != nil && s.outcomeCurrentLocked(tag, state.outcome) {
		return state.outcome
	}
	return nil
}

// latestProbeFailedLocked reports whether tag's latest current probe failed,
// even when an outage suspicion forgave the failure so it doesn't demote tag.
func (s *MutableAutoSelect) latestProbeFailedLocked(tag string) bool {
	return s.latestProbeFailedOfLocked(tag, s.members[tag])
}

// latestProbeFailedOfLocked is latestProbeFailedLocked for tag's probe state
// state.
func (s *MutableAutoSelect) latestProbeFailedOfLocked(tag string, state *memberState) bool {
	return state != nil && state.outcome != nil && !state.outcome.success && s.outcomeCurrentLocked(tag, state.outcome)
}

// passedSinceLocked reports whether tag's latest probe passed and completed
// no earlier than since; a zero since sets no bound.
func (s *MutableAutoSelect) passedSinceLocked(tag string, since time.Time) bool {
	if since.IsZero() {
		return true
	}
	o := s.currentOutcomeLocked(tag)
	return o != nil && o.success && !o.completed.Before(since)
}

// passedHereSinceLocked is passedSinceLocked for a probe on the current
// network only: a last-resort probe from an earlier one still ranks its
// member, but says nothing of whether the network now is up.
func (s *MutableAutoSelect) passedHereSinceLocked(tag string, since time.Time) bool {
	o := s.currentOutcomeLocked(tag)
	return o != nil && o.success && !o.completed.Before(since) && s.matchesGenerationLocked(o.generation)
}

// passedStartedSinceLocked reports whether tag's latest probe passed and
// started no earlier than since, so it tested the network as it was from
// since on.
func (s *MutableAutoSelect) passedStartedSinceLocked(tag string, since time.Time) bool {
	o := s.currentOutcomeLocked(tag)
	return o != nil && o.success && !o.started.Before(since)
}

// probedBeforeLocked reports whether tag's latest probe started before t,
// or it has none; a zero t is before every probe.
func (s *MutableAutoSelect) probedBeforeLocked(tag string, t time.Time) bool {
	if t.IsZero() {
		return false
	}
	state := s.members[tag]
	return state == nil || state.outcome == nil || state.outcome.started.Before(t)
}

func (s *MutableAutoSelect) sameMembershipLocked(tag string, membershipID uint64) bool {
	state := s.members[tag]
	return state != nil && state.membershipID == membershipID
}

func (s *MutableAutoSelect) probeLimit() int { return s.cfg.probeConcurrency }

func (s *MutableAutoSelect) dispatchProbesLocked() {
	if s.isClosed() || s.paused() {
		return
	}
	s.startLadderBudgetLocked()
	now := time.Now()
	for _, tag := range s.dispatchOrderLocked() {
		state := s.members[tag]
		if state == nil || state.need == probeNotNeeded {
			continue
		}
		beh := s.behaviorOf(state.outbound)
		if beh.excludeFromPool {
			state.need = probeNotNeeded
			continue
		}
		if state.need == probeIfStale && s.hasFreshProbeOutcomeLocked(tag, now) {
			state.need = probeNotNeeded
			continue
		}
		// A confirmation decides whether to move traffic off a failing
		// selection, so it doesn't wait behind background probes for a slot.
		needsSlot := !beh.lastResort && !state.confirmationPending
		if s.inFlightProbes[state.outbound] != nil || (needsSlot && s.probeSlotsUsed >= s.probeLimit()) {
			continue
		}
		s.startProbeLocked(tag, state, beh, needsSlot)
	}
}

func (s *MutableAutoSelect) startProbeLocked(tag string, state *memberState, beh protocolBehavior, holdsSlot bool) {
	out := state.outbound
	ctx, cancel := context.WithCancel(s.ctx)
	s.probeSequence++
	attempt := &probeAttempt{
		sequence:     s.probeSequence,
		tag:          tag,
		outbound:     out,
		membershipID: state.membershipID,
		generation:   s.networkGeneration.Load(),
		url:          s.probeURLForLocked(tag),
		started:      time.Now(),
		deadline:     time.Now().Add(probeBound(beh)),
		lastResort:   beh.lastResort,
		holdsSlot:    holdsSlot,
		cancel:       cancel,
	}
	s.inFlightProbes[out] = attempt
	if holdsSlot {
		s.probeSlotsUsed++
	}
	attempt.watchdog = time.AfterFunc(time.Until(attempt.deadline), func() {
		s.access.Lock()
		defer s.access.Unlock()
		if s.inFlightProbes[out] != attempt {
			return
		}
		s.timeoutProbeLocked(attempt)
		s.dispatchProbesLocked()
	})
	go func() {
		delay, err := probe.Run(ctx, out, attempt.url, beh.probeTimeout)
		s.completeProbe(attempt, err, uint32(max(1, delay/time.Millisecond)))
	}()
}

func (s *MutableAutoSelect) validProbeLocked(attempt *probeAttempt) bool {
	if s.isClosed() || s.paused() {
		return false
	}
	state := s.members[attempt.tag]
	return state != nil && state.outbound == attempt.outbound && state.membershipID == attempt.membershipID &&
		s.scopeCurrentLocked(attempt.tag, attempt.url, attempt.generation, attempt.lastResort)
}

func (s *MutableAutoSelect) releaseProbeSlotLocked(attempt *probeAttempt) {
	if attempt.holdsSlot {
		attempt.holdsSlot = false
		s.probeSlotsUsed--
	}
	s.startLadderBudgetLocked()
}

var errProbeWatchdog = errors.New("probe watchdog expired")

func (s *MutableAutoSelect) timeoutProbeLocked(attempt *probeAttempt) {
	s.expireLadderLocked()
	if attempt.stuck {
		return
	}
	attempt.stuck = true
	s.logger.Warn("probe watchdog expired: ", attempt.tag)
	s.finishProbeLocked(attempt, errProbeWatchdog, 0)
	s.notifyProbesLocked()
}

func (s *MutableAutoSelect) completeProbe(attempt *probeAttempt, err error, delayMs uint32) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.inFlightProbes[attempt.outbound] != attempt {
		return
	}
	if !time.Now().Before(attempt.deadline) {
		s.timeoutProbeLocked(attempt)
	}
	s.finishProbeLocked(attempt, err, delayMs)
	attempt.watchdog.Stop()
	delete(s.inFlightProbes, attempt.outbound)
	s.notifyProbesLocked()
	s.dispatchProbesLocked()
}

func (s *MutableAutoSelect) acceptProbeLocked(attempt *probeAttempt, err error, delayMs uint32) {
	s.expireLadderLocked()
	if !s.validProbeLocked(attempt) {
		return
	}
	state := s.members[attempt.tag]
	success := err == nil
	if success {
		s.logger.Debug("probe: tag=" + attempt.tag + " ok=true delay=" + delayText(delayMs))
	} else {
		s.logger.Debug("probe: tag=" + attempt.tag + " ok=false after=" + time.Since(attempt.started).Round(time.Millisecond).String() + " err=" + err.Error())
	}
	outcome := s.recordProbeOutcomeLocked(attempt.tag, &probeOutcome{
		success:    success,
		delayMs:    delayMs,
		started:    attempt.started,
		generation: attempt.generation,
		url:        attempt.url,
		lastResort: attempt.lastResort,
	})
	// A last-resort pass begun on an earlier network says nothing of this one.
	if success && s.outageSuspectedLocked() && s.matchesGenerationLocked(attempt.generation) {
		s.endOutageLocked()
		s.probeSelectionAfterOutageLocked(attempt.tag, outcome.completed)
	}
	if success && !attempt.lastResort {
		for waiter := range s.urlWaiters {
			member, ok := waiter.members[attempt.tag]
			if ok && member.membershipID == attempt.membershipID && outcome.sequence > waiter.sequence {
				waiter.successes[attempt.tag] = outcome
			}
		}
	}
	confirmation := state.confirmationPending && attempt.sequence > state.confirmSequence
	if !state.confirmationPending || confirmation {
		state.need = probeNotNeeded
	}
	if confirmation {
		replacement := state.replacement
		state.confirmationPending = false
		state.replacement = ""
		state.confirmedAt = outcome.completed
		first := state.firstConfirmFailedAt
		switch {
		case success:
			state.firstConfirmFailedAt = time.Time{}
		// The gap runs to the second confirmation's start, so a probe timeout
		// longer than the window still lets it conclude.
		case first.IsZero() || attempt.started.Sub(first) > confirmStrikeWindow:
			// One failed probe can be chance on a working member: confirm
			// again, and meanwhile probe where the selection would move.
			state.firstConfirmFailedAt = outcome.completed
			s.rearmConfirmationLocked(attempt.tag, replacement)
			s.probeTCPReplacementsLocked(attempt.tag, outcome.completed)
		default:
			state.firstConfirmFailedAt = time.Time{}
			// A fast-failover replacement that has answered user traffic since
			// the first strike, while no other replacement failed, needs no
			// recheck; otherwise the switch goes through the pending path,
			// which rechecks a mixed picture.
			replacementFailed := s.replacementFailedSinceLocked(attempt.tag, first)
			named := replacement != "" && s.eligibleReplacementLocked(time.Now(), replacement) &&
				s.answeredSinceOnLocked(replacement, N.NetworkTCP, first) && !replacementFailed
			if !named || !s.trySwitchAfterConfirmedFailureLocked(attempt.tag, replacement, first) {
				s.pendConfirmedSwitchLocked(attempt.tag, first, outcome.completed, "")
			}
		}
	}
	// After the need above is settled, so a probe it requests stands.
	s.settleAfterOutageLocked(attempt.tag, outcome)
	// A probe that leaves the probes unable to decide may make a trial due.
	if sticky := s.selected(N.NetworkUDP); sticky != "" {
		s.closeForTrialLocked(sticky, "", time.Now())
	}
	// A pass since the switch was decided ends the run of failures it rests
	// on.
	if p := &s.pendingConfirmedFailure; success && p.tag == attempt.tag && !attempt.started.Before(p.at) {
		p.tag = ""
	}
	s.retryWaitingReleasesLocked()
}

// recordProbeOutcomeLocked sequences outcome, makes it tag's latest, and
// records it in tag's history. tag must have probe state.
func (s *MutableAutoSelect) recordProbeOutcomeLocked(tag string, outcome *probeOutcome) *probeOutcome {
	s.probeSequence++
	outcome.sequence = s.probeSequence
	outcome.completed = time.Now()
	s.members[tag].outcome = outcome
	forgiven := !outcome.success && s.startedInOutageLocked(outcome.started)
	// A last-resort probe started on an earlier network doesn't measure this
	// one.
	earlier := !s.matchesGenerationLocked(outcome.generation)
	s.mutateHistoryLocked(tag, func(h *localHistory, now time.Time) bool {
		switch {
		case forgiven:
			h.recordForgivenProbeFailure(now)
		case outcome.success && earlier:
			h.recordEarlierNetworkSuccess(outcome.delayMs, now)
		case outcome.success:
			h.recordProbeSuccess(outcome.delayMs, now)
		default:
			h.recordProbeFailure(now)
		}
		return true
	})
	if !outcome.success && !outcome.lastResort {
		if p := &s.pendingConfirmedFailure; p.tag != "" && p.tag != tag {
			p.replacementFailed = true
		}
	}
	return outcome
}

// finishProbeLocked records attempt's outcome unless it already ended, then
// cancels it and frees its slot. Call it once the operation returns or the
// watchdog fires; the attempt stays in inFlightProbes until the operation
// returns.
func (s *MutableAutoSelect) finishProbeLocked(attempt *probeAttempt, err error, delayMs uint32) {
	if !attempt.finalized {
		attempt.finalized = true
		s.acceptProbeLocked(attempt, err, delayMs)
	}
	attempt.cancel()
	s.releaseProbeSlotLocked(attempt)
}

// cancelProbeLocked ends attempt without recording an outcome. It keeps its
// slot until the operation returns or the watchdog fires.
func (s *MutableAutoSelect) cancelProbeLocked(attempt *probeAttempt) {
	attempt.finalized = true
	attempt.cancel()
}

func (s *MutableAutoSelect) cancelProbesLocked(ordinaryOnly bool) {
	for _, attempt := range s.inFlightProbes {
		if attempt.finalized || (ordinaryOnly && attempt.lastResort) {
			continue
		}
		s.cancelProbeLocked(attempt)
	}
	s.notifyProbesLocked()
}

func (s *MutableAutoSelect) stuckProbeLocked(out A.Outbound) bool {
	attempt := s.inFlightProbes[out]
	return attempt != nil && attempt.stuck
}

func (s *MutableAutoSelect) newProbeWaiterLocked(filtered bool) *probeWaiter {
	now := time.Now()
	waiter := &probeWaiter{
		sequence:   s.probeSequence,
		generation: s.networkGeneration.Load(),
		pauseEpoch: s.pauseEpoch,
		members:    make(map[string]probeWaitMember),
	}
	for _, tag := range s.tags {
		state := s.members[tag]
		if state == nil {
			continue
		}
		beh := s.behaviorOf(state.outbound)
		if beh.excludeFromPool || beh.lastResort {
			continue
		}
		member := probeWaitMember{membershipID: state.membershipID}
		if filtered && s.hasFreshProbeOutcomeLocked(tag, now) {
			member.fresh = state.outcome
		}
		waiter.members[tag] = member
	}
	return waiter
}

func (s *MutableAutoSelect) waiterFinishedLocked(waiter *probeWaiter) bool {
	for tag, member := range waiter.members {
		state := s.members[tag]
		if state == nil || state.membershipID != member.membershipID || s.stuckProbeLocked(state.outbound) {
			continue
		}
		outcome := state.outcome
		if outcome == nil || !s.outcomeCurrentLocked(tag, outcome) || (outcome != member.fresh && outcome.sequence <= waiter.sequence) {
			return false
		}
	}
	return true
}

func (s *MutableAutoSelect) waiterDoneLocked(waiter *probeWaiter) bool {
	switch {
	case s.isClosed():
		return true
	case waiter.successes == nil && s.waiterScopeChangedLocked(waiter):
		return true
	case waiter.pastDeadline(time.Now()):
		return true
	default:
		return s.waiterFinishedLocked(waiter)
	}
}

func (s *MutableAutoSelect) waiterScopeChangedLocked(waiter *probeWaiter) bool {
	return !s.matchesGenerationLocked(waiter.generation) || waiter.pauseEpoch != s.pauseEpoch
}

func (w *probeWaiter) pastDeadline(now time.Time) bool {
	return !w.deadline.IsZero() && !now.Before(w.deadline)
}

func (w *probeWaiter) successWithinBudget(outcome *probeOutcome) bool {
	return outcome.success && (w.deadline.IsZero() || !outcome.completed.After(w.deadline))
}

func (s *MutableAutoSelect) waitForProbes(ctx context.Context, waiter *probeWaiter) {
	for {
		s.access.Lock()
		finished := s.waiterDoneLocked(waiter)
		changed := s.probeChanged
		s.access.Unlock()
		if finished {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.ctx.Done():
			return
		case <-changed:
		}
	}
}

func (s *MutableAutoSelect) evaluateProbesLocked(waiter *probeWaiter) {
	if waiter.evaluated {
		return
	}
	waiter.evaluated = true
	if s.isClosed() || s.paused() || s.waiterScopeChangedLocked(waiter) {
		return
	}
	waiter.counted = true
	reachable := 0
	// The waiter's members decide when to stop waiting, but any current
	// member counts, so one added or re-added meanwhile isn't overlooked.
	for _, tag := range s.tags {
		state := s.members[tag]
		if state == nil || state.outcome == nil || s.behaviorOf(state.outbound).lastResort || s.stuckProbeLocked(state.outbound) {
			continue
		}
		outcome := state.outcome
		member, inSnapshot := waiter.members[tag]
		acceptedFresh := inSnapshot && member.membershipID == state.membershipID && outcome == member.fresh
		if (acceptedFresh || outcome.sequence > waiter.sequence) && s.outcomeCurrentLocked(tag, outcome) && waiter.successWithinBudget(outcome) {
			reachable++
		}
	}
	// A hard-demoted or stuck last resort ranks demoteHard, and its probe
	// success doesn't make it reachable.
	for _, c := range s.rankLocked(time.Now()) {
		if c.demote != demoteLastResort {
			continue
		}
		state := s.members[c.tag]
		if state == nil || state.outcome == nil {
			continue
		}
		outcome := state.outcome
		current := s.outcomeCurrentLocked(c.tag, outcome) && time.Since(outcome.completed) <= lastResortSuccessFreshness
		if current && waiter.successWithinBudget(outcome) {
			reachable++
		}
	}
	if waiter.source == "ladder" {
		s.logger.Info("ladder complete: reachable=" + strconv.Itoa(reachable))
	} else {
		s.logger.Debug(waiter.source + " complete: reachable=" + strconv.Itoa(reachable))
	}
	if reachable == 0 {
		s.logger.Warn(waiter.source, " exhausted: no candidate succeeded")
		s.emitExhaustionLocked()
	}
}

func (s *MutableAutoSelect) startLadderBudgetLocked() {
	waiter := s.ladderWaiter
	if waiter == nil || !waiter.deadline.IsZero() || s.probeSlotsUsed >= s.probeLimit() {
		return
	}
	waiter.deadline = time.Now().Add(s.cfg.ladderTotalBudget)
	waiter.timer = time.AfterFunc(time.Until(waiter.deadline), func() {
		s.access.Lock()
		defer s.access.Unlock()
		s.evaluateProbesLocked(waiter)
		s.notifyProbesLocked()
	})
}

func (s *MutableAutoSelect) runLadder(target string, generation uint64) {
	s.access.Lock()
	if s.isClosed() || s.paused() || s.ladderWaiter != nil || !s.matchesGenerationLocked(generation) {
		s.access.Unlock()
		return
	}
	if last := s.lastLadderAt.Load(); last != 0 && time.Since(time.Unix(0, last)) < s.cfg.ladderCooldown {
		s.access.Unlock()
		return
	}
	waiter := s.newProbeWaiterLocked(false)
	waiter.source = "ladder"
	s.logger.Info("ladder started: ", target)
	s.ladderWaiter = waiter
	s.requestProbesLocked(nil, probeForced, false)
	s.dispatchProbesLocked()
	s.access.Unlock()
	s.waitForProbes(s.ctx, waiter)
	s.access.Lock()
	defer s.access.Unlock()
	if waiter.timer != nil {
		waiter.timer.Stop()
	}
	s.evaluateProbesLocked(waiter)
	// A ladder that skipped evaluation, or whose network has since changed,
	// mustn't hold off the next one.
	if waiter.counted && !s.waiterScopeChangedLocked(waiter) {
		s.lastLadderAt.Store(time.Now().UnixNano())
	}
	s.ladderWaiter = nil
}

func (s *MutableAutoSelect) runProbeCycle() {
	s.access.Lock()
	if s.isClosed() || s.paused() || s.periodicWaiter != nil {
		s.access.Unlock()
		return
	}
	waiter := s.newProbeWaiterLocked(true)
	waiter.source = "cycle"
	s.periodicWaiter = waiter
	s.requestProbesLocked(nil, probeIfStale, false)
	s.dispatchProbesLocked()
	s.access.Unlock()
	s.waitForProbes(s.ctx, waiter)
	s.access.Lock()
	defer s.access.Unlock()
	s.evaluateProbesLocked(waiter)
	s.periodicWaiter = nil
}

// CheckOutbounds requests probes without waiting for results, skipping fresh outcomes.
func (s *MutableAutoSelect) CheckOutbounds() {
	s.access.Lock()
	defer s.access.Unlock()
	s.requestProbesLocked(nil, probeIfStale, false)
	s.dispatchProbesLocked()
}

// URLTest returns ordinary-member successes, including partial results when its context ends.
func (s *MutableAutoSelect) URLTest(ctx context.Context) (map[string]uint16, error) {
	s.access.Lock()
	for _, tag := range s.tags {
		if s.members[tag] != nil || s.outboundMgr == nil {
			continue
		}
		if out, ok := s.outboundMgr.Outbound(tag); ok {
			s.addMemberLocked(tag, out)
		}
	}
	waiter := s.newProbeWaiterLocked(false)
	waiter.successes = make(map[string]*probeOutcome)
	s.urlWaiters[waiter] = struct{}{}
	s.requestProbesLocked(nil, probeForced, false)
	s.dispatchProbesLocked()
	s.access.Unlock()
	s.waitForProbes(ctx, waiter)
	s.access.Lock()
	defer s.access.Unlock()
	delete(s.urlWaiters, waiter)
	results := make(map[string]uint16)
	for tag, outcome := range waiter.successes {
		if s.sameMembershipLocked(tag, waiter.members[tag].membershipID) && s.outcomeCurrentLocked(tag, outcome) {
			results[tag] = uint16(min(65535, outcome.delayMs))
		}
	}
	return results, nil
}

// requestEarlyConfirmation confirms origin's member, the TCP selection, when
// its traffic is slow to be answered: unless a confirmation of it is running
// or concluded within earlyConfirmCooldown.
func (s *MutableAutoSelect) requestEarlyConfirmation(origin connOrigin) {
	s.access.Lock()
	defer s.access.Unlock()
	if !s.confirmableLocked(origin) {
		return
	}
	tag := origin.out.Tag()
	state := s.members[tag]
	if state.confirmationPending ||
		(!state.firstConfirmFailedAt.IsZero() && time.Since(state.firstConfirmFailedAt) <= confirmStrikeWindow) ||
		(!state.confirmedAt.IsZero() && time.Since(state.confirmedAt) < earlyConfirmCooldown) {
		return
	}
	s.requestFailureConfirmationLocked(tag, "", origin.generation)
}

// rearmConfirmationLocked confirms tag again after a failed confirmation,
// while tag is still the TCP selection.
func (s *MutableAutoSelect) rearmConfirmationLocked(tag, replacement string) {
	state := s.members[tag]
	if s.selected(N.NetworkTCP) != tag || s.outageSuspectedLocked() {
		// No second confirmation will conclude to clear the strike.
		state.firstConfirmFailedAt = time.Time{}
		return
	}
	s.requestProbesLocked([]string{tag}, probeForced, false)
	state.confirmationPending = true
	s.probeSequence++
	state.confirmSequence = s.probeSequence
	state.replacement = replacement
	s.dispatchProbesLocked()
}

// maxReplacementProbes bounds the members probed as replacements at a time.
const maxReplacementProbes = 3

// probeTCPReplacementsLocked probes the highest-ranked members TCP selection
// would move to from tag that have no probe outcome since since, and reports
// whether there were any.
func (s *MutableAutoSelect) probeTCPReplacementsLocked(tag string, since time.Time) bool {
	return s.probeReplacementsLocked(s.replacementPoolLocked(time.Now(), N.NetworkTCP, tag), since)
}

func (s *MutableAutoSelect) probeReplacementsLocked(pool []rankedCandidate, since time.Time) bool {
	var tags []string
	for _, c := range pool {
		if len(tags) == maxReplacementProbes {
			break
		}
		if state := s.members[c.tag]; state != nil && state.outcome != nil && !state.outcome.completed.Before(since) {
			continue
		}
		tags = append(tags, c.tag)
	}
	s.forceProbesLocked(tags...)
	return len(tags) > 0
}

// forceProbesLocked probes tags now, if there are any, taking free slots in
// their order.
func (s *MutableAutoSelect) forceProbesLocked(tags ...string) {
	// requestProbesLocked reads nil as every member.
	if len(tags) == 0 {
		return
	}
	s.requestProbesLocked(tags, probeForced, false)
	s.queueForcedLocked(tags)
	s.dispatchProbesLocked()
}

// forceQueueHoldsLocked reports whether forceQueue holds tags' forced
// probes in tags' order.
func (s *MutableAutoSelect) forceQueueHoldsLocked(tags []string) bool {
	q := 0
	for _, tag := range tags {
		if state := s.members[tag]; state == nil || state.need != probeForced {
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

// queueForcedLocked adds tags' forced probes to forceQueue. One new to the
// queue goes ahead of the first tag after it in tags that is queued, or else
// last; then the queued tags in tags take the places they hold in tags'
// order, leaving the others where they are. It takes time quadratic in the
// members.
func (s *MutableAutoSelect) queueForcedLocked(tags []string) {
	// Nothing changes when the queue already holds them in this order, as
	// for dials repeating a waiting release's request.
	if s.forceQueueHoldsLocked(tags) {
		return
	}
	var named []string
	for _, tag := range tags {
		if state := s.members[tag]; state != nil && state.need == probeForced && !slices.Contains(named, tag) {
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

// confirmDestinationFailure confirms origin's member, the TCP selection,
// after it failed to reach a destination, unless it passed a probe within
// probeFreshnessWindow, so a run of such failures on a member that passes
// costs at most one probe in that time: a server that can reach nothing
// fails every destination alike, and only its probe tells it from a
// destination that is down.
func (s *MutableAutoSelect) confirmDestinationFailure(origin connOrigin) {
	s.access.Lock()
	defer s.access.Unlock()
	tag := origin.out.Tag()
	if s.confirmableLocked(origin) && !s.passedSinceLocked(tag, time.Now().Add(-probeFreshnessWindow)) {
		s.requestFailureConfirmationLocked(tag, "", origin.generation)
	}
}

// confirmableLocked reports whether origin's member is current and its setup
// began in the current era.
func (s *MutableAutoSelect) confirmableLocked(origin connOrigin) bool {
	return s.originCurrentLocked(origin) && s.setupInEraLocked(origin)
}

// requestFailureConfirmation confirms origin's member, the TCP selection, with
// replacement, if not empty, as the member to move to should it fail.
func (s *MutableAutoSelect) requestFailureConfirmation(origin connOrigin, replacement string) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.confirmableLocked(origin) {
		s.requestFailureConfirmationLocked(origin.out.Tag(), replacement, origin.generation)
	}
}

// requestFailureConfirmationLocked is requestFailureConfirmation for tag.
func (s *MutableAutoSelect) requestFailureConfirmationLocked(tag, replacement string, generation uint64) {
	if s.isClosed() || s.paused() || !s.matchesGenerationLocked(generation) || s.selected(N.NetworkTCP) != tag ||
		s.outageSuspectedLocked() {
		return
	}
	state := s.members[tag]
	if state == nil || s.behaviorOf(state.outbound).excludeFromPool || probe.ValidateURL(s.probeURLForLocked(tag)) != nil {
		return
	}
	s.requestProbesLocked([]string{tag}, probeForced, false)
	// A repeat request keeps the pending boundary, or repeated failures could
	// keep a running confirmation from ever satisfying it.
	if !state.confirmationPending {
		state.confirmationPending = true
		s.probeSequence++
		state.confirmSequence = s.probeSequence
		state.replacement = replacement
	} else if replacement != "" {
		state.replacement = replacement
	}
	s.dispatchProbesLocked()
}

func (s *MutableAutoSelect) registerProbePauseCallback() {
	s.pauseCallbackAccess.Lock()
	defer s.pauseCallbackAccess.Unlock()
	if s.pauseCallback != nil || s.isClosed() {
		return
	}
	pm := service.FromContext[pause.Manager](s.ctx)
	if pm == nil {
		return
	}
	s.probePauseManager = pm
	s.pauseCallback = pm.RegisterCallback(s.onProbePause)
	// The manager reports transitions only, not a pause already under way.
	// Read under access, a wake handled meanwhile can't leave pausedSince
	// set.
	s.access.Lock()
	if s.paused() {
		s.evidenceLocked().NewEra(time.Now())
		s.pausedSince = time.Now()
	}
	s.access.Unlock()
}

// unregisterProbePauseCallback must not be called with s.access held: the
// pause manager holds its own lock while delivering onProbePause.
func (s *MutableAutoSelect) unregisterProbePauseCallback() {
	s.pauseCallbackAccess.Lock()
	defer s.pauseCallbackAccess.Unlock()
	if s.pauseCallback != nil {
		s.probePauseManager.UnregisterCallback(s.pauseCallback)
		s.pauseCallback = nil
	}
}

func (s *MutableAutoSelect) onProbePause(event int) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.isClosed() {
		return
	}
	switch event {
	case pause.EventDevicePaused, pause.EventNetworkPause:
		s.pauseEpoch++
		if s.pausedSince.IsZero() {
			s.pausedSince = time.Now()
		}
		s.cancelProbesLocked(false)
		// A switch held after an outage goes back to probing the selection
		// once awake.
		if p := s.pendingConfirmedFailure; p.tag != "" && p.outagePassed != "" {
			s.afterOutage.tag, s.afterOutage.passed, s.afterOutage.at = p.tag, p.outagePassed, p.since
			s.requestProbesLocked([]string{p.tag}, probeForced, false)
		}
		// Probes are canceled unrecorded, and probes after the pause say
		// nothing about failures before it.
		s.resetConfirmationsLocked()
		// Nor do conns after it, which may fail as the network comes back:
		// a failure on each side mustn't add up to a release or a trial,
		// nor trials before it hold back ones after.
		s.evidenceLocked().NewEra(time.Now())
		for i := range s.selections {
			s.selections[i].trials.lastAt = time.Time{}
		}
		if s.periodicTimer != nil {
			s.periodicTimer.Stop()
			s.periodicTimer = nil
		}
		s.logger.Debug("pause: new era; probes canceled, confirmations and trial spacing reset")
	case pause.EventDeviceWake, pause.EventNetworkWake:
		if !s.paused() {
			// What began during the pause may have met the network
			// coming back.
			s.evidenceLocked().NewEra(time.Now())
			s.armPeriodicLocked()
			if s.outageSuspectedLocked() {
				s.armOutageRecheckLocked()
			}
			// Only a pass since the wake can move the selection probed after
			// an outage, so the member whose pass ended it is probed again.
			if a := &s.afterOutage; a.tag != "" {
				a.replaceAfter = time.Now()
				s.requestProbesLocked([]string{a.passed}, probeForced, false)
			}
			s.dispatchProbesLocked()
			// Releases that waited through the pause wait again, from now.
			s.pausedSince = time.Time{}
			clear(s.releaseAnchors)
			s.logger.Debug("wake: new era; periodic probing rearmed")
		}
	}
}

// resetConfirmationsLocked drops every confirmation under way, its strikes
// and cooldowns, and a pending switch.
func (s *MutableAutoSelect) resetConfirmationsLocked() {
	for _, state := range s.members {
		state.confirmationPending, state.replacement = false, ""
		state.firstConfirmFailedAt, state.confirmedAt = time.Time{}, time.Time{}
	}
	s.pendingConfirmedFailure.tag = ""
}

func (s *MutableAutoSelect) armPeriodicLocked() {
	if !s.probing || s.paused() || s.isClosed() {
		return
	}
	if s.periodicTimer != nil {
		s.periodicTimer.Stop()
	}
	s.periodicTimer = time.AfterFunc(s.cfg.activeInterval, func() {
		s.access.Lock()
		if !s.probing || s.paused() || s.isClosed() {
			s.access.Unlock()
			return
		}
		s.armPeriodicLocked()
		s.access.Unlock()
		s.runProbeCycle()
	})
}

func (s *MutableAutoSelect) keepAliveLocked() {
	if !s.started || s.isClosed() {
		return
	}
	s.lastActive = time.Now()
	if s.probing {
		return
	}
	s.probing = true
	s.logger.Info("background probing started")
	s.requestProbesLocked(nil, probeIfStale, false)
	s.dispatchProbesLocked()
	s.armPeriodicLocked()
	if s.outageSuspectedLocked() {
		s.armOutageRecheckLocked()
	}
	s.armIdleLocked(s.cfg.idleThreshold)
}

func (s *MutableAutoSelect) armIdleLocked(delay time.Duration) {
	s.idleTimer = time.AfterFunc(delay, func() {
		s.access.Lock()
		defer s.access.Unlock()
		if s.isClosed() || !s.probing {
			return
		}
		lastUse := s.lastActive
		if data := time.Unix(0, s.lastDataAt.Load()); data.After(lastUse) {
			lastUse = data
		}
		if remaining := s.cfg.idleThreshold - time.Since(lastUse); remaining > 0 {
			s.armIdleLocked(remaining)
			return
		}
		s.probing = false
		s.logger.Info("background probing stopped: idle")
		if s.periodicTimer != nil {
			s.periodicTimer.Stop()
			s.periodicTimer = nil
		}
	})
}

func (s *MutableAutoSelect) closeProbesLocked() {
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
	if s.replacementWake != nil {
		s.replacementWake.Stop()
	}
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	if s.ladderWaiter != nil && s.ladderWaiter.timer != nil {
		s.ladderWaiter.timer.Stop()
	}
	s.notifyProbesLocked()
}

func (s *MutableAutoSelect) expireLadderLocked() {
	if waiter := s.ladderWaiter; waiter != nil && waiter.pastDeadline(time.Now()) {
		s.evaluateProbesLocked(waiter)
	}
}

func (s *MutableAutoSelect) matchesGenerationLocked(generation uint64) bool {
	return generation == s.networkGeneration.Load()
}

func (s *MutableAutoSelect) advanceNetworkLocked() {
	generation := s.networkGeneration.Add(1)
	now := time.Now()
	cut := now.Add(-reportLateness)
	s.networkChanges = slices.DeleteFunc(s.networkChanges, func(c networkChange) bool { return c.at.Before(cut) })
	s.networkChanges = append(s.networkChanges, networkChange{generation: generation, at: now})
	// Only the first update after a quiet ladderCooldown lifts the ladder
	// cooldown, so a flapping interface can't rerun the ladder on every flap.
	if now.Sub(s.lastNetworkAdvanceAt) >= s.cfg.ladderCooldown {
		s.lastLadderAt.Store(0)
	}
	s.lastNetworkAdvanceAt = now
	s.cancelProbesLocked(true)
	// Confirmations and failure streaks on the old network say nothing about
	// the new one.
	s.resetConfirmationsLocked()
	// Probes on the new network decide whether it is down too.
	s.outageSince = time.Time{}
	s.evidenceLocked().SetOutage(false, time.Time{})
	s.evidenceLocked().NewEra(now)
	for _, h := range s.histories {
		h.staleDelays()
	}
	for i := range s.selections {
		sel := &s.selections[i]
		sel.lastStreakSwitch, sel.releasedSince, sel.trials = time.Time{}, time.Time{}, trialState{}
	}
	// A decision armed on the old network says nothing about the new one.
	s.afterOutage.tag = ""
	if s.probing {
		s.requestProbesLocked(nil, probeForced, true)
	}
	var requested []string
	for waiter := range s.urlWaiters {
		for tag, member := range waiter.members {
			if s.sameMembershipLocked(tag, member.membershipID) {
				requested = append(requested, tag)
			}
		}
	}
	if len(requested) > 0 {
		s.requestProbesLocked(requested, probeForced, true)
	}
}

var probeBound = func(beh protocolBehavior) time.Duration {
	return beh.probeTimeout + probeWatchdogMargin
}
