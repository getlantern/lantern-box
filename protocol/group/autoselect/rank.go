package autoselect

import (
	"fmt"
	"slices"
	"strings"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

// stickLocked makes applyStickiness's winner network's selection, and
// returns it.
func (s *MutableAutoSelect) stickLocked(network string, pool, forNetwork []rankedCandidate) rankedCandidate {
	winner, why := s.applyStickiness(network, pool, forNetwork)
	if prev := s.selected(network); prev != winner.tag {
		now := time.Now()
		s.logger.Debug(network, " candidates: ", describeCandidates(forNetwork, func(tag string) bool { return s.heldOffLocked(tag, network, now) }))
		s.switchSelectionLocked(network, prev, winner.tag, why)
	}
	return winner
}

func (s *MutableAutoSelect) applyStickiness(network string, pool, forNetwork []rankedCandidate) (rankedCandidate, switchReason) {
	sticky := s.selected(network)
	now := time.Now()
	choice := s.decisions.selectMember(network, sticky, pool, forNetwork,
		func(tag string) bool { return s.heldOffLocked(tag, network, now) },
		func(c rankedCandidate) string { return s.streakReleaseDueLocked(network, c) },
		func(tag string) bool {
			return !s.probePendingLocked(tag) && !s.probedBeforeLocked(tag, s.selectionFor(network).releasedSince) && !s.delayReturnLocked(network, tag, time.Now())
		},
	)
	switch choice.action {
	case recoverHard:
		passed, hold := s.hardDemotionReleaseLocked(network, sticky, pool, forNetwork)
		if hold {
			s.logHoldLocked(network, sticky, holdHardDemotion, s.members[sticky].outcome.started, "")
			return choice.candidate, switchReason{}
		}
		if passed.tag != "" {
			s.selectionFor(network).releasedSince = s.members[sticky].outcome.started
			return passed, choice.reason
		}
		return s.recoveryChoiceLocked(sticky, network, time.Now(), pool[0], pool[1:], nil), choice.reason
	case recoverPastRetention:
		return s.recoveryChoiceLocked(sticky, network, now, pool[0], pool[1:], nil), choice.reason
	case recoverStreak:
		if replacement, ok := s.releaseForStreakLocked(network, pool, forNetwork, sticky); ok {
			return replacement, choice.reason
		}
		return choice.candidate, switchReason{}
	case holdStreak:
		s.logHoldLocked(network, sticky, holdStreakOnly, s.streakLocked(sticky, network).FirstAt, " best="+pool[0].tag)
	}
	return choice.candidate, choice.reason
}

// describeCandidates names the first few of ranked, in rank order, with what
// ranked them and whether heldOff holds them off, for a log line.
func describeCandidates(ranked []rankedCandidate, heldOff func(tag string) bool) string {
	const shown = 6
	var b strings.Builder
	for i, c := range ranked {
		if i == shown {
			fmt.Fprintf(&b, ", and %d more", len(ranked)-shown)
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s %s %s", c.tag, delayText(c.delayMs), c.demote)
		if c.streak > 0 {
			fmt.Fprintf(&b, " streak=%d", c.streak)
		}
		if c.probeFailed {
			b.WriteString(" probe-failed")
		}
		if heldOff(c.tag) {
			b.WriteString(" held-off")
		}
	}
	return b.String()
}

// switchReason is why a network's selection moved off its previous member.
type switchReason struct {
	text string
	// released means the previous member was released for failing, so its
	// stuck conns are closed.
	released bool
	// probesFailed means the release was confirmed by failed probes, so
	// every TCP conn the member hasn't answered is doomed, however briefly
	// it has waited.
	probesFailed bool
}

// switchSelectionLocked makes next network's selection in place of prev and
// logs why; a churn report is only actionable if the logs say which rule
// moved the group. The destinations that answered through a UDP selection
// pass to its successor.
func (s *MutableAutoSelect) switchSelectionLocked(network, prev, next string, why switchReason) {
	sel := s.selectionFor(network)
	sel.rankWait.reset()
	sel.tag.Store(next)
	sel.since = time.Now()
	sel.trials.retry = nil
	sel.fallbackFrom, sel.fallbackDest = ledger.Owner{}, 0
	if prev != "" && why.released && !s.detector.outageSuspectedLocked() {
		if m := s.members[prev]; m != nil {
			m.recoveryFailure[streakNetFor(network)] = sel.since
			sel.fallbackFrom = s.ownerLocked(prev)
			sel.fallbackDest = s.streakLocked(prev, network).Dest
		}
	}
	if network == N.NetworkTCP && prev != "" && !sel.lastStreakSwitch.IsZero() &&
		(why.released || sel.since.Sub(sel.lastStreakSwitch) < streakSwitchCooldown) {
		sel.lastStreakSwitch = sel.since
	}
	sel.heldLogged = heldLog{}
	n := streakNetFor(network)
	s.scheduler.notifyProbesLocked()
	if prev == "" {
		s.logger.Info(network + " select: " + next + " (" + why.text + ")")
		return
	}
	s.logger.Info(network + " switch: " + prev + " -> " + next + " (" + why.text + ")")
	s.detector.book.Switch(n, s.ownerLocked(prev), s.ownerLocked(next), sel.since, why.released)
	// A member released for failing has its stuck UDP sessions or doomed
	// TCP conns closed.
	switch {
	case !why.released:
	case network == N.NetworkUDP:
		s.closeStuckUDPLocked(prev, "", 0, true)
	case why.probesFailed:
		s.closeDoomedTCPLocked(prev, 0)
	default:
		s.closeDoomedTCPLocked(prev, dataplane.EarlyConfirmAfter)
	}
}

// clearSelectionLocked drops the selection of any network where it is tag.
// Unlike a switch it logs nothing and passes no destinations on, since tag is
// no longer a member.
func (s *MutableAutoSelect) clearSelectionLocked(tag string) {
	for i := range s.selections {
		if slot := &s.selections[i].tag; loadString(slot) == tag {
			s.selections[i].rankWait.reset()
			slot.Store("")
		}
	}
}

// demoteLevel ranks how cautious selection should be about a candidate.
// Ordering is load-bearing: rankLocked sorts on the integer value, so
// demoteClean must compare < demoteSoft < demoteLastResort < demoteHard for
// the tiers to land in the right order.
type demoteLevel uint8

func (l demoteLevel) String() string {
	switch l {
	case demoteClean:
		return "clean"
	case demoteSoft:
		return "soft"
	case demoteLastResort:
		return "last resort"
	default:
		return "hard"
	}
}

const (
	demoteClean      demoteLevel = iota
	demoteSoft                   // windowed user failures at the soft limit, or a failure streak at its limit
	demoteLastResort             // a lastResort member that isn't hard-demoted
	demoteHard                   // probe or windowed user failures at the hard limit (demoted), or a stuck probe
)

type rankedCandidate struct {
	outbound            A.Outbound
	tag                 string
	delayMs             uint32
	latestMs            uint32
	consecutiveFailures uint32
	demote              demoteLevel
	userFails           uint32
	streak              uint32
	// probeFailed is set when the member's latest probe failed.
	probeFailed     bool
	lastResort      bool
	hasRecoveryGate bool
}

// splitHealthyForLocked filters ranked to network and prefers ungated members
// before choosing the cleanest non-empty tier (clean, soft, last resort, hard).
// Gated members remain eligible only when no ungated member is available, or
// when every ungated member is hard-demoted and a gated one is not, so the gate
// never forces selection onto a member already known to be failing.
// forNetwork retains every eligible tier for stickiness.
//
// ranked must be sorted by demote level, as rankLocked returns it. Requires
// s.access; both returned slices alias s.decisions.scratchSplit.
func (s *MutableAutoSelect) splitHealthyForLocked(ranked []rankedCandidate, network string, now time.Time) (pool, forNetwork []rankedCandidate) {
	clear(s.decisions.scratchSplit)
	out := s.decisions.scratchSplit[:0]
	bumped, useLatest := false, false
	n := streakNetFor(network)
	sticky := s.selected(network)
	// Slower alternate probes during the wait cannot undo the failure that triggered it.
	failed := s.selectionFor(network).rankWait.failure
	for _, c := range ranked {
		if !slices.Contains(c.outbound.Network(), network) {
			continue
		}
		if failed != nil && c.tag == sticky && s.currentOutcomeLocked(sticky) == failed && !s.answeredSinceOnLocked(sticky, network, failed.started) {
			c.demote, bumped = demoteHard, true
		}
		st := s.detector.book.StreakOf(s.memberEvidenceLocked(c.tag), n, now)
		c.streak = uint32(st.Count)
		if n == ledger.TCP && c.tag == sticky && st.Count == 1 && st.FirstAt.Equal(s.selectionFor(network).firstMissAt) {
			useLatest = s.probationLocked(sticky, network).IsZero()
		}
		if n == ledger.UDP {
			// A held selection or misses to one destination may be a silent
			// far end; a member capped for the latter still leaves
			// (leavingUDPLocked), so its stuck sessions move.
			if _, held := s.heldForTrialLocked(c.tag, network); held || c.tag != sticky && st.OneDestination {
				c.streak = min(c.streak, consecutiveUserFailureLimit-1)
			}
		}
		if c.demote == demoteClean && c.streak >= consecutiveUserFailureLimit {
			c.demote, bumped = demoteSoft, true
		}
		out = append(out, c)
	}
	return s.decisions.tiers(out, bumped, useLatest)
}

// rankLocked requires s.access to be held.
func (s *MutableAutoSelect) rankLocked(now time.Time) []rankedCandidate {
	return s.decisions.rank(s.tags, s.hist, func(tag string) (rankedCandidate, bool) {
		state := s.members[tag]
		if state == nil {
			return rankedCandidate{}, false
		}
		beh := behaviorFor(state.outbound.Type())
		if beh.excludeFromPool {
			return rankedCandidate{}, false
		}
		c := rankedCandidate{outbound: state.outbound, tag: tag, lastResort: beh.lastResort}
		if h, ok := s.peekHistoryLocked(tag); ok {
			var failures int
			c.delayMs, c.consecutiveFailures, failures, c.hasRecoveryGate = h.snapshot(now, s.hist.userFailureWindow)
			c.latestMs = h.latestDelay()
			c.userFails = uint32(failures)
		} else if s.history != nil {
			if seed := s.history.Load(tag); seed != nil && !seedExpired(seed, now, s.cfg.maxPersistedAge) {
				c.delayMs, c.latestMs = seed.LastSuccessDelayMs, seed.LastSuccessDelayMs
				c.consecutiveFailures = seed.ConsecutiveFailures
				c.userFails = countUserFailuresInWindow(seed.UserFailures, now, s.hist.userFailureWindow)
			}
		}
		c.probeFailed = c.consecutiveFailures > 0 || s.latestProbeFailedOfLocked(tag, state)
		return c, true
	}, s.scheduler.stuckProbeLocked)
}

func (e *decisionEngine) rank(tags []string, hist historyParams, candidate func(string) (rankedCandidate, bool), stuck func(A.Outbound) bool) []rankedCandidate {
	clear(e.scratchRanked)
	out := e.scratchRanked[:0]
	// The two fastest measured regular members give each candidate its best alternative.
	var min1, min2 uint32
	for _, tag := range tags {
		c, ok := candidate(tag)
		if !ok {
			continue
		}
		out = append(out, c)
		if c.latestMs == 0 || c.lastResort {
			continue
		}
		switch {
		case min1 == 0 || c.latestMs < min1:
			min1, min2 = c.latestMs, min1
		case min2 == 0 || c.latestMs < min2:
			min2 = c.latestMs
		}
	}

	for i := range out {
		c := &out[i]
		var selfMs, bestAlt uint32
		// A last resort isn't rescued by the switch-penalty boost: the normal
		// hard threshold always applies to it.
		if c.latestMs > 0 && !c.lastResort {
			selfMs = c.latestMs
			bestAlt = min1
			if c.latestMs == min1 {
				bestAlt = min2
			}
		}
		hard, soft, _ := demoted(c.consecutiveFailures, c.userFails, selfMs, bestAlt, hist)
		switch {
		case hard || stuck(c.outbound):
			c.demote = demoteHard
		case c.lastResort:
			c.demote = demoteLastResort
		case soft:
			c.demote = demoteSoft
		}
	}
	e.scratchRanked = out
	slices.SortStableFunc(out, compareRanked)
	return out
}

// compareRanked orders a and b as rankedBefore does, ties equal.
func compareRanked(a, b rankedCandidate) int {
	switch {
	case rankedBefore(a, b):
		return -1
	case rankedBefore(b, a):
		return 1
	}
	return 0
}

func rankedBefore(a, b rankedCandidate) bool {
	if a.demote != b.demote {
		return a.demote < b.demote
	}
	// Within a tier (in practice demoteHard, the only one both share), a
	// regular member outranks a last resort whatever their delays.
	if a.lastResort != b.lastResort {
		return !a.lastResort
	}
	// An unmeasured member (delay 0) ranks after measured ones.
	if (a.delayMs == 0) != (b.delayMs == 0) {
		return a.delayMs != 0
	}
	// Among measured members, one whose latest probe failed ranks after
	// one whose latest passed, whatever their older delays: servers that
	// fail together often rank together.
	if a.probeFailed != b.probeFailed {
		return !a.probeFailed
	}
	return a.delayMs < b.delayMs
}

func (s *MutableAutoSelect) probePendingLocked(tag string) bool {
	state := s.members[tag]
	if state == nil {
		return false
	}
	// The attempt being accepted is still in flight but finalized.
	attempt := s.scheduler.inFlightProbes[state.outbound]
	return state.need != probeNotNeeded || attempt != nil && !attempt.finalized
}

func (s *MutableAutoSelect) replacementProbesPendingLocked(pool []rankedCandidate) bool {
	for _, c := range pool {
		if s.probePendingLocked(c.tag) {
			return true
		}
	}
	return false
}

// eligibleReplacementLocked requires membership, no recovery gate, and a
// passing latest probe, regardless of age.
func (s *MutableAutoSelect) eligibleReplacementLocked(now time.Time, tag string) bool {
	if state := s.members[tag]; state == nil || s.scheduler.stuckProbeLocked(state.outbound) {
		return false
	}
	h, ok := s.peekHistoryLocked(tag)
	if !ok {
		return false
	}
	delay, consec, _, gated := h.snapshot(now, s.hist.userFailureWindow)
	return delay > 0 && consec == 0 && !gated
}

func (s *MutableAutoSelect) findProbedReplacementLocked(now time.Time, pool []rankedCandidate, since time.Time) string {
	var above []string
	cleanUndecided := false
	for i, c := range pool {
		if c.demote == demoteClean {
			o := s.currentOutcomeLocked(c.tag)
			cleanUndecided = cleanUndecided || o == nil || o.completed.Before(since)
		} else if cleanUndecided {
			break
		}
		if s.eligibleReplacementLocked(now, c.tag) && s.passedSinceLocked(c.tag, since) {
			if !s.confirmedSwitchCoolingLocked(s.selected(N.NetworkTCP), now) && s.waitForRankLocked(N.NetworkTCP, since, above) {
				return ""
			}
			return s.recoveryChoiceLocked(s.selected(N.NetworkTCP), N.NetworkTCP, now, c, pool[i+1:], func(alt rankedCandidate) bool {
				return s.eligibleReplacementLocked(now, alt.tag) && s.passedHereSinceLocked(alt.tag, since)
			}).tag
		}
		if !c.hasRecoveryGate && !c.lastResort && s.probePendingLocked(c.tag) && !s.heldOffLocked(c.tag, N.NetworkTCP, now) {
			above = append(above, c.tag)
		}
	}
	return ""
}

// replacementPoolLocked returns the members network's selection could move
// to from tag, in rank order: network's healthiest tier after excluding tag,
// followed by its soft tier when that tier is clean, since a failed probe
// leaves a member clean. A member past softFailLimit is left out of that
// appended tier, since applyStickiness releases one to a cleaner tier at
// once; a pool that is itself the soft tier keeps it, as nothing cleaner
// exists to release it to. The result aliases scratch space reused by the
// next split.
func (s *MutableAutoSelect) replacementPoolLocked(now time.Time, network, tag string) []rankedCandidate {
	ranked := slices.DeleteFunc(s.rankLocked(now), func(c rankedCandidate) bool {
		return c.tag == tag
	})
	pool, forNetwork := s.splitHealthyForLocked(ranked, network, now)
	if len(pool) == 0 || pool[0].demote != demoteClean {
		return pool
	}
	n := len(pool)
	for n < len(forNetwork) && forNetwork[n].demote == demoteSoft {
		n++
	}
	soft := slices.DeleteFunc(forNetwork[len(pool):n], s.decisions.pastRetention)
	return forNetwork[:len(pool)+len(soft)]
}

func (e *decisionEngine) tiers(out []rankedCandidate, bumped, useLatest bool) ([]rankedCandidate, []rankedCandidate) {
	if useLatest {
		// A recent slowdown can justify a switch before the streak reaches its limit.
		for i := range out {
			out[i].delayMs = out[i].latestMs
		}
	}
	if bumped || useLatest {
		slices.SortStableFunc(out, compareRanked)
	}
	var ungated, ungatedUsable, gatedUsable bool
	for _, c := range out {
		usable := c.demote < demoteHard
		if c.hasRecoveryGate {
			gatedUsable = gatedUsable || usable
		} else {
			ungated = true
			ungatedUsable = ungatedUsable || usable
		}
	}
	if ungatedUsable || (ungated && !gatedUsable) {
		out = slices.DeleteFunc(out, func(c rankedCandidate) bool { return c.hasRecoveryGate })
	}
	e.scratchSplit = out
	for i := 1; i < len(out); i++ {
		if out[i].demote != out[0].demote {
			return out[:i], out
		}
	}
	return out, out
}
