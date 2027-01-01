// Package dataplane observes stream and datagram traffic without replaying application data.
package dataplane

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/quic-go"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/adapter"
)

// MaxNotifiedSources bounds the peers whose first replies bypass rate limiting on one UDP handle.
const MaxNotifiedSources = 64

// MinUnanswered excludes small keepalives while admitting a typical HTTP/2 preface and request.
const MinUnanswered = 256

// Hooks receives events from concurrent I/O, timers and local close.
type Hooks interface {
	// Failure receives a nil cause for stalls and missing responses.
	Failure(kind adapter.UserFailureKind, cause error, at time.Time)
	// IOError runs on the IO goroutine, outside the watchdog's lock.
	IOError(err error, state IOState, excused bool)
	Activity(at time.Time)
	// Response runs synchronously on the first TCP reply and sampled UDP replies.
	Response(at time.Time, dest string)
	// Unanswered runs asynchronously with the start and end of the wait.
	Unanswered(waitingSince time.Time, dest string, at time.Time)
	// Closed runs once, on the conn's first Close.
	Closed()
	// SlowResponse runs asynchronously at most once when the first reply
	// is overdue or the caller closes earlier while waiting for it.
	SlowResponse()
	// GraceEnded runs asynchronously if an overdue UDP peer remains silent.
	GraceEnded(dest string)
	// Reset runs before asynchronous Failure and must not block on I/O.
	Reset()
}

// FailureHooks forwards only failures and resets and requires both callbacks.
type FailureHooks struct {
	OnFailure func(kind adapter.UserFailureKind, cause error)
	OnReset   func()
}

func (h FailureHooks) Failure(kind adapter.UserFailureKind, cause error, _ time.Time) {
	h.OnFailure(kind, cause)
}

func (h FailureHooks) Reset() { h.OnReset() }

func (FailureHooks) IOError(error, IOState, bool) {}

func (FailureHooks) Activity(time.Time) {}

func (FailureHooks) Response(time.Time, string) {}

func (FailureHooks) Unanswered(time.Time, string, time.Time) {}

func (FailureHooks) Closed() {}

func (FailureHooks) SlowResponse() {}

func (FailureHooks) GraceEnded(string) {}

// IOState describes traffic preceding an I/O error.
type IOState struct {
	HasIO        bool
	LastWasWrite bool
	Unanswered   uint64
	Quiet        time.Duration
	Proven       bool
}

// After a reply, only time blocked in Read counts toward a read stall.
type watchdog struct {
	idle                 time.Duration
	FirstResponseTimeout time.Duration
	UnansweredAfter      time.Duration
	SlowResponseAfter    time.Duration
	UnansweredWhileOpen  bool
	ThroughputRecovery   bool
	// ExcuseQuietWrites ignores zero-byte write errors after a quiet period following a read.
	ExcuseQuietWrites bool
	hooks             Hooks
	provedReadBytes   uint64
	born              time.Time
	ioMu              sync.Mutex
	lastIO            time.Time // guarded by ioMu
	lastWasWrite      bool      // guarded by ioMu
	// Guarded by ioMu: the bytes written since the latest read, which was at
	// lastReadAt.
	unanswered uint64
	lastReadAt time.Time
	// Guarded by ioMu: the stall timer, created once the conn is proven,
	// fires idle after the IO that armed it, and one that finds IO since
	// waits out the rest; stallArmed is whether it is pending.
	stallTimer *time.Timer
	stallArmed bool
	// Guarded by ioMu: the response timer fires SlowResponseAfter after the
	// first write while slowPending, then at noResponseAt.
	responseTimer *time.Timer
	slowPending   bool
	noResponseAt  time.Time
	firstWriteAt  time.Time // guarded by ioMu
	// udp is a UDP handle's exchanges, nil for a stream.
	udp                  *datagramExchanges
	readBytes            atomic.Uint64
	progress             transferProgress
	reading              atomic.Int32
	readSince, timeoutAt time.Time // ioMu protects both timestamps.
	// ThroughputTrial runs at most once outside the I/O lock when a trial sustains sufficient throughput.
	ThroughputTrial func(time.Time)
	// FreezeTrial runs at most once outside the I/O lock after FreezeTarget bytes arrive.
	FreezeTrial  func(time.Time)
	FreezeTarget uint64
	received     uint64

	readStarted atomic.Bool
	responded   atomic.Bool
	answered    atomic.Bool // set by the first read of data
	peerClosed  atomic.Bool // set once the far end closed the conn in order, or reset it quiet (endsQuiet)
	closed      atomic.Bool
	proven      atomic.Bool
	stalled     atomic.Bool
	fired       atomic.Bool
	closeOnce   sync.Once
}

