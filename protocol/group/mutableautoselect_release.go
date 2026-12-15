package group

import (
	"context"
	"maps"
	"net"
	"slices"
	"strconv"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/internal/probe"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

// holdKind is a hold on releasing a selection, as logged.
type holdKind int

const (
	holdCooldown holdKind = iota
	holdOwnProbe
	holdNoReplacement
	holdStreakOnly
	holdHardDemotion
	holdKinds
)

var holdNames = [holdKinds]string{
	holdCooldown:      "cooldown",
	holdOwnProbe:      "awaiting its probe",
	holdNoReplacement: "no replacement passed",
	holdStreakOnly:    "streak-only demotion",
	holdHardDemotion:  "hard-demoted, awaiting a replacement",
}

// heldLog is the run, for each hold, that a hold of owner's release was
// last logged for since it became the selection.
type heldLog struct {
	owner ledger.Owner
	runs  [holdKinds]time.Time
}

// logHoldLocked logs that kind holds the release of tag, network's
// selection, once per run, the failure run or failed probe it holds.
func (s *MutableAutoSelect) logHoldLocked(network, tag string, kind holdKind, run time.Time, detail string) {
	l := &s.selectionFor(network).heldLogged
	if owner := s.ownerLocked(tag); l.owner != owner {
		*l = heldLog{owner: owner}
	}
	if l.runs[kind].Equal(run) {
		return
	}
	l.runs[kind] = run
	s.logger.Debug(network + " release held: tag=" + tag + " hold=" + holdNames[kind] + detail)
}

// afterUDPFailureLocked acts on a UDP failure of tag. If the group is leaving
// tag, its sessions stuck past their grace are closed: those left on it at
// its release were idle or within it then. Otherwise a release it allows is
// applied.
func (s *MutableAutoSelect) afterUDPFailureLocked(tag string) {
	if s.leavingUDPLocked(tag) {
		s.closeStuckUDPLocked(tag, "", 0, true)
	}
	s.reselectUDPLocked()
}

// leavingUDPLocked reports whether the group is leaving tag on UDP, so its
// sessions stuck past their grace belong elsewhere: tag isn't the UDP
// selection, and since it last answered on UDP it was released as the
// selection for failing, or its failure streak reached the limit.
func (s *MutableAutoSelect) leavingUDPLocked(tag string) bool {
	return s.selected(N.NetworkUDP) != tag &&
		(s.evidenceLocked().Departed(s.memberEvidenceLocked(tag), ledger.UDP) || s.udpFailedSinceAnswerLocked(tag))
}

// udpFailedSinceAnswerLocked reports whether tag's UDP failure streak
// reached the limit with no UDP answer since, as ledger.Streak's
// FailedSinceAnswer has it.
func (s *MutableAutoSelect) udpFailedSinceAnswerLocked(tag string) bool {
	return !s.streakSinceLocked(tag, N.NetworkUDP).IsZero() || s.streakLocked(tag, N.NetworkUDP).FailedSinceAnswer
}

// reselectUDPLocked applies a pending release of the UDP selection for
// consecutive failures without waiting for the next ListenPacket, which an
// app holding one socket never makes.
func (s *MutableAutoSelect) reselectUDPLocked() {
	sticky := s.selected(N.NetworkUDP)
	if sticky == "" {
		return
	}
	since := s.streakSinceLocked(sticky, N.NetworkUDP)
	if since.IsZero() {
		return
	}
	if !s.streakReleaseAllowedLocked(N.NetworkUDP, sticky, since) {
		s.probeHeldStreakLocked(N.NetworkUDP, sticky, since)
	}
	now := time.Now()
	pool, forNetwork := s.splitHealthyForLocked(s.rankLocked(now), N.NetworkUDP, now)
	if len(pool) == 0 {
		return
	}
	s.stickLocked(N.NetworkUDP, pool, forNetwork)
}

// hardDemotionReleaseLocked decides the release of sticky, network's
// selection, hard-demoted by a probe that failed: it holds until a member of
// pool passes a probe started since that one, requesting the probes, and
// returns that member to release to; hold is set while none has passed, or
// while awaitHigherRankedLocked holds back the one that has. Once each of
// pool's members, the clean tier, has failed such a probe, a member of
// forNetwork's soft tier that passes one may take the selection, as for a
// streak release. A device that lost its own network fails every probe, so
// releasing sticky then only walks the selection off a member that may still
// work, and a pass from before says nothing of now; failures it gathers
// meanwhile are forgiven once the outage is suspected. A member that can't be
// probed counts as passing.
func (s *MutableAutoSelect) hardDemotionReleaseLocked(network, sticky string, pool, forNetwork []rankedCandidate) (passed rankedCandidate, hold bool) {
	if !s.latestProbeFailedLocked(sticky) {
		return rankedCandidate{}, false
	}
	since := s.members[sticky].outcome.started
	var requested []string
	for i, tier := range [2][]rankedCandidate{pool, forNetwork} {
		if i == 1 && (len(pool) == 0 || pool[0].demote != demoteClean || len(requested) > 0) {
			break
		}
		for _, c := range tier {
			if i == 1 && (c.tag == sticky || c.demote != demoteSoft || s.pastRetention(c)) {
				continue
			}
			if probe.ValidateURL(s.probeURLForLocked(c.tag)) != nil {
				s.forceProbesLocked(requested...)
				return c, false
			}
			if s.passedStartedSinceLocked(c.tag, since) {
				s.forceProbesLocked(requested...)
				return c, s.awaitHigherRankedLocked(requested, network, since, true)
			}
			// One ranked above the member passing is probed too, so its delay
			// from before isn't taken at face value on the next dial.
			if o := s.currentOutcomeLocked(c.tag); o == nil || o.started.Before(since) {
				requested = append(requested, c.tag)
			}
		}
	}
	if len(requested) > maxReplacementProbes {
		requested = requested[:maxReplacementProbes]
	}
	s.forceProbesLocked(requested...)
	return rankedCandidate{}, true
}

// streakReleaseDueLocked returns why c, network's selection, may be released
// for its failure streak, as streakReleasePathLocked has it, if it is at the
// streak's limit, or on probation (probationLocked) with a failure since it
// came back; or "" if it may not be released for it.
func (s *MutableAutoSelect) streakReleaseDueLocked(network string, c rankedCandidate) string {
	if c.streak < consecutiveUserFailureLimit && s.probationLocked(c.tag, network).IsZero() {
		return ""
	}
	since := s.streakSinceLocked(c.tag, network)
	if since.IsZero() {
		return ""
	}
	path := s.streakReleasePathLocked(network, c.tag, since)
	if path == "" {
		left := streakSwitchCooldown - time.Since(s.selectionFor(network).lastStreakSwitch)
		s.logHoldLocked(network, c.tag, holdCooldown, s.streakLocked(c.tag, network).FirstAt, " left="+left.Round(time.Second).String())
	}
	return path
}

// releaseForStreakLocked releases network's selection, sticky, for
// consecutive failures to the member streakReplacementLocked finds, if any,
// for the caller to switch to.
func (s *MutableAutoSelect) releaseForStreakLocked(network string, pool, forNetwork []rankedCandidate, sticky string) (rankedCandidate, bool) {
	replacement, ok, pending := s.streakReplacementLocked(pool, forNetwork, network, sticky, s.streakSinceLocked(sticky, network))
	if !ok {
		s.logHoldLocked(network, sticky, holdNoReplacement, s.streakLocked(sticky, network).FirstAt, " probing="+strconv.FormatBool(pending))
		return rankedCandidate{}, false
	}
	// replacement's streak from before the probe that chose it would
	// release it again at once; one that went on failing after the probe
	// stands.
	if state := s.members[replacement.tag]; replacement.streak >= consecutiveUserFailureLimit &&
		state != nil && state.outcome != nil && state.outcome.success &&
		s.streakLocked(replacement.tag, network).LastAt.Before(state.outcome.completed) {
		s.evidenceLocked().Absolve(s.ownerLocked(replacement.tag), streakNetFor(network), state.outcome.completed, time.Now())
	}
	s.selectionFor(network).lastStreakSwitch = time.Now()
	return replacement, true
}

// streakReleaseAllowedLocked reports whether network's selection, sticky,
// may be released for its failure streak, at the limit, or failing on
// probation, since since: once streakSwitchCooldown has passed since the
// last such release, at once if sticky hasn't answered since then or its
// streak is at least longStreak with no answer since it began, and otherwise
// once a probe of sticky started since since has failed, which a chance pair
// of failures on a member that works doesn't bring. A block that passes
// probes never fails one. For a run held for a trial (heldForTrialLocked),
// longStreak only brings the trial forward, at its own pacing.
func (s *MutableAutoSelect) streakReleaseAllowedLocked(network, sticky string, since time.Time) bool {
	return s.streakReleasePathLocked(network, sticky, since) != ""
}

// streakReleasePathLocked returns which of streakReleaseAllowedLocked's
// conditions allows the release, or "" if none does.
func (s *MutableAutoSelect) streakReleasePathLocked(network, sticky string, since time.Time) string {
	last := s.selectionFor(network).lastStreakSwitch
	if last.IsZero() {
		return "no prior release"
	}
	if time.Since(last) >= streakSwitchCooldown {
		return "cooldown elapsed"
	}
	if !s.answeredSinceOnLocked(sticky, network, last) {
		return "no answer since last release"
	}
	if st := s.streakLocked(sticky, network); st.Count >= longStreak && !s.answeredSinceOnLocked(sticky, network, st.FirstAt) {
		return "long streak"
	}
	if o := s.streakProbeLocked(sticky, since); o != nil && !o.success {
		return "probe failed"
	}
	return ""
}

// streakProbeLocked returns sticky's latest current probe outcome if that
// probe started no earlier than since, when its failure streak reached the
// limit, or else nil.
func (s *MutableAutoSelect) streakProbeLocked(sticky string, since time.Time) *probeOutcome {
	if o := s.currentOutcomeLocked(sticky); o != nil && !o.started.Before(since) {
		return o
	}
	return nil
}

// probeHeldStreakLocked probes sticky, a selection whose release for its
// failure streak, at the limit since since, streakSwitchCooldown holds back,
// unless a probe of it started since then has completed. It reports whether
// that probe is still to complete.
func (s *MutableAutoSelect) probeHeldStreakLocked(network, sticky string, since time.Time) bool {
	if s.members[sticky] == nil || s.streakProbeLocked(sticky, since) != nil ||
		probe.ValidateURL(s.probeURLForLocked(sticky)) != nil {
		return false
	}
	// A probe started before since completing drops this request, so
	// each later failure, dial and UDP reselection requests it again.
	s.forceProbesLocked(sticky)
	s.logHoldLocked(network, sticky, holdOwnProbe, s.streakLocked(sticky, network).FirstAt, "")
	return true
}

// streakReplacementLocked returns the member to release network's selection,
// sticky, to for consecutive failures since since: the highest-ranked member
// in pool that passed a probe since sticky's streak's first failure or, when
// pool is the clean tier and each of its members failed a probe completed
// since since, such a member of forNetwork's soft tier; one held off
// (heldOffLocked) comes last. It requests probes of the others, reporting
// pending while awaitHigherRankedLocked holds back the member found, and
// counts a member that can't be probed as passing. When every fresh probe failed,
// sticky is probed unless its own result is fresh, and the release waits on
// that; its streak is then cleared instead of walking the pool, and an outage
// of the device's network is suspected if sticky's probe failed too, unless
// the far end answered since since, as behind a captive portal that resets
// every conn.
func (s *MutableAutoSelect) streakReplacementLocked(pool, forNetwork []rankedCandidate, network, sticky string, since time.Time) (replacement rankedCandidate, ok, pending bool) {
	var requested []string
	failed := 0
	now := time.Now()
	// A member that passed while sticky was failing is as current as one
	// probed once the streak reached its limit; one that failed then is
	// probed again, as its failure may have been the same trouble.
	passedSince := since
	if st := s.streakLocked(sticky, network); st.Count > 0 && st.FirstAt.Before(since) {
		passedSince = st.FirstAt
	}
	// consider reports whether c, if usable, is the replacement, counting it
	// as failed or to be probed otherwise; passed is set if c passed a probe
	// rather than being unprobeable.
	consider := func(c rankedCandidate, usable bool) (ok, passed bool) {
		if probe.ValidateURL(s.probeURLForLocked(c.tag)) != nil {
			return usable, false
		}
		// A pass counts from passedSince, a failure from since.
		if o := s.currentOutcomeLocked(c.tag); o != nil &&
			(o.success && !o.completed.Before(passedSince) || !o.success && !o.completed.Before(since)) {
			if !o.success {
				failed++
				return false, false
			}
			return usable, usable
		}
		requested = append(requested, c.tag)
		return false, false
	}
	var heldOff []rankedCandidate
	for i, tier := range [2][]rankedCandidate{pool, forNetwork} {
		if i == 1 && (len(pool) == 0 || pool[0].demote != demoteClean) {
			break
		}
		// The soft tier's members are probed alongside pool's, but one is
		// returned only once none of pool's is still being probed.
		usable := i == 0 || len(requested) == 0
		for _, c := range tier {
			if c.tag == sticky || (i == 1 && (c.demote != demoteSoft || s.pastRetention(c))) {
				continue
			}
			if s.heldOffLocked(c.tag, network, now) {
				heldOff = append(heldOff, c)
				continue
			}
			ok, passed := consider(c, usable)
			if !ok {
				continue
			}
			if passed {
				// Those ranked above are probed too, and may be worth the wait.
				s.forceProbesLocked(requested...)
				if s.awaitHigherRankedLocked(requested, network, since, false) {
					return rankedCandidate{}, false, true
				}
			}
			return c, true, false
		}
	}
	if len(requested) == 0 {
		for _, c := range heldOff {
			if ok, _ := consider(c, true); ok {
				return c, true, false
			}
		}
	}
	if len(requested) > 0 {
		s.forceProbesLocked(requested...)
	} else if failed > 0 {
		own := s.members[sticky]
		// sticky's own probe must start since since, as within
		// streakSwitchCooldown only such a probe decides its release.
		ownOutcome := s.currentOutcomeLocked(sticky)
		fresh := ownOutcome != nil && !ownOutcome.started.Before(since)
		if !fresh && own != nil && probe.ValidateURL(s.probeURLForLocked(sticky)) == nil {
			s.forceProbesLocked(sticky)
			return rankedCandidate{}, false, true
		}
		now := time.Now()
		s.evidenceLocked().Absolve(s.ownerLocked(sticky), streakNetFor(network), now, now)
		s.logger.Info(network, " consecutive failures on ", sticky, " kept: no other member reachable")
		// A member outside network's pool, such as one without it, passing,
		// or the far end answering shows the device's network is up.
		if fresh && !ownOutcome.success && !s.otherMemberPassedSinceLocked(sticky, since) {
			s.suspectOutageLocked(since)
		}
	}
	return rankedCandidate{}, false, len(requested) > 0
}

// probeStreakReplacementLocked starts the probes a release of tag as
// network's selection for consecutive failures waits on, as soon as the
// streak reaches its limit, so they are likely done by the next dial: with
// them, within streakSwitchCooldown, a probe of tag that decides whether it
// is released.
func (s *MutableAutoSelect) probeStreakReplacementLocked(tag, network string) {
	// A hold lasts only while the selection passes probes.
	if _, held := s.heldForTrialLocked(tag, network); held {
		s.probeHeldStreakLocked(network, tag, s.streakLocked(tag, network).LimitAt)
		return
	}
	since := s.streakSinceLocked(tag, network)
	if since.IsZero() || s.selected(network) != tag {
		return
	}
	if !s.streakReleaseAllowedLocked(network, tag, since) && !s.probeHeldStreakLocked(network, tag, since) {
		return
	}
	now := time.Now()
	pool, forNetwork := s.splitHealthyForLocked(s.rankLocked(now), network, now)
	s.streakReplacementLocked(pool, forNetwork, network, tag, since)
}

// streakSinceLocked returns when tag's live failure streak on network reached
// consecutiveUserFailureLimit, or began if tag is on probation
// (probationLocked); or zero without such a streak, when it is left to
// confirmations, or when it is held for a trial (heldForTrialLocked). Probes
// from then on decide its replacement; failures that extend the streak don't
// make them stale.
func (s *MutableAutoSelect) streakSinceLocked(tag, network string) time.Time {
	st := s.streakLocked(tag, network)
	if _, held := s.heldForTrialLocked(tag, network); held {
		return time.Time{}
	}
	limitAt := st.LimitAt
	if p := s.probationLocked(tag, network); !p.IsZero() {
		limitAt = p
	}
	if limitAt.IsZero() || network != N.NetworkTCP {
		return limitAt
	}
	// A TCP selection whose own probe failed during the streak is left to
	// confirmations under way, which recheck it when its replacements failed
	// too, as in an outage of the device's own network; the streak is for a
	// selection that passes probes while its traffic fails.
	if state := s.members[tag]; state != nil && state.outcome != nil && !state.outcome.success && s.confirmingLocked(tag) &&
		!st.FirstStarted.IsZero() && !state.outcome.completed.Before(st.FirstStarted) {
		return time.Time{}
	}
	return limitAt
}

// confirmingLocked reports whether confirmations of tag are under way: one
// is pending, one failed awaiting the next, or a switch off tag awaits a
// replacement.
func (s *MutableAutoSelect) confirmingLocked(tag string) bool {
	state := s.members[tag]
	return state != nil && (state.confirmationPending || !state.firstConfirmFailedAt.IsZero()) ||
		s.pendingConfirmedFailure.tag == tag
}

// awaitReplacement delays a dial while network's selection is at the
// consecutive-failure limit and the probes deciding its replacement are
// still running, or is hard-demoted or confirmed failing and its release to
// a member that passed waits for higher-ranked ones, for at most
// replacementProbeWait. A dial sent to the failing selection meanwhile would
// most likely fail too. It returns ctx's error if ctx has ended, or else
// net.ErrClosed if the group has closed.
func (s *MutableAutoSelect) awaitReplacement(ctx context.Context, network string) error {
	done := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.isClosed() {
			return net.ErrClosed
		}
		return nil
	}
	if !supportedNetwork(network) {
		// selectOrigin rejects it.
		return nil
	}
	var timeout <-chan time.Time
	for {
		s.access.Lock()
		// A closed group switches nothing, and a paused one waits for the
		// wake to.
		if err := done(); err != nil || s.pausingLocked() {
			s.access.Unlock()
			return err
		}
		pending, changed := s.releasesWaitingLocked(network), s.probeChanged
		s.access.Unlock()
		if !pending {
			return done()
		}
		if timeout == nil {
			timer := time.NewTimer(replacementProbeWait)
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case <-changed:
		case <-timeout:
			// The dial goes to a member that passed, if there is one, rather
			// than the failing selection.
			s.access.Lock()
			defer s.access.Unlock()
			if err := done(); err != nil || s.paused() {
				return err
			}
			s.endReleaseWaitsLocked(network)
			return nil
		case <-ctx.Done():
			return done()
		case <-s.ctx.Done():
			return done()
		}
	}
}

