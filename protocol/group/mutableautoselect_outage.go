package group

import (
	"slices"
	"time"

	N "github.com/sagernet/sing/common/network"
)

// suspectOutageLocked holds off confirmations until an answer or a passing
// probe: probing on through an outage only piles up failures that
// hard-demote every member. evidence is when the failures that led here
// began; traffic that showed the network up since (networkUpAt) means no
// outage.
func (s *MutableAutoSelect) suspectOutageLocked(evidence time.Time) {
	if !s.networkUpAt.Before(evidence) {
		return
	}
	if s.outageSince.IsZero() {
		s.outageSince, s.outageEvidence = time.Now(), evidence
		s.armOutageRecheckLocked()
		s.logger.Info("no member reachable: holding off confirmations")
		// Those failures were the network's, not the members'; left counted
		// they hard-demote members that still work, or release a selection
		// once the outage ends.
		s.evidenceLocked().SetOutage(true, time.Time{})
		now := time.Now()
		for tag, h := range s.histories {
			if h.forgiveProbeFailures(evidence) && s.history != nil {
				s.history.Store(tag, h.toTagHistory(now, s.hist))
			}
		}
	}
}

func (s *MutableAutoSelect) outageSuspectedLocked() bool {
	return !s.outageSince.IsZero()
}

// armOutageRecheckLocked probes, while an outage is suspected and background
// probing runs, the TCP selection and the members it would move to, a few at
// a time in turn: every outageRecheckInterval for the suspicion's first
// outageRecheckSteady, then at twice the previous wait, up to
// outageRecheckMax. Their failures are forgiven, and a pass ends the
// suspicion. A pause stops it and probing going idle ends it; waking and
// probing resuming arm it again from outageRecheckInterval, as a new
// suspicion does.
func (s *MutableAutoSelect) armOutageRecheckLocked() {
	s.armOutageRecheckAfterLocked(outageRecheckInterval)
}

func (s *MutableAutoSelect) armOutageRecheckAfterLocked(delay time.Duration) {
	if s.outageRecheck != nil {
		s.outageRecheck.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		s.access.Lock()
		defer s.access.Unlock()
		// One already firing when a later arm replaced it leaves it be.
		if s.outageRecheck != timer || s.isClosed() || s.paused() || !s.probing || !s.outageSuspectedLocked() {
			return
		}
		sticky := s.selected(N.NetworkTCP)
		var tags []string
		if sticky != "" {
			tags = append(tags, sticky)
		}
		pool := s.replacementPoolLocked(time.Now(), N.NetworkTCP, sticky)
		for i := range min(len(pool), maxReplacementProbes) {
			tags = append(tags, pool[(s.recheckNext+i)%len(pool)].tag)
		}
		s.recheckNext += maxReplacementProbes
		s.forceProbesLocked(tags...)
		next := delay
		if time.Since(s.outageSince) >= outageRecheckSteady {
			next = min(2*delay, outageRecheckMax)
		}
		s.armOutageRecheckAfterLocked(next)
	})
	s.outageRecheck = timer
}

// probeSelectionAfterOutageLocked probes the TCP selection again once
// passed's pass, completed at at, ended a suspected outage: the selection's
// own failures until then may have been the outage's, or its own.
func (s *MutableAutoSelect) probeSelectionAfterOutageLocked(passed string, at time.Time) {
	sticky := s.selected(N.NetworkTCP)
	if sticky == "" || sticky == passed {
		return
	}
	s.afterOutage.tag, s.afterOutage.passed, s.afterOutage.at = sticky, passed, at
	s.afterOutage.replaceAfter = time.Time{}
	s.forceProbesLocked(sticky)
}

// settleAfterOutageLocked moves the TCP selection, tag, off itself if tag's
// probe, started after the pass that ended the outage, failed: the network
// was up for it as for the pass. It moves to that member, if it has answered
// since, or else to one whose probe passed since. A failure of one started
// earlier may have been the outage's, so tag is probed again. Once tag has
// answered traffic since the pass, it serves, and it stays.
// After a pause, only a pass since the wake shows where to move: one from
// before says nothing of the network now.
func (s *MutableAutoSelect) settleAfterOutageLocked(tag string, outcome *probeOutcome) {
	a := &s.afterOutage
	if a.tag == "" || a.tag != tag {
		return
	}
	if s.answeredSinceOnLocked(tag, N.NetworkTCP, a.at) {
		a.tag = ""
		return
	}
	if outcome.started.Before(a.at) {
		if outcome.success {
			a.tag = ""
		} else {
			s.requestProbesLocked([]string{tag}, probeForced, false)
		}
		return
	}
	passed, since := a.passed, a.at
	if a.replaceAfter.After(since) {
		since = a.replaceAfter
	}
	a.tag = ""
	// The pass to move to may still be under way, as after a wake.
	if !outcome.success && !s.trySwitchAfterConfirmedFailureLocked(tag, passed, since) {
		s.pendConfirmedSwitchLocked(tag, since, outcome.completed, passed)
	}
}

type timeSpan struct{ from, to time.Time }

// maxPastOutages bounds the past outages kept: a probe outlives few.
const maxPastOutages = 4

// startedInOutageLocked reports whether a probe started at started ran into
// an outage of the device's own network: one suspected now, or a past one,
// from its evidence to its end.
func (s *MutableAutoSelect) startedInOutageLocked(started time.Time) bool {
	return s.outageSuspectedLocked() || slices.ContainsFunc(s.pastOutages, func(o timeSpan) bool {
		return !started.Before(o.from) && started.Before(o.to)
	})
}

// noteNetworkUpLocked records traffic on the current network, seen at at,
// that showed the device's network up. It rules out an outage from failures
// begun before at (suspectOutageLocked), and ends a suspicion whose failures
// began no later than at: traffic seen before them, however late reported,
// says nothing of the network since.
func (s *MutableAutoSelect) noteNetworkUpLocked(at time.Time) {
	if at.After(s.networkUpAt) {
		s.networkUpAt = at
	}
	if !at.Before(s.outageEvidence) {
		s.endOutageLocked()
	}
}

// endOutageLocked clears an outage suspicion once something answered.
func (s *MutableAutoSelect) endOutageLocked() {
	if !s.outageSince.IsZero() {
		end := time.Now()
		s.pastOutages = append(s.pastOutages, timeSpan{s.outageEvidence, end})
		s.outageSince = time.Time{}
		s.evidenceLocked().SetOutage(false, end)
		if len(s.pastOutages) > maxPastOutages {
			s.pastOutages = s.pastOutages[1:]
		}
		if s.outageRecheck != nil {
			s.outageRecheck.Stop()
		}
		s.logger.Info("member reachable again: confirmations resume")
	}
}

// lastOutageEndLocked returns when the latest outage suspicion was cleared,
// or zero if none was.
func (s *MutableAutoSelect) lastOutageEndLocked() time.Time {
	if len(s.pastOutages) == 0 {
		return time.Time{}
	}
	return s.pastOutages[len(s.pastOutages)-1].to
}

// outageEvidenceLocked reports whether a failure on a conn opened at opened
// says more about an outage of the device's own network than about its
// member: an outage is suspected, or the conn was opened before the latest
// one ended. Such failures aren't counted.
func (s *MutableAutoSelect) outageEvidenceLocked(opened time.Time) bool {
	return s.outageSuspectedLocked() || (!opened.IsZero() && opened.Before(s.lastOutageEndLocked()))
}