// datagramExchanges is a UDP handle's exchanges, guarded by its watchdog's
// ioMu.
type datagramExchanges struct {
	// The current wait: when it began and its destination, the latest
	// destination waited on, whether an unanswered report awaits a reply,
	// when a reply was last passed to response, and the sources a reply has
	// been passed on from. A report leaves the handle's other detection
	// armed, since the group may not count it.
	awaitingSince       time.Time
	awaitingDest        string
	lastDest            string
	reportedSinceAnswer bool
	// reportedDest is the destination of the latest unanswered report.
	reportedDest     string
	lastAnswerNotify time.Time
	notifiedSources  sourceSet
	// silentSince is when the first send since the latest reply went out,
	// or zero once a reply came, maxReplyDelay the longest a reply has
	// taken from such a send, and replied whether any reply has come.
	silentSince   time.Time
	maxReplyDelay time.Duration
	replied       bool
	// The current wait's id; its sends still under way and how many joined
	// it; the join order of the earliest send that sent, or -1; and the
	// latest destination waited on before it began.
	waitID           uint64
	waitSends        int
	waitJoins        int
	waitSentSeq      int
	waitPrevDest     string
	sentTo, readFrom addrName
	// The unanswered timer, once created, is pending until unansweredDue,
	// or not if that is zero. One that fires before its wait is due waits
	// out the rest, so a wait need not re-arm it. A reply leaves it to lapse
	// rather than stopping it: a fire per UnansweredAfter costs less than a
	// timer operation per datagram.
	unansweredTimer *time.Timer
	unansweredDue   time.Time
	// graceTimer runs GraceEnded once a reported handle's grace is over.
	graceTimer *time.Timer
}

func (w *watchdog) init(idle time.Duration, provedReadBytes uint64, hooks Hooks) {
	w.idle = idle
	w.provedReadBytes = provedReadBytes
	w.hooks = hooks
	w.born = time.Now()
}

// isDataPlaneFailure reports whether err should demote the outbound.
// Clean closes, caller cancellation, and timeouts are ignored.
func isDataPlaneFailure(err error) bool {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || closedByServer(err) {
		return false
	}
	return !IsTimeout(err)
}

// closedByServer reports whether err is a QUIC stream the far end canceled
// with code 0, as a Hysteria2 server does on closing a stream in order, such
// as when its destination closed: a clean close.
func closedByServer(err error) bool {
	se, ok := errors.AsType[*quic.StreamError](err)
	return ok && se.Remote && se.ErrorCode == 0
}

// IsTimeout reports whether the first wrapped network error indicates a timeout.
func IsTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// endsQuiet reports whether an IO error that moved no bytes ends a conn that
// has been quiet since its last read.
func endsQuiet(n int, state IOState) bool {
	return n == 0 && state.HasIO && !state.LastWasWrite && state.Quiet >= ResetQuiet
}

func (w *watchdog) noteIO(n int, err error, isRead bool) {
	w.noteIOFrom(n, err, isRead, M.Socksaddr{}, time.Time{})
}

// noteIOFrom is noteIO for a read that reports where its datagram came from.
func (w *watchdog) noteIOFrom(n int, err error, isRead bool, source M.Socksaddr, readStart time.Time) {
	var now time.Time
	if n > 0 && err == nil {
		now = time.Now()
		// Before the stalled check: a stall leaves the conn open, and
		// traffic that resumes on it is still use of the group.
		w.hooks.Activity(now)
	}
	// Before the stalled check too: an answer that arrives after the conn
	// was reported unanswered still shows the member delivering.
	if isRead && n > 0 {
		at := now
		if at.IsZero() {
			at = time.Now()
		}
		first := !w.answered.Load() && w.answered.CompareAndSwap(false, true)
		switch {
		case w.UnansweredWhileOpen:
			if dest, notify := w.noteDatagramReceived(at, source); notify {
				w.hooks.Response(at, dest)
			}
		case first:
			// The hook can block on the group's lock, so the response
			// timers stop first.
			if w.needsResponseTracking() {
				w.markResponded()
			}
			w.hooks.Response(at, "")
		}
	}
	// Short-circuit once stalled: a late noteIO must not re-arm the
	// timer or attribute a failure after the conn is logically gone.
	if w.stalled.Load() {
		return
	}
	closed := n == 0 && (isRead && errors.Is(err, io.EOF) || closedByServer(err))
	if closed {
		w.peerClosed.Store(true)
	}
	if w.needsResponseTracking() {
		var wroteAt time.Time
		if closed && w.UnansweredAfter > 0 {
			wroteAt = w.FirstWrite()
		}
		switch {
		case !wroteAt.IsZero():
			if w.stalled.CompareAndSwap(false, true) {
				w.reportUnanswered(wroteAt, "")
			}
			return
		case isRead && (n > 0 || (err != nil && !IsTimeout(err))):
			w.markResponded()
		case !isRead && n > 0:
			w.startFirstResponseTimer()
		}
	}
	if isDataPlaneFailure(err) {
		state := w.snapshotIO()
		excused := (isRead || w.ExcuseQuietWrites) && endsQuiet(n, state)
		if excused {
			// The far end ended the conn, as one idle too long: a close
			// after it waited for nothing.
			w.peerClosed.Store(true)
		} else {
			w.fireResetFailure(err)
		}
		w.hooks.IOError(err, state, excused)
		return
	}
	// Ignore empty I/O and benign terminal conditions, but add bytes read with
	// them to received.
	if n <= 0 {
		return
	}
	if err != nil {
		if isRead && !readStart.IsZero() {
			w.ioMu.Lock()
			confirmed := w.receiveLocked(n)
			w.ioMu.Unlock()
			if confirmed != nil {
				confirmed(time.Now())
			}
		}
		return
	}
	// Mark the conn proven once cumulative Read bytes cross the
	// threshold. provedReadBytes==0 keeps the legacy "any non-empty Read
	// proves" behavior for tests that don't care about the threshold;
	// production callers always pass a non-zero default.
	if isRead && !w.proven.Load() && w.readBytes.Add(uint64(n)) >= w.provedReadBytes {
		w.proven.Store(true)
	}
	var improved func(time.Time)
	w.ioMu.Lock()
	if isRead && !readStart.IsZero() {
		improved = w.receiveLocked(n)
	}
	// An IO that took its time getting here doesn't undo a later one, whose
	// time the stall counts from.
	if !now.Before(w.lastIO) {
		w.lastIO, w.lastWasWrite = now, !isRead
	}
	// Likewise a write counts unless a later read answered it. A read recorded
	// after a later write still clears that write's bytes: exact accounting
	// would need each write's time, and the cost is a stall gone uncharged,
	// never one charged wrongly.
	switch {
	case now.Before(w.lastReadAt):
	case isRead:
		if !readStart.IsZero() {
			if w.progress.read(n, readStart, now, w.lastReadAt, w.unanswered, w.ThroughputRecovery, w.ThroughputTrial != nil) {
				improved = w.ThroughputTrial
				w.ThroughputTrial = nil
			}
		}
		w.lastReadAt, w.unanswered = now, 0
	default:
		w.unanswered += uint64(n)
	}
	w.armStallLocked()
	// A later read may have been recorded first.
	improvedAt := now
	if w.lastReadAt.After(now) {
		improvedAt = w.lastReadAt
	}
	w.ioMu.Unlock()
	if improved != nil {
		improved(improvedAt)
	}
}

