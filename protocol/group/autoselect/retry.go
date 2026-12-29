package autoselect

import (
	"slices"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

type retryReason uint8

const (
	retryFirstResponse retryReason = iota
	retryFreeze
	retryThroughput
	retryStalledRead
	retryColdTimeout
	retrySilentDestination
)

// A delayed dial is more likely to be a new request on an expired pool entry.
const freezeRedialWindow = 3 * time.Second

// The budget spans destinations and promotions so alternating hosts cannot reset it.
type freezeBudget struct {
	last  time.Time
	count int
}

func (b *freezeBudget) available(now time.Time) bool {
	// A second trial lets recovery continue if the first alternate also freezes.
	return now.Sub(b.last) >= streakSwitchCooldown || b.count < 2
}

func (b *freezeBudget) record(now time.Time) {
	if now.Sub(b.last) >= streakSwitchCooldown {
		b.count = 0
	}
	b.last = now
	b.count++
}

// Require another 4 KiB beyond the stall to avoid promoting on a repeated reply.
const freezeProgress = 4 << 10

type tcpRetry struct {
	freezeTarget uint64
	reason       retryReason
	dest         uint64
	first, last  time.Time
	waited       time.Duration
	ready, sent  bool
}

func (r *tcpRetry) window() time.Duration {
	switch {
	case r.reason == retryFreeze && !r.sent:
		return freezeRedialWindow
	case r.reason == retrySilentDestination:
		// Infrequent callers need a trial while the cooldown prevents another switch.
		return streakSwitchCooldown
	default:
		return dataplane.FreshnessWindow
	}
}

func (r *tcpRetry) needsProgress() bool {
	return r.reason == retryThroughput || r.reason == retryFreeze
}

func (r *connReport) watchTransferTrial() {
	retry := r.origin.retry
	if retry == nil {
		return
	}
	switch retry.reason {
	case retryThroughput:
		r.stream.ThroughputTrial = r.confirmTransfer
	case retryFreeze:
		r.stream.FreezeTarget = retry.freezeTarget
		r.stream.FreezeTrial = r.confirmTransfer
	}
}

func (r *connReport) noteTCPRetry() {
	if r.origin.retry != nil {
		defer r.s.retireRetry(r.origin.retry)
	}
	if r.destKey == 0 {
		return
	}
	signal, since, end, received := r.stream.ReadWindow()
	var reason retryReason
	switch signal {
	case dataplane.MissingResponse:
		reason = retryFirstResponse
	case dataplane.FrozenTransfer:
		reason = retryFreeze
	case dataplane.SlowTransfer:
		reason = retryThroughput
	default:
		return
	}
	r.s.noteRetry(r.origin, r.destKey, since, end, reason, received)
}

func (s *MutableAutoSelect) retireRetry(retry *tcpRetry) {
	s.access.Lock()
	defer s.access.Unlock()
	if t := s.trialsLocked(N.NetworkTCP); t.retry == retry {
		t.retry = nil
	}
}

func (s *MutableAutoSelect) noteRetry(o connOrigin, dest uint64, since, now time.Time, reason retryReason, received uint64) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.isClosed() {
		return
	}
	if reason == retryFreeze && o.retry != nil && o.retry.reason == retryFreeze && s.selected(N.NetworkTCP) != o.out.Tag() {
		s.retryFrozenAlternateLocked(o, since, now, received)
		return
	}
	if !s.retryCurrentLocked(o, since) || s.retryAnsweredLocked(o.owner(), dest, reason, since) {
		return
	}
	ready := reason != retryFirstResponse
	waited := now.Sub(since)
	if !ready && waited >= dataplane.UnansweredAfter {
		at, _ := s.detector.book.LastAnswer(o.owner(), ledger.TCP)
		sel := s.selectionFor(N.NetworkTCP)
		cluster := sel.firstMissDest == dest && sel.firstMissAt.After(sel.since) &&
			since.After(sel.firstMissAt) && since.Sub(sel.firstMissAt) < dataplane.UnansweredAfter &&
			at.After(sel.firstMissAt) && s.passedHereSinceLocked(o.out.Tag(), sel.firstMissStart) &&
			s.detector.book.Known(o.owner(), ledger.TCP, dest, since) && now.Sub(sel.lastStreakSwitch) >= streakSwitchCooldown
		if !cluster && (!at.IsZero() || !s.passedHereSinceLocked(o.out.Tag(), since)) {
			return
		}
		ready = true
	}
	t := s.trialsLocked(N.NetworkTCP)
	if reason == retryThroughput && now.Sub(t.lastThroughputTrial) < streakSwitchCooldown {
		return
	}
	prev := t.retry
	if prev != nil && prev.ready && s.retryFreshLocked(t, now) {
		if !ready || prev.dest != dest && (prev.sent || now.Sub(prev.last) < trialInterval) {
			return
		}
	}
	if prev != nil && prev.dest == dest && now.Sub(prev.first) < dataplane.FreshnessWindow {
		if since.Before(prev.last) || prev.sent && now.Sub(t.lastAt) < trialInterval {
			return
		}
		if !ready && !prev.ready {
			prev.last = now
			prev.waited += waited
			prev.ready = prev.waited >= dataplane.EarlyConfirmAfter && s.passedHereSinceLocked(o.out.Tag(), prev.first) &&
				s.detector.book.Known(o.owner(), ledger.TCP, dest, prev.first) &&
				s.streakReleaseAllowedLocked(N.NetworkTCP, o.out.Tag(), prev.first)
			return
		}
	}
	t.retry = &tcpRetry{reason: reason, dest: dest, first: since, last: now, waited: waited, ready: ready}
	if reason == retryFreeze {
		t.retry.freezeTarget = received + freezeProgress
		if now.Sub(t.lastFreezeProbe) < dataplane.FreshnessWindow || !s.selectionFor(N.NetworkTCP).freezeBudget.available(now) {
			return
		}
		t.lastFreezeProbe = now
	}
	if ready {
		s.probeTCPReplacementsLocked(o.out.Tag(), since)
	}
}

