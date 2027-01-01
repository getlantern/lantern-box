package autoselect

import (
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
	"strings"
	"time"

	tun "github.com/sagernet/sing-tun"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
)

// silentDestination reports whether a TCP conn through origin's member,
// opened at opened to the destination with destKey key and waiting for its
// first response since waiting, went unanswered for its destination's sake:
// the member answered a conn opened after the wait began, and the
// destination hadn't answered through the member before, as with a P2P peer
// that never does. A member going silent on a destination it served is still
// charged.
func (s *MutableAutoSelect) silentDestination(origin connOrigin, opened, waiting time.Time, key uint64) bool {
	s.access.Lock()
	defer s.access.Unlock()
	book, owner := s.detector.book, origin.owner()
	_, answeredStarted := book.LastAnswer(owner, ledger.TCP)
	return answeredStarted.After(waiting) && !book.Known(owner, ledger.TCP, key, opened)
}

// destKeySeed seeds destKey.
var destKeySeed = maphash.MakeSeed()

// destKey is the key a TCP conn's destination is remembered by, which costs
// a conn neither a string nor an allocation.
func destKey(dest M.Socksaddr) uint64 {
	return maphash.Comparable(destKeySeed, dest)
}

// destLogID returns what names a destination in logs, given as a UDP
// destination dest or a TCP destKey key, or "" if neither is known: the same
// for a destination throughout the process, but never its address, which
// logs must not hold.
func destLogID(dest string, key uint64) string {
	return logID(destID(dest, key))
}

// logID is destLogID for a destination the evidence knows by id.
func logID(id uint64) string {
	if id == 0 {
		return ""
	}
	return fmt.Sprintf("%08x", uint32(id>>32))
}

// destID returns what the evidence knows a destination by, given as a UDP
// destination dest or a TCP destKey key, or zero if neither is known.
func destID(dest string, key uint64) uint64 {
	if key != 0 || dest == "" {
		return key
	}
	return maphash.String(destKeySeed, dest)
}

// inEra reports whether a conn or exchange begun at started began since the
// latest pause, wake or network change.
func (s *MutableAutoSelect) inEra(started time.Time) bool {
	s.access.Lock()
	defer s.access.Unlock()
	return s.detector.inEraLocked(started)
}

// heldThroughPause reports whether the device or network is paused and a
// handle opened at opened was open before the pause began: an exchange on it
// meanwhile, though begun during the pause, may be meeting the pause's own
// loss. A handle opened during a pause shows the device can set one up, as
// when sing-box leaves the network paused after it came back.
func (s *MutableAutoSelect) heldThroughPause(opened time.Time) bool {
	return s.paused() && !s.inEra(opened)
}

// lateLocked reports, and logs, whether a report of what tag's I/O saw at at
// comes later than reportLateness, so that nothing acts on it: every
// verdict's independence from report order rests on that bound.
func (s *MutableAutoSelect) lateLocked(tag string, at time.Time) bool {
	if age := time.Since(at); age > reportLateness {
		s.logger.Debug("late report dropped: tag=" + tag + " seen " + age.Round(time.Millisecond).String() + " ago")
		return true
	}
	return false
}

// heldOffLocked reports whether tag, released as network's selection for
// failing, is within its hold-off there at now (ledger.Book.HoldOffUntil).
// As it may still fail as it did, such a member doesn't win network's
// selection on delay, takes no held trial, and is the last streak
// replacement; other releases, such as a hard demotion's, don't consult it.
func (s *MutableAutoSelect) heldOffLocked(tag, network string, now time.Time) bool {
	return now.Before(s.detector.book.HoldOffUntil(s.memberEvidenceLocked(tag), streakNetFor(network)))
}

// probationLocked returns when tag's live run on network began if tag is
// network's selection on probation (ledger.Book.ProbationAt): back as the
// selection while its release there is unanswered, it is released on its
// first counted failure since it came back. Otherwise it returns zero.
func (s *MutableAutoSelect) probationLocked(tag, network string) time.Time {
	if s.selected(network) != tag {
		return time.Time{}
	}
	return s.detector.book.ProbationAt(s.memberEvidenceLocked(tag), streakNetFor(network), s.selectionFor(network).since, time.Now())
}

// ownerLocked returns tag's member as it is now.
func (s *MutableAutoSelect) ownerLocked(tag string) ledger.Owner {
	o := ledger.Owner{Tag: tag}
	if state := s.members[tag]; state != nil {
		o.Membership = state.membershipID
	}
	return o
}

// recordLocked requires e's membership and report time to have been validated
// under s.access.
func (s *MutableAutoSelect) recordLocked(e ledger.Event) {
	s.detector.book.RecordFor(s.memberEvidenceLocked(e.Member.Tag), e, time.Now())
}