// releasesWaitingLocked reports whether a release of network's selection
// waits on probes, starting or settling the ones due.
func (s *MutableAutoSelect) releasesWaitingLocked(network string) bool {
	return s.startStreakReplacementLocked(network) || s.hardDemotionWaitingLocked(network) ||
		s.confirmedSwitchWaitingLocked(network)
}

// endReleaseWaitsLocked ends the waits of network's releases for
// higher-ranked members' probes, and makes a pending confirmed switch that
// waited on them.
func (s *MutableAutoSelect) endReleaseWaitsLocked(network string) {
	// A release a member passed for just now starts its wait first, so
	// there is one to end; each is evaluated, as the selection may be
	// released by more than one path.
	s.startStreakReplacementLocked(network)
	s.hardDemotionWaitingLocked(network)
	s.confirmedSwitchWaitingLocked(network)
	n := streakNetFor(network)
	for key, anchor := range s.releaseAnchors {
		if key.network == n {
			anchor.over = true
			s.releaseAnchors[key] = anchor
		}
	}
	if n == ledger.TCP {
		s.tryPendingConfirmedSwitchLocked()
	}
}

// hardDemotionWaitingLocked reports whether network's selection, hard-demoted,
// waits to be released to a member that passed while higher-ranked members'
// probes run.
func (s *MutableAutoSelect) hardDemotionWaitingLocked(network string) bool {
	sticky := s.selected(network)
	if sticky == "" || !s.latestProbeFailedLocked(sticky) || !s.mayBeHardDemotedLocked(sticky) {
		return false
	}
	// Only a member that passed since the failed probe can be held back.
	since := s.members[sticky].outcome.started
	if !slices.ContainsFunc(s.tags, func(tag string) bool { return s.passedStartedSinceLocked(tag, since) }) {
		return false
	}
	c, pool, forNetwork, ok := s.rankSelectionLocked(network, sticky)
	if !ok || c.demote != demoteHard || pool[0].demote >= demoteHard {
		return false
	}
	passed, hold := s.hardDemotionReleaseLocked(network, sticky, pool, forNetwork)
	return hold && passed.tag != ""
}

