package group

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

func (s *MutableAutoSelect) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "MutableAutoSelect.DialContext", trace.WithAttributes(
		attribute.String("network", network),
		attribute.StringSlice("supported_network_options", s.Network()),
		tagAttr("outbound", s.Now()),
		tagAttr("tag", s.Tag()),
		attribute.String("type", s.Type()),
	))
	defer span.End()
	conn, err := setUp(ctx, s, streamKind{s, network, destination})
	if err != nil {
		recordError(span, err)
	}
	return conn, err
}

func (s *MutableAutoSelect) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	ctx, span := otel.Tracer(tracerName).Start(ctx, "MutableAutoSelect.ListenPacket", trace.WithAttributes(
		attribute.StringSlice("supported_network_options", s.Network()),
		tagAttr("outbound", s.Now()),
		tagAttr("tag", s.Tag()),
		attribute.String("type", s.Type()),
	))
	defer span.End()
	conn, err := setUp(ctx, s, packetKind{s, destination})
	if err != nil {
		recordError(span, err)
	}
	return conn, err
}

func (s *MutableAutoSelect) NewConnection(ctx context.Context, conn net.Conn, metadata A.InboundContext, onClose N.CloseHandlerFunc) {
	s.connMgr.NewConnection(ctx, s, conn, metadata, onClose)
}

func (s *MutableAutoSelect) NewPacketConnection(ctx context.Context, conn N.PacketConn, metadata A.InboundContext, onClose N.CloseHandlerFunc) {
	s.connMgr.NewPacketConnection(ctx, s, conn, metadata, onClose)
}

// connKind is how setUp sets up and hands out one kind of conn, C. Kinds are
// values rather than closures, so a setup allocates nothing for them.
type connKind[C io.Closer] interface {
	network() string
	// dial sets up a conn through o, for a trial or a failover.
	dial(ctx context.Context, o A.Outbound) (C, error)
	// dialSelection sets up a conn through origin, the selection's, at
	// dialed; a non-nil release goes to wrap.
	dialSelection(ctx context.Context, origin connOrigin, dialed time.Time) (C, func(), error)
	// wrap watches c, set up through origin, and returns what the caller gets.
	wrap(c C, origin connOrigin, release func()) C
	// recheck reports whether a conn through the selection is abandoned,
	// once registered, if its member failed since it was dialed.
	recheck() bool
	// dest identifies the conn's destination as the evidence does, or is
	// zero if unknown.
	dest() uint64
}

// streamKind is DialContext's conn to destination on network.
type streamKind struct {
	s           *MutableAutoSelect
	net         string
	destination M.Socksaddr
}

func (k streamKind) network() string { return k.net }

func (k streamKind) dial(ctx context.Context, o A.Outbound) (net.Conn, error) {
	return o.DialContext(ctx, k.net, k.destination)
}

func (k streamKind) dialSelection(ctx context.Context, origin connOrigin, dialed time.Time) (net.Conn, func(), error) {
	return k.s.dialPrimary(ctx, origin, k.net, k.destination, dialed)
}

func (k streamKind) wrap(c net.Conn, origin connOrigin, release func()) net.Conn {
	return k.s.wrapStream(c, k.net, k.destination, origin, release)
}

// recheck holds for TCP only: a UDP conn from DialContext isn't tracked, so
// no release sweep passes it by.
func (k streamKind) recheck() bool { return N.NetworkName(k.net) == N.NetworkTCP }

func (k streamKind) dest() uint64 {
	if d := k.destination.Unwrap(); N.NetworkName(k.net) == N.NetworkTCP && d.IsValid() {
		return destKey(d)
	}
	return 0
}

// packetKind is ListenPacket's handle first addressed to destination.
type packetKind struct {
	s           *MutableAutoSelect
	destination M.Socksaddr
}

func (packetKind) network() string { return N.NetworkUDP }

func (k packetKind) dial(ctx context.Context, o A.Outbound) (net.PacketConn, error) {
	return o.ListenPacket(ctx, k.destination)
}