// receiveLocked counts n bytes read, whatever order concurrent reads are
// recorded in. If they reach FreezeTarget, it clears and returns FreezeTrial,
// which must run without ioMu held.
func (w *watchdog) receiveLocked(n int) (confirmed func(time.Time)) {
	w.received += uint64(n)
	if w.FreezeTrial != nil && w.received >= w.FreezeTarget {
		confirmed, w.FreezeTrial = w.FreezeTrial, nil
	}
	return confirmed
}

func (w *watchdog) armStallLocked() {
	if !w.proven.Load() || w.stallArmed || w.stalled.Load() {
		return
	}
	w.stallArmed = true
	if w.stallTimer == nil {
		w.stallTimer = time.AfterFunc(w.idle, w.fireStall)
	} else {
		w.stallTimer.Reset(w.idle)
	}
}

func (w *watchdog) snapshotIO() IOState {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	last := w.lastIO
	hasIO := !last.IsZero()
	if !hasIO {
		last = w.born
	}
	return IOState{
		HasIO:        hasIO,
		LastWasWrite: w.lastWasWrite,
		Unanswered:   w.unanswered,
		Quiet:        time.Since(last),
		Proven:       w.proven.Load(),
	}
}

// closeWatchdog sets stalled=true before Stop so any concurrent noteIO
// short-circuits and any concurrent fireStall CAS-fails — late I/O can't
// deliver a phantom onFailure after Close.
func (w *watchdog) closeWatchdog() (firstClose bool) {
	w.closeOnce.Do(func() {
		w.stalled.Store(true)
		w.closed.Store(true)
		w.ioMu.Lock()
		if w.stallTimer != nil {
			w.stallTimer.Stop()
		}
		w.stopResponseTimerLocked()
		if w.udp != nil && w.udp.unansweredTimer != nil {
			w.udp.unansweredTimer.Stop()
		}
		if w.udp != nil && w.udp.graceTimer != nil {
			w.udp.graceTimer.Stop()
		}
		w.ioMu.Unlock()
		w.hooks.Closed()
		firstClose = true
	})
	return firstClose
}

func (w *watchdog) needsResponseTracking() bool {
	return w.FirstResponseTimeout > 0 && !w.responded.Load()
}

func (w *watchdog) startFirstResponseTimer() {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	if w.responseTimer != nil || w.responded.Load() || w.stalled.Load() {
		return
	}
	w.noResponseAt = time.Now().Add(w.FirstResponseTimeout)
	first := w.FirstResponseTimeout
	if w.SlowResponseAfter > 0 && w.SlowResponseAfter < first {
		first, w.slowPending = w.SlowResponseAfter, true
	}
	w.responseTimer = time.AfterFunc(first, w.fireResponseTimer)
}

