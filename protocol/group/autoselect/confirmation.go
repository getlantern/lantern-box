package autoselect

import (
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/internal/probe"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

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

// confirmShortWaitsLocked confirms o's member, the TCP selection, for waits
// that only together amount to a slow response, unless a confirmation is
// pending or its latest probe failed. It ignores the cooldown of other early
// confirmations but runs at most once per earlyConfirmCooldown itself, however
// many destinations go unanswered.
func (s *MutableAutoSelect) confirmShortWaitsLocked(o connOrigin, now time.Time) {
	tag := o.out.Tag()
	state := s.members[tag]
	if state.confirmationPending || s.latestProbeFailedLocked(tag) || now.Sub(state.shortWaitsConfirmedAt) < earlyConfirmCooldown {
		return
	}
	state.shortWaitsConfirmedAt = now
	s.requestFailureConfirmationLocked(tag, "", o.generation)
}

// rearmConfirmationLocked confirms tag again after a failed confirmation,
// while tag is still the TCP selection.
func (s *MutableAutoSelect) rearmConfirmationLocked(tag, replacement string) {
	state := s.members[tag]
	if s.selected(N.NetworkTCP) != tag || s.detector.outageSuspectedLocked() {
		// No second confirmation will conclude to clear the strike.
		state.firstConfirmFailedAt = time.Time{}
		return
	}
	s.requestProbesLocked([]string{tag}, probeForced, false)
	state.confirmationPending = true
	state.confirmSequence = s.scheduler.nextSequenceLocked()
	state.replacement = replacement
	s.dispatchProbesLocked()
}

// maxReplacementProbes bounds the members probed as replacements at a time.
const maxReplacementProbes = 3

// probeTCPReplacementsLocked reports whether any replacements needed a fresh probe.
func (s *MutableAutoSelect) probeTCPReplacementsLocked(tag string, since time.Time) bool {
	return s.probeReplacementsLocked(s.replacementPoolLocked(time.Now(), N.NetworkTCP, tag), since)
}

func (s *MutableAutoSelect) probeReplacementsLocked(pool []rankedCandidate, since time.Time) bool {
	var requested recoveryProbes
	tag := s.selected(N.NetworkTCP)
	for _, c := range pool {
		if o := s.currentOutcomeLocked(c.tag); o != nil && !o.completed.Before(since) {
			continue
		}
		if requested.addBoundedLocked(s, tag, N.NetworkTCP, c) {
			break
		}
	}
	s.forceProbesLocked(requested.tags...)
	return len(requested.tags) > 0
}

// forceProbesLocked probes tags now, if there are any, taking free slots in
// their order.
func (s *MutableAutoSelect) forceProbesLocked(tags ...string) {
	// requestProbesLocked reads nil as every member.
	if len(tags) == 0 {
		return
	}
	s.requestProbesLocked(tags, probeForced, false)
	s.scheduler.queueForcedLocked(tags, s.members)
	s.dispatchProbesLocked()
}

// confirmDestinationFailure confirms origin's member, the TCP selection,
// after it failed to reach a destination, unless it passed a probe within
// dataplane.FreshnessWindow, so a run of such failures on a member that passes
// costs at most one probe in that time: a server that can reach nothing
// fails every destination alike, and only its probe tells it from a
// destination that is down.
func (s *MutableAutoSelect) confirmDestinationFailure(origin connOrigin) {
	s.access.Lock()
	defer s.access.Unlock()
	tag := origin.out.Tag()
	if s.confirmableLocked(origin) && !s.passedSinceLocked(tag, time.Now().Add(-dataplane.FreshnessWindow)) {
		s.requestFailureConfirmationLocked(tag, "", origin.generation)
	}
}

// confirmableLocked reports whether origin's member is current and its setup
// began in the current era.
func (s *MutableAutoSelect) confirmableLocked(origin connOrigin) bool {
	return s.originCurrentLocked(origin) && s.detector.setupInEraLocked(origin)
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
	if s.isClosed() || s.paused() || !s.detector.matchesGenerationLocked(generation) || s.selected(N.NetworkTCP) != tag ||
		s.detector.outageSuspectedLocked() {
		return
	}
	state := s.members[tag]
	if state == nil || behaviorFor(state.outbound.Type()).excludeFromPool || probe.ValidateURL(s.probeURLForLocked(tag)) != nil {
		return
	}
	s.requestProbesLocked([]string{tag}, probeForced, false)
	// A repeat request keeps the pending boundary, or repeated failures could
	// keep a running confirmation from ever satisfying it.
	if !state.confirmationPending {
		state.confirmationPending = true
		state.confirmSequence = s.scheduler.nextSequenceLocked()
		state.replacement = replacement
	} else if replacement != "" {
		state.replacement = replacement
	}
	s.dispatchProbesLocked()
}
