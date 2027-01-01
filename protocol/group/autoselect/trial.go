package autoselect

import (
	"slices"
	"sync/atomic"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
)

// claimTrialUnanswered reports whether it set failed for a trial conn of
// origin's left waiting on network since waitingSince, which it never does if
// the member answered on network after waitingSince, checking and swapping
// atomically with respect to answers being recorded.
func (s *MutableAutoSelect) claimTrialUnanswered(origin connOrigin, network string, waitingSince time.Time, failed *atomic.Bool) bool {
	s.access.Lock()
	defer s.access.Unlock()
	if at, _ := s.detector.book.LastAnswer(origin.owner(), streakNetFor(network)); at.After(waitingSince) {
		return false
	}
	return failed.CompareAndSwap(false, true)
}

type trialState struct {
	retry *tcpRetry
	// shortWaits is ordered by each latest wait, oldest first.
	shortWaits []shortWait
	lastRetry  ledger.Owner
	// destinationTrials is when each member last took a retrySilentDestination
	// trial for triedDestination.
	destinationTrials   map[ledger.Owner]time.Time
	triedDestination    uint64
	lastFreezeProbe     time.Time
	lastThroughputProbe time.Time
	owner               ledger.Owner
	// setupOK is whether the selection's latest setup succeeded and its
	// traffic since hasn't failed locally: a device that lost its own
	// network fails its conns itself, so trials then would learn nothing.
	setupOK bool
	// lastAt is when the latest trial was made, and next the rank of the
	// member the next one goes to, so trials move on past one that failed.
	lastAt time.Time
	next   int
}

// trialsLocked returns the trial state of network's selection, starting it
// afresh when the selection is another member, or another membership of its
// tag, than it was kept for.
func (s *MutableAutoSelect) trialsLocked(network string) *trialState {
	t := &s.selectionFor(network).trials
	if owner := s.ownerLocked(s.selected(network)); t.owner != owner {
		*t = trialState{owner: owner}
	}
	return t
}

// takeTrial reserves a TCP retry for its original destination but allows any connection to take a general trial.
func (s *MutableAutoSelect) takeTrial(network string, dest uint64) (trial connOrigin, ok bool) {
	s.access.Lock()
	defer s.access.Unlock()
	sticky := s.selected(network)
	t := s.trialsLocked(network)
	now := time.Now()
	if sticky == "" {
		return connOrigin{}, false
	}
	if network == N.NetworkTCP {
		if o, ok := s.takeRetryLocked(t, dest, now); ok {
			return o, true
		}
	}
	only, due := s.trialDueForLocked(network, sticky, now)
	if !due {
		return connOrigin{}, false
	}
	pool := s.trialPoolLocked(now, network, sticky, only != 0)
	if len(pool) == 0 {
		return connOrigin{}, false
	}
	c := pool[t.next%len(pool)]
	if len(pool) > 1 {
		preferred := s.recoveryChoiceLocked(sticky, network, now, pool[0], pool[1:], nil)
		cutoff := s.detector.recoveryCutoffLocked(now)
		c = s.decisions.trialCandidate(c, pool[0], preferred, func(tag string) bool { return s.failedRecoveryLocked(tag, network, cutoff) })
	}
	t.next++
	t.lastAt = now
	held := ""
	if only != 0 {
		held = " held dest=" + logID(only)
	}
	s.logger.Debug(network + " trial: tag=" + c.tag + " for=" + sticky + held)
	trial = s.originOfLocked(c.outbound, trialRoute, s.detector.networkGeneration.Load())
	trial.trialFor = t.owner
	return trial, true
}

// trialDueForLocked reports whether a trial for sticky, network's selection,
// is due at now, and returns the one destination whose stuck sessions close
// for it, or zero for any: a trial due only for a held streak
// (heldForTrialLocked) leaves sessions to other destinations alone.
func (s *MutableAutoSelect) trialDueForLocked(network, sticky string, now time.Time) (only uint64, due bool) {
	t := s.trialsLocked(network)
	if !t.setupOK {
		return 0, false
	}
	ev := s.trialEvidenceLocked(network, now)
	if !ev.Fresh {
		return 0, false
	}
	if now.Sub(t.lastAt) >= trialSpacing(ev.Failures()) && (s.detector.outageSuspectedLocked() || s.probesCantDecideLocked(network, sticky)) {
		return 0, true
	}
	// A held trial stands in for a release, so it waits as one would.
	dest, held := s.heldForTrialLocked(sticky, network)
	if !held || !s.streakReleaseAllowedLocked(network, sticky, s.streakLocked(sticky, network).LimitAt) {
		return 0, false
	}
	return dest, now.Sub(t.lastAt) >= s.heldTrialSpacingLocked(network, sticky, dest, ev, now)
}

