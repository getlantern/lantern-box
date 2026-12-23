package autoselect

import (
	"slices"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/internal/probe"
)

func (s *MutableAutoSelect) failedProtocolLocked(tag string) string {
	m := s.members[tag]
	if m == nil || s.detector.outageSuspectedLocked() || s.paused() || s.afterOutage.tag == tag {
		return ""
	}
	if p := s.pendingConfirmedFailure; p.tag == tag && p.outagePassed != "" {
		return ""
	}
	return m.outbound.Type()
}

func (s *MutableAutoSelect) rememberRecoveryFailureLocked(tag, network string, started, at time.Time) {
	if !s.detector.inEraLocked(started) || s.detector.outageEvidenceLocked(started) || s.answeredSinceOnLocked(tag, network, started) {
		return
	}
	m, n := s.members[tag], streakNetFor(network)
	if at.After(m.recoveryFailure[n]) {
		m.recoveryFailure[n] = at
	}
}

func (s *MutableAutoSelect) failedRecoveryLocked(tag, network string, cutoff time.Time) bool {
	m := s.members[tag]
	if m == nil {
		return false
	}
	if network == N.NetworkTCP && !m.lastFreeze.IsZero() && !m.lastFreeze.Before(cutoff) && s.detector.inEraLocked(m.lastFreeze) {
		return true
	}
	at := m.recoveryFailure[streakNetFor(network)]
	return !at.IsZero() && !at.Before(cutoff) && s.detector.inEraLocked(at) && !s.answeredSinceOnLocked(tag, network, at)
}

// delayReturnLocked reports whether recent failures rule out a switch based on latency alone.
func (s *MutableAutoSelect) delayReturnLocked(network, tag string, now time.Time) bool {
	sel := s.selectionFor(network)
	from := sel.fallbackFrom
	if from.Tag == "" || now.Sub(sel.since) >= streakSwitchCooldown || s.detector.outageEvidenceLocked(sel.since) ||
		from != s.ownerLocked(from.Tag) || s.answeredSinceOnLocked(tag, network, sel.since) {
		return false
	}
	if network == N.NetworkTCP && sel.fallbackDest != 0 {
		st := s.streakLocked(tag, network)
		if st.Dest == sel.fallbackDest && s.sameSilentDestinationLocked(from, st) {
			selected := s.ownerLocked(s.selected(network))
			if at := s.detector.book.LastDestinationAnswer(selected, streakNetFor(network), st.Dest); !at.Before(sel.since) {
				return true
			}
		}
	}
	protocol := s.failedProtocolLocked(from.Tag)
	candidate, current := s.members[tag], s.members[s.selected(network)]
	if protocol == "" || candidate == nil || current == nil || candidate.outbound.Type() != protocol ||
		current.outbound.Type() == protocol {
		return false
	}
	cutoff := s.detector.recoveryCutoffLocked(sel.since)
	for other, m := range s.members {
		if other != from.Tag && other != current.outbound.Tag() && m.outbound.Type() == protocol && s.failedRecoveryLocked(other, network, cutoff) {
			return true
		}
	}
	return false
}

func (s *MutableAutoSelect) failedProtocolsLocked(tag, network, protocol string, cutoff time.Time) map[string]bool {
	var failed map[string]bool
	var prior bool
	for name, m := range s.members {
		if name == tag || !slices.Contains(m.outbound.Network(), network) {
			continue
		}
		typ := m.outbound.Type()
		if beh := behaviorFor(typ); typ == "" || beh.excludeFromPool || beh.lastResort {
			continue
		}
		if s.failedRecoveryLocked(name, network, cutoff) {
			prior = true
		} else if !s.recentFailureLocked(name, network, cutoff) {
			continue
		}
		if failed == nil {
			failed = map[string]bool{protocol: true}
		}
		failed[typ] = true
	}
	if !prior && len(failed) != 1 {
		return nil
	}
	return failed
}

func (s *MutableAutoSelect) recentFailureLocked(tag, network string, cutoff time.Time) bool {
	if o := s.currentOutcomeLocked(tag); o != nil && !o.success && !o.started.Before(cutoff) && s.detector.inEraLocked(o.started) &&
		s.detector.matchesGenerationLocked(o.generation) && !s.answeredSinceOnLocked(tag, network, o.started) {
		return true
	}
	st := s.streakLocked(tag, network)
	return st.Count >= consecutiveUserFailureLimit && !st.LastAt.Before(cutoff) && s.detector.inEraLocked(st.FirstStarted)
}