// fireResponseTimer reports a slow response while one is pending, then a
// missing one.
func (w *watchdog) fireResponseTimer() {
	w.ioMu.Lock()
	if !w.slowPending {
		w.ioMu.Unlock()
		w.fireNoResponse()
		return
	}
	w.slowPending = false
	fire := !w.responded.Load() && !w.stalled.Load()
	if fire {
		w.responseTimer.Reset(time.Until(w.noResponseAt))
	}
	w.ioMu.Unlock()
	if fire {
		go w.hooks.SlowResponse()
	}
}

// AwaitingFirstResponse reports whether the first write has waited minWait for a response. A zero wait includes unwritten streams.
func (w *Stream) AwaitingFirstResponse(now time.Time, minWait time.Duration) bool {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	if w.responded.Load() || w.answered.Load() {
		return false
	}
	return minWait == 0 || (!w.firstWriteAt.IsZero() && now.Sub(w.firstWriteAt) >= minWait)
}

// noteWriteStarting starts waiting for a response as a write begins, since a
// first write can block on a deferred handshake while its caller waits. It
// returns what noteFirstWrite does.
func (w *Stream) noteWriteStarting(p []byte) (before methodPrefix, noted bool) {
	if w.UnansweredAfter > 0 {
		before, noted = w.noteFirstWrite(p)
	}
	if !w.stalled.Load() && w.needsResponseTracking() {
		w.startFirstResponseTimer()
	}
	return before, noted
}

// noteFirstWrite records when the first write began and adds p to the method
// prefix until that is decided. It reports whether it added p and, if so,
// returns the prefix from before it.
func (w *Stream) noteFirstWrite(p []byte) (before methodPrefix, noted bool) {
	if w.prefixDone.Load() {
		return methodPrefix{}, false
	}
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	if w.firstWriteAt.IsZero() {
		if w.stalled.Load() {
			return methodPrefix{}, false
		}
		w.firstWriteAt = time.Now()
	}
	if w.prefixDone.Load() {
		return methodPrefix{}, false
	}
	before = w.method
	w.prefixDone.Store(w.method.consume(p))
	return before, true
}

// notePartialWrite replaces the bytes noteFirstWrite added after before with
// sent, those the write delivered, as its caller may send the rest again. A
// recognized method stands, as an overlapping write may have sent the request.
func (w *Stream) notePartialWrite(before methodPrefix, sent []byte) {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	if w.prefixDone.Load() && w.method.possible != 0 {
		return
	}
	w.method = before
	w.prefixDone.Store(len(sent) > 0 && w.method.consume(sent))
}

// A methodPrefix tracks candidate methods across writes without retaining request bytes.
type methodPrefix struct {
	possible uint16
	offset   uint8
}

func (m *methodPrefix) consume(p []byte) bool {
	if m.offset == 0 && len(p) > 0 && (p[0] < 'A' || p[0] > 'Z') {
		return true
	}
	methods := [...]string{"GET ", "HEAD ", "POST ", "PUT ", "DELETE ", "CONNECT ", "OPTIONS ", "TRACE ", "PATCH "}
	if m.offset == 0 {
		m.possible = 1<<len(methods) - 1
	}
	for i, method := range methods {
		bit := uint16(1 << i)
		if m.possible&bit == 0 {
			continue
		}
		rest := method[m.offset:]
		n := min(len(rest), len(p))
		if string(p[:n]) != rest[:n] {
			m.possible &^= bit
		} else if n == len(rest) {
			return true
		}
	}
	if m.possible == 0 {
		return true
	}
	m.offset += uint8(len(p))
	return false
}

// StartsWithHTTPMethod reports whether the stream opened with a recognized
// HTTP method followed by a space, even if the write of it failed. Tracking
// requires a positive UnansweredAfter.
func (w *Stream) StartsWithHTTPMethod() bool {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	return w.prefixDone.Load() && w.method.possible != 0
}

// datagramWait identifies the wait a send began or joined, the send's place
// in it, when it began and where to, so its outcome can be recorded against
// the wait.
type datagramWait struct {
	id    uint64
	seq   int
	since time.Time
	dest  string
}

// beginDatagramWait starts a wait for a reply to a datagram about to be sent
// to dest, unless one is already running. It runs before the send, so a reply
// read before the send returns still ends the wait.
func (w *watchdog) beginDatagramWait(dest M.Socksaddr) datagramWait {
	// An idle stall leaves the handle open, so exchanges are still watched.
	if !w.UnansweredWhileOpen || w.closed.Load() {
		return datagramWait{}
	}
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	x := w.udp
	// Unwrapped so an IPv4 destination has one spelling however the
	// datagram was addressed.
	to := x.lastDest
	if dest = dest.Unwrap(); dest.IsValid() {
		to = x.sentTo.of(dest)
	}
	if !x.awaitingSince.IsZero() {
		x.waitSends++
		x.waitJoins++
		return datagramWait{id: x.waitID, seq: x.waitJoins, since: time.Now(), dest: to}
	}
	x.waitID++
	started := datagramWait{id: x.waitID, since: time.Now(), dest: to}
	x.awaitingSince, x.waitSends, x.waitJoins, x.waitSentSeq, x.waitPrevDest = started.since, 1, 0, -1, x.lastDest
	x.lastDest, x.awaitingDest = to, to
	w.armUnansweredLocked(w.unansweredDueLocked(started.since))
	return started
}