// heldTrialSpacingLocked returns how long a held trial to dest for sticky,
// network's selection, waits after the last, by ev at now.
func (s *MutableAutoSelect) heldTrialSpacingLocked(network, sticky string, dest uint64, ev ledger.Trial, now time.Time) time.Duration {
	// Each member gets its trial before failed ones space them out: one
	// failing too may be as dead as the selection. Only trials to dest, or
	// failed before reaching one, count: any conn takes a trial.
	if failures := ev.FailuresTo(dest); failures > 0 && failures >= len(s.trialPoolLocked(now, network, sticky, true)) {
		return trialSpacing(failures)
	}
	return trialInterval
}

// heldForTrialLocked returns the destination of tag's UDP failure streak at
// the limit, if tag is the UDP selection, every failure of the run is a miss
// to that one destination, and no probe of tag started since the limit
// failed. A silent far end looks the same as a dead relay to a member that
// passes probes, so the run makes a trial to the destination due instead of
// a release.
func (s *MutableAutoSelect) heldForTrialLocked(tag, network string) (dest uint64, held bool) {
	if network != N.NetworkUDP || s.selected(N.NetworkUDP) != tag {
		return 0, false
	}
	st := s.streakLocked(tag, network)
	if !st.OneDestination || st.Count < consecutiveUserFailureLimit {
		return 0, false
	}
	if o := s.probeStartedSinceLocked(tag, st.LimitAt); o != nil && !o.success {
		return 0, false
	}
	return st.Dest, true
}

// trialMoveLocked returns the member a trial moves tag, network's
// selection, to at now, or "": as ledger.Book.TrialOf has it or, while tag is held
// for a trial (heldForTrialLocked), as ledger.Book.HeldMove has it. No probe
// of a held run's member since the limit has failed, so the far end answering
// through another member shows the relay at fault. byHold reports whether the hold's
// rule named the move: such a move stands in for a release.
func (s *MutableAutoSelect) trialMoveLocked(network, tag string, now time.Time) (member string, byHold bool) {
	dest, held := s.heldForTrialLocked(tag, network)
	if !held {
		return s.trialEvidenceLocked(network, now).Move, false
	}
	sel := s.selectionFor(network)
	st := s.streakLocked(tag, network)
	return s.detector.book.HeldMove(s.memberEvidenceLocked(tag), tag, streakNetFor(network), dest, st.LimitAt, sel.since, now)
}

// trialEvidenceLocked returns what the evidence says, at now, of trials for
// network's selection since it became the selection.
func (s *MutableAutoSelect) trialEvidenceLocked(network string, now time.Time) ledger.Trial {
	sel := s.selectionFor(network)
	tag := loadString(&sel.tag)
	return s.detector.book.TrialOf(s.memberEvidenceLocked(tag), tag, streakNetFor(network), sel.since, now)
}

// probesCantDecideLocked reports whether probes can't tell whether sticky,
// network's selection, alone is failing: its latest probe failed while no
// member it could move to has passed one since that probe started, or its
// failure streak is at the limit and every such member failed a probe since,
// while its own is still to come.
func (s *MutableAutoSelect) probesCantDecideLocked(network, sticky string) bool {
	now := time.Now()
	if s.latestProbeFailedLocked(sticky) {
		since := s.members[sticky].outcome.started
		pool := s.replacementPoolLocked(now, network, sticky)
		return len(pool) > 0 && !slices.ContainsFunc(pool, func(c rankedCandidate) bool { return s.passedSinceLocked(c.tag, since) })
	}
	since := s.streakSinceLocked(sticky, network)
	if since.IsZero() {
		return false
	}
	pool := s.replacementPoolLocked(now, network, sticky)
	return len(pool) > 0 && !slices.ContainsFunc(pool, func(c rankedCandidate) bool {
		o := s.currentOutcomeLocked(c.tag)
		return o == nil || o.success || o.completed.Before(since)
	})
}