// recoveryChoiceLocked favors a different protocol only after corroborating
// failures or an unsuccessful fallback.
func (s *MutableAutoSelect) recoveryChoiceLocked(
	tag, network string, now time.Time,
	best rankedCandidate, rest []rankedCandidate, eligible func(rankedCandidate) bool,
) rankedCandidate {
	if len(rest) == 0 || best.demote >= demoteLastResort || best.lastResort || best.hasRecoveryGate {
		return best
	}
	protocol := s.failedProtocolLocked(tag)
	if protocol == "" {
		return best
	}
	cutoff := s.detector.recoveryCutoffLocked(now)
	tried := s.failedRecoveryLocked(best.tag, network, cutoff)
	if !tried {
		if at, _ := s.detector.book.LastAnswer(s.ownerLocked(best.tag), streakNetFor(network)); at.After(cutoff) && s.detector.inEraLocked(at) {
			return best
		}
	}
	failed := s.failedProtocolsLocked(tag, network, protocol, cutoff)
	if len(failed) == 0 || !tried && !failed[best.outbound.Type()] {
		return best
	}
	return s.decisions.recoveryChoice(best, rest, tried, failed, func(c rankedCandidate) bool {
		return c.tag != tag && !s.failedRecoveryLocked(c.tag, network, cutoff) && !s.heldOffLocked(c.tag, network, now) &&
			!s.probePendingLocked(c.tag) && (eligible == nil || eligible(c))
	})
}

type recoveryProbes struct {
	tags     []string
	protocol string
	tier     demoteLevel
}

// addLocked preserves the first choice and can move a different protocol
// into the last slot of the first batch without crossing health tiers.
func (p *recoveryProbes) addLocked(s *MutableAutoSelect, tag, network string, c rankedCandidate) {
	width := min(maxReplacementProbes, s.probeLimit())
	p.tags = append(p.tags, c.tag)
	if width < 2 || len(p.tags) < width {
		return
	}
	if len(p.tags) == width {
		protocol := s.failedProtocolLocked(tag)
		if protocol == "" {
			return
		}
		for _, t := range p.tags {
			if s.members[t].outbound.Type() != protocol {
				return
			}
		}
		p.protocol, p.tier = protocol, c.demote
		return
	}
	if p.protocol == "" || c.demote != p.tier || c.demote >= demoteLastResort {
		p.protocol = ""
		return
	}
	typ := c.outbound.Type()
	if typ == "" || typ == p.protocol || c.probeFailed || c.hasRecoveryGate || c.lastResort ||
		s.heldOffLocked(c.tag, network, time.Now()) || probe.ValidateURL(s.probeURLForLocked(c.tag)) != nil {
		return
	}
	copy(p.tags[width:], p.tags[width-1:])
	p.tags[width-1] = c.tag
	p.protocol = ""
}

func (p *recoveryProbes) addBoundedLocked(s *MutableAutoSelect, tag, network string, c rankedCandidate) bool {
	p.addLocked(s, tag, network, c)
	if len(p.tags) < maxReplacementProbes {
		return false
	}
	p.tags = p.tags[:maxReplacementProbes]
	return p.protocol == ""
}

func (e *decisionEngine) recoveryChoice(best rankedCandidate, rest []rankedCandidate, tried bool, failed map[string]bool, eligible func(rankedCandidate) bool) rankedCandidate {
	for _, c := range rest {
		if c.demote != best.demote || c.probeFailed && !best.probeFailed || c.delayMs == 0 && best.delayMs != 0 {
			break
		}
		if c.lastResort || c.hasRecoveryGate || c.streak > best.streak || !eligible(c) {
			continue
		}
		if tried {
			best, tried = c, false
		}
		if typ := c.outbound.Type(); typ == "" || failed[typ] {
			continue
		}
		if c.delayMs >= best.delayMs && c.delayMs-best.delayMs <= 200 && uint64(c.delayMs) <= 3*uint64(best.delayMs) {
			return c
		}
		break
	}
	return best
}