// memberEvidenceLocked returns what the book holds on tag's member as it is
// now.
func (s *MutableAutoSelect) memberEvidenceLocked(tag string) *ledger.Member {
	state := s.members[tag]
	if state == nil {
		return s.detector.book.Member(ledger.Owner{Tag: tag})
	}
	if state.evidence == nil {
		state.evidence = s.detector.book.Member(ledger.Owner{Tag: tag, Membership: state.membershipID})
	}
	return state.evidence
}

// streakLocked returns tag's live failure streak on network.
func (s *MutableAutoSelect) streakLocked(tag, network string) ledger.Streak {
	return s.detector.book.StreakOf(s.memberEvidenceLocked(tag), streakNetFor(network), time.Now())
}

// failedSince is failedSinceLocked for a caller not holding s.access.
func (s *MutableAutoSelect) failedSince(tag, network string, since time.Time) bool {
	s.access.Lock()
	defer s.access.Unlock()
	return s.failedSinceLocked(tag, network, since)
}

// failedSinceLocked reports whether tag is no longer network's selection and
// is failing: its latest probe failed, completed after since or followed by
// the selection moving off it since, or its failure streak is at the limit.
func (s *MutableAutoSelect) failedSinceLocked(tag, network string, since time.Time) bool {
	if s.selected(network) == tag {
		return false
	}
	if !s.streakSinceLocked(tag, network).IsZero() {
		return true
	}
	o := s.currentOutcomeLocked(tag)
	return o != nil && !o.success && (o.completed.After(since) || !s.selectionFor(network).since.Before(since))
}

// noNetwork reports whether err is sing-box finding no interface to dial on,
// which every member would fail alike.
func noNetwork(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, tun.ErrNoRoute) {
		return true
	}
	// sing-box's network-strategy dialer, as on Android, makes this error
	// anew each time; a server relaying its own is the server's failure.
	msg := err.Error()
	return strings.Contains(msg, "no available network interface") && !strings.Contains(msg, "remote error: ")
}

// destinationFailed reports whether err is a server's report that it failed
// to reach the destination, in the form a sing-box server's router gives,
// relayed as Hysteria2 relays it: the server answered, so the error says
// nothing about it.
func destinationFailed(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "remote error: open connection to ") ||
		strings.Contains(msg, "remote error: open packet connection to ")
}

// recordSetupFailure records the failed setup of a conn on network through
// origin, dialed at dialed, to the destination dest identifies, or zero.
// One the stack aborted, as Windows does both on a dead path and on the
// device's own network going, is charged only once failureSettle shows the
// network held, as a transport lost under a conn is.
func (s *MutableAutoSelect) recordSetupFailure(origin connOrigin, dialed time.Time, network string, dest uint64, err error) {
	at := time.Now()
	if !stackAborted(err) {
		s.recordUserFailureAt(at, origin, adapter.UserFailureDial, dialed, dialed, network, dest, err)
		return
	}
	time.AfterFunc(failureSettle, func() {
		s.recordUserFailureAt(at, origin, adapter.UserFailureDial, dialed, dialed, network, dest, err)
	})
}

// recordUserFailureAt reports whether a failure of origin's member, seen at
// at on a network conn opened at opened, and waiting for its first response
// since waiting, to the destination dest identifies (zero if unknown), raised
// its window's count; at, not the time of the call, places a deferred charge
// among the outcomes reported before it. A failure whose cause shows the far
// end answered ends an outage suspicion whose failures began no later than
// at, and is charged unless its conn predates the outage; any other isn't while outage
// evidence holds, as one from another network generation or an earlier era
// isn't. Neither counts toward a streak if its conn opened before an outage
// ended.
func (s *MutableAutoSelect) recordUserFailureAt(at time.Time, origin connOrigin, kind adapter.UserFailureKind, opened, waiting time.Time, network string, dest uint64, cause error) bool {
	// A conn the device failed itself, or one with no network to dial on,
	// says nothing of the member.
	if s.isClosed() || destinationFailed(cause) || failedLocally(cause) || noNetwork(cause) {
		return false
	}
	s.access.Lock()
	defer s.access.Unlock()
	if !s.originCurrentLocked(origin) || !s.detector.matchesGenerationLocked(origin.generation) || !s.detector.inEraLocked(opened) ||
		s.lateLocked(origin.out.Tag(), at) {
		return false
	}
	tag := origin.out.Tag()
	sn := streakNetFor(network)
	stale := s.detector.outageEvidenceLocked(opened)
	if peerAnswered(cause) {
		// A conn the outage outlasted may have been dropped by the far end
		// meanwhile, so its reset says nothing about the member; one opened
		// during it is the member's, though it began before the outage
		// ended and so counts toward no streak.
		stale = !opened.IsZero() && (opened.Before(s.detector.outageSince) || opened.Before(s.detector.lastOutageEndLocked()))
		s.noteNetworkUpLocked(at)
	}
	recorded := false
	event := ledger.Event{Member: origin.owner(), Net: sn, Outcome: ledger.Failed, Started: opened, Waiting: waiting, At: at, Dest: dest}
	if kind == adapter.UserFailureNoResponse && origin.firstResponse != nil {
		if origin.firstResponse.answered {
			return false
		}
		origin.firstResponse.timeoutID = s.lastHandle.Add(1)
		event.TimeoutID = origin.firstResponse.timeoutID
	}
	if assessment := s.detector.observeFailureLocked(s.memberEvidenceLocked(tag), event, kind, stale); assessment.charge {
		if event.TimeoutID != 0 {
			assessment.failure.response = origin.firstResponse
		}
		if origin.route == fallbackRoute && !assessment.silent {
			s.rememberRecoveryFailureLocked(tag, network, opened, at)
		}
		s.mutateHistoryLocked(tag, func(h *localHistory, _ time.Time) bool {
			var changed bool
			recorded, changed = h.chargeUserFailure(assessment.failure, s.hist.userFailureWindow, s.hist.userFailureDedupeWindow)
			return changed
		})
	}
	if recorded {
		s.logger.Info("user failure: tag=" + tag + " kind=" + string(kind))
	}
	s.afterMissLocked(network, tag, "", dest, waiting, at)
	return recorded
}