// mayBeHardDemotedLocked reports whether tag has what a hard demotion takes
// at the least: failures at the unboosted limit, or a stuck probe. It spares
// ranking every member on each dial after one failed probe.
func (s *MutableAutoSelect) mayBeHardDemotedLocked(tag string) bool {
	if state := s.members[tag]; state != nil && s.stuckProbeLocked(state.outbound) {
		return true
	}
	h, ok := s.peekHistoryLocked(tag)
	if !ok {
		return false
	}
	_, consec, userFails, _ := h.snapshot(time.Now(), s.hist.userFailureWindow)
	hard, _, _ := demoted(consec, uint32(userFails), 0, 0, s.hist)
	return hard
}

// confirmedSwitchWaitingLocked settles a pending confirmed-failure switch off
// network's selection, then reports whether it waits to land on a member
// that passed while higher-ranked members' probes run.
func (s *MutableAutoSelect) confirmedSwitchWaitingLocked(network string) bool {
	p := &s.pendingConfirmedFailure
	if streakNetFor(network) != ledger.TCP || p.tag == "" {
		return false
	}
	// One the cooldown holds back doesn't wait on probes.
	return s.tryPendingConfirmedSwitchLocked() && !s.confirmedSwitchCoolingLocked(p.tag, time.Now())
}

