package autoselect

import (
	"fmt"
	"slices"
	"time"

	N "github.com/sagernet/sing/common/network"
)

// The ranking buffers are borrowed until the next ranking under the selector lock.
type decisionEngine struct {
	switchTolerance             time.Duration
	switchTolerancePercent      uint32
	softFailLimit               uint32
	scratchRanked, scratchSplit []rankedCandidate
}

func newDecisionEngine(cfg mutableAutoSelectConfig, hist historyParams) decisionEngine {
	return decisionEngine{switchTolerance: cfg.switchTolerance, switchTolerancePercent: cfg.switchTolerancePercent, softFailLimit: hist.softFailLimit}
}

type selectionAction uint8

const (
	chooseMember selectionAction = iota
	recoverHard
	recoverStreak
	recoverPastRetention
	holdStreak
)

type decision struct {
	action    selectionAction
	candidate rankedCandidate
	reason    switchReason
}

func (e *decisionEngine) selectMember(network, sticky string, pool, candidates []rankedCandidate,
	heldOff func(string) bool, releasePath func(rankedCandidate) string, freshDelay func(string) bool,
) decision {
	best := pool[0]
	if sticky == "" {
		return decision{candidate: best, reason: switchReason{text: fmt.Sprint(delayText(best.delayMs), ", ", best.demote)}}
	}
	current := best
	if sticky != best.tag {
		i := slices.IndexFunc(candidates, func(c rankedCandidate) bool { return c.tag == sticky })
		if i < 0 {
			return decision{action: chooseMember, candidate: best, reason: switchReason{text: "not a candidate"}}
		}
		current = candidates[i]
	}
	if current.demote == demoteHard && best.demote < demoteHard {
		return decision{action: recoverHard, candidate: current, reason: switchReason{text: "hard-demoted", released: true}}
	}
	var delay rankedCandidate
	streakOnly := func(c rankedCandidate) bool {
		return current.delayMs > 0 && c.delayMs == 0 && current.demote == demoteSoft && c.demote < current.demote &&
			current.streak >= consecutiveUserFailureLimit && current.userFails < e.softFailLimit
	}
	if best.tag != sticky {
		delay = delayContender(pool, sticky, heldOff)
		measured := best
		if heldOff(best.tag) {
			measured = delay
		}
		switch {
		case measured.tag != "" && (current.delayMs == 0) != (measured.delayMs == 0) && !streakOnly(measured) && !(current.delayMs > 0 && measured.probeFailed):
			return decision{candidate: measured, reason: switchReason{text: "unmeasured"}}
		case current.lastResort && !best.lastResort && best.demote <= current.demote:
			return decision{candidate: best, reason: switchReason{text: "last resort no longer needed"}}
		case current.demote > best.demote && e.pastRetention(current):
			return decision{action: recoverPastRetention, candidate: best, reason: switchReason{text: "failures past retention", released: true}}
		}
	}
	if current.demote >= best.demote {
		if path := releasePath(current); path != "" {
			return decision{action: recoverStreak, candidate: current, reason: switchReason{text: "consecutive failures, " + path, released: true}}
		}
	}
	if streakOnly(best) {
		return decision{action: holdStreak, candidate: current}
	}
	if delay.tag != "" && delay.delayMs > 0 && e.beatsOnDelay(delay.delayMs, current.delayMs) && !delay.probeFailed && delay.streak < consecutiveUserFailureLimit &&
		(network != N.NetworkTCP || delay.streak == 0 || e.beatsOnDelay(delay.latestMs, current.latestMs)) && freshDelay(delay.tag) {
		return decision{candidate: delay, reason: switchReason{text: fmt.Sprint("beaten on delay: ", delayText(delay.delayMs), " vs ", delayText(current.delayMs))}}
	}
	return decision{candidate: current}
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

// beatsOnDelay reports whether candidateMs improves on stickyMs by at least
// switchTolerance and by at least switchTolerancePercent of stickyMs.
func (e *decisionEngine) beatsOnDelay(candidateMs, stickyMs uint32) bool {
	if candidateMs >= stickyMs {
		return false
	}
	gain := uint64(stickyMs - candidateMs)
	return gain >= uint64(e.switchTolerance/time.Millisecond) &&
		gain*100 >= uint64(stickyMs)*uint64(e.switchTolerancePercent)
}

// pastRetention reports whether c has more than softFailLimit failures:
// applyStickiness then releases it as a selection, however fast it is.
func (e *decisionEngine) pastRetention(c rankedCandidate) bool {
	return c.userFails > e.softFailLimit
}