func (k packetKind) dialSelection(ctx context.Context, origin connOrigin, _ time.Time) (net.PacketConn, func(), error) {
	conn, err := k.dial(ctx, origin.out)
	return conn, nil, err
}

func (k packetKind) wrap(c net.PacketConn, origin connOrigin, release func()) net.PacketConn {
	return k.s.wrapPacket(c, origin, k.destination, release)
}

// recheck holds because the release sweep closes only sessions already
// waiting on a reply.
func (packetKind) recheck() bool { return true }

func (k packetKind) dest() uint64 {
	if d := k.destination.Unwrap(); d.IsValid() {
		return destID(d.String(), 0)
	}
	return 0
}

// errTrialDialTimeout is a trial's setup that outlasted its budget.
var errTrialDialTimeout = errors.New("trial setup timed out")

// dialTrial runs dial within limit, so a member on trial that never connects
// leaves the caller time to dial the selection. Past limit, or once ctx ends,
// it abandons dial and closes the conn it may still return. The context dial
// gets lives until release is called, which the caller must do once done with
// conn, since conn may use it.
func dialTrial[C io.Closer](ctx context.Context, limit time.Duration, dial func(context.Context) (C, error)) (conn C, release func(), err error) {
	type result struct {
		conn C
		err  error
	}
	dialCtx, cancel := context.WithCancel(ctx)
	done := make(chan result, 1)
	go func() {
		conn, err := dial(dialCtx)
		done <- result{conn, err}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			cancel()
			return r.conn, nil, r.err
		}
		if err := ctx.Err(); err != nil {
			cancel()
			// Its close may block, which mustn't hold the caller.
			go r.conn.Close()
			return conn, nil, err
		}
		return r.conn, cancel, nil
	case <-timer.C:
	case <-ctx.Done():
	}
	cancel()
	go func() {
		if r := <-done; r.err == nil {
			r.conn.Close()
		}
	}()
	if err := ctx.Err(); err != nil {
		return conn, nil, err
	}
	return conn, nil, errTrialDialTimeout
}