// rankSelectionLocked ranks the members for network and returns sticky, its
// selection, as ranked, with the healthy pool and forNetwork as
// applyStickiness gets them; ok is false unless sticky is a candidate and
// the pool isn't empty.
func (s *MutableAutoSelect) rankSelectionLocked(network, sticky string) (c rankedCandidate, pool, forNetwork []rankedCandidate, ok bool) {
	now := time.Now()
	pool, forNetwork = s.splitHealthyForLocked(s.rankLocked(now), network, now)
	idx := slices.IndexFunc(forNetwork, func(c rankedCandidate) bool { return c.tag == sticky })
	if idx < 0 || len(pool) == 0 {
		return rankedCandidate{}, nil, nil, false
	}
	return forNetwork[idx], pool, forNetwork, true
}

// releaseKey identifies a release of network's selection that began at
// began.
type releaseKey struct {
	network ledger.Net
	began   time.Time
}

// releaseAnchor is when a release first had a member to go to; over is set
// once a dial waited on it for all of replacementProbeWait.
type releaseAnchor struct {
	at   time.Time
	over bool
}

// awaitHigherRankedLocked reports whether a release of network's selection
// that began at began, to a member that passed, should wait for above, the
// members ranked over that one without a probe outcome since began. Only
// those whose probes are requested or running count. With startedSince set,
// only a probe started since began decides the release. While it waits, it
// arms replacementWake to retry the release when the earliest wait ends;
// while paused, it waits for the wake, up to pausedReleaseHold from the
// pause.
func (s *MutableAutoSelect) awaitHigherRankedLocked(above []string, network string, began time.Time, startedSince bool) bool {
	if len(above) == 0 {
		return false
	}
	now := time.Now()
	key := releaseKey{streakNetFor(network), began}
	anchor, ok := s.releaseAnchors[key]
	if !ok {
		// A wait long over needs no anchor.
		maps.DeleteFunc(s.releaseAnchors, func(_ releaseKey, a releaseAnchor) bool { return now.Sub(a.at) > time.Minute })
		if s.releaseAnchors == nil {
			s.releaseAnchors = make(map[releaseKey]releaseAnchor)
		}
		anchor = releaseAnchor{at: now}
		s.releaseAnchors[key] = anchor
	}
	if s.pausingLocked() {
		// Paused, a pending probe can't run, and nothing from before says it
		// won't pass.
		if !slices.ContainsFunc(above, s.probePendingLocked) {
			return false
		}
		pausedAt := s.pausedSince
		if pausedAt.IsZero() {
			pausedAt = now
		}
		holdUntil := pausedAt.Add(pausedReleaseHold)
		if !now.Before(holdUntil) {
			return false
		}
		s.armReplacementWakeLocked(holdUntil)
		return true
	}
	if anchor.over {
		return false
	}
	end := anchor.at.Add(replacementWaitMax)
	var until time.Time
	for _, tag := range above {
		if !s.probePendingLocked(tag) {
			continue
		}
		state, attempt := s.members[tag], s.runningProbeLocked(tag)
		// A running probe that can't decide the release is ignored: the one
		// that can starts later.
		start := now
		if attempt != nil && s.scopeCurrentLocked(tag, attempt.url, attempt.generation, attempt.lastResort) &&
			(!startedSince || !attempt.started.Before(began)) {
			start = attempt.started
		}
		var wait time.Duration
		if h, ok := s.peekHistoryLocked(tag); ok {
			wait = replacementWaitFactor * time.Duration(h.rankDelay) * time.Millisecond
		}
		// A probe's delay leaves out its dial and handshake.
		if o := state.outcome; o != nil && o.success {
			wait += max(o.completed.Sub(o.started)-time.Duration(o.delayMs)*time.Millisecond, 0)
		}
		deadline := start.Add(max(wait, replacementWaitFloor))
		if deadline.After(end) {
			deadline = end
		}
		if deadline.After(now) && (until.IsZero() || deadline.Before(until)) {
			until = deadline
		}
	}
	if until.IsZero() {
		return false
	}
	s.armReplacementWakeLocked(until)
	return true
}

