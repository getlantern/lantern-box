package autoselect

import (
	"context"
	"errors"
	"strconv"
	"time"

	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

func (s *MutableAutoSelect) requestProbesLocked(tags []string, need probeNeed, ordinaryOnly bool) {
	if tags == nil {
		tags = s.tags
	}
	s.scheduler.requestLocked(tags, s.members, need, ordinaryOnly, s.behaviorOf)
}

func (s *MutableAutoSelect) hasFreshProbeOutcomeLocked(tag string, now time.Time) bool {
	o := s.currentOutcomeLocked(tag)
	return o != nil && now.Sub(o.completed) < dataplane.FreshnessWindow
}

// scopeCurrentLocked reports whether a probe of tag against url in generation
// still applies: the member's URL is unchanged and, for an ordinary member,
// so is the network generation. Last-resort results span networks.
func (s *MutableAutoSelect) scopeCurrentLocked(tag, url string, generation uint64, lastResort bool) bool {
	return url == s.probeURLForLocked(tag) && (lastResort || s.detector.matchesGenerationLocked(generation))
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
	return o != nil && o.success && !o.completed.Before(since) && s.detector.matchesGenerationLocked(o.generation)
}

// probeStartedSinceLocked excludes probes already in flight when the failure occurred.
func (s *MutableAutoSelect) probeStartedSinceLocked(tag string, since time.Time) *probeOutcome {
	if o := s.currentOutcomeLocked(tag); o != nil && !o.started.Before(since) {
		return o
	}
	return nil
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
	for _, tag := range s.scheduler.dispatchOrderLocked(s.tags, s.members) {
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
		if !s.scheduler.canStartLocked(state.outbound, needsSlot, s.probeLimit()) {
			continue
		}
		attempt := &probeAttempt{
			tag: tag, outbound: state.outbound, membershipID: state.membershipID,
			generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked(tag),
			lastResort: beh.lastResort, holdsSlot: needsSlot,
		}
		s.scheduler.startProbeLocked(s.ctx, attempt, beh, s.watchdogExpired, s.completeProbe)
	}
}

func (s *MutableAutoSelect) validProbeLocked(attempt *probeAttempt) bool {
	if s.isClosed() || s.paused() {
		return false
	}
	state := s.members[attempt.tag]
	return state != nil && state.outbound == attempt.outbound && state.membershipID == attempt.membershipID &&
		s.scopeCurrentLocked(attempt.tag, attempt.url, attempt.generation, attempt.lastResort)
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
	s.scheduler.notifyProbesLocked()
}

func (s *MutableAutoSelect) completeProbe(attempt *probeAttempt, err error, delayMs uint32) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.scheduler.inFlightProbes[attempt.outbound] != attempt {
		return
	}
	if !time.Now().Before(attempt.deadline) {
		s.timeoutProbeLocked(attempt)
	}
	s.finishProbeLocked(attempt, err, delayMs)
	s.scheduler.returnedLocked(attempt)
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
	if success && s.detector.outageSuspectedLocked() && s.detector.matchesGenerationLocked(attempt.generation) {
		s.endOutageLocked()
		s.probeSelectionAfterOutageLocked(attempt.tag, outcome.completed)
	}
	if success && !attempt.lastResort {
		for waiter := range s.scheduler.urlWaiters {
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
	s.tryPendingConfirmedSwitchLocked()
	s.reselectUDPLocked()
}

// recordProbeOutcomeLocked sequences outcome, makes it tag's latest, and
// records it in tag's history. tag must have probe state.
func (s *MutableAutoSelect) recordProbeOutcomeLocked(tag string, outcome *probeOutcome) *probeOutcome {
	outcome.sequence = s.scheduler.nextSequenceLocked()
	outcome.completed = time.Now()
	s.members[tag].outcome = outcome
	forgiven := !outcome.success && s.detector.startedInOutageLocked(outcome.started)
	// A last-resort probe started on an earlier network doesn't measure this
	// one.
	earlier := !s.detector.matchesGenerationLocked(outcome.generation)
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
	s.scheduler.releaseProbeSlotLocked(attempt)
	s.startLadderBudgetLocked()
}

func (s *MutableAutoSelect) newProbeWaiterLocked(filtered bool) *probeWaiter {
	now := time.Now()
	waiter := &probeWaiter{
		sequence:   s.scheduler.probeSequence,
		generation: s.detector.networkGeneration.Load(),
		pauseEpoch: s.pauseEpoch,
		members:    make(map[string]probeWaitMember),
	}
	for _, tag := range s.tags {
		state := s.members[tag]
		if state == nil {
			continue
		}
		beh := behaviorFor(state.outbound.Type())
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
		if state == nil || state.membershipID != member.membershipID || s.scheduler.stuckProbeLocked(state.outbound) {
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
	return !s.detector.matchesGenerationLocked(waiter.generation) || waiter.pauseEpoch != s.pauseEpoch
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
		changed := s.scheduler.probeChanged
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
		if state == nil || state.outcome == nil || behaviorFor(state.outbound.Type()).lastResort || s.scheduler.stuckProbeLocked(state.outbound) {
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
	waiter := s.scheduler.ladderWaiter
	if waiter == nil || !waiter.deadline.IsZero() || s.scheduler.probeSlotsUsed >= s.probeLimit() {
		return
	}
	waiter.deadline = time.Now().Add(s.cfg.ladderTotalBudget)
	waiter.timer = time.AfterFunc(time.Until(waiter.deadline), func() {
		s.access.Lock()
		defer s.access.Unlock()
		s.evaluateProbesLocked(waiter)
		s.scheduler.notifyProbesLocked()
	})
}

func (s *MutableAutoSelect) runLadder(target string, generation uint64) {
	s.access.Lock()
	if s.isClosed() || s.paused() || s.scheduler.ladderWaiter != nil || !s.detector.matchesGenerationLocked(generation) {
		s.access.Unlock()
		return
	}
	if last := s.scheduler.lastLadderAt.Load(); last != 0 && time.Since(time.Unix(0, last)) < s.cfg.ladderCooldown {
		s.access.Unlock()
		return
	}
	waiter := s.newProbeWaiterLocked(false)
	waiter.source = "ladder"
	s.logger.Info("ladder started: ", target)
	s.scheduler.ladderWaiter = waiter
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
		s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
	}
	s.scheduler.ladderWaiter = nil
}

func (s *MutableAutoSelect) runProbeCycle() {
	s.access.Lock()
	if s.isClosed() || s.paused() || s.scheduler.periodicWaiter != nil {
		s.access.Unlock()
		return
	}
	waiter := s.newProbeWaiterLocked(true)
	waiter.source = "cycle"
	s.scheduler.periodicWaiter = waiter
	s.requestProbesLocked(nil, probeIfStale, false)
	s.dispatchProbesLocked()
	s.access.Unlock()
	s.waitForProbes(s.ctx, waiter)
	s.access.Lock()
	defer s.access.Unlock()
	s.evaluateProbesLocked(waiter)
	s.scheduler.periodicWaiter = nil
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
	s.scheduler.urlWaiters[waiter] = struct{}{}
	s.requestProbesLocked(nil, probeForced, false)
	s.dispatchProbesLocked()
	s.access.Unlock()
	s.waitForProbes(ctx, waiter)
	s.access.Lock()
	defer s.access.Unlock()
	delete(s.scheduler.urlWaiters, waiter)
	results := make(map[string]uint16)
	for tag, outcome := range waiter.successes {
		if s.sameMembershipLocked(tag, waiter.members[tag].membershipID) && s.outcomeCurrentLocked(tag, outcome) {
			results[tag] = uint16(min(65535, outcome.delayMs))
		}
	}
	return results, nil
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
	s.access.Lock()
	if s.paused() {
		s.detector.book.NewEra(time.Now())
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
		s.scheduler.cancelProbesLocked(false)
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
		s.detector.book.NewEra(time.Now())
		for i := range s.selections {
			s.selections[i].trials.lastAt = time.Time{}
		}
		if s.scheduler.periodicTimer != nil {
			s.scheduler.periodicTimer.Stop()
			s.scheduler.periodicTimer = nil
		}
		s.logger.Debug("pause: new era; probes canceled, confirmations and trial spacing reset")
	case pause.EventDeviceWake, pause.EventNetworkWake:
		if !s.paused() {
			// What began during the pause may have met the network
			// coming back.
			s.detector.book.NewEra(time.Now())
			s.armPeriodicLocked()
			if s.detector.outageSuspectedLocked() {
				s.armOutageRecheckLocked()
			}
			// Only a pass since the wake can move the selection probed after
			// an outage, so the member whose pass ended it is probed again.
			if a := &s.afterOutage; a.tag != "" {
				a.replaceAfter = time.Now()
				s.requestProbesLocked([]string{a.passed}, probeForced, false)
			}
			s.confirmWaitingTCPAfterResumeLocked()
			s.dispatchProbesLocked()
			s.logger.Debug("wake: new era; periodic probing rearmed")
		}
	}
}

func (s *MutableAutoSelect) confirmWaitingTCPAfterResumeLocked() {
	tag := s.selected(N.NetworkTCP)
	if state := s.members[tag]; state != nil && state.need == probeForced && s.afterOutage.tag == "" {
		for c := range s.tcpStreams[tag] {
			if c.Reading() && c.AwaitingFirstResponse(time.Now(), dataplane.EarlyConfirmAfter) {
				s.requestFailureConfirmationLocked(tag, "", s.detector.networkGeneration.Load())
				break
			}
		}
	}
}

// resetConfirmationsLocked drops every confirmation under way, its strikes
// and cooldowns, and a pending switch.
func (s *MutableAutoSelect) resetConfirmationsLocked() {
	for _, state := range s.members {
		state.confirmationPending, state.replacement = false, ""
		state.firstConfirmFailedAt, state.confirmedAt, state.shortWaitsConfirmedAt = time.Time{}, time.Time{}, time.Time{}
		state.recoveryFailure = [2]time.Time{}
		state.lastFreeze = time.Time{}
	}
	s.pendingConfirmedFailure.tag = ""
	s.selectionFor(N.NetworkTCP).resetTCPRecovery()
}

func (s *MutableAutoSelect) armPeriodicLocked() {
	if !s.scheduler.probing || s.paused() || s.isClosed() {
		return
	}
	if s.scheduler.periodicTimer != nil {
		s.scheduler.periodicTimer.Stop()
	}
	s.scheduler.periodicTimer = time.AfterFunc(s.cfg.activeInterval, func() {
		s.access.Lock()
		if !s.scheduler.probing || s.paused() || s.isClosed() {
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
	s.scheduler.lastActive = time.Now()
	if s.scheduler.probing {
		return
	}
	s.scheduler.probing = true
	s.logger.Info("background probing started")
	s.requestProbesLocked(nil, probeIfStale, false)
	s.dispatchProbesLocked()
	s.armPeriodicLocked()
	if s.detector.outageSuspectedLocked() {
		s.armOutageRecheckLocked()
	}
	s.armIdleLocked(s.cfg.idleThreshold)
}

func (s *MutableAutoSelect) armIdleLocked(delay time.Duration) {
	s.scheduler.idleTimer = time.AfterFunc(delay, func() {
		s.access.Lock()
		defer s.access.Unlock()
		if s.isClosed() || !s.scheduler.probing {
			return
		}
		lastUse := s.scheduler.lastActive
		if data := time.Unix(0, s.scheduler.lastDataAt.Load()); data.After(lastUse) {
			lastUse = data
		}
		if remaining := s.cfg.idleThreshold - time.Since(lastUse); remaining > 0 {
			s.armIdleLocked(remaining)
			return
		}
		s.scheduler.probing = false
		s.logger.Info("background probing stopped: idle")
		if s.scheduler.periodicTimer != nil {
			s.scheduler.periodicTimer.Stop()
			s.scheduler.periodicTimer = nil
		}
	})
}

func (s *MutableAutoSelect) expireLadderLocked() {
	if waiter := s.scheduler.ladderWaiter; waiter != nil && waiter.pastDeadline(time.Now()) {
		s.evaluateProbesLocked(waiter)
	}
}

func (s *MutableAutoSelect) advanceNetworkLocked() {
	now := s.detector.advanceNetworkLocked()
	// Only the first update after a quiet ladderCooldown lifts the ladder
	// cooldown, so a flapping interface can't rerun the ladder on every flap.
	if now.Sub(s.scheduler.lastNetworkAdvanceAt) >= s.cfg.ladderCooldown {
		s.scheduler.lastLadderAt.Store(0)
	}
	s.scheduler.lastNetworkAdvanceAt = now
	s.scheduler.cancelProbesLocked(true)
	// Confirmations and failure streaks on the old network say nothing about
	// the new one.
	s.resetConfirmationsLocked()
	for _, h := range s.histories {
		h.staleDelays()
	}
	for i := range s.selections {
		sel := &s.selections[i]
		sel.lastStreakSwitch, sel.releasedSince, sel.trials = time.Time{}, time.Time{}, trialState{}
		sel.lastThroughputTrial, sel.throughputSetup = time.Time{}, nil
	}
	// A decision armed on the old network says nothing about the new one.
	s.afterOutage.tag = ""
	if s.scheduler.probing {
		s.requestProbesLocked(nil, probeForced, true)
	}
	var requested []string
	for waiter := range s.scheduler.urlWaiters {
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

func (s *MutableAutoSelect) watchdogExpired(attempt *probeAttempt) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.scheduler.inFlightProbes[attempt.outbound] != attempt {
		return
	}
	s.timeoutProbeLocked(attempt)
	s.dispatchProbesLocked()
}