// unansweredDueLocked returns when a UDP wait begun at since is reported
// unanswered. Caller must hold ioMu.
func (w *watchdog) unansweredDueLocked(since time.Time) time.Time {
	x := w.udp
	due := since.Add(w.UnansweredAfter)
	// A handle that never had a reply has no reply cadence to wait out.
	if x.reportedSinceAnswer && x.replied && !x.silentSince.IsZero() {
		if repeat := x.silentSince.Add(x.repeatSilenceLocked()); repeat.After(due) {
			return repeat
		}
	}
	return due
}

// repeatSilenceLocked returns how long a handle that has had replies goes
// without one before it is reported again. Caller must hold the watchdog's
// ioMu.
func (x *datagramExchanges) repeatSilenceLocked() time.Duration {
	return max(UDPRepeatSilence, min(2*x.maxReplyDelay, UDPUnansweredMax))
}

// armUnansweredLocked has the unanswered timer fire by due. Caller must hold
// ioMu.
func (w *watchdog) armUnansweredLocked(due time.Time) {
	x := w.udp
	switch {
	case x.unansweredTimer == nil:
		x.unansweredTimer = time.AfterFunc(time.Until(due), w.fireUnansweredWhileOpen)
	case x.unansweredDue.IsZero() || due.Before(x.unansweredDue):
		x.unansweredTimer.Reset(time.Until(due))
	default:
		return
	}
	x.unansweredDue = due
}

// endDatagramSend records whether a send that began or joined wait sent its
// datagram. A wait still running is for the earliest send that sent: its
// destination, from when it began. Once every send has ended and none sent,
// the wait is undone.
func (w *watchdog) endDatagramSend(wait datagramWait, sent bool) {
	if wait.id == 0 {
		return
	}
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	x := w.udp
	if x.awaitingSince.IsZero() || wait.id != x.waitID {
		return
	}
	x.waitSends--
	if sent && (x.waitSentSeq < 0 || wait.seq < x.waitSentSeq) {
		x.waitSentSeq = wait.seq
		x.awaitingSince, x.awaitingDest, x.lastDest = wait.since, wait.dest, wait.dest
		if x.silentSince.IsZero() {
			x.silentSince = wait.since
		}
		w.armUnansweredLocked(w.unansweredDueLocked(wait.since))
		return
	}
	if x.waitSends > 0 || x.waitSentSeq >= 0 {
		return
	}
	// The timer, finding no wait, lapses.
	x.awaitingSince, x.lastDest = time.Time{}, x.waitPrevDest
}

// noteDatagramReceived ends the current wait, since the handle delivered,
// and reports whether to pass the reply on and the address it came from,
// source, falling back to the destination waited on when source is unknown.
// A reply credits its destination only if it comes back addressed as it was
// sent, as sing-box's NAT-wrapped conns are; otherwise detection for that
// destination stays quiet rather than misfiring. The first reply from each of
// up to MaxNotifiedSources sources is passed on; others at most once per
// AnswerNotifyInterval.
func (w *watchdog) noteDatagramReceived(at time.Time, source M.Socksaddr) (dest string, notify bool) {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	x := w.udp
	if source = source.Unwrap(); source.IsValid() {
		dest = x.readFrom.of(source)
	} else if dest = x.lastDest; !x.awaitingSince.IsZero() {
		dest = x.awaitingDest
	}
	// A reply after an unanswered report is always passed on, ending the
	// streak it fed (AnswerNotifyInterval).
	notify = x.lastAnswerNotify.IsZero() || at.Sub(x.lastAnswerNotify) >= AnswerNotifyInterval
	// Past the limit, as on a peer-to-peer socket, new sources share the
	// AnswerNotifyInterval pass, which bounds the group lock taken per handle.
	if dest != "" && !x.notifiedSources.has(dest) && x.notifiedSources.len() < MaxNotifiedSources {
		x.notifiedSources.add(dest)
		notify = true
	}
	// The timer, finding no wait, lapses.
	x.awaitingSince = time.Time{}
	x.reportedSinceAnswer, x.replied = false, true
	if !x.silentSince.IsZero() {
		x.maxReplyDelay = max(x.maxReplyDelay, at.Sub(x.silentSince))
		x.silentSince = time.Time{}
	}
	if notify {
		x.lastAnswerNotify = at
	}
	return dest, notify
}

// sourceListMax is how many sources a sourceSet lists before it switches to a
// map: a handle mostly hears from one or two, for which a map costs far more.
const sourceListMax = 8

// sourceSet is a set of source names.
type sourceSet struct {
	list []string
	set  map[string]struct{}
}

func (s *sourceSet) len() int {
	if s.set != nil {
		return len(s.set)
	}
	return len(s.list)
}