// noteSelectionSetup records whether a setup on network through origin, the
// selection's, succeeded, and reports whether origin's membership still
// holds; if not, nothing is recorded, nor is it for a setup begun before the
// latest pause, wake or network change. A conn the device itself failed
// counts as a failed setup: trials stop until the next one succeeds.
func (s *MutableAutoSelect) noteSelectionSetup(origin connOrigin, network string, ok bool) bool {
	s.access.Lock()
	defer s.access.Unlock()
	if !s.originCurrentLocked(origin) {
		return false
	}
	if t := s.trialsLocked(network); t.owner == origin.owner() && s.detector.matchesGenerationLocked(origin.generation) && s.detector.setupInEraLocked(origin) {
		t.setupOK = ok
	}
	return true
}

// noteFailover reports whether alt's membership still holds, so a conn on
// network set up through it, failing over from the selection's origin,
// serves. For TCP it also confirms origin's member, with alt's as the
// replacement, if origin's membership still holds too and its setup began in
// the current era.
func (s *MutableAutoSelect) noteFailover(origin, alt connOrigin, network string) bool {
	s.access.Lock()
	defer s.access.Unlock()
	if !s.originCurrentLocked(alt) {
		return false
	}
	if network == N.NetworkTCP && s.confirmableLocked(origin) {
		s.requestFailureConfirmationLocked(origin.out.Tag(), alt.out.Tag(), origin.generation)
	}
	return true
}

// noteTrialOutcomeTo records the outcome of a trial conn on network through
// origin to dest, or to the TCP destination with destKey key, either unknown
// if empty, begun at started, at at; for one left unanswered, waiting for its
// response since waiting. It moves the selection as trialMoveLocked has it.
func (s *MutableAutoSelect) noteTrialOutcomeTo(origin connOrigin, network, dest string, key uint64, outcome ledger.Outcome, started, waiting, at time.Time) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.recordTrialOutcomeLocked(origin, network, dest, key, outcome, started, waiting, at) {
		s.reconcileLocked(network)
	}
}

// recordTrialOutcomeLocked is noteTrialOutcomeTo without acting on what the
// evidence then says, and reports whether the outcome counted: not for a
// selection that has since changed.
func (s *MutableAutoSelect) recordTrialOutcomeLocked(origin connOrigin, network, dest string, key uint64, outcome ledger.Outcome, started, waiting, at time.Time) bool {
	if !s.originCurrentLocked(origin) || !s.detector.matchesGenerationLocked(origin.generation) {
		return false
	}
	sel := origin.trialFor
	if s.selected(network) != sel.Tag || s.ownerLocked(sel.Tag) != sel || s.lateLocked(origin.out.Tag(), at) {
		return false
	}
	if outcome != ledger.Answered && !started.Before(s.selectionFor(network).since) {
		s.rememberRecoveryFailureLocked(origin.out.Tag(), network, started, at)
	}
	if origin.retry != nil {
		return false
	}
	id := destID(dest, key)
	s.detector.book.RecordTrial(ledger.Event{Member: origin.owner(), Net: streakNetFor(network), Outcome: outcome,
		Started: started, Waiting: waiting, At: at, Dest: id, TrialFor: sel}, time.Now())
	s.logTrialOutcomeLocked(network, origin.out.Tag(), sel.Tag, id, outcome)
	return true
}

// logTrialOutcomeLocked logs a trial of member's for sel, network's
// selection, that failed, with the spacing its failures impose, or whose answer
// to dest only made a move pending because the selection's misses are on
// another destination.
func (s *MutableAutoSelect) logTrialOutcomeLocked(network, member, sel string, dest uint64, outcome ledger.Outcome) {
	now := time.Now()
	ev := s.trialEvidenceLocked(network, now)
	if outcome != ledger.Answered {
		spacing := trialSpacing(ev.Failures())
		if heldDest, held := s.heldForTrialLocked(sel, network); held {
			spacing = s.heldTrialSpacingLocked(network, sel, heldDest, ev, now)
		}
		what := "failed"
		if outcome == ledger.Unanswered {
			what = "unanswered"
		}
		s.logger.Debug(network + " trial " + what + ": tag=" + member + " for=" + sel + " backoff=" + spacing.String())
		return
	}
	if move, _ := s.trialMoveLocked(network, sel, now); move == "" && ev.Pending == member &&
		!ev.Failed && ev.Misses >= consecutiveUserFailureLimit {
		msg := network + " trial pending: tag=" + member + " for=" + sel
		if id := logID(dest); id != "" {
			msg += " dest=" + id
		}
		s.logger.Debug(msg + " (misses on another destination)")
	}
}