// armReplacementWakeLocked retries waiting releases at at, unless a retry
// is already due no later.
func (s *MutableAutoSelect) armReplacementWakeLocked(at time.Time) {
	if s.replacementWake != nil {
		if !s.replacementWakeAt.After(at) {
			return
		}
		s.replacementWake.Stop()
	}
	var wake *time.Timer
	wake = time.AfterFunc(time.Until(at), func() {
		s.access.Lock()
		defer s.access.Unlock()
		if s.replacementWake != wake || s.isClosed() {
			return
		}
		s.replacementWake = nil
		s.retryWaitingReleasesLocked()
		s.notifyProbesLocked()
	})
	s.replacementWake, s.replacementWakeAt = wake, at
}

// retryWaitingReleasesLocked retries what waits on probes: a pending
// confirmed-failure switch and a UDP selection's streak release. Dials in
// awaitReplacement retry on notifyProbesLocked.
func (s *MutableAutoSelect) retryWaitingReleasesLocked() {
	s.tryPendingConfirmedSwitchLocked()
	s.reselectUDPLocked()
}

// startStreakReplacementLocked does what streakReplacementLocked does for
// network's selection when applyStickiness would release it for consecutive
// failures: it requests the probes that decide the replacement, or clears the
// selection's streak if every fresh probe failed. Within
// streakSwitchCooldown, it also probes the selection, as
// probeHeldStreakLocked does. It reports whether the release is still
// waiting on probes.
func (s *MutableAutoSelect) startStreakReplacementLocked(network string) bool {
	sticky := s.selected(network)
	if sticky == "" {
		return false
	}
	since := s.streakSinceLocked(sticky, network)
	if since.IsZero() {
		return false
	}
	held := !s.streakReleaseAllowedLocked(network, sticky, since)
	if held && !s.probeHeldStreakLocked(network, sticky, since) {
		return false
	}
	c, pool, forNetwork, ok := s.rankSelectionLocked(network, sticky)
	if !ok || c.demote < pool[0].demote {
		return false
	}
	_, _, pending := s.streakReplacementLocked(pool, forNetwork, network, sticky, since)
	// A held release holds dials too, when there is a member to release to:
	// one that comes once the selection's probe has failed goes to it
	// instead of failing on the selection. No probe runs while paused, so
	// nothing is waited on then.
	return (pending || held && hasStreakReplacement(pool, forNetwork, sticky, s.pastRetention)) && !s.paused()
}