// setUp sets up a conn of kind k: through a member on trial if one is due,
// else through the selection, failing over once to another member, and
// starting the ladder if that fails too.
func setUp[C io.Closer, K connKind[C]](ctx context.Context, s *MutableAutoSelect, k K) (C, error) {
	var none C
	network := k.network()
	if err := ctx.Err(); err != nil {
		return none, err
	}
	if s.isClosed() {
		return none, net.ErrClosed
	}
	// Background probes must not consume a trial or count as user traffic.
	if adapter.IsBackgroundProbe(ctx) {
		origin, err := s.selectOrigin(network, primaryRoute)
		if err != nil {
			return none, err
		}
		conn, err := k.dial(ctx, origin.out)
		if err == nil && s.isClosed() {
			conn.Close()
			return none, net.ErrClosed
		}
		return conn, err
	}
	// A trial due goes first: the probes a release waits on can't decide.
	trial, ok := s.takeTrial(network)
	if !ok {
		if err := s.awaitStreakReplacement(ctx, network); err != nil {
			return none, err
		}
		trial, ok = s.takeTrial(network)
	}
	// trialFailed is the member whose trial failed in this setup, if one did,
	// with trialErr, its setup begun at trialStarted.
	var trialFailed string
	var trialErr error
	var trialStarted time.Time
	if ok {
		// Deliberately fixed and not the member's probe timeout or override:
		// the caller's dial waits on the trial, and against a dead member the
		// selection must still fit in an app's 5s connect timeout.
		// Do Not Change to use the member's probe timeout or override.
		limit := trialSetupTimeout
		if beh := behaviorFor(trial.out.Type()); beh.lastResort {
			// Trialed only once no regular member is healthy, so its slow
			// setup holds up no one a regular member could serve. Its
			// built-in timeout, not an override: an override tunes a type
			// whose outbounds can differ in configuration, and there is
			// only ever one last resort.
			limit = beh.probeTimeout
		}
		trialDialed := time.Now()
		trial.setupStarted = trialDialed
		conn, release, err := dialTrial(ctx, limit, func(ctx context.Context) (C, error) { return k.dial(ctx, trial.out) })
		switch {
		case err == nil && s.isClosed():
			// Close removes no members, so the trial is still current.
			conn.Close()
			release()
			return none, net.ErrClosed
		case err == nil && s.originCurrent(trial):
			return k.wrap(conn, trial, release), nil
		case err == nil:
			// Removed during the setup: no one's trial.
			conn.Close()
			release()
		default:
			trialFailed, trialErr, trialStarted = trial.out.Tag(), err, trialDialed
			s.logger.ErrorContext(ctx, err)
			// A caller giving up says nothing about the member on trial.
			if ctx.Err() == nil && !destinationFailed(err) {
				s.noteTrialOutcomeTo(trial, network, "", 0, ledger.Failed, trialDialed, time.Time{}, time.Now())
			}
		}
		if ctx.Err() != nil {
			// The trial used up the caller's deadline, so the selection isn't
			// dialed and charged for a setup that had no time to run.
			if err == nil {
				err = ctx.Err()
			}
			return none, err
		}
		if s.isClosed() {
			return none, net.ErrClosed
		}
	}
	origin, err := s.selectOrigin(network, primaryRoute)
	if err != nil {
		return none, err
	}
	outerTag, ladderGeneration := origin.out.Tag(), origin.generation
	dialed := time.Now()
	var conn C
	if outerTag == trialFailed {
		// Its setup just failed as a trial: dialed again, now without the
		// trial's limit, it could use up the caller's deadline. The alternate
		// is tried instead, and the selection is left as the pick made it.
		// A trial that failed only for its destination, or for want of a
		// network, says nothing of the members, as below.
		if destinationFailed(trialErr) || noNetwork(trialErr) {
			return none, trialErr
		}
		origin.setupStarted = trialStarted
		err = trialErr
	} else {
		origin.setupStarted = dialed
		var release func()
		conn, release, err = k.dialSelection(ctx, origin, dialed)
		if s.isClosed() {
			// Nothing is charged or failed over to for a group that's gone.
			if err == nil {
				conn.Close()
				if release != nil {
					release()
				}
			}
			return none, net.ErrClosed
		}
		var current bool
		if err != nil && ctx.Err() != nil {
			// The caller's context ending says nothing of whether the device
			// can set up conns.
			current = s.originCurrent(origin)
		} else {
			current = s.noteSelectionSetup(origin, network, err == nil || destinationFailed(err))
		}
		if !current {
			// The member was removed during the setup: its result is no one's.
			if err == nil {
				conn.Close()
				if release != nil {
					release()
				}
				err = errAbandonedDial
			}
			return none, err
		}
		// discarded is set for a setup that succeeded, on a member already failing.
		discarded := false
		if err == nil {
			wrapped := k.wrap(conn, origin, release)
			// Registered by now, so a release from here on closes it with the
			// rest; one that came before it was registered is caught here.
			if !k.recheck() || !s.failedSince(outerTag, N.NetworkName(network), dialed) {
				return wrapped, nil
			}
			wrapped.Close()
			err, discarded = errAbandonedDial, true
		}
		s.logger.ErrorContext(ctx, err)
		// A caller giving up says nothing about the member, nor does a server
		// that answered but couldn't reach the destination, nor a device with no
		// network to dial on, so nothing is charged or probed; the caller's
		// deadline expiring does. A device that failed only this member's dial,
		// as with no route to its address, still tries the alternate.
		if errors.Is(ctx.Err(), context.Canceled) || destinationFailed(err) || noNetwork(err) {
			if destinationFailed(err) && confirms(origin, network) {
				s.confirmDestinationFailure(origin)
			}
			return none, err
		}
		if !discarded {
			s.recordSetupFailure(origin, dialed, network, k.dest(), err)
		}
	}

	// Fast failover: try one alternate from the current rank. The active
	// 3-min cadence keeps the probe history fresh enough to pick a working
	// peer without re-probing. The network may have changed during the
	// primary dial, so the alternate carries its own generation. An
	// alternate dialed after the caller's context ended fails at once
	// without saying anything about the alternate, so none is tried.
	// A member whose trial failed in this setup isn't tried again, now
	// without the trial's time limit.
	altOrigin, altErr := s.selectOrigin(network, fallbackRoute, outerTag, trialFailed)
	if altErr == nil && ctx.Err() == nil {
		dialed = time.Now()
		altOrigin.setupStarted = dialed
		conn, err = k.dial(ctx, altOrigin.out)
		if err == nil {
			if s.isClosed() {
				conn.Close()
				return none, net.ErrClosed
			}
			if s.noteFailover(origin, altOrigin, network) {
				return k.wrap(conn, altOrigin, nil), nil
			}
			// Removed during the setup: its conn is no one's.
			conn.Close()
			err = errAbandonedDial
		}
		s.logger.ErrorContext(ctx, err)
		// The primary dial used up most of the caller's deadline, so an
		// alternate cut off by it isn't charged.
		if ctx.Err() == nil {
			s.recordSetupFailure(altOrigin, dialed, network, k.dest(), err)
		}
		outerTag, ladderGeneration = altOrigin.out.Tag(), altOrigin.generation
	}

	go s.runLadder(outerTag, ladderGeneration)
	return none, err
}