// noteSelectionMissLocked acts on tag, if network's selection, having left a
// conn to dest, or for a failure to any destination if dest is "",
// unanswered or failed: a pending trial member takes the selection as
// trialMoveLocked has it. A UDP selection with a trial due and a member to try
// has its sessions stuck on dest closed, so an app holding one socket sets up
// a new session, which the trial takes.
func (s *MutableAutoSelect) noteSelectionMissLocked(network, tag, dest string) {
	if s.selected(network) != tag {
		return
	}
	now := time.Now()
	if move, byHold := s.trialMoveLocked(network, tag, now); move != "" {
		s.moveToTrialLocked(network, tag, move, byHold, false)
		return
	}
	if network == N.NetworkUDP {
		s.closeForTrialLocked(tag, dest, now)
	}
}

// closeForTrialLocked closes the UDP sessions of tag, the UDP selection,
// stuck past their grace on dest, or on any destination the trial due is for
// if dest is "", if a trial to it is due and a member to try exists.
func (s *MutableAutoSelect) closeForTrialLocked(tag, dest string, now time.Time) {
	if only, closes := s.closesForTrialLocked(tag, dest, now); closes {
		s.closeStuckUDPLocked(tag, dest, only, true)
	}
}

// closesForTrialLocked reports whether tag's UDP sessions stuck on dest, or,
// if dest is "", on any destination the trial due is for, close for a trial:
// tag is the UDP selection, a trial to dest is due, and a member to try
// exists. It returns the one destination a trial due only for it closes
// sessions to, or zero for any.
func (s *MutableAutoSelect) closesForTrialLocked(tag, dest string, now time.Time) (only uint64, closes bool) {
	if s.selected(N.NetworkUDP) != tag {
		return 0, false
	}
	only, due := s.trialDueForLocked(N.NetworkUDP, tag, now)
	if !due || only != 0 && dest != "" && destID(dest, 0) != only {
		return 0, false
	}
	return only, len(s.trialPoolLocked(now, N.NetworkUDP, tag, only != 0)) > 0
}

// trialPoolLocked returns the members a trial for sticky, network's
// selection, may go to: its replacement pool, without, for a held trial
// (heldForTrialLocked), last-resort members and the members the group is
// leaving: failing on UDP since their last answer, or within the hold-off of
// a release (heldOffLocked). A held trial stands in for a release of a
// selection that still passes its probes, so it isn't one of every regular
// member failing, and it shouldn't bounce the selection straight back to a
// member it just left; a release past its hold-off keeps no member from
// being tried.
func (s *MutableAutoSelect) trialPoolLocked(now time.Time, network, sticky string, held bool) []rankedCandidate {
	pool := s.replacementPoolLocked(now, network, sticky)
	if !held {
		return pool
	}
	return slices.DeleteFunc(pool, func(c rankedCandidate) bool {
		return c.lastResort || s.udpFailedSinceAnswerLocked(c.tag) || s.heldOffLocked(c.tag, network, now)
	})
}

// moveToTrialLocked moves network's selection from prev to tag, whose trial
// answered. A move a hold's rule named (trialMoveLocked's byHold) stands in
// for a release, so it starts the streak cooldown as one would. keepWaiting is
// as switchReason has it.
func (s *MutableAutoSelect) moveToTrialLocked(network, prev, tag string, byHold, keepWaiting bool) {
	if s.members[tag] == nil {
		return
	}
	if byHold {
		s.selectionFor(network).lastStreakSwitch = time.Now()
	}
	s.switchSelectionLocked(network, prev, tag, switchReason{text: "trial answered", released: true, keepWaiting: keepWaiting})
	// Its trial's setup succeeded, and an app may keep using that handle.
	s.trialsLocked(network).setupOK = true
}

func (e *decisionEngine) trialCandidate(next, first, preferred rankedCandidate, failed func(string) bool) rankedCandidate {
	if preferred.tag != first.tag || failed(next.tag) && !failed(preferred.tag) {
		return preferred
	}
	return next
}