func (s *sourceSet) has(name string) bool {
	if s.set != nil {
		_, ok := s.set[name]
		return ok
	}
	return slices.Contains(s.list, name)
}

func (s *sourceSet) add(name string) {
	switch {
	case s.set != nil:
		s.set[name] = struct{}{}
	case len(s.list) < sourceListMax:
		s.list = append(s.list, name)
	default:
		s.set = make(map[string]struct{}, 2*sourceListMax)
		for _, n := range s.list {
			s.set[n] = struct{}{}
		}
		s.set[name] = struct{}{}
		s.list = nil
	}
}

// addrName caches the string form of the address last named, since a
// handle's datagrams mostly go to and come from the same one.
type addrName struct {
	addr M.Socksaddr
	name string
}

func (a *addrName) of(addr M.Socksaddr) string {
	if a.name == "" || a.addr != addr {
		a.addr, a.name = addr, addr.String()
	}
	return a.name
}

func (w *watchdog) fireUnansweredWhileOpen() {
	w.ioMu.Lock()
	x := w.udp
	x.unansweredDue = time.Time{}
	since, dest := x.awaitingSince, x.awaitingDest
	// Until one of its sends has sent, the wait may be for nothing; a send
	// that does re-arms the timer.
	waiting := !since.IsZero() && x.waitSentSeq >= 0 && !w.closed.Load()
	due := w.unansweredDueLocked(since)
	// Read under ioMu, so a wait begun after this report starts no earlier.
	now := time.Now()
	report := waiting && !now.Before(due)
	switch {
	case report:
		x.awaitingSince, x.reportedSinceAnswer, x.reportedDest = time.Time{}, true, dest
		if x.replied && !x.silentSince.IsZero() {
			w.armGraceLocked(x.silentSince.Add(x.repeatSilenceLocked()), dest)
		}
	case waiting:
		w.armUnansweredLocked(due)
	}
	w.ioMu.Unlock()
	if report {
		go w.hooks.Unanswered(since, dest, now)
	}
}

// armGraceLocked runs GraceEnded with dest at end, the reported handle's
// grace end. Caller must hold ioMu.
func (w *watchdog) armGraceLocked(end time.Time, dest string) {
	x := w.udp
	if x.graceTimer != nil {
		x.graceTimer.Stop()
	}
	x.graceTimer = time.AfterFunc(time.Until(end), func() { w.hooks.GraceEnded(dest) })
}

// AwaitingReply returns the awaited peer and whether the matching exchange is overdue.
// An empty dest matches any peer. Grace allows extra time after a prior reply.
func (w *Packet) AwaitingReply(now time.Time, dest string, grace bool) (string, bool) {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	return w.awaitingReplyLocked(now, dest, grace)
}

func (w *watchdog) awaitingReplyLocked(now time.Time, dest string, grace bool) (string, bool) {
	x := w.udp
	waiting := !x.awaitingSince.IsZero() && x.waitSentSeq >= 0 && (dest == "" || x.awaitingDest == dest)
	reported := x.reportedSinceAnswer && (dest == "" || x.reportedDest == dest)
	overdue := waiting && !now.Before(w.unansweredDueLocked(x.awaitingSince))
	awaited := x.awaitingDest
	if reported && !overdue {
		awaited = x.reportedDest
	}
	switch {
	case !reported && !overdue:
		return awaited, false
	case grace && x.replied && !x.silentSince.IsZero():
		return awaited, !now.Before(x.silentSince.Add(x.repeatSilenceLocked()))
	}
	return awaited, true
}

// FirstWrite returns the first tracked write time, or zero if none was tracked.
func (w *watchdog) FirstWrite() time.Time {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	return w.firstWriteAt
}

// reportUnanswered dispatches Hooks.Unanswered asynchronously after the caller sets stalled.
func (w *watchdog) reportUnanswered(waitingSince time.Time, dest string) {
	if !w.fired.CompareAndSwap(false, true) {
		return
	}
	go w.hooks.Unanswered(waitingSince, dest, time.Now())
}

// closeUnanswered can request a probe before UnansweredAfter, but only
// a full wait counts as a miss. After a short reply, a parked read can
// still look like an interrupted transfer.
func (w *watchdog) closeUnanswered() {
	if w.UnansweredAfter <= 0 || w.peerClosed.Load() {
		return
	}
	w.ioMu.Lock()
	var since time.Time
	var dest string
	switch {
	case w.UnansweredWhileOpen:
		dest = w.udp.awaitingDest
		if w.udp.waitSentSeq >= 0 {
			since = w.udp.awaitingSince
		}
	case !w.answered.Load():
		since = w.firstWriteAt
	case w.lastWasWrite && (!w.progress.streaming || w.unanswered >= MinUnanswered):
		since = w.lastIO
	case !w.progress.streaming:
		since = w.freezeSinceLocked(time.Now())
	}
	due := since.Add(w.UnansweredAfter)
	if w.UnansweredWhileOpen && !since.IsZero() {
		due = w.unansweredDueLocked(since)
	}
	report := !since.IsZero() && !time.Now().Before(due) && w.stalled.CompareAndSwap(false, true)
	confirm := w.slowPending && w.unanswered > 0 && w.readStarted.Load() &&
		!w.answered.Load() && !w.responded.Load() && w.stalled.CompareAndSwap(false, true)
	if report && w.UnansweredWhileOpen {
		// The open-handle timer must not report this wait as well.
		w.udp.awaitingSince = time.Time{}
	}
	w.ioMu.Unlock()
	if report {
		w.reportUnanswered(since, dest)
	} else if confirm {
		go w.hooks.SlowResponse()
	}
}

