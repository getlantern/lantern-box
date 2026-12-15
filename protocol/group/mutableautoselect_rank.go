package group

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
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

// applyStickiness applies switch-tolerance hysteresis between the sticky tag
// and best, the pool's preferred candidate. It looks for the sticky tag
// across every demotion tier, not just the pool, so soft demotion still goes
// through the normal comparison instead of looking like removal, and it is
// kept no further than pastRetention allows. A winner other than a set
// sticky tag comes with why it replaces it. Caller must hold s.access.
func (s *MutableAutoSelect) applyStickiness(
	network string,
	pool []rankedCandidate,
	forNetwork []rankedCandidate,
) (winner rankedCandidate, why switchReason) {
	best := pool[0]
	sticky := s.selected(network)
	if sticky == "" {
		return best, switchReason{text: fmt.Sprint(delayText(best.delayMs), ", ", best.demote)}
	}
	if sticky == best.tag {
		// Ranking first among its tier says nothing about a selection whose
		// traffic keeps failing.
		if path := s.streakReleaseDueLocked(network, best); path != "" {
			if replacement, ok := s.releaseForStreakLocked(network, pool, forNetwork, sticky); ok {
				return replacement, switchReason{text: "consecutive failures, " + path, released: true}
			}
		}
		return best, switchReason{}
	}
	idx := slices.IndexFunc(forNetwork, func(c rankedCandidate) bool {
		return c.tag == sticky
	})
	if idx < 0 {
		return best, switchReason{text: "not a candidate"}
	}
	c := forNetwork[idx]
	// A measured selection soft-demoted only by its failure streak is
	// released through the streak's safeguards, not to an unmeasured member
	// m at once.
	streakOnlyFor := func(m rankedCandidate) bool {
		return c.delayMs > 0 && m.delayMs == 0 && c.demote == demoteSoft && m.demote < c.demote &&
			c.streak >= consecutiveUserFailureLimit && c.userFails < s.hist.softFailLimit
	}
	streakOnly := streakOnlyFor(best)
	if c.demote == demoteHard && best.demote < demoteHard {
		passed, hold := s.hardDemotionReleaseLocked(network, sticky, pool, forNetwork)
		if hold {
			s.logHoldLocked(network, sticky, holdHardDemotion, s.members[sticky].outcome.started, "")
			return c, switchReason{}
		}
		if passed.tag != "" {
			best = passed
			s.selectionFor(network).releasedSince = s.members[sticky].outcome.started
		}
	}
	var path string
	releaseDue := func() bool {
		path = s.streakReleaseDueLocked(network, c)
		return path != ""
	}
	now := time.Now()
	delay := delayContender(pool, sticky, func(tag string) bool { return s.heldOffLocked(tag, network, now) })
	// Nor is a member within a hold-off taken for being measured where the
	// selection isn't, or the other way round.
	unmeasured := best
	if s.heldOffLocked(best.tag, network, now) {
		unmeasured = delay
	}
	switch {
	// Before the measurement comparison: a hard-demoted selection's release
	// closes its stuck conns whatever either member's delay.
	case c.demote == demoteHard && best.demote < demoteHard:
		return best, switchReason{text: "hard-demoted", released: true}
	case unmeasured.tag != "" && (c.delayMs == 0) != (unmeasured.delayMs == 0) && !streakOnlyFor(unmeasured) &&
		!(c.delayMs > 0 && unmeasured.probeFailed):
		// The tolerance comparison only means something between two real
		// measurements: delayMs 0 means never measured, and comparing it with
		// a real delay would let a never-probed sticky's 0ms retain it.
		// rankLocked already sorts measured members first, so defer to it.
		// A measured selection isn't given up as unmeasured for a cleaner
		// member whose latest probe failed.
		return unmeasured, switchReason{text: "unmeasured"}
	case c.lastResort && !best.lastResort && best.demote <= c.demote:
		return best, switchReason{text: "last resort no longer needed"}
	case c.demote > best.demote && s.pastRetention(c):
		return best, switchReason{text: "failures past retention", released: true}
	case c.demote >= best.demote && releaseDue():
		if replacement, ok := s.releaseForStreakLocked(network, pool, forNetwork, sticky); ok {
			return replacement, switchReason{text: "consecutive failures, " + path, released: true}
		}
		return c, switchReason{}
	case streakOnly:
		s.logHoldLocked(network, sticky, holdStreakOnly, s.streakLocked(sticky, network).FirstAt, " best="+best.tag)
		return c, switchReason{}
	case s.beatsOnDelayLocked(network, delay, c):
		return delay, switchReason{text: fmt.Sprint("beaten on delay: ", delayText(delay.delayMs), " vs ", delayText(c.delayMs))}
	default:
		return c, switchReason{}
	}
}