func (s *MutableAutoSelect) retryAnsweredLocked(owner ledger.Owner, dest uint64, reason retryReason, since time.Time) bool {
	if reason == retryFreeze {
		return s.detector.book.LastDestinationAnswer(owner, ledger.TCP, dest).After(since)
	}
	return s.answeredSinceOnLocked(owner.Tag, N.NetworkTCP, since)
}

func (s *MutableAutoSelect) retryFrozenAlternateLocked(o connOrigin, since, now time.Time, received uint64) {
	t := s.trialsLocked(N.NetworkTCP)
	if !s.originCurrentLocked(o) || !s.matchesRetryLocked(t, o, now) {
		return
	}
	s.members[o.out.Tag()].lastFreeze = now
	if !s.selectionFor(N.NetworkTCP).freezeBudget.available(now) {
		t.retry = nil
		return
	}
	pool := s.replacementPoolLocked(now, N.NetworkTCP, t.owner.Tag)
	s.probeReplacementsLocked(slices.DeleteFunc(pool, func(c rankedCandidate) bool { return c.tag == o.out.Tag() }), since)
	t.retry = &tcpRetry{reason: retryFreeze, dest: o.retry.dest, first: o.retry.first, last: now, ready: true, freezeTarget: received + freezeProgress}
}

func (s *MutableAutoSelect) retryCurrentLocked(o connOrigin, since time.Time) bool {
	if s.isClosed() || s.paused() || !s.detector.matchesGenerationLocked(o.generation) || !s.confirmableLocked(o) {
		return false
	}
	sel := s.selectionFor(N.NetworkTCP)
	return s.selected(N.NetworkTCP) == o.out.Tag() && !since.Before(sel.since) &&
		(o.retry != nil || !o.setupStarted.Before(sel.since))
}

func (s *MutableAutoSelect) silentDestinationRetryLocked(t *trialState, dest uint64, now time.Time) *tcpRetry {
	sel := s.selectionFor(N.NetworkTCP)
	if dest == 0 || sel.fallbackFrom.Tag == "" || now.Sub(sel.lastStreakSwitch) >= streakSwitchCooldown || !t.setupOK {
		return nil
	}
	st := s.streakLocked(t.owner.Tag, N.NetworkTCP)
	if st.Dest != dest || st.Count < consecutiveUserFailureLimit ||
		s.answeredSinceOnLocked(t.owner.Tag, N.NetworkTCP, sel.since) ||
		!s.sameSilentDestinationLocked(sel.fallbackFrom, st) || !s.passedHereSinceLocked(t.owner.Tag, st.LimitAt) {
		return nil
	}
	return &tcpRetry{reason: retrySilentDestination, dest: dest, first: st.FirstAt, last: st.LastAt, ready: true}
}

