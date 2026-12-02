package group

import (
	"fmt"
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
		passed, hold := s.hardDemotionReleaseLocked(sticky, pool)
		if hold {
			s.logHoldLocked(network, sticky, holdHardDemotion, s.probeMembers[sticky].outcome.started, "")
			return c, switchReason{}
		}
		if passed.tag != "" {
			best = passed
			s.selectionFor(network).releasedSince = s.probeMembers[sticky].outcome.started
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
	if prev == "" {
		s.logger.Info(network + " select: " + next + " (" + why.text + ")")
		return
	}
	s.logger.Info(network + " switch: " + prev + " -> " + next + " (" + why.text + ")")
	s.evidenceLocked().Switch(streakNetFor(network), s.ownerLocked(prev), s.ownerLocked(next), sel.since, why.released)
	// A member released for failing has its stuck UDP sessions or doomed
	// TCP conns closed.
	switch {
	case !why.released:
	case network == N.NetworkUDP:
		s.closeStuckUDPLocked(prev, "", 0, true)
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
	demoteSoft                   // window_count(userFailures) >= 1, hard threshold not reached
	demoteLastResort             // a lastResort member that isn't hard-demoted
	demoteHard                   // consecutive_failures or windowed user-failures at limit
)

type rankedCandidate struct {
	outbound  A.Outbound
	tag       string
	delayMs   uint32
	demote    demoteLevel
	userFails uint32
	streaks   [2]uint32
	// streak is streaks for the network splitHealthyForLocked filtered on.
	streak uint32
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
func (s *MutableAutoSelect) splitHealthyForLocked(ranked []rankedCandidate, network string) (pool, forNetwork []rankedCandidate) {
	clear(s.scratchSplit)
	out := s.scratchSplit[:0]
	bumped := false
	for _, c := range ranked {
		if !slices.Contains(c.outbound.Network(), network) {
			continue
		}
		c.streak = c.streaks[streakNetFor(network)]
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
	var nClean, nSoft, nLast int
	for _, c := range out {
		switch c.demote {
		case demoteClean:
			nClean++
		case demoteSoft:
			nSoft++
		case demoteLastResort:
			nLast++
		}
	}
	s.scratchSplit = out
	switch {
	case nClean > 0:
		return out[:nClean], out
	case nSoft > 0:
		return out[nClean : nClean+nSoft], out
	case nLast > 0:
		return out[nClean+nSoft : nClean+nSoft+nLast], out
	default:
		return out, out
	}
}

// preCandidate holds a member's pre-demotion state while rankLocked assembles
// the candidate set.
type preCandidate struct {
	o               A.Outbound
	tag             string
	state           *memberProbeState
	delayMs         uint32
	consec          uint32
	userFails       uint32
	streaks         [2]uint32
	lastResort      bool
	hasRecoveryGate bool
}

// rankLocked requires s.access to be held.
func (s *MutableAutoSelect) rankLocked(now time.Time) []rankedCandidate {
	clear(s.scratchPres)
	pres := s.scratchPres[:0]
	for _, tag := range s.tags {
		o, ok := s.members.Load(tag)
		if !ok {
			continue
		}
		beh := s.behavior(o.Type())
		if beh.excludeFromPool {
			continue
		}
		var (
			rawDelay        uint32
			consec          uint32
			userFails       uint32
			streaks         [2]uint32
			hasRecoveryGate bool
		)
		state := s.probeMembers[tag]
		book, evidence := s.evidenceLocked(), s.memberEvidenceOfLocked(tag, state)
		for n := range streaks {
			st := book.StreakOf(evidence, ledger.Net(n), now)
			streaks[n] = uint32(st.Count)
			// A UDP selection held for a trial isn't released for its
			// streak meanwhile, and another member isn't ranked down for
			// one destination's misses: either may be that far end gone
			// silent. The latter still leaves the member, so its sessions
			// stuck there move (leavingUDPLocked).
			if ledger.Net(n) == ledger.UDP {
				if _, held := s.heldForTrialLocked(tag, N.NetworkUDP); held || s.selected(N.NetworkUDP) != tag && st.OneDestination {
					streaks[n] = min(streaks[n], consecutiveUserFailureLimit-1)
				}
			}
		}
		if h, ok := s.peekHistoryLocked(tag); ok {
			lastDelay, c, uf, gated := h.snapshot(now, s.hist.userFailureWindow)
			rawDelay = lastDelay
			consec = c
			userFails = uint32(uf)
			hasRecoveryGate = gated
		} else if s.history != nil {
			if seed := s.history.Load(tag); seed != nil && !seedExpired(seed, now, s.cfg.maxPersistedAge) {
				rawDelay = seed.LastSuccessDelayMs
				consec = seed.ConsecutiveFailures
				userFails = countUserFailuresInWindow(seed.UserFailures, now, s.hist.userFailureWindow)
			}
		}
		pres = append(pres, preCandidate{o: o, tag: tag, state: state, delayMs: rawDelay, consec: consec, userFails: userFails, streaks: streaks, lastResort: beh.lastResort, hasRecoveryGate: hasRecoveryGate})
	}
	s.scratchPres = pres

	// Switch-penalty awareness: when deciding whether to hard-demote a
	// candidate, demoted() needs to see the best alternative's delay so
	// the rule can soften when the only fallback is much slower. A 0 delay
	// means never measured, so it doesn't participate. lastResort members
	// don't either: they are not an alternative a regular member competes
	// with.
	var min1, min2 uint32
	for _, p := range pres {
		if p.delayMs == 0 || p.lastResort {
			continue
		}
		switch {
		case min1 == 0 || p.delayMs < min1:
			min2 = min1
			min1 = p.delayMs
		case min2 == 0 || p.delayMs < min2:
			min2 = p.delayMs
		}
	}

	clear(s.scratchRanked)
	out := s.scratchRanked[:0]
	for _, p := range pres {
		// selfMs stays 0 for an unmeasured candidate, which demoted reads as
		// no boost.
		var selfMs, bestAlt uint32
		// A last resort isn't rescued by the switch-penalty boost: the normal
		// hard threshold always applies to it.
		if p.delayMs > 0 && !p.lastResort {
			selfMs = p.delayMs
			bestAlt = min1
			if p.delayMs == min1 {
				bestAlt = min2
			}
		}
		hard, soft, _ := demoted(p.consec, p.userFails, selfMs, bestAlt, s.hist)
		level := demoteClean
		switch {
		case hard || s.stuckProbeLocked(p.o):
			level = demoteHard
		case p.lastResort:
			level = demoteLastResort
		case soft:
			level = demoteSoft
		}
		out = append(out, rankedCandidate{outbound: p.o, tag: p.tag, delayMs: p.delayMs, demote: level, userFails: p.userFails, streaks: p.streaks, probeFailed: p.consec > 0 || s.latestProbeFailedOfLocked(p.tag, p.state), lastResort: p.lastResort, hasRecoveryGate: p.hasRecoveryGate})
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
	if state := s.probeMembers[tag]; state != nil && state.need != probeNotNeeded {
		return true
	}
	out, member := s.members.Load(tag)
	// The attempt being accepted is still in flight but finalized.
	attempt := s.inFlightProbes[out]
	return member && attempt != nil && !attempt.finalized
}

// replacementProbesPendingLocked reports whether a member TCP selection could
// move to from tag has a probe requested or running.
func (s *MutableAutoSelect) replacementProbesPendingLocked(tag string) bool {
	for _, c := range s.replacementPoolLocked(time.Now(), N.NetworkTCP, tag) {
		if s.probePendingLocked(c.tag) {
			return true
		}
	}
	return false
}

// eligibleReplacementLocked requires membership, no recovery gate, and a
// passing latest probe, regardless of age.
func (s *MutableAutoSelect) eligibleReplacementLocked(now time.Time, tag string) bool {
	if out, member := s.members.Load(tag); !member || s.stuckProbeLocked(out) {
		return false
	}
	h, ok := s.peekHistoryLocked(tag)
	if !ok {
		return false
	}
	delay, consec, _, gated := h.snapshot(now, s.hist.userFailureWindow)
	return delay > 0 && consec == 0 && !gated
}

// findProbedReplacementLocked returns the highest-ranked member of
// replacementPoolLocked whose latest probe passed no earlier than since and
// that has no recovery gate, or "" if there is none. A soft-demoted member is
// returned only once every clean one has a probe outcome since since.
func (s *MutableAutoSelect) findProbedReplacementLocked(now time.Time, network, excludeTag string, since time.Time) string {
	cleanUndecided := false
	for _, c := range s.replacementPoolLocked(now, network, excludeTag) {
		if c.demote == demoteClean {
			state := s.probeMembers[c.tag]
			cleanUndecided = cleanUndecided || state == nil || state.outcome == nil || state.outcome.completed.Before(since)
		} else if cleanUndecided {
			break
		}
		if s.eligibleReplacementLocked(now, c.tag) && s.passedSinceLocked(c.tag, since) {
			return c.tag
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
	pool, forNetwork := s.splitHealthyForLocked(ranked, network)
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