// noteAnswer records that a network conn through origin, opened at opened,
// answered at at: for UDP one to dest, for TCP one to the destination with
// destKey key, or zero if unknown.
func (s *MutableAutoSelect) noteAnswer(origin connOrigin, network, dest string, key uint64, opened, at time.Time) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.recordAnswerLocked(origin, network, dest, key, opened, at) {
		s.reconcileLocked(network)
	}
}

// noteTrialAnswer is noteAnswer and noteTrialOutcomeTo for a trial conn's
// answer, in one step: the answer makes a miss of the trial's own obsolete
// before the trial is judged, and the evidence is acted on only once both
// are in, as the trial's own outcome may come before another trial's.
func (s *MutableAutoSelect) noteTrialAnswer(origin connOrigin, network, dest string, key uint64, opened, at time.Time) {
	s.access.Lock()
	defer s.access.Unlock()
	answered := s.recordAnswerLocked(origin, network, dest, key, opened, at)
	if origin.retry != nil {
		switch {
		case !answered:
		case origin.retry.needsProgress():
			origin.retry.answered = true
		default:
			s.finishRetryLocked(origin, at)
		}
		return
	}
	if s.recordTrialOutcomeLocked(origin, network, dest, key, ledger.Answered, opened, time.Time{}, at) || answered {
		s.reconcileLocked(network)
	}
}

// recordAnswerLocked is noteAnswer without acting on what the evidence then
// says, and reports whether the answer counted.
func (s *MutableAutoSelect) recordAnswerLocked(origin connOrigin, network, dest string, key uint64, opened, at time.Time) bool {
	if s.isClosed() || !s.originCurrentLocked(origin) || !s.detector.seenOnItsNetworkLocked(origin.generation, at) || s.lateLocked(origin.out.Tag(), at) {
		return false
	}
	sn := streakNetFor(network)
	tag := origin.out.Tag()
	if sn == ledger.TCP && s.detector.matchesGenerationLocked(origin.generation) && tag == s.selected(network) {
		t := s.trialsLocked(network)
		if t.retry != nil && !at.Before(t.retry.last) && (t.retry.reason != retryFreeze || t.retry.dest == key) {
			t.retry = nil
			t.lastRetry = ledger.Owner{}
		}
		t.shortWaits = slices.DeleteFunc(t.shortWaits, func(w shortWait) bool { return !at.Before(w.last) })
	}
	streaking := tag == s.selected(network) && !s.streakSinceLocked(tag, network).IsZero()
	answer := ledger.Event{Member: origin.owner(), Net: sn, Outcome: ledger.Answered,
		Started: opened, At: at, Dest: destID(dest, key)}
	if origin.firstResponse != nil {
		origin.firstResponse.answered = true
		answer.TimeoutID = origin.firstResponse.timeoutID
	}
	s.recordLocked(answer)
	if streaking && s.streakSinceLocked(tag, network).IsZero() {
		s.scheduler.notifyProbesLocked()
	}
	if h, ok := s.peekHistoryLocked(tag); ok && h.withdrawServed(at, opened, sn, origin.firstResponse) && s.history != nil {
		s.history.Store(tag, h.toTagHistory(time.Now(), s.hist))
	}
	// One seen before a network change says nothing of the network now.
	if s.detector.matchesGenerationLocked(origin.generation) {
		s.noteNetworkUpLocked(at)
	}
	return true
}