// selectOrigin picks the member to set up a conn on network through, other
// than those in exclude, and returns the conn's origin by route, captured as
// it picks it. With none excluded, it picks the selection.
func (s *MutableAutoSelect) selectOrigin(network string, route routeKind, exclude ...string) (connOrigin, error) {
	if network != N.NetworkTCP && network != N.NetworkUDP {
		return connOrigin{}, fmt.Errorf("network %s not supported", network)
	}
	s.access.Lock()
	if len(exclude) == 0 {
		s.keepAliveLocked()
	}
	now := time.Now()
	ranked := s.rankLocked(now)
	generation := s.networkGeneration.Load()
	if len(exclude) > 0 {
		// A regular member still clean or soft-demoted, the excluded ones
		// included, means the network isn't down to its last resort: one
		// failed dial shouldn't send a request through it, in any tier.
		regularHealthy := slices.ContainsFunc(ranked, func(c rankedCandidate) bool {
			return c.demote < demoteLastResort && slices.Contains(c.outbound.Network(), network)
		})
		ranked = slices.DeleteFunc(ranked, func(c rankedCandidate) bool {
			return slices.Contains(exclude, c.tag) || (regularHealthy && c.lastResort)
		})
	}
	pool, forNetwork := s.splitHealthyForLocked(ranked, network, now)
	if len(pool) == 0 {
		if len(exclude) == 0 {
			// No-pool on the primary path: probe so the next attempt has data.
			s.requestProbesLocked(nil, probeIfStale, false)
			s.dispatchProbesLocked()
		}
		s.access.Unlock()
		return connOrigin{generation: generation}, errors.New("no outbound available, recovery in progress")
	}
	winner := pool[0]
	if len(exclude) == 0 {
		winner = s.stickLocked(network, pool, forNetwork)
	}
	origin := s.originOfLocked(winner.outbound, route, generation)
	s.access.Unlock()
	return origin, nil
}

var errAbandonedDial = errors.New("dial abandoned: member failed while it was set up")

