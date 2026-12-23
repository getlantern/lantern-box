package autoselect

import (
	"context"
	"net"
	"slices"
	"strconv"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/internal/probe"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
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
		(s.detector.book.Departed(s.memberEvidenceLocked(tag), ledger.UDP) || s.udpFailedSinceAnswerLocked(tag))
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

func (s *MutableAutoSelect) hardDemotionReleaseLocked(network, sticky string, pool, forNetwork []rankedCandidate) (passed rankedCandidate, hold bool) {
	if !s.latestProbeFailedLocked(sticky) {
		return rankedCandidate{}, false
	}
	since := s.members[sticky].outcome.started
	var requested recoveryProbes
	for i, tier := range [2][]rankedCandidate{pool, forNetwork} {
		if i == 1 && (len(pool) == 0 || pool[0].demote != demoteClean || len(requested.tags) > 0) {
			break
		}
		for j, c := range tier {
			if i == 1 && (c.tag == sticky || c.demote != demoteSoft || s.decisions.pastRetention(c)) {
				continue
			}
			outcome := s.probeStartedSinceLocked(c.tag, since)
			if outcome != nil && outcome.success || probe.ValidateURL(s.probeURLForLocked(c.tag)) != nil {
				s.forceProbesLocked(requested.tags...)
				if s.waitForRankLocked(network, since, requested.tags) {
					s.selectionFor(network).rankWait.failure = s.members[sticky].outcome
					return rankedCandidate{}, true
				}
				return s.recoveryChoiceLocked(sticky, network, time.Now(), c, tier[j+1:], func(alt rankedCandidate) bool {
					o := s.probeStartedSinceLocked(alt.tag, since)
					return o != nil && o.success && (i == 0 || !s.decisions.pastRetention(alt))
				}), false
			}
			if outcome == nil {
				requested.addLocked(s, sticky, network, c)
			}
		}
	}
	if len(requested.tags) > maxReplacementProbes {
		requested.tags = requested.tags[:maxReplacementProbes]
	}
	s.forceProbesLocked(requested.tags...)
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
		s.detector.book.Absolve(s.ownerLocked(replacement.tag), streakNetFor(network), state.outcome.completed, time.Now())
	}
	s.selectionFor(network).lastStreakSwitch = time.Now()
	return replacement, true
}

func (s *MutableAutoSelect) streakReleaseAllowedLocked(network, sticky string, since time.Time) bool {
	return s.streakReleasePathLocked(network, sticky, since) != ""
}

func (s *MutableAutoSelect) streakReleasePathLocked(network, sticky string, since time.Time) string {
	sel := s.selectionFor(network)
	last := sel.lastStreakSwitch
	if last.IsZero() {
		return "no prior release"
	}
	if time.Since(last) >= streakSwitchCooldown {
		return "cooldown elapsed"
	}
	if !s.answeredSinceOnLocked(sticky, network, last) {
		if network == N.NetworkTCP && s.sameSilentDestinationLocked(sel.fallbackFrom, s.streakLocked(sticky, network)) &&
			probe.ValidateURL(s.probeURLForLocked(sticky)) == nil {
			if o := s.probeStartedSinceLocked(sticky, since); o == nil || o.success {
				return ""
			}
		}
		return "no answer since last release"
	}
	if st := s.streakLocked(sticky, network); st.Count >= longStreak && !s.answeredSinceOnLocked(sticky, network, st.FirstAt) {
		return "long streak"
	}
	if o := s.probeStartedSinceLocked(sticky, since); o != nil && !o.success {
		return "probe failed"
	}
	return ""
}

func (s *MutableAutoSelect) sameSilentDestinationLocked(from ledger.Owner, current ledger.Streak) bool {
	if !current.OneDestination || from.Tag == "" || from != s.ownerLocked(from.Tag) {
		return false
	}
	prior := s.streakLocked(from.Tag, N.NetworkTCP)
	return prior.OneDestination && prior.Dest == current.Dest && prior.Count >= consecutiveUserFailureLimit &&
		s.passedHereSinceLocked(from.Tag, prior.FirstStarted)
}

// probeHeldStreakLocked probes sticky, a selection whose release for its
// failure streak, at the limit since since, streakSwitchCooldown holds back,
// unless a probe of it started since then has completed. It reports whether
// that probe is still to complete.
func (s *MutableAutoSelect) probeHeldStreakLocked(network, sticky string, since time.Time) bool {
	if s.members[sticky] == nil || s.probeStartedSinceLocked(sticky, since) != nil ||
		probe.ValidateURL(s.probeURLForLocked(sticky)) != nil {
		return false
	}
	// A probe started before since completing drops this request, so
	// each later failure, dial and UDP reselection requests it again.
	s.forceProbesLocked(sticky)
	s.logHoldLocked(network, sticky, holdOwnProbe, s.streakLocked(sticky, network).FirstAt, "")
	return true
}