// reconcileLocked acts on what the evidence on network's selection says now,
// whichever member's report changed it: an answer reported late can make a
// miss count, through the member or through the one it took over from.
func (s *MutableAutoSelect) reconcileLocked(network string) {
	sel := s.selected(network)
	if sel == "" {
		return
	}
	now := time.Now()
	if move, byHold := s.trialMoveLocked(network, sel, now); move != "" && move != sel {
		s.moveToTrialLocked(network, sel, move, byHold, false)
		return
	}
	if network == N.NetworkUDP {
		s.closeForTrialLocked(sel, "", now)
	}
	s.probeStreakReplacementLocked(sel, network)
	if network == N.NetworkUDP {
		s.reselectUDPLocked()
	}
}

// answeredSinceOnLocked reports whether one of tag's network conns was
// answered after since. A fast-failover dial succeeding doesn't count: a
// member that blackholes traffic still accepts connections.
func (s *MutableAutoSelect) answeredSinceOnLocked(tag, network string, since time.Time) bool {
	at, _ := s.detector.book.LastAnswer(s.ownerLocked(tag), streakNetFor(network))
	return at.After(since)
}

// noteUnansweredAt records that a network conn to dest, or to the TCP
// destination with destKey key, through origin, opened at opened, was seen at
// at going unanswered while its caller had been waiting for data since
// waitingSince. It doesn't count if the member answered on network since the
// wait began: the wait was this conn's, as a slow destination's. A UDP report
// doesn't count either unless dest had answered through the member before: a
// destination that never answers looks the same as a dead relay.
func (s *MutableAutoSelect) noteUnansweredAt(origin connOrigin, network, dest string, key uint64, opened, waitingSince, at time.Time) {
	s.access.Lock()
	defer s.access.Unlock()
	s.noteUnansweredLocked(origin, network, dest, key, opened, waitingSince, at)
}

// noteUnansweredOffSelection is noteUnanswered for a UDP report that isn't
// chargeable, through a member that isn't the UDP selection. It counts in the
// member's evidence, never its failure window, so a streak of them leaves the
// member (leavingUDPLocked) and sessions stuck on it move, as they would on
// the selection.
func (s *MutableAutoSelect) noteUnansweredOffSelection(origin connOrigin, dest string, opened, waitingSince, at time.Time) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.selected(N.NetworkUDP) != origin.out.Tag() {
		s.noteUnansweredLocked(origin, N.NetworkUDP, dest, 0, opened, waitingSince, at)
	}
}

// noteUnansweredLocked is noteUnanswered with s.access held.
func (s *MutableAutoSelect) noteUnansweredLocked(origin connOrigin, network, dest string, key uint64, opened, waitingSince, at time.Time) {
	if s.isClosed() || !s.originCurrentLocked(origin) || !s.detector.matchesGenerationLocked(origin.generation) || s.lateLocked(origin.out.Tag(), at) {
		return
	}
	tag := origin.out.Tag()
	sn := streakNetFor(network)
	book := s.detector.book
	miss := ledger.Event{Member: origin.owner(), Net: sn, Outcome: ledger.Unanswered, Started: opened, Waiting: waitingSince,
		At: at, Dest: destID(dest, key), Conn: origin.handle}
	s.recordLocked(miss)
	if origin.route == fallbackRoute {
		s.rememberRecoveryFailureLocked(tag, network, waitingSince, at)
	}
	msg := network + " unanswered: tag=" + tag
	if id := destLogID(dest, key); id != "" {
		msg += " dest=" + id
	}
	// One the member answered since, or to a UDP destination that never
	// answered through it, counts toward nothing.
	answeredAt, _ := book.LastAnswer(miss.Member, sn)
	if answeredAt.After(waitingSince) || sn == ledger.UDP && !book.Known(miss.Member, sn, miss.Dest, opened) {
		msg += " uncounted"
	}
	s.logger.Debug(msg + " waited=" + at.Sub(waitingSince).Round(time.Millisecond).String())
	s.afterMissLocked(network, tag, dest, key, waitingSince, at)
}

// afterMissLocked acts on tag having left a conn on network to dest, or for
// a failure to any destination if dest is "", unanswered or failed.
func (s *MutableAutoSelect) afterMissLocked(network, tag, dest string, key uint64, waiting, at time.Time) {
	s.noteSelectionMissLocked(network, tag, dest)
	if network == N.NetworkTCP {
		s.noteFirstTCPMissLocked(tag, key, waiting, at)
	}
	s.probeStreakReplacementLocked(tag, network)
	if network == N.NetworkUDP {
		s.afterUDPFailureLocked(tag)
	}
}