// delayContender returns the member of pool that may win network's
// selection from sticky on delay: the best member ranked above sticky that
// isn't within a hold-off (heldOff), as one whose probes may pass while its
// traffic fails isn't a contender; or one with an empty tag if there is none.
// A member ranked below sticky never contends, though it may measure faster,
// as an unmeasured one's 0ms does.
func delayContender(pool []rankedCandidate, sticky string, heldOff func(tag string) bool) rankedCandidate {
	for _, c := range pool {
		if c.tag == sticky {
			break
		}
		if !heldOff(c.tag) {
			return c
		}
	}
	return rankedCandidate{}
}

// beatsOnDelayLocked reports whether d beats c, network's selection, on
// delay with evidence that says how d would serve now. An unmeasured d
// doesn't, as its 0ms is no delay; nor does a delay from before d's latest,
// failed probe, one of a member whose traffic keeps failing, one being
// probed again, or one measured before the failure that last released a
// hard-demoted selection.
func (s *MutableAutoSelect) beatsOnDelayLocked(network string, d, c rankedCandidate) bool {
	return d.tag != "" && d.delayMs > 0 && s.beatsOnDelay(d.delayMs, c.delayMs) && !d.probeFailed && d.streak < consecutiveUserFailureLimit &&
		!s.probePendingLocked(d.tag) && !s.probedBeforeLocked(d.tag, s.selectionFor(network).releasedSince)
}

// beatsOnDelay reports whether candidateMs improves on stickyMs by at least
// switchTolerance and by at least switchTolerancePercent of stickyMs.
func (s *MutableAutoSelect) beatsOnDelay(candidateMs, stickyMs uint32) bool {
	if candidateMs >= stickyMs {
		return false
	}
	gain := uint64(stickyMs - candidateMs)
	return gain >= uint64(s.cfg.switchTolerance/time.Millisecond) &&
		gain*100 >= uint64(stickyMs)*uint64(s.cfg.switchTolerancePercent)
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
	sel.tag.Store(next)
	sel.since = time.Now()
	sel.heldLogged = heldLog{}
	// The releases of the selection before are over, and dials waiting on
	// them go ahead. A setup pending through prev rechecks whether prev, no
	// longer the selection, now counts as failing (failedSinceLocked).
	n := streakNetFor(network)
	maps.DeleteFunc(s.releaseAnchors, func(key releaseKey, _ releaseAnchor) bool { return key.network == n })
	s.notifyProbesLocked()
	if prev == "" {
		s.logger.Info(network + " select: " + next + " (" + why.text + ")")
		return
	}
	s.logger.Info(network + " switch: " + prev + " -> " + next + " (" + why.text + ")")
	s.evidenceLocked().Switch(n, s.ownerLocked(prev), s.ownerLocked(next), sel.since, why.released)
	// A member released for failing has its stuck UDP sessions or doomed
	// TCP conns closed.
	switch {
	case !why.released:
	case network == N.NetworkUDP:
		s.closeStuckUDPLocked(prev, "", 0, true)
	case why.probesFailed:
		s.closeDoomedTCPLocked(prev, 0)
	default:
		s.closeDoomedTCPLocked(prev, earlyConfirmAfter)
	}
}