func (s *MutableAutoSelect) streakReplacementLocked(pool, forNetwork []rankedCandidate, network, sticky string, since time.Time) (replacement rankedCandidate, ok, pending bool) {
	var requested recoveryProbes
	failed := 0
	now := time.Now()
	// A member that passed while sticky was failing is as current as one
	// probed once the streak reached its limit; one that failed then is
	// probed again, as its failure may have been the same trouble.
	passedSince := since
	if st := s.streakLocked(sticky, network); st.Count > 0 && st.FirstAt.Before(since) {
		passedSince = st.FirstAt
	}
	consider := func(c rankedCandidate, usable bool) bool {
		if probe.ValidateURL(s.probeURLForLocked(c.tag)) != nil {
			return usable
		}
		// A pass counts from passedSince, a failure from since.
		if o := s.currentOutcomeLocked(c.tag); o != nil &&
			(o.success && !o.completed.Before(passedSince) || !o.success && !o.completed.Before(since)) {
			if !o.success {
				failed++
				return false
			}
			return usable
		}
		requested.addLocked(s, sticky, network, c)
		return false
	}
	var heldOff []rankedCandidate
	for i, tier := range [2][]rankedCandidate{pool, forNetwork} {
		if i == 1 && (len(pool) == 0 || pool[0].demote != demoteClean) {
			break
		}
		// The soft tier's members are probed alongside pool's, but one is
		// returned only once none of pool's is still being probed.
		usable := i == 0 || len(requested.tags) == 0
		for j, c := range tier {
			if c.tag == sticky || (i == 1 && (c.demote != demoteSoft || s.decisions.pastRetention(c))) {
				continue
			}
			if s.heldOffLocked(c.tag, network, now) {
				heldOff = append(heldOff, c)
				continue
			}
			if consider(c, usable) {
				s.forceProbesLocked(requested.tags...)
				if s.waitForRankLocked(network, since, requested.tags) {
					return rankedCandidate{}, false, false
				}
				return s.recoveryChoiceLocked(sticky, network, now, c, tier[j+1:], func(alt rankedCandidate) bool {
					return (i == 0 || !s.decisions.pastRetention(alt)) && s.passedHereSinceLocked(alt.tag, passedSince)
				}), true, false
			}
		}
	}
	if len(requested.tags) == 0 {
		for _, c := range heldOff {
			if consider(c, true) {
				return c, true, false
			}
		}
	}
	if len(requested.tags) > 0 {
		s.forceProbesLocked(requested.tags...)
	} else if failed > 0 {
		ownOutcome := s.probeStartedSinceLocked(sticky, since)
		if ownOutcome == nil && s.members[sticky] != nil && probe.ValidateURL(s.probeURLForLocked(sticky)) == nil {
			s.forceProbesLocked(sticky)
			return rankedCandidate{}, false, true
		}
		now := time.Now()
		s.detector.book.Absolve(s.ownerLocked(sticky), streakNetFor(network), now, now)
		s.logger.Info(network, " consecutive failures on ", sticky, " kept: no other member reachable")
		// A member outside network's pool, such as one without it, passing,
		// or the far end answering shows the device's network is up.
		if ownOutcome != nil && !ownOutcome.success && !s.otherMemberPassedSinceLocked(sticky, since) {
			s.suspectOutageLocked(since)
		}
	}
	return rankedCandidate{}, false, len(requested.tags) > 0
}