// dialPrimary dials through origin, the TCP selection, and probes it, if its
// membership still holds, once the dial has been pending earlyConfirmAfter.
// If that probe fails and the selection moves off it while the dial is still
// pending, it gives up on the dial with errAbandonedDial so the caller fails
// over now rather than at its deadline, and cancels the abandoned dial; a
// conn it returns late is closed. The dial runs under a context derived from
// ctx, which some outbounds tie their conns to, so a TCP conn comes with a
// release that cancels it, to run once the conn closes. If ctx ends first, it
// gives up the same way and returns ctx's error, or net.ErrClosed if the
// group closes first. The dial runs on its own
// goroutine so giving up never waits on an outbound that ignores ctx.
func (s *MutableAutoSelect) dialPrimary(ctx context.Context, origin connOrigin, network string, destination M.Socksaddr, dialed time.Time) (net.Conn, func(), error) {
	o := origin.out
	if network != N.NetworkTCP {
		conn, err := o.DialContext(ctx, network, destination)
		return conn, nil, err
	}
	type result struct {
		conn net.Conn
		err  error
	}
	dialCtx, cancel := context.WithCancel(ctx)
	done := make(chan result, 1)
	go func() {
		conn, err := o.DialContext(dialCtx, network, destination)
		done <- result{conn, err}
	}()
	slow := time.NewTimer(earlyConfirmAfter)
	defer slow.Stop()
	tag := o.Tag()
	abandon := func(err error) (net.Conn, func(), error) {
		cancel()
		go func() {
			if r := <-done; r.conn != nil {
				r.conn.Close()
			}
		}()
		return nil, nil, err
	}
	finish := func(r result) (net.Conn, func(), error) {
		if r.err != nil {
			cancel()
			return nil, nil, r.err
		}
		return r.conn, cancel, nil
	}
	for {
		s.access.Lock()
		changed, failed := s.probeChanged, s.failedSinceLocked(tag, N.NetworkTCP, dialed)
		s.access.Unlock()
		if failed {
			// A setup already done isn't abandoned: the caller drops a
			// conn on a failed member without charging it.
			select {
			case r := <-done:
				return finish(r)
			default:
			}
			return abandon(errAbandonedDial)
		}
		select {
		case r := <-done:
			return finish(r)
		case <-ctx.Done():
			return abandon(ctx.Err())
		case <-s.ctx.Done():
			return abandon(net.ErrClosed)
		case <-slow.C:
			s.requestEarlyConfirmation(origin)
		case <-changed:
		}
	}
}

// routeKind records whether a conn used the selected member or a
// fast-failover alternate.
type routeKind uint8

const (
	primaryRoute routeKind = iota
	fallbackRoute
	// trialRoute is user traffic sent to another member while an outage is
	// suspected, to learn whether the selection alone is failing.
	trialRoute
)

// chargeable reports whether a data-plane failure should count against tag.
// Primary-route failures are counted only while tag is selected for TCP or
// UDP; fallback-route failures are always counted as fresh failover traffic.
func (s *MutableAutoSelect) chargeable(tag string, route routeKind) bool {
	return !s.cfg.demoteOnlySelected || route == fallbackRoute || route == trialRoute ||
		s.selected(N.NetworkTCP) == tag || s.selected(N.NetworkUDP) == tag
}

// connOrigin is what a conn was set up through, as of when it was chosen.
// Reports on the conn are made through it, and each is dropped unless its
// membership still holds when the report reaches the group, so a report
// can't land on a member re-added under the same tag.
type connOrigin struct {
	out        A.Outbound
	route      routeKind
	generation uint64
	// membership is out's tag's membership then, or 0 if out wasn't a member.
	membership uint64
	// trialFor identifies the selection's membership when the trial was made.
	trialFor ledger.Owner
	// setupStarted is when its conn's setup began, or zero: its outcomes
	// count as of then, so one set up across a pause counts for neither era,
	// as a setup that fails across one doesn't.
	setupStarted time.Time
	// handle identifies a UDP handle's conn, or is zero.
	handle uint64
}

// owner returns the member origin's conn was set up through.
func (o connOrigin) owner() ledger.Owner {
	return ledger.Owner{Tag: o.out.Tag(), Membership: o.membership}
}

func (s *MutableAutoSelect) originOfLocked(o A.Outbound, route routeKind, generation uint64) connOrigin {
	return connOrigin{out: o, route: route, generation: generation, membership: s.ownerLocked(o.Tag()).Membership}
}

// originCurrent reports whether origin's membership still holds.
func (s *MutableAutoSelect) originCurrent(origin connOrigin) bool {
	s.access.Lock()
	defer s.access.Unlock()
	return s.originCurrentLocked(origin)
}

func (s *MutableAutoSelect) originCurrentLocked(origin connOrigin) bool {
	state := s.members[origin.out.Tag()]
	return state != nil && state.outbound == origin.out && state.membershipID == origin.membership
}

