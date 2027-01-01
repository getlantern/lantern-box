package autoselect

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

// connReport reports a conn's events to the group: one on network through
// origin, set up at opened. It records chargeable failures and starts
// recovery; only primary TCP resets and unanswered writes trigger selection
// confirmation.
type connReport struct {
	s       *MutableAutoSelect
	origin  connOrigin
	network string
	opened  time.Time
	// destKey is a TCP conn's destination's destKey, which its answer
	// doesn't report, or zero if unknown.
	destKey uint64
	// trialFailed is set once a trial's conn reported failing, until it
	// answers again, so it reports a failure once however many ways it fails.
	trialFailed atomic.Bool
	// stream or packet is the conn, untracked when it closes; a non-nil
	// release then runs too. A trial's packet that never answered is closed
	// once it goes unanswered.
	stream  *dataplane.Stream
	packet  *dataplane.Packet
	release func()
}

type firstResponse struct {
	// The group lock orders the timer and reply, which can arrive in either order.
	timeoutID uint64
	answered  bool
	closed    atomic.Bool
}

func (s *MutableAutoSelect) makeHooks(origin connOrigin, network string) *connReport {
	opened := origin.setupStarted
	if opened.IsZero() {
		opened = time.Now()
	}
	if network == N.NetworkTCP {
		origin.firstResponse = new(firstResponse)
	}
	return &connReport{s: s, origin: origin, network: network, opened: opened}
}

func (r *connReport) confirms() bool { return confirms(r.origin, r.network) }

// confirms reports whether failures of a conn on network through origin
// confirm its member: TCP on the selection's own route.
func confirms(origin connOrigin, network string) bool {
	return network == N.NetworkTCP && origin.route == primaryRoute
}

// noteTrialFailed records, once until the conn answers again, that a trial's
// conn failed at at.
func (r *connReport) noteTrialFailed(at time.Time) {
	if r.origin.route == trialRoute && r.trialFailed.CompareAndSwap(false, true) {
		r.s.noteTrialOutcomeTo(r.origin, r.network, "", 0, ledger.Failed, r.opened, time.Time{}, at)
	}
}

func (r *connReport) Unanswered(waitingSince time.Time, dest string, at time.Time) {
	// A UDP handle carries many exchanges; each counts as a conn opened when
	// its wait began.
	exchangeOpened := r.opened
	if r.network == N.NetworkUDP {
		exchangeOpened = waitingSince
	}
	// A trial whose member answered since the wait began didn't fail, and
	// one on a handle from before the era says nothing, as its replies
	// don't.
	if r.origin.route == trialRoute && (r.network != N.NetworkUDP || r.s.inEra(r.opened)) &&
		r.s.claimTrialUnanswered(r.origin, r.network, waitingSince, &r.trialFailed) {
		r.s.noteTrialOutcomeTo(r.origin, r.network, dest, r.destKey, ledger.Unanswered, exchangeOpened, waitingSince, at)
	}
	switch {
	case r.network == N.NetworkUDP && r.s.heldThroughPause(r.opened):
		// An exchange on a handle that predates a pause says nothing about
		// the member, though the exchange began during it.
	case r.s.chargeable(r.origin.out.Tag(), r.origin.route):
		r.s.noteUnansweredAt(r.origin, r.network, dest, r.destKey, exchangeOpened, waitingSince, at)
	case r.network == N.NetworkUDP:
		r.s.noteUnansweredOffSelection(r.origin, dest, exchangeOpened, waitingSince, at)
	}
	// A trial that never answered closes, so an app holding its socket sets
	// up again rather than staying on a member that failed; one that
	// answered serves its app. So does a handle left on a member the group
	// is leaving, once its own wait shows it stuck there past its grace.
	switch {
	case r.packet == nil:
	// A reply arriving meanwhile keeps the handle: closeIfAwaiting decides
	// under the lock that notes it.
	case r.origin.route == trialRoute && !r.packet.Answered():
		r.packet.CloseIfAwaiting(dest, false)
	default:
		r.s.closeIfLeft(r.origin, r.packet, dest)
	}
}

// GraceEnded rechecks whether a silent UDP handle still belongs to a member the group has left.
func (r *connReport) GraceEnded(dest string) {
	// A trial's handle that answered serves its app as any other does.
	if r.packet != nil && (r.origin.route != trialRoute || r.packet.Answered()) {
		r.s.closeIfLeft(r.origin, r.packet, dest)
	}
}