// markResponded and fireNoResponse decide under ioMu, so a reply recorded
// before the timeout decision is never charged.
func (w *watchdog) markResponded() {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	w.responded.Store(true)
	w.stopResponseTimerLocked()
}

// stopResponseTimerLocked stops the response timer for good, once responded
// or stalled is set, and drops it so an open conn doesn't keep it.
func (w *watchdog) stopResponseTimerLocked() {
	if w.responseTimer != nil {
		w.responseTimer.Stop()
		w.responseTimer = nil
	}
}

func (w *watchdog) fireNoResponse() {
	w.ioMu.Lock()
	charge := !w.responded.Load() && w.stalled.CompareAndSwap(false, true)
	w.ioMu.Unlock()
	if !charge || !w.fired.CompareAndSwap(false, true) {
		return
	}
	w.hooks.Failure(adapter.UserFailureNoResponse, nil, time.Now())
}

// fireStall is the stall timer's callback: it demotes a proven conn that went
// quiet mid-stream, idle having passed since its last non-empty IO, once it
// has written at least MinUnanswered bytes since its last read,
// which also means its last IO was a write. It decides under ioMu, which IO
// takes to record itself, so IO either came before and defers the stall or
// comes after a conn already stalled.
func (w *watchdog) fireStall() {
	w.ioMu.Lock()
	if quiet := time.Since(w.lastIO); quiet < w.idle && !w.stalled.Load() {
		w.stallTimer.Reset(w.idle - quiet)
		w.ioMu.Unlock()
		return
	}
	w.stallArmed = false
	charge := w.unanswered >= MinUnanswered && w.proven.Load() && w.stalled.CompareAndSwap(false, true) &&
		w.fired.CompareAndSwap(false, true)
	w.ioMu.Unlock()
	if charge {
		w.hooks.Failure(adapter.UserFailureStall, nil, time.Now())
	}
}

// fireResetFailure attributes a non-excused error once, even on an unproven conn.
func (w *watchdog) fireResetFailure(cause error) {
	if !w.stalled.CompareAndSwap(false, true) || !w.fired.CompareAndSwap(false, true) {
		return
	}
	at := time.Now()
	w.hooks.Reset()
	// failure runs on its own goroutine to avoid deadlocks: it may call back
	// into the selector, which may hold locks that the data-plane IO path
	// also needs.
	go w.hooks.Failure(adapter.UserFailureReset, cause, at)
}

// Stream monitors a connection for unanswered writes and stalled reads.
type Stream struct {
	net.Conn
	watchdog
	// ioMu protects method. prefixDone is whether it is decided, which a
	// partial write can undo unless a method was recognized.
	prefixDone atomic.Bool
	method     methodPrefix
}

// NewStream wraps c with independent stall and response tracking. Set optional thresholds before the first I/O.
func NewStream(c net.Conn, idle time.Duration, provedReadBytes uint64, hooks Hooks) *Stream {
	d := &Stream{Conn: c}
	d.init(idle, provedReadBytes, hooks)
	return d
}

// Read counts time blocked on the underlying stream toward transfer stalls.
func (d *Stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return d.Conn.Read(p)
	}
	if d.SlowResponseAfter > 0 && !d.readStarted.Load() {
		d.readStarted.Store(true)
	}
	if d.UnansweredAfter <= 0 {
		n, err := d.Conn.Read(p)
		d.noteIO(n, err, true)
		return n, err
	}
	d.ioMu.Lock()
	started := time.Now()
	if d.reading.Add(1) == 1 {
		d.readSince = started
		d.timeoutAt = time.Time{}
	}
	d.ioMu.Unlock()
	n, err := d.Conn.Read(p)
	var timeoutAt time.Time
	if n == 0 && err != nil && IsTimeout(err) {
		timeoutAt = time.Now()
	}
	d.ioMu.Lock()
	if d.reading.Add(-1) == 0 {
		if !timeoutAt.IsZero() {
			d.readSince = started
			d.timeoutAt = timeoutAt
		} else {
			d.readSince = time.Time{}
		}
	}
	d.ioMu.Unlock()
	d.noteIOFrom(n, err, true, M.Socksaddr{}, started)
	return n, err
}