// wrapStream enables response tracking for TCP only; a conn from
// DialContext("udp") is not tracked, so no release sweep closes it. sing-box
// sets up user UDP that way only for routes with udp_connect, and for a DNS
// server or outbound that dials through the group. A non-nil release runs
// when a TCP conn closes.
func (s *MutableAutoSelect) wrapStream(conn net.Conn, network string, destination M.Socksaddr, origin connOrigin, release func()) net.Conn {
	o := origin.out
	report := s.makeHooks(origin, N.NetworkName(network))
	wrapped := newDataPlaneStream(conn, s.cfg.dataPlaneIdle, s.cfg.dataPlaneProvedRead, report)
	wrapped.excuseQuietWrites = true
	if N.NetworkName(network) == N.NetworkTCP {
		if destination = destination.Unwrap(); destination.IsValid() {
			report.destKey = destKey(destination)
		}
		wrapped.firstResponseTimeout = s.cfg.dataPlaneFirstResponseTimeout
		wrapped.unansweredAfter = defaultUnansweredAfter
		if report.confirms() {
			wrapped.slowResponseAfter = earlyConfirmAfter
		}
		report.stream = wrapped
	}
	report.release = release
	s.access.Lock()
	if N.NetworkName(network) == N.NetworkTCP && s.originCurrentLocked(origin) {
		trackConnLocked(&s.tcpStreams, o.Tag(), wrapped)
	}
	s.access.Unlock()
	return adapter.NewTaggedConn(wrapped, realTag(o))
}

// wrapPacket watches each exchange on a handle first addressed to
// destination, and tracks the handle until it closes, then calls release if
// it isn't nil.
func (s *MutableAutoSelect) wrapPacket(conn net.PacketConn, origin connOrigin, destination M.Socksaddr, release func()) net.PacketConn {
	o := origin.out
	tag := o.Tag()
	origin.handle = s.lastHandle.Add(1)
	report := s.makeHooks(origin, N.NetworkUDP)
	wrapped := newDataPlanePacket(conn, s.cfg.dataPlaneIdle, s.cfg.dataPlaneProvedRead, report)
	wrapped.unansweredAfter = defaultUDPUnansweredAfter
	wrapped.unansweredWhileOpen = true
	wrapped.excuseQuietWrites = true
	if destination = destination.Unwrap(); destination.IsValid() {
		wrapped.exchanges.lastDest = destination.String()
	}
	report.packet, report.release = wrapped, release
	s.access.Lock()
	if s.originCurrentLocked(origin) {
		trackConnLocked(&s.udpHandles, tag, wrapped)
	}
	s.access.Unlock()
	return adapter.NewTaggedPacketConn(wrapped, realTag(o))
}

// untrackConnsLocked untracks tag's conns and handles, so a member later
// added under tag isn't swept with them.
func (s *MutableAutoSelect) untrackConnsLocked(tag string) {
	delete(s.tcpStreams, tag)
	delete(s.udpHandles, tag)
}

// trackConnLocked adds c to tag's conns.
func trackConnLocked[C comparable](conns *map[string]map[C]struct{}, tag string, c C) {
	if *conns == nil {
		*conns = make(map[string]map[C]struct{})
	}
	if (*conns)[tag] == nil {
		(*conns)[tag] = make(map[C]struct{})
	}
	(*conns)[tag][c] = struct{}{}
}

// untrackConn removes c from tag's conns, one of s's conn sets.
func untrackConn[C comparable](s *MutableAutoSelect, conns *map[string]map[C]struct{}, tag string, c C) {
	s.access.Lock()
	defer s.access.Unlock()
	delete((*conns)[tag], c)
	if len((*conns)[tag]) == 0 {
		delete(*conns, tag)
	}
}

