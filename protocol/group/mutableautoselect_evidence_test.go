package group

import (
	"time"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

// streakLog drives one member's evidence through calls shaped like the
// streak's own, for tests of its rules.
type streakLog struct {
	book    *ledger.Book
	history *localHistory
	// known is the UDP destination misses go to, which answered through the
	// member long before.
	known bool
}

var streakLogMember = ledger.Owner{Tag: "m", Membership: 1}

func newStreakLog(window time.Duration) *streakLog {
	return &streakLog{
		book:    ledger.NewBook(ledgerRules(window)),
		history: newLocalHistory(),
	}
}

// knowDest has the UDP destination misses go to answer through the member
// long before at.
func (l *streakLog) knowDest(at time.Time) {
	if !l.known {
		l.known = true
		recordAt(l.book, ledger.Event{Member: streakLogMember, Net: ledger.UDP, Outcome: ledger.Answered,
			Started: at.Add(-time.Hour), At: at.Add(-time.Hour), Dest: 1})
	}
}

func (l *streakLog) addUnanswered(n ledger.Net, at, opened time.Time, _ time.Duration, key uint64) {
	if n == ledger.UDP {
		l.knowDest(opened)
		key = 1
	}
	recordAt(l.book, ledger.Event{Member: streakLogMember, Net: n, Outcome: ledger.Unanswered, Started: opened, At: at, Dest: key})
}

func (l *streakLog) addUserFailure(failure adapter.UserFailure, n ledger.Net, opened time.Time, window, dedupe time.Duration) bool {
	recordAt(l.book, ledger.Event{Member: streakLogMember, Net: n, Outcome: ledger.Failed, Started: opened, At: failure.At})
	return l.history.addUserFailure(failure, n, window, dedupe)
}

func (l *streakLog) noteUserResponse(n ledger.Net, _ string, opened, at time.Time) {
	recordAt(l.book, ledger.Event{Member: streakLogMember, Net: n, Outcome: ledger.Answered, Started: opened, At: at})
}

func (l *streakLog) streakCount(n ledger.Net, now time.Time, _ time.Duration) uint32 {
	return uint32(l.book.StreakOf(l.book.Member(streakLogMember), n, now).Count)
}

func (l *streakLog) failedSinceAnswer(n ledger.Net, now time.Time, _ time.Duration) bool {
	return l.book.StreakOf(l.book.Member(streakLogMember), n, now).FailedSinceAnswer
}

func (l *streakLog) snapshot(now time.Time, window time.Duration) (uint32, uint32, int, bool) {
	return l.history.snapshot(now, window)
}

// streakCountOf returns tag's live failure streak on n at now.
func (s *MutableAutoSelect) streakCountOf(tag string, n ledger.Net, now time.Time) uint32 {
	s.access.Lock()
	defer s.access.Unlock()
	return uint32(s.evidenceLocked().StreakOf(s.memberEvidenceLocked(tag), n, now).Count)
}

// limitReachedAtOf returns when tag's live failure streak on n reached the
// limit, or zero.
func (s *MutableAutoSelect) limitReachedAtOf(tag string, n ledger.Net) time.Time {
	s.access.Lock()
	defer s.access.Unlock()
	return s.evidenceLocked().StreakOf(s.memberEvidenceLocked(tag), n, time.Now()).LimitAt
}

// noteUserResponse records that a network conn through origin, opened at
// opened, answered at at; dest is used for UDP only.
func (s *MutableAutoSelect) noteUserResponse(origin connOrigin, network, dest string, opened, at time.Time) {
	s.noteAnswer(origin, network, dest, 0, opened, at)
}

// noteTrialAnswered records that a trial conn through origin answered now.
func (s *MutableAutoSelect) noteTrialAnswered(origin connOrigin, network string) {
	now := time.Now()
	s.noteTrialOutcomeTo(origin, network, "", 0, ledger.Answered, now, time.Time{}, now)
}

// noteTrialFailed records that a trial conn through origin failed now.
func (s *MutableAutoSelect) noteTrialFailed(origin connOrigin, network string) {
	now := time.Now()
	s.noteTrialOutcomeTo(origin, network, "", 0, ledger.Failed, now, time.Time{}, now)
}

// failedTrialMember is the member failTrialLocked's trials are made through.
var failedTrialMember = ledger.Owner{Tag: "failed trial"}

// failTrialLocked records n trials for network's selection failing just
// before now. Caller must hold s.access.
func (s *MutableAutoSelect) failTrialLocked(network string, n int) {
	now := time.Now().Add(-time.Millisecond)
	sel := s.ownerLocked(s.selected(network))
	for range n {
		recordTrialAt(s.evidenceLocked(), ledger.Event{Member: failedTrialMember, Net: streakNetFor(network), Outcome: ledger.Failed,
			Started: now, At: now, TrialFor: sel})
	}
}

// failTrial is failTrialLocked for one trial, without s.access held.
func (s *MutableAutoSelect) failTrial(network string) {
	s.access.Lock()
	defer s.access.Unlock()
	s.failTrialLocked(network, 1)
}

// missLocked records network's selection leaving n conns, to destinations
// that never answered through it, unanswered now; on UDP, to one that
// answered just before. Caller must hold s.access.
func (s *MutableAutoSelect) missLocked(network string, n int) {
	now := time.Now()
	sel := s.ownerLocked(s.selected(network))
	sn := streakNetFor(network)
	book := s.evidenceLocked()
	var dest uint64
	if sn == ledger.UDP {
		dest = destID("192.0.2.200:53", 0)
		if !book.Known(sel, sn, dest, now) {
			recordAt(book, ledger.Event{Member: sel, Net: sn, Outcome: ledger.Answered, Started: now.Add(-time.Hour),
				At: now.Add(-time.Hour), Dest: dest})
		}
	}
	for range n {
		recordAt(book, ledger.Event{Member: sel, Net: sn, Outcome: ledger.Unanswered, Started: now, At: now, Dest: dest})
	}
}

// streakCountLocked is streakCountOf with s.access held.
func streakCountLocked(s *MutableAutoSelect, tag string, n ledger.Net, now time.Time) uint32 {
	return uint32(s.evidenceLocked().StreakOf(s.memberEvidenceLocked(tag), n, now).Count)
}

// trialAnswerLocked records a trial through tag for network's selection
// answering now. Caller must hold s.access.
func (s *MutableAutoSelect) trialAnswerLocked(network, tag string) {
	now := time.Now()
	recordTrialAt(s.evidenceLocked(), ledger.Event{Member: s.ownerLocked(tag), Net: streakNetFor(network), Outcome: ledger.Answered,
		Started: now, At: now, TrialFor: s.ownerLocked(s.selected(network))})
}

// recordAt records e in b as reported the moment its I/O saw it.
func recordAt(b *ledger.Book, e ledger.Event) { b.Record(e, e.At) }

// recordTrialAt records e, a trial outcome, in b as reported the moment its
// I/O saw it.
func recordTrialAt(b *ledger.Book, e ledger.Event) { b.RecordTrial(e, e.At) }

// recordUserFailure reports whether a failure of origin's member, on a
// network conn opened at opened, was added to its window. A zero opened means
// unknown. A failure whose cause shows the far end answered ends an outage
// suspicion, and is charged unless its conn predates the outage; any other
// isn't while outage evidence holds, as one from another network generation
// or an earlier era isn't. Neither counts toward a streak if its conn opened
// before an outage ended.
func (s *MutableAutoSelect) recordUserFailure(origin connOrigin, kind adapter.UserFailureKind, opened time.Time, network string, cause error) bool {
	return s.recordUserFailureAt(time.Now(), origin, kind, opened, opened, network, 0, cause)
}

// noteUnanswered records that a network conn to dest through origin, opened
// at opened, went unanswered while its caller had been waiting for data since
// waitingSince. It doesn't count if another of the member's conns on network
// answered meanwhile: the member was delivering, so the wait was this conn's,
// such as an idle keep-alive conn or a slow destination. A UDP report doesn't
// count either unless dest had answered through the member before: a
// destination that never answers looks the same as a dead relay.
func (s *MutableAutoSelect) noteUnanswered(origin connOrigin, network, dest string, opened, waitingSince time.Time) {
	s.noteUnansweredTo(origin, network, dest, 0, opened, waitingSince)
}

// noteUnansweredTo is noteUnanswered for a TCP conn whose destination has
// destKey key, or zero if unknown.
func (s *MutableAutoSelect) noteUnansweredTo(origin connOrigin, network, dest string, key uint64, opened, waitingSince time.Time) {
	s.noteUnansweredAt(origin, network, dest, key, opened, waitingSince, time.Now())
}