func (s *MutableAutoSelect) takeRetryLocked(t *trialState, dest uint64, now time.Time) (connOrigin, bool) {
	if now.Sub(t.lastAt) < trialInterval {
		return connOrigin{}, false
	}
	r := t.retry
	if r != nil && !s.retryFreshLocked(t, now) {
		r = nil
	}
	if r != nil && (!r.ready || r.sent || dest != r.dest) {
		return connOrigin{}, false
	}
	if r == nil || r.reason == retryFirstResponse {
		if trial := s.silentDestinationRetryLocked(t, dest, now); trial != nil && s.freshRetryForLocked(t.owner, trial, now) {
			r = trial
		}
	}
	if r == nil {
		return connOrigin{}, false
	}
	if r.reason == retryFreeze && !s.selectionFor(N.NetworkTCP).freezeBudget.available(now) {
		t.retry = nil
		return connOrigin{}, false
	}
	candidate, ok := s.retryCandidateLocked(t, now, r, true)
	if !ok {
		return connOrigin{}, false
	}
	trial := s.originOfLocked(candidate.outbound, trialRoute, s.detector.networkGeneration.Load())
	trial.trialFor = t.owner
	trial.retry = r
	t.retry = r
	t.lastAt = now
	t.lastRetry = trial.owner()
	if r.reason == retryFreeze {
		s.selectionFor(N.NetworkTCP).freezeBudget.record(now)
		s.members[t.owner.Tag].lastFreeze = r.last
	}
	if r.reason == retryThroughput {
		t.lastThroughputTrial = now
	}
	r.sent = true
	return trial, true
}

func (s *MutableAutoSelect) retryCandidateLocked(t *trialState, now time.Time, r *tcpRetry, rank bool) (rankedCandidate, bool) {
	tag := t.owner.Tag
	pool := s.replacementPoolLocked(now, N.NetworkTCP, tag)
	eligible := func(candidate rankedCandidate) bool {
		if r.reason == retrySilentDestination {
			st := s.streakLocked(candidate.tag, N.NetworkTCP)
			if st.OneDestination && st.Dest == r.dest {
				return false
			}
		}
		if r.reason == retryStalledRead && !s.passedHereSinceLocked(candidate.tag, r.first) {
			return false
		}
		if len(pool) > 1 && s.probePendingLocked(candidate.tag) {
			return false
		}
		if candidate.probeFailed && r.reason != retryColdTimeout || candidate.hasRecoveryGate || candidate.lastResort ||
			s.heldOffLocked(candidate.tag, N.NetworkTCP, now) || candidate.demote == demoteHard {
			return false
		}
		if now.Sub(t.lastAt) < trialRetryAfter && t.lastRetry == s.ownerLocked(candidate.tag) {
			return false
		}
		return true
	}
	for i, c := range pool {
		if eligible(c) {
			if !rank {
				return c, true
			}
			return s.recoveryChoiceLocked(tag, N.NetworkTCP, now, c, pool[i+1:], eligible), true
		}
	}
	return rankedCandidate{}, false
}

// One second after the slow-response signal leaves time for a fresh dial
// within 15 seconds even after two five-second caller timeouts.
const fallbackReadGrace = time.Second

func (r *connReport) fallbackWaitLocked() time.Time {
	s := r.s
	sel := s.selectionFor(N.NetworkTCP)
	prior := sel.fallbackFrom
	if prior.Tag == "" || r.destKey != sel.fallbackDest || prior != s.ownerLocked(prior.Tag) {
		return time.Time{}
	}
	if !s.retryCurrentLocked(r.origin, r.opened) ||
		!s.failedRecoveryLocked(prior.Tag, N.NetworkTCP, s.detector.recoveryCutoffLocked(time.Now())) ||
		!s.detector.book.Known(prior, ledger.TCP, r.destKey, sel.since) ||
		s.answeredSinceOnLocked(r.origin.out.Tag(), N.NetworkTCP, sel.since) || s.detector.outageSuspectedLocked() {
		return time.Time{}
	}
	st := s.streakLocked(prior.Tag, N.NetworkTCP)
	if st.Count < consecutiveUserFailureLimit || st.FirstStarted.Before(s.detector.recoveryCutoffLocked(time.Now())) ||
		!s.passedHereSinceLocked(prior.Tag, st.FirstStarted) {
		return time.Time{}
	}
	return st.FirstStarted
}

func (r *connReport) checkFallbackRead() {
	if r.stream == nil || r.destKey == 0 || r.stream.IsClosed() || !r.stream.Reading() {
		return
	}
	s := r.s
	s.access.Lock()
	since := r.fallbackWaitLocked()
	s.access.Unlock()
	if since.IsZero() {
		return
	}
	time.AfterFunc(fallbackReadGrace, func() {
		s.access.Lock()
		ok := r.fallbackWaitLocked().Equal(since) && r.stream.BlockedRead() && r.reserveReadRetryLocked(since)
		if ok {
			s.selectionFor(N.NetworkTCP).fallbackDest = 0
		}
		s.access.Unlock()
		if ok && r.stream.BlockedRead() {
			r.stream.Close()
		}
	})
}