func (r *connReport) Failure(kind adapter.UserFailureKind, cause error, at time.Time) {
	if destinationFailed(cause) {
		if r.confirms() {
			r.s.confirmDestinationFailure(r.origin)
		}
		return
	}
	if lostTransport(cause) {
		// The deferred charge holds only what it needs, not the dead conn.
		r.noteTrialFailed(at)
		s, origin, opened, network, dest := r.s, r.origin, r.opened, r.network, r.destKey
		time.AfterFunc(failureSettle, func() { s.chargeFailure(at, origin, kind, opened, opened, network, dest, cause) })
		return
	}
	waiting := r.opened
	if kind == adapter.UserFailureNoResponse {
		waiting = r.waitingSince()
		silent := r.s.silentDestination(r.origin, r.opened, waiting, r.destKey)
		r.s.logger.Debug("no response: tag=" + r.origin.out.Tag() + " opened=" +
			time.Since(r.opened).Round(time.Millisecond).String() + " ago, destination's=" + strconv.FormatBool(silent))
		if silent {
			return
		}
		r.checkStalledRead(waiting)
	}
	r.noteTrialFailed(at)
	r.s.chargeFailure(at, r.origin, kind, r.opened, waiting, r.network, r.destKey, cause)
}

// waitingSince returns when r's conn began waiting for its first response:
// its first write, or when it opened if that isn't known.
func (r *connReport) waitingSince() time.Time {
	if r.stream != nil {
		if w := r.stream.FirstWrite(); !w.IsZero() {
			return w
		}
	}
	return r.opened
}

// lostTransport reports whether err is a conn closed under it, as when its
// member's transport was torn down, or one the stack aborted, as stackAborted
// reports, with nothing to say what tore it down.
func lostTransport(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) || stackAborted(err)
}

// chargeFailure charges a failure of a conn through origin's member to the
// destination dest identifies, or zero, seen at at, if it is chargeable, and
// confirms a TCP selection that reset or went unanswered. waiting is when the
// conn began waiting for its first response.
func (s *MutableAutoSelect) chargeFailure(at time.Time, origin connOrigin, kind adapter.UserFailureKind, opened, waiting time.Time, network string, dest uint64, cause error) {
	if !s.chargeable(origin.out.Tag(), origin.route) || !s.recordUserFailureAt(at, origin, kind, opened, waiting, network, dest, cause) {
		return
	}
	if confirms(origin, network) && (kind == adapter.UserFailureReset || kind == adapter.UserFailureNoResponse) {
		s.requestFailureConfirmation(origin, "")
	}
}

func (r *connReport) IOError(err error, state dataplane.IOState, excused bool) {
	if failedLocally(err) {
		if r.origin.route == trialRoute {
			r.noteTrialFailed(time.Now())
		} else {
			r.s.noteSelectionSetup(r.origin, r.network, false)
		}
	}
	decision := "candidate"
	switch {
	case excused:
		decision = "excused"
	case destinationFailed(err):
		decision = "destination"
	}
	last := "none"
	if state.HasIO {
		last = "read"
		if state.LastWasWrite {
			last = "write"
		}
	}
	r.s.logger.Debug("data-plane error: tag=" + r.origin.out.Tag() + " decision=" + decision +
		" err=" + fmt.Sprint(err) + " quiet=" + state.Quiet.String() + " last=" + last +
		" proven=" + strconv.FormatBool(state.Proven) + " unanswered=" + strconv.FormatUint(state.Unanswered, 10))
}

func (r *connReport) Activity(at time.Time) { r.s.scheduler.noteDataActivity(at) }

func (r *connReport) Response(at time.Time, dest string) {
	if r.origin.route != trialRoute {
		r.s.noteAnswer(r.origin, r.network, dest, r.destKey, r.opened, at)
		return
	}
	r.s.noteTrialAnswer(r.origin, r.network, dest, r.destKey, r.opened, at)
	// After noteTrialAnswer releases s.access: an unanswered whose wait began
	// before this answer either sees it, if it counted, or set the flag first.
	r.trialFailed.Store(false)
}

func (r *connReport) Closed() {
	tag := r.origin.out.Tag()
	switch {
	case r.stream != nil:
		if r.origin.firstResponse != nil {
			r.origin.firstResponse.closed.Store(true)
		}
		untrackConn(r.s, &r.s.tcpStreams, tag, r.stream)
		r.noteTCPRetry()
	case r.packet != nil:
		untrackConn(r.s, &r.s.udpHandles, tag, r.packet)
	}
	if r.release != nil {
		r.release()
	}
}

func (r *connReport) SlowResponse() {
	if r.confirms() {
		r.s.requestEarlyConfirmation(r.origin)
		r.checkFallbackRead()
	}
}

// Reset leaves failure accounting to the asynchronous Failure callback.
func (r *connReport) Reset() {}