// closeWaitingLocked runs closeIfWaiting, on another goroutine, on tag's conns
// in conns that pick picks now, and logs how many it closed as what. pick is
// called with s.access held, closeIfWaiting without. Caller must hold
// s.access.
func closeWaitingLocked[C comparable](s *MutableAutoSelect, conns map[string]map[C]struct{}, tag, what string, pick func(C, time.Time) bool, closeIfWaiting func(C) bool) {
	now := time.Now()
	var picked []C
	for c := range conns[tag] {
		if pick(c, now) {
			picked = append(picked, c)
		}
	}
	if len(picked) == 0 {
		return
	}
	go func() {
		closed := 0
		for _, c := range picked {
			// A conn answered since it was picked has recovered.
			if closeIfWaiting(c) {
				closed++
			}
		}
		if closed > 0 {
			s.logger.Info(what + " closed: tag=" + tag + " count=" + strconv.Itoa(closed))
		}
	}()
}

// closeDoomedTCPLocked closes tag's TCP conns that have waited at least
// minWait for their first response, once tag has been released as the TCP
// selection for failing, so their callers retry through the new selection
// instead of waiting out their own timeouts. Conns that have answered are
// left alone. Caller must hold s.access; the conns are closed on another
// goroutine.
func (s *MutableAutoSelect) closeDoomedTCPLocked(tag string, minWait time.Duration) {
	waiting := func(conn *dataPlaneStream, now time.Time) bool {
		return conn.awaitingFirstResponse(now, minWait)
	}
	closeWaitingLocked(s, s.tcpStreams, tag, "tcp conns", waiting, func(conn *dataPlaneStream) bool {
		if !waiting(conn, time.Now()) {
			return false
		}
		conn.Close()
		return true
	})
}

// closeStuckUDPLocked closes tag's UDP handles stuck on a destination that
// answered through tag (dest, unless dest is "", and then the one whose
// destID is only, unless only is zero), once tag has been released
// as the UDP selection for failing, or a trial for it is due. sing-box then
// rebuilds each session through the group's selection on the app's next
// datagram. Handles still getting replies are left alone, so working flows
// keep their egress; with grace, so is one whose replies are only slower than
// its silence so far, as awaitingReply has it. Caller must hold s.access; the
// handles are closed on another goroutine.
func (s *MutableAutoSelect) closeStuckUDPLocked(tag, dest string, only uint64, grace bool) {
	book, owner := s.evidenceLocked(), s.ownerLocked(tag)
	// awaited holds the destination each picked handle was stuck on, which
	// it must still be stuck on when closed.
	awaited := make(map[*dataPlanePacket]string)
	closeWaitingLocked(s, s.udpHandles, tag, "udp sessions", func(handle *dataPlanePacket, now time.Time) bool {
		d, stuck := handle.awaitingReply(now, dest, grace)
		// A destination that never answered through tag, as a one-way
		// stream's, may never answer anywhere.
		id := destID(d, 0)
		if !stuck || only != 0 && id != only || !book.Known(owner, ledger.UDP, id, now) {
			return false
		}
		awaited[handle] = d
		return true
	}, func(handle *dataPlanePacket) bool {
		return handle.closeIfAwaiting(awaited[handle], grace)
	})
}

// closeIfLeft closes handle, through origin, if the handle is stuck past its
// grace on dest, a destination that answered through its member before, and
// the group is leaving the member or, the member being the UDP selection, a
// trial to dest is due: the app sets up again, through the selection or the
// trial. It runs when the handle's own exchange went unanswered and when its
// grace ends.
func (s *MutableAutoSelect) closeIfLeft(origin connOrigin, handle *dataPlanePacket, dest string) {
	s.access.Lock()
	now := time.Now()
	_, stuck := handle.awaitingReply(now, dest, true)
	tag := origin.out.Tag()
	left := stuck && !s.isClosed() && s.originCurrentLocked(origin) && s.evidenceLocked().Known(origin.owner(), ledger.UDP, destID(dest, 0), now)
	if left && !s.leavingUDPLocked(tag) {
		_, left = s.closesForTrialLocked(tag, dest, now)
	}
	s.access.Unlock()
	// Close reaches untrackConn, which takes s.access.
	if left {
		handle.closeIfAwaiting(dest, true)
	}
}