// hasStreakReplacement reports whether pool, or, when pool is the clean tier,
// forNetwork's soft tier, holds a member other than sticky that
// streakReplacementLocked could release sticky to.
func hasStreakReplacement(pool, forNetwork []rankedCandidate, sticky string, pastRetention func(rankedCandidate) bool) bool {
	if slices.ContainsFunc(pool, func(c rankedCandidate) bool { return c.tag != sticky }) {
		return true
	}
	return len(pool) > 0 && pool[0].demote == demoteClean && slices.ContainsFunc(forNetwork, func(c rankedCandidate) bool {
		return c.tag != sticky && c.demote == demoteSoft && !pastRetention(c)
	})
}

// trySwitchAfterConfirmedFailureLocked moves TCP selection off failedTag,
// whose confirmations failed twice in a row from since, to replacementTag if
// it answered a conn after since, or else a member whose probe passed after
// since that awaitHigherRankedLocked doesn't hold back. With none, as in an
// outage of the device's own network, the selection stays.
func (s *MutableAutoSelect) trySwitchAfterConfirmedFailureLocked(failedTag, replacementTag string, since time.Time) bool {
	h := s.confirmedFailureHistoryLocked(failedTag)
	if h == nil {
		return false
	}
	now := time.Now()
	if replacementTag == "" || !s.eligibleReplacementLocked(now, replacementTag) || !s.answeredSinceOnLocked(replacementTag, N.NetworkTCP, since) {
		pool := s.replacementPoolLocked(now, N.NetworkTCP, failedTag)
		replacementTag, _ = s.findProbedReplacementLocked(now, pool, since)
	}
	return s.tryConfirmedFailureSwitchLocked(now, failedTag, replacementTag, h)
}