func (r *connReport) checkStalledRead(since time.Time) {
	if r.stream == nil || r.destKey == 0 || !r.confirms() || !r.stream.Reading() || r.stream.StartsWithHTTPMethod() {
		return
	}
	s := r.s
	s.access.Lock()
	defer s.access.Unlock()
	if !s.retryCurrentLocked(r.origin, since) {
		return
	}
	sel := s.selectionFor(N.NetworkTCP)
	quiet := time.Since(sel.lastReadTimeout) >= streakSwitchCooldown
	sel.lastReadTimeout = time.Now()
	if !quiet || !r.canRetryReadLocked(since) {
		return
	}
	s.probeTCPReplacementsLocked(r.origin.out.Tag(), since)
	time.AfterFunc(streakProbeWait, func() {
		s.access.Lock()
		ok := r.canRetryReadLocked(since) && r.reserveReadRetryLocked(since)
		s.access.Unlock()
		if ok && r.stream.Reading() && r.stream.AwaitingFirstResponse(time.Now(), dataplane.UnansweredAfter) {
			r.stream.Close()
		}
	})
}

func (r *connReport) canRetryReadLocked(since time.Time) bool {
	s, o := r.s, r.origin
	return !r.stream.IsClosed() && r.stream.Reading() && !r.stream.Answered() &&
		s.retryCurrentLocked(o, since) && s.detector.book.Known(o.owner(), ledger.TCP, r.destKey, r.opened) &&
		!s.answeredSinceOnLocked(o.out.Tag(), N.NetworkTCP, since) &&
		s.streakReleaseAllowedLocked(N.NetworkTCP, o.out.Tag(), since) && !s.detector.outageSuspectedLocked()
}

func (r *connReport) reserveReadRetryLocked(since time.Time) bool {
	// An HTTP server may still be processing the request. Closing the stream
	// could prompt the caller to submit it twice.
	if r.stream.StartsWithHTTPMethod() {
		return false
	}
	s := r.s
	now := time.Now()
	t := s.trialsLocked(N.NetworkTCP)
	if now.Sub(t.lastAt) < trialInterval || s.retryReservedLocked(t, now) {
		return false
	}
	retry := &tcpRetry{dest: r.destKey, first: since, last: now, ready: true, reason: retryStalledRead}
	if _, ok := s.retryCandidateLocked(t, now, retry, false); !ok {
		return false
	}
	t.retry = retry
	return true
}

func (s *MutableAutoSelect) retryReservedLocked(t *trialState, now time.Time) bool {
	r := t.retry
	return r != nil && r.ready && s.retryFreshLocked(t, now) && (r.sent || now.Sub(r.last) < trialInterval)
}

func (s *MutableAutoSelect) retryFreshLocked(t *trialState, now time.Time) bool {
	return s.freshRetryForLocked(t.owner, t.retry, now)
}

func (s *MutableAutoSelect) freshRetryForLocked(owner ledger.Owner, r *tcpRetry, now time.Time) bool {
	return now.Sub(r.last) <= r.window() && !s.paused() && s.detector.inEraLocked(r.first) &&
		!s.retryAnsweredLocked(owner, r.dest, r.reason, r.last)
}

func (r *connReport) confirmTransfer(at time.Time) {
	s := r.s
	s.access.Lock()
	defer s.access.Unlock()
	if s.isClosed() || r.stream.IsClosed() || !s.originCurrentLocked(r.origin) {
		return
	}
	s.finishRetryLocked(r.origin, at)
}

func (s *MutableAutoSelect) matchesRetryLocked(t *trialState, o connOrigin, now time.Time) bool {
	return t.owner == o.trialFor && t.retry == o.retry && s.detector.matchesGenerationLocked(o.generation) && s.retryFreshLocked(t, now)
}

func (s *MutableAutoSelect) finishRetryLocked(o connOrigin, at time.Time) {
	t := s.trialsLocked(N.NetworkTCP)
	if !s.matchesRetryLocked(t, o, at) {
		return
	}
	s.moveToTrialLocked(N.NetworkTCP, t.owner.Tag, o.out.Tag(), true)
}

func (s *MutableAutoSelect) noteColdTimeout(o connOrigin, dest uint64, started time.Time) {
	s.access.Lock()
	defer s.access.Unlock()
	if !s.retryCurrentLocked(o, started) || !s.latestProbeFailedLocked(o.out.Tag()) {
		return
	}
	if h, ok := s.peekHistoryLocked(o.out.Tag()); ok && h.rankDelay != 0 {
		return
	}
	t := s.trialsLocked(N.NetworkTCP)
	now := time.Now()
	if !s.retryReservedLocked(t, now) {
		t.retry = &tcpRetry{dest: dest, first: started, last: now, ready: true, reason: retryColdTimeout}
	}
}