// Write starts tracking the first request before a potentially blocking write.
func (d *Stream) Write(p []byte) (int, error) {
	var before methodPrefix
	var noted bool
	if len(p) > 0 {
		before, noted = d.noteWriteStarting(p)
	}
	n, err := d.Conn.Write(p)
	if noted && n < len(p) {
		d.notePartialWrite(before, p[:max(n, 0)])
	}
	d.noteIO(n, err, false)
	return n, err
}

// Close stops monitoring and closes the underlying stream at most once.
func (d *Stream) Close() error {
	d.closeUnanswered()
	if !d.closeWatchdog() {
		return nil
	}
	return d.Conn.Close()
}

// Upstream exposes the wrapped stream for optional interface discovery.
func (d *Stream) Upstream() any { return d.Conn }

// Packet tracks unanswered exchanges separately from transport errors.
type Packet struct {
	net.PacketConn
	watchdog
	exchanges datagramExchanges
	writer    N.PacketWriter
}

// NewPacket wraps c while preserving packet buffer ownership and destination addresses.
func NewPacket(
	c net.PacketConn,
	idle time.Duration,
	provedReadBytes uint64,
	hooks Hooks,
) *Packet {
	d := &Packet{PacketConn: c, writer: bufio.NewPacketConn(c)}
	d.init(idle, provedReadBytes, hooks)
	d.udp = &d.exchanges
	return d
}

// ReadFrom attributes replies to their source when available.
func (d *Packet) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := d.PacketConn.ReadFrom(p)
	var source M.Socksaddr
	if n > 0 && err == nil && d.UnansweredWhileOpen {
		source = socksaddrFromNet(addr)
	}
	d.noteIOFrom(n, err, true, source, time.Time{})
	return n, addr, err
}

// WriteTo starts an exchange that a failed send can withdraw.
func (d *Packet) WriteTo(p []byte, addr net.Addr) (int, error) {
	var started datagramWait
	if len(p) > 0 {
		started = d.beginDatagramWait(socksaddrFromNet(addr))
	}
	n, err := d.PacketConn.WriteTo(p, addr)
	d.endDatagramSend(started, err == nil && n > 0)
	d.noteIO(n, err, false)
	return n, err
}

// ReadPacket reads into the supplied buffer and returns the source address.
func (d *Packet) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	_, addr, err := buffer.ReadPacketFrom(d)
	if err != nil {
		return M.Socksaddr{}, err
	}
	return M.SocksaddrFromNet(addr).Unwrap(), nil
}

// WritePacket preserves domain destinations when the underlying writer supports them.
func (d *Packet) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	n := buffer.Len()
	var started datagramWait
	if n > 0 {
		started = d.beginDatagramWait(destination)
	}
	err := d.writer.WritePacket(buffer, destination)
	d.endDatagramSend(started, err == nil)
	d.noteIO(n, err, false)
	return err
}

// Close stops monitoring and closes the underlying packet connection at most once.
func (d *Packet) Close() error {
	d.closeUnanswered()
	if !d.closeWatchdog() {
		return nil
	}
	return d.PacketConn.Close()
}

// CloseIfAwaiting reports whether the exchange was still overdue at the synchronized close decision.
func (d *Packet) CloseIfAwaiting(dest string, grace bool) bool {
	d.ioMu.Lock()
	_, stuck := d.awaitingReplyLocked(time.Now(), dest, grace)
	if stuck {
		d.closed.Store(true)
	}
	d.ioMu.Unlock()
	if stuck {
		d.Close()
	}
	return stuck
}

// Upstream exposes the wrapped connection for optional interface discovery.
func (d *Packet) Upstream() any { return d.PacketConn }

// socksaddrFromNet is M.SocksaddrFromNet, taking the common *net.UDPAddr
// without its type switches.
func socksaddrFromNet(addr net.Addr) M.Socksaddr {
	if u, ok := addr.(*net.UDPAddr); ok {
		if a := M.SocksaddrFromNetIP(netip.AddrPortFrom(M.AddrFromIP(u.IP), uint16(u.Port))); a.IsValid() {
			return a
		}
	}
	return M.SocksaddrFromNet(addr)
}

var (
	_ net.Conn        = (*Stream)(nil)
	_ N.NetPacketConn = (*Packet)(nil)
)

// SetDestination supplies the initial peer before the first datagram.
func (d *Packet) SetDestination(dest string) { d.exchanges.lastDest = dest }

// Hooks returns the observer installed when the packet connection was wrapped.
func (d *Packet) Hooks() Hooks { return d.hooks }

// Answered reports whether the connection has delivered any data.
func (w *watchdog) Answered() bool { return w.answered.Load() }

// IsClosed reports whether local close has started.
func (d *Stream) IsClosed() bool { return d.closed.Load() }

// Reading reports whether a nonempty read is in flight on a monitored stream.
func (d *Stream) Reading() bool { return d.reading.Load() > 0 }

// BlockedRead reports whether the first reply is overdue on an open read.
func (w *Stream) BlockedRead() bool {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	return !w.closed.Load() && !w.responded.Load() && !w.answered.Load() && w.reading.Load() > 0 && time.Since(w.readSince) >= UnansweredAfter
}