func (s *MutableAutoSelect) confirmedFailureHistoryLocked(tag string) *localHistory {
	if s.selected(N.NetworkTCP) != tag || s.members[tag] == nil {
		return nil
	}
	h, ok := s.peekHistoryLocked(tag)
	if !ok || h.consecutiveFailures == 0 {
		return nil
	}
	return h
}

func (s *MutableAutoSelect) tryConfirmedFailureSwitchLocked(now time.Time, failedTag, replacementTag string, h *localHistory) bool {
	if h == nil || replacementTag == "" {
		return false
	}
	if s.confirmedSwitchCoolingLocked(failedTag, now) {
		// A pending switch retries on every probe completion; log it once.
		if s.pendingConfirmedFailure.tag != failedTag {
			s.logger.Info("tcp switch deferred: ", failedTag, " -> ", replacementTag, " (confirmed-failure switch cooldown)")
		}
		return false
	}
	s.switchSelectionLocked(N.NetworkTCP, failedTag, replacementTag, switchReason{text: "failed confirmation", released: true, probesFailed: true})
	h.startRecoveryGate(now)
	s.lastConfirmedFailureSwitch.at, s.lastConfirmedFailureSwitch.selectedTag = now, replacementTag
	return true
}

// confirmedSwitchCoolingLocked reports whether the confirmed-failure switch
// cooldown holds back a switch off failedTag at now.
func (s *MutableAutoSelect) confirmedSwitchCoolingLocked(failedTag string, now time.Time) bool {
	last := s.lastConfirmedFailureSwitch
	return !last.at.IsZero() && now.Sub(last.at) < s.cfg.confirmedFailureSwitchCooldown && last.selectedTag != failedTag
}

// pendConfirmedSwitchLocked leaves the switch off tag, the TCP selection,
// whose failures from since were confirmed at at, for
// tryPendingConfirmedSwitchLocked to make. outagePassed, for one that
// follows the selection's failed probe after an outage, is the member whose
// pass ended the outage.
func (s *MutableAutoSelect) pendConfirmedSwitchLocked(tag string, since, at time.Time, outagePassed string) {
	p := &s.pendingConfirmedFailure
	p.tag, p.since, p.at, p.outagePassed = tag, since, at, outagePassed
	p.replacementFailed = s.replacementFailedSinceLocked(tag, since)
}