func (s *MutableAutoSelect) noteFirstTCPMissLocked(tag string, key uint64, waiting, at time.Time) {
	sel := s.selectionFor(N.NetworkTCP)
	if s.selected(N.NetworkTCP) != tag || at.Sub(sel.firstMissAt) < streakSwitchCooldown {
		return
	}
	st := s.streakLocked(tag, N.NetworkTCP)
	if st.Count != 1 || !st.FirstAt.Equal(at) {
		return
	}
	sel.firstMissAt, sel.firstMissDest, sel.firstMissStart = at, key, waiting
	if s.scheduler.probeSlotsUsed >= s.probeLimit() || len(s.tags) <= s.probeLimit()+1 || s.confirmingLocked(tag) || s.paused() || !s.probationLocked(tag, N.NetworkTCP).IsZero() {
		return
	}
	now := time.Now()
	pool := s.replacementPoolLocked(now, N.NetworkTCP, tag)
	if len(pool) <= s.probeLimit() {
		return
	}
	best := pool[0]
	if best.demote != demoteClean || s.heldOffLocked(best.tag, N.NetworkTCP, now) || s.probePendingLocked(best.tag) {
		return
	}
	if s.passedSinceLocked(best.tag, st.FirstAt) || probe.ValidateURL(s.probeURLForLocked(best.tag)) != nil {
		return
	}
	s.forceProbesLocked(best.tag)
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
		if err := done(); err != nil || s.paused() {
			s.access.Unlock()
			return err
		}
		if network == N.NetworkTCP {
			s.tryPendingConfirmedSwitchLocked()
		}
		pending, changed := s.startStreakReplacementLocked(network), s.scheduler.probeChanged
		s.access.Unlock()
		if !pending {
			return done()
		}
		if timeout == nil {
			timer := time.NewTimer(streakProbeWait)
			defer timer.Stop()
			timeout = timer.C
		}
		select {
		case <-changed:
		case <-timeout:
			return done()
		case <-ctx.Done():
			return done()
		case <-s.ctx.Done():
			return done()
		}
	}
}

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
	now := time.Now()
	pool, forNetwork := s.splitHealthyForLocked(s.rankLocked(now), network, now)
	idx := slices.IndexFunc(forNetwork, func(c rankedCandidate) bool { return c.tag == sticky })
	if idx < 0 || len(pool) == 0 || forNetwork[idx].demote < pool[0].demote {
		return false
	}
	_, _, pending := s.streakReplacementLocked(pool, forNetwork, network, sticky, since)
	// A held release holds dials too, when there is a member to release to:
	// one that comes once the selection's probe has failed goes to it
	// instead of failing on the selection. No probe runs while paused, so
	// nothing is waited on then.
	return (pending || held && hasStreakReplacement(pool, forNetwork, sticky, s.decisions.pastRetention)) && !s.paused()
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

func (s *MutableAutoSelect) trySwitchAfterConfirmedFailureLocked(failedTag, replacementTag string, since time.Time) bool {
	h := s.confirmedFailureHistoryLocked(failedTag)
	if h == nil {
		return false
	}
	now := time.Now()
	if replacementTag == "" || !s.eligibleReplacementLocked(now, replacementTag) || !s.answeredSinceOnLocked(replacementTag, N.NetworkTCP, since) {
		pool := s.replacementPoolLocked(now, N.NetworkTCP, failedTag)
		replacementTag = s.findProbedReplacementLocked(now, pool, since)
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

func (s *MutableAutoSelect) tryPendingConfirmedSwitchLocked() {
	p := &s.pendingConfirmedFailure
	if p.tag == "" {
		return
	}
	if s.selected(N.NetworkTCP) != p.tag || (time.Since(p.at) > confirmStrikeWindow && !p.awaitingProbes) ||
		(p.outagePassed != "" && s.answeredSinceOnLocked(p.tag, N.NetworkTCP, p.since)) {
		p.tag = ""
		return
	}
	now := time.Now()
	pool := s.replacementPoolLocked(now, N.NetworkTCP, p.tag)
	// Another split would overwrite pool before the deferred check.
	defer func() {
		if p.tag != "" {
			p.awaitingProbes = s.probePendingLocked(p.tag) || s.replacementProbesPendingLocked(pool)
		}
	}()
	if recheck, abort := s.recheckFailedSelectionLocked(p.tag, p.since, p.replacementFailed, pool); abort {
		p.tag = ""
		return
	} else if recheck {
		return
	}
	replacement := s.findProbedReplacementLocked(now, pool, p.since)
	switch {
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

// A slow probe gets one short grace period per release, shared by concurrent callers.
const replacementGrace = 250 * time.Millisecond

type replacementWait struct {
	failure *probeOutcome
	until   time.Time
	timer   *time.Timer
	pending bool
}

func (w *replacementWait) reset() {
	if w.timer != nil {
		w.timer.Stop()
	}
	*w = replacementWait{}
}

func (s *MutableAutoSelect) waitForRankLocked(network string, since time.Time, above []string) bool {
	if len(above) == 0 || s.paused() || !slices.ContainsFunc(above, func(tag string) bool {
		m := s.members[tag]
		if m == nil {
			return false
		}
		if attempt := s.scheduler.inFlightProbes[m.outbound]; attempt != nil {
			return !attempt.finalized && !attempt.started.Before(since) && s.validProbeLocked(attempt)
		}
		return m.need != probeNotNeeded
	}) {
		return false
	}
	w := &s.selectionFor(network).rankWait
	if w.until.IsZero() || since.After(w.until) {
		w.reset()
		w.until = time.Now().Add(replacementGrace)
		var timer *time.Timer
		timer = time.AfterFunc(replacementGrace, func() {
			s.access.Lock()
			defer s.access.Unlock()
			if w.timer != timer || s.isClosed() {
				return
			}
			w.timer = nil
			s.scheduler.notifyProbesLocked()
			if s.paused() {
				return
			}
			if network == N.NetworkTCP {
				s.tryPendingConfirmedSwitchLocked()
			} else {
				s.reselectUDPLocked()
			}
		})
		w.timer = timer
	}
	if !time.Now().Before(w.until) {
		return false
	}
	w.pending = true
	return true
}