// clearSelectionLocked drops the selection of any network where it is tag.
// Unlike a switch it logs nothing and passes no destinations on, since tag is
// no longer a member.
func (s *MutableAutoSelect) clearSelectionLocked(tag string) {
	for i := range s.selections {
		if slot := &s.selections[i].tag; loadString(slot) == tag {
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
// s.access; both returned slices alias s.scratchSplit.
func (s *MutableAutoSelect) splitHealthyForLocked(ranked []rankedCandidate, network string, now time.Time) (pool, forNetwork []rankedCandidate) {
	clear(s.scratchSplit)
	out := s.scratchSplit[:0]
	bumped := false
	n := streakNetFor(network)
	sticky := s.selected(network)
	for _, c := range ranked {
		if !slices.Contains(c.outbound.Network(), network) {
			continue
		}
		st := s.evidenceLocked().StreakOf(s.memberEvidenceLocked(c.tag), n, now)
		c.streak = uint32(st.Count)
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
	if bumped {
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
	s.scratchSplit = out
	for i := 1; i < len(out); i++ {
		if out[i].demote != out[0].demote {
			return out[:i], out
		}
	}
	return out, out
}

// rankLocked requires s.access to be held.
func (s *MutableAutoSelect) rankLocked(now time.Time) []rankedCandidate {
	clear(s.scratchRanked)
	out := s.scratchRanked[:0]
	// The two fastest measured regular members give each candidate its best alternative.
	var min1, min2 uint32
	for _, tag := range s.tags {
		state := s.members[tag]
		if state == nil {
			continue
		}
		beh := s.behaviorOf(state.outbound)
		if beh.excludeFromPool {
			continue
		}
		c := rankedCandidate{outbound: state.outbound, tag: tag, lastResort: beh.lastResort}
		if h, ok := s.peekHistoryLocked(tag); ok {
			var failures int
			c.delayMs, c.consecutiveFailures, failures, c.hasRecoveryGate = h.snapshot(now, s.hist.userFailureWindow)
			c.userFails = uint32(failures)
		} else if s.history != nil {
			if seed := s.history.Load(tag); seed != nil && !seedExpired(seed, now, s.cfg.maxPersistedAge) {
				c.delayMs = seed.LastSuccessDelayMs
				c.consecutiveFailures = seed.ConsecutiveFailures
				c.userFails = countUserFailuresInWindow(seed.UserFailures, now, s.hist.userFailureWindow)
			}
		}
		c.probeFailed = c.consecutiveFailures > 0 || s.latestProbeFailedOfLocked(tag, state)
		out = append(out, c)
		if c.delayMs == 0 || c.lastResort {
			continue
		}
		switch {
		case min1 == 0 || c.delayMs < min1:
			min1, min2 = c.delayMs, min1
		case min2 == 0 || c.delayMs < min2:
			min2 = c.delayMs
		}
	}

	for i := range out {
		c := &out[i]
		var selfMs, bestAlt uint32
		// A last resort isn't rescued by the switch-penalty boost: the normal
		// hard threshold always applies to it.
		if c.delayMs > 0 && !c.lastResort {
			selfMs = c.delayMs
			bestAlt = min1
			if c.delayMs == min1 {
				bestAlt = min2
			}
		}
		hard, soft, _ := demoted(c.consecutiveFailures, c.userFails, selfMs, bestAlt, s.hist)
		switch {
		case hard || s.stuckProbeLocked(c.outbound):
			c.demote = demoteHard
		case c.lastResort:
			c.demote = demoteLastResort
		case soft:
			c.demote = demoteSoft
		}
	}
	s.scratchRanked = out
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

// probePendingLocked reports whether tag has a probe requested or running.
func (s *MutableAutoSelect) probePendingLocked(tag string) bool {
	state := s.members[tag]
	return state != nil && (state.need != probeNotNeeded || s.runningProbeLocked(tag) != nil)
}

// runningProbeLocked returns tag's probe attempt still running, or nil. The
// attempt being accepted is still in flight but finalized, so not running.
func (s *MutableAutoSelect) runningProbeLocked(tag string) *probeAttempt {
	state := s.members[tag]
	if state == nil {
		return nil
	}
	if attempt := s.inFlightProbes[state.outbound]; attempt != nil && !attempt.finalized {
		return attempt
	}
	return nil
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
	if state := s.members[tag]; state == nil || s.stuckProbeLocked(state.outbound) {
		return false
	}
	h, ok := s.peekHistoryLocked(tag)
	if !ok {
		return false
	}
	delay, consec, _, gated := h.snapshot(now, s.hist.userFailureWindow)
	return delay > 0 && consec == 0 && !gated
}

// findProbedReplacementLocked returns the highest-ranked member of pool,
// the members the TCP selection could move to, whose latest probe passed
// no earlier than since and that has no recovery gate, or "" if there is none
// or, with waiting set, awaitHigherRankedLocked holds it back. A soft-demoted
// member is returned only once every clean one has a probe outcome since
// since.
func (s *MutableAutoSelect) findProbedReplacementLocked(now time.Time, pool []rankedCandidate, since time.Time) (tag string, waiting bool) {
	cleanUndecided := false
	var above []string
	for _, c := range pool {
		o := s.currentOutcomeLocked(c.tag)
		undecided := o == nil || o.completed.Before(since)
		if c.demote == demoteClean {
			cleanUndecided = cleanUndecided || undecided
		} else if cleanUndecided {
			break
		}
		if s.eligibleReplacementLocked(now, c.tag) && s.passedSinceLocked(c.tag, since) {
			if s.awaitHigherRankedLocked(above, N.NetworkTCP, since, false) {
				return "", true
			}
			return c.tag, false
		}
		if undecided {
			above = append(above, c.tag)
		}
	}
	return "", false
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
	soft := slices.DeleteFunc(forNetwork[len(pool):n], s.pastRetention)
	return forNetwork[:len(pool)+len(soft)]
}

// pastRetention reports whether c has more than softFailLimit failures:
// applyStickiness then releases it as a selection, however fast it is.
func (s *MutableAutoSelect) pastRetention(c rankedCandidate) bool {
	return c.userFails > s.hist.softFailLimit
}