// tryPendingConfirmedSwitchLocked retries the switch off a TCP selection
// whose confirmations failed twice, as replacement probes complete, probing
// further members while those probed fail. It gives up once the selection
// has moved, confirmStrikeWindow has passed with no probe left that could
// decide it, every member it could move to failed, or, for one after an
// outage, the selection answered traffic. It reports whether the switch,
// still pending, waits for higher-ranked members' probes.
func (s *MutableAutoSelect) tryPendingConfirmedSwitchLocked() (waiting bool) {
	p := &s.pendingConfirmedFailure
	if p.tag == "" {
		return false
	}
	if s.selected(N.NetworkTCP) != p.tag || (time.Since(p.at) > confirmStrikeWindow && !p.awaitingProbes) ||
		(p.outagePassed != "" && s.answeredSinceOnLocked(p.tag, N.NetworkTCP, p.since)) {
		p.tag = ""
		return false
	}
	now := time.Now()
	pool := s.replacementPoolLocked(now, N.NetworkTCP, p.tag)
	// pool aliases s.scratchSplit: nothing below may call splitHealthyForLocked.
	defer func() {
		if p.tag != "" {
			p.awaitingProbes = s.probePendingLocked(p.tag) || s.replacementProbesPendingLocked(pool)
		}
	}()
	if recheck, abort := s.recheckFailedSelectionLocked(p.tag, p.since, p.replacementFailed, pool); abort {
		p.tag = ""
		return false
	} else if recheck {
		return false
	}
	replacement, waiting := s.findProbedReplacementLocked(now, pool, p.since)
	switch {
	case waiting:
	case s.tryConfirmedFailureSwitchLocked(now, p.tag, replacement, s.confirmedFailureHistoryLocked(p.tag)):
		p.tag = ""
	case s.replacementProbesPendingLocked(pool):
	case s.probeReplacementsLocked(pool, p.since):
	case replacement != "":
		// The switch cooldown held it back; a probe completing within
		// confirmStrikeWindow retries it.
	default:
		tag, since := p.tag, p.since
		p.tag = ""
		// A member that passed, the selection itself or one that may not take
		// the selection yet, as in its recovery gate, shows the network is up.
		if !s.passedHereSinceLocked(tag, since) && !s.otherMemberPassedSinceLocked(tag, since) {
			s.suspectOutageLocked(since)
		}
	}
	return waiting
}

// recheckFailedSelectionLocked decides whether tag, whose confirmations
// failed twice from since, still needs probing before a switch. If some
// member tag could move to also failed its probe since, as failed may
// already report, the failures may have been the device's own network, now
// back: a switch then waits for a probe of tag completed after the passing
// replacement's. It reports recheck while that probe is outstanding, and
// abort if it passed.
func (s *MutableAutoSelect) recheckFailedSelectionLocked(tag string, since time.Time, failed bool, pool []rankedCandidate) (recheck, abort bool) {
	var passed time.Time
	for _, c := range pool {
		state := s.members[c.tag]
		if state == nil || state.outcome == nil || state.outcome.completed.Before(since) {
			continue
		}
		if !state.outcome.success {
			failed = true
		} else if passed.IsZero() || state.outcome.completed.Before(passed) {
			passed = state.outcome.completed
		}
	}
	if !failed || passed.IsZero() {
		return false, false
	}
	// A probe of tag that started before the pass may have run while the
	// network was still down.
	own := s.members[tag]
	if own != nil && own.outcome != nil && !own.outcome.started.Before(passed) {
		return false, own.outcome.success
	}
	s.forceProbesLocked(tag)
	return true, false
}

// replacementFailedSinceLocked reports whether a member TCP selection could
// move to from tag has a latest probe that failed no earlier than since.
func (s *MutableAutoSelect) replacementFailedSinceLocked(tag string, since time.Time) bool {
	for _, c := range s.replacementPoolLocked(time.Now(), N.NetworkTCP, tag) {
		state := s.members[c.tag]
		if state != nil && state.outcome != nil && !state.outcome.success && !state.outcome.completed.Before(since) {
			return true
		}
	}
	return false
}

// otherMemberPassedSinceLocked reports whether a member other than tag has a
// latest probe on the current network that passed no earlier than since,
// whether or not the selection could move to it.
func (s *MutableAutoSelect) otherMemberPassedSinceLocked(tag string, since time.Time) bool {
	for _, other := range s.tags {
		if s.members[other] != nil && other != tag && s.passedHereSinceLocked(other, since) {
			return true
		}
	}
	return false
}
