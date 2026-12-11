// Package unbounded implements a consumer-side Unbounded outbound for
// sing-box.
//
// Unbounded is Lantern's WebRTC-based peer-to-peer circumvention system. A
// volunteer "producer" (a browser tab running the Unbounded widget) pairs
// with a "consumer" (this outbound). The consumer sends QUIC-over-data-channel
// to the producer, which forwards it to an egress server that speaks plain
// internet.
//
// # Architecture in the refactored radiance
//
// The outbound lives entirely inside the VPN tunnel process (the Android VPN
// service, the iOS/macOS NetworkExtension, the Windows service, or the Linux
// daemon). That makes the plumbing simpler than the split-process design:
//
//   - broflake + pion run in the same process that owns the TUN
//   - signaling to freddie goes out the physical interface because the
//     hosting process injects a kindling-backed RoundTripper via
//     adapter.ContextWithDirectTransport
//   - STUN/DTLS to the peer goes through the sing-box dialer — we bind
//     straight to the physical interface via the direct outbound, which in
//     turn applies VpnService.protect / IP_BOUND_IF automatically
//
// # Options
//
// option.UnboundedOutboundOptions holds only JSON-serializable fields.
// Runtime-only deps (HTTP transport for signaling, helper pairing tickets,
// logger) come in via the ctx and the sing-box logger interface.
package unbounded

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	UBClientcore "github.com/getlantern/broflake/clientcore"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	sblog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"
	"github.com/sagernet/sing/service"

	lbAdapter "github.com/getlantern/lantern-box/adapter"
	C "github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/internal/failureclass"
)

// RegisterOutbound registers the Unbounded outbound with the given sing-box
// OutboundRegistry.
func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.UnboundedOutboundOptions](registry, C.TypeUnbounded, NewOutbound)
}

// Outbound is the consumer-side Unbounded outbound.
//
// Construction (NewOutbound) collects options and produces a zero-value
// broflake tree. The WebRTC + QUIC machinery doesn't spin up until Start is
// called at PostStart — that's when the tunnel's direct outbound is ready to
// accept dials, so any earlier attempt would hit "no available network
// interface" on Android.
type Outbound struct {
	outbound.Adapter
	logger logger.ContextLogger

	rtcOpt *UBClientcore.WebRTCOptions
	bfOpt  *UBClientcore.BroflakeOptions
	egOpt  *UBClientcore.EgressOptions
	tlsCfg *tlsProvider
	// creds offers the client's info to the egress on each SOCKS5 dial; nil
	// when ctx carries no lbAdapter.UnboundedCredentialsFn.
	creds UBClientcore.SOCKS5Credentials

	// Set at Start():
	broflakeConn *UBClientcore.BroflakeConn
	dial         UBClientcore.SOCKS5Dialer
	ui           UBClientcore.UI
	ql           *UBClientcore.QUICLayer
	uot          *uot.Client
	// consumerSlots reports broflake's WebRTC slots. A rooms-only consumer
	// reads it before each dial so it can fail at once when no helper is
	// connected.
	consumerSlots func() []UBClientcore.ConsumerSlot
	// path is what HelperPath reads, set at Start. Atomic because status
	// readers may call HelperPath while Start is setting it.
	path atomic.Pointer[helperPathSource]

	// Constructed in NewOutbound; observes successful dial latencies and
	// emits structured warnings when the current pairing's dials look
	// pathological. Purely passive in this PR — the soft-reset action is
	// gated on a follow-up that adds a re-pairing API in broflake. See
	// watchdog.go for the trip heuristic.
	watchdog *dialWatchdog

	// exits holds the volunteers' direct exits; nil when the outbound takes none.
	exits *exitPaths
}

// tlsProvider carries the inputs needed to generate a TLS config lazily at
// Start time, so a key-generation failure surfaces as a Start error rather
// than an option-parsing error.
type tlsProvider struct {
	insecure   bool
	ca         string
	serverName string
}

func NewOutbound(
	ctx context.Context,
	router adapter.Router,
	lg sblog.ContextLogger,
	tag string,
	opts option.UnboundedOutboundOptions,
) (adapter.Outbound, error) {
	bfOpt := UBClientcore.NewDefaultBroflakeOptions()
	setIfNonZero(&bfOpt.CTableSize, opts.CTableSize)
	setIfNonZero(&bfOpt.PTableSize, opts.PTableSize)
	setIfNonZero(&bfOpt.BusBufferSz, opts.BusBufferSz)
	setStringIfNonEmpty(&bfOpt.Netstated, opts.Netstated)

	rtcOpt := UBClientcore.NewDefaultWebRTCOptions()
	setStringIfNonEmpty(&rtcOpt.DiscoverySrv, opts.DiscoverySrv)
	setStringIfNonEmpty(&rtcOpt.Endpoint, opts.DiscoveryEndpoint)
	setStringIfNonEmpty(&rtcOpt.GenesisAddr, opts.GenesisAddr)
	setStringIfNonEmpty(&rtcOpt.Tag, opts.Tag)
	setStringIfNonEmpty(&rtcOpt.ConsumerSessionID, opts.ConsumerSessionID)
	setDurationSeconds(&rtcOpt.NATFailTimeout, opts.NATFailTimeout)
	tuning, ignored := parseTuning(opts.Tuning)
	rtcOpt.Tuning = tuning
	if len(ignored) > 0 {
		lg.WarnContext(ctx, "unbounded: ignoring unknown or invalid tuning options", "ignored", strings.Join(ignored, ","))
	}
	setDurationSeconds(&rtcOpt.Patience, opts.Patience)
	setDurationSeconds(&rtcOpt.ErrorBackoff, opts.ErrorBackoff)
	if opts.STUNBatchSize != 0 {
		if opts.STUNBatchSize < 0 {
			return nil, fmt.Errorf("unbounded: stun_batch_size must be non-negative, got %d", opts.STUNBatchSize)
		}
		rtcOpt.STUNBatchSize = uint32(opts.STUNBatchSize)
	}
	rtcOpt.STUNBatch = randomSTUNBatch(opts.STUNServers)

	egOpt := UBClientcore.NewDefaultEgressOptions()
	setStringIfNonEmpty(&egOpt.Addr, opts.EgressAddr)
	setStringIfNonEmpty(&egOpt.Endpoint, opts.EgressEndpoint)
	setDurationSeconds(&egOpt.ConnectTimeout, opts.EgressConnectTimeout)
	setDurationSeconds(&egOpt.ErrorBackoff, opts.EgressErrorBackoff)

	// The sing-box dialer honours DialerOptions (detour, bind_interface, etc).
	// We use it for WebRTC candidate dials. Signaling uses a separate path
	// (the direct-transport injected via ctx) because it has to bypass the
	// VPN tunnel entirely.
	outboundDialer, err := dialer.New(ctx, opts.DialerOptions, opts.ServerIsDomain())
	if err != nil {
		return nil, fmt.Errorf("unbounded: build sing-box dialer: %w", err)
	}
	rtcNet, err := newRTCNet(ctx, outboundDialer, lg, directFallbackAllowed(opts.DialerOptions))
	if err != nil {
		return nil, fmt.Errorf("unbounded: build pion net shim: %w", err)
	}
	rtcOpt.Net = rtcNet
	rtcOpt.HTTPClient = signalingClient(ctx, outboundDialer, opts.InsecureDoNotVerifyDiscoveryCert)
	// Helper pairing rooms: broflake reads the tickets at every subscribe, so
	// radiance can renew them without restarting the outbound. Only the
	// consumer lantern-cloud dedicates to the inviter's helpers presents
	// them: the pool consumers the bandit assigns read the same context, and
	// if they joined her rooms too she would hold up to twice her helpers'
	// slots.
	//
	// That consumer is also rooms-only: it answers only her helpers' room
	// genesis messages and never falls back to the stranger pool, which
	// would route a personal proxy through strangers. With no helper online
	// it has no connection; the bandit's pool outbounds cover that case.
	if lbAdapter.IsHelperTag(tag) {
		rtcOpt.RoomTicketSource = lbAdapter.RoomTicketSourceFromContext(ctx)
		rtcOpt.ConsumerRoomsOnly = true
		rtcOpt.ConsumerNoPathGrace = lbAdapter.HelperPathGrace
	}

	o := &Outbound{
		Adapter: outbound.NewAdapterWithDialerOptions(
			C.TypeUnbounded,
			tag,
			[]string{N.NetworkTCP, N.NetworkUDP},
			opts.DialerOptions,
		),
		logger: lg,
		rtcOpt: rtcOpt,
		bfOpt:  bfOpt,
		egOpt:  egOpt,
		tlsCfg: &tlsProvider{
			insecure:   opts.InsecureDoNotVerifyClientCert,
			ca:         opts.EgressCA,
			serverName: opts.EgressServerName,
		},
		creds: UBClientcore.SOCKS5Credentials(service.FromContext[lbAdapter.UnboundedCredentialsFn](ctx)),
	}
	o.uot = &uot.Client{
		Dialer:  (*uotDialer)(o),
		Version: uot.Version,
	}
	o.watchdog = newDialWatchdog()
	if opts.DirectExit != nil && opts.DirectExit.ServerName != "" {
		// nil in a build without with_quic.
		allowlist, err := newPoolAllowlist(ctx, lg, opts.DirectExit.PoolAllowlist)
		if err != nil {
			// A pool exit then carries nothing, which is safe: those connections take the relay.
			lg.WarnContext(ctx, "unbounded direct exit pool allowlist ignored: ", err)
			allowlist = nil
		}
		if exits := newExitPaths(ctx, lg, opts.DirectExit.ServerName, allowlist); exits != nil {
			o.exits = exits
			rtcOpt.OnExitPath = exits.onExitPath
			rtcOpt.TakeExit = exits.takeExit
		}
	}
	return o, nil
}

// Start brings broflake up and begins maintaining the QUIC connection to the
// paired peer. Runs at PostStart so the tunnel's direct outbound is ready.
func (o *Outbound) Start(stage adapter.StartStage) error {
	if stage != adapter.StartStatePostStart {
		return nil
	}

	startCtx := context.Background()
	o.logger.InfoContext(startCtx, "unbounded Start begin",
		"tag", lbAdapter.RedactHelperTags(o.Tag()),
		"discovery_srv", o.rtcOpt.DiscoverySrv,
		"egress_addr", o.egOpt.Addr,
		"ctable_size", o.bfOpt.CTableSize,
		"ptable_size", o.bfOpt.PTableSize,
		"client_type", o.bfOpt.ClientType,
		"insecure_tls", o.tlsCfg.insecure,
	)
	startedAt := time.Now()

	tlsConf, err := selfSignedTLSConfig(o.tlsCfg.insecure, o.tlsCfg.ca, o.tlsCfg.serverName)
	if err != nil {
		return fmt.Errorf("unbounded: build TLS config: %w", err)
	}

	bfConn, ui, err := UBClientcore.NewBroflake(o.bfOpt, o.rtcOpt, o.egOpt)
	if err != nil {
		return fmt.Errorf("unbounded: start broflake: %w", err)
	}
	o.logger.InfoContext(startCtx, "unbounded broflake built", "elapsed", time.Since(startedAt))
	ql, err := UBClientcore.NewQUICLayer(bfConn, tlsConf)
	if err != nil {
		ui.Stop()
		return fmt.Errorf("unbounded: start QUIC layer: %w", err)
	}

	o.broflakeConn = bfConn
	o.ui = ui
	o.consumerSlots = ui.BroflakeEngine.ConsumerSlots
	o.path.Store(&helperPathSource{connected: ui.BroflakeEngine.ConsumerConnected, started: startedAt})
	o.ql = ql
	o.dial = UBClientcore.CreateSOCKS5DialerWithCredentials(ql, o.creds)

	go o.ql.ListenAndMaintainQUICConnection()
	o.logger.InfoContext(startCtx, "unbounded Start complete, SOCKS5Dialer ready",
		"elapsed", time.Since(startedAt))
	return nil
}

func (o *Outbound) Close() error {
	// Stop the broflake workers before closing the QUIC layer they drain into. A
	// worker blocked mid-send cannot be cancelled until that send completes, so
	// removing the drain first risks stranding one — which blocks the engine's
	// teardown and retains its whole stack.
	if o.ui != nil {
		o.ui.Stop()
	}
	if o.exits != nil {
		o.exits.close()
	}
	if o.ql != nil {
		o.ql.Close()
	}
	return nil
}

func (o *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	// Populate outbound / destination on the connection metadata so per-outbound
	// routing, logging, and tracker integrations see this dial. All the other
	// custom outbounds in lantern-box do this; Nelson's earlier draft only did
	// it on ListenPacket.
	ctx, md := adapter.ExtendContext(ctx)
	md.Outbound = o.Tag()
	md.Destination = destination

	if conn, ok, err := o.dialExit(ctx, network, destination); ok {
		return conn, err
	}
	if o.dial == nil {
		return nil, fmt.Errorf("unbounded: not started (DialContext called before Start)")
	}
	if err := o.checkHelperConnected(); err != nil {
		return nil, err
	}
	started := time.Now()
	dest := destination.String()
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		o.logger.DebugContext(ctx, "unbounded TCP dial start", "dest", dest)
		conn, err := o.dial(ctx, network, dest)
		if err != nil {
			if err, ok := helperUnavailable(err); ok {
				o.logger.DebugContext(ctx, "unbounded TCP dial failed: helper unavailable")
				return nil, err
			}
			o.logger.ErrorContext(ctx, "unbounded TCP dial failed",
				"dest", dest,
				"elapsed", time.Since(started),
				"err", err)
			return nil, err
		}
		elapsed := time.Since(started)
		o.logger.DebugContext(ctx, "unbounded TCP dial ok",
			"dest", dest,
			"elapsed", elapsed)
		o.recordWatchdog(ctx, elapsed)
		return conn, nil
	case N.NetworkUDP:
		o.logger.DebugContext(ctx, "unbounded UoT dial start", "dest", dest)
		conn, err := o.uot.DialContext(ctx, network, destination)
		if err != nil {
			if err, ok := helperUnavailable(err); ok {
				o.logger.DebugContext(ctx, "unbounded UoT dial failed: helper unavailable")
				return nil, err
			}
			o.logger.ErrorContext(ctx, "unbounded UoT dial failed",
				"dest", dest,
				"elapsed", time.Since(started),
				"err", err)
			return nil, err
		}
		elapsed := time.Since(started)
		o.logger.DebugContext(ctx, "unbounded UoT dial ok",
			"dest", dest,
			"elapsed", elapsed)
		o.recordWatchdog(ctx, elapsed)
		return conn, nil
	}
	return nil, fmt.Errorf("unbounded: unsupported network %q", network)
}

func (o *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	ctx, md := adapter.ExtendContext(ctx)
	md.Outbound = o.Tag()
	md.Destination = destination

	if pc, ok, err := o.listenExit(ctx, destination); ok {
		return pc, err
	}
	if o.dial == nil {
		return nil, fmt.Errorf("unbounded: not started (ListenPacket called before Start)")
	}
	if err := o.checkHelperConnected(); err != nil {
		return nil, err
	}
	started := time.Now()
	dest := destination.String()
	o.logger.DebugContext(ctx, "unbounded UoT ListenPacket start", "dest", dest)
	pc, err := o.uot.ListenPacket(ctx, destination)
	if err != nil {
		if err, ok := helperUnavailable(err); ok {
			o.logger.DebugContext(ctx, "unbounded UoT ListenPacket failed: helper unavailable")
			return nil, err
		}
		o.logger.ErrorContext(ctx, "unbounded UoT ListenPacket failed",
			"dest", dest,
			"elapsed", time.Since(started),
			"err", err)
		return nil, err
	}
	elapsed := time.Since(started)
	o.logger.DebugContext(ctx, "unbounded UoT ListenPacket ok",
		"dest", dest,
		"elapsed", elapsed)
	o.recordWatchdog(ctx, elapsed)
	return pc, nil
}

// errNoExitPath is what exitPaths returns when it has no live direct exit path; the outbound
// then takes today's path.
var errNoExitPath = errors.New("unbounded: no direct exit")

// dialExit dials through a direct exit when the outbound has a live one. ok is false when it
// has none, and the caller takes today's path. Its error is logged by class only: a direct
// exit client's errors can carry the volunteer's certificate pin.
func (o *Outbound) dialExit(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, bool, error) {
	if o.exits == nil {
		return nil, false, nil
	}
	started := time.Now()
	conn, err := o.exits.dial(ctx, network, destination)
	if errors.Is(err, errNoExitPath) {
		return nil, false, nil
	}
	o.logExit(ctx, "unbounded dial", network, started, err)
	return conn, true, err
}

// listenExit is ListenPacket's dialExit.
func (o *Outbound) listenExit(ctx context.Context, destination M.Socksaddr) (net.PacketConn, bool, error) {
	if o.exits == nil {
		return nil, false, nil
	}
	started := time.Now()
	pc, err := o.exits.listenPacket(ctx, destination)
	if errors.Is(err, errNoExitPath) {
		return nil, false, nil
	}
	o.logExit(ctx, "unbounded ListenPacket", N.NetworkUDP, started, err)
	return pc, true, err
}

// logExit logs a direct exit dial without its destination: the traffic is a stranger's, carried
// by a volunteer.
func (o *Outbound) logExit(ctx context.Context, what, network string, started time.Time, err error) {
	if err != nil {
		o.logger.ErrorContext(ctx, what+" failed",
			"network", network,
			"path", "direct_exit",
			"elapsed", time.Since(started),
			"err", failureclass.Of(err))
		return
	}
	o.logger.DebugContext(ctx, what+" ok",
		"network", network,
		"path", "direct_exit",
		"elapsed", time.Since(started))
}

// ErrNoHelperConnected is returned by a rooms-only (helper) outbound's dials
// while none of its WebRTC slots is connected to a helper, and wraps
// broflake's ErrNoConnectedPath when the path died under a dial already in
// broflake's hands: either way the helper is unavailable.
var ErrNoHelperConnected = errors.New("unbounded: no helper connected")

// helperUnavailable returns err as ErrNoHelperConnected, and true, if
// broflake failed it for want of a connected WebRTC path. Only a rooms-only
// consumer's dials fail so; a pool consumer's wait for a peer.
func helperUnavailable(err error) (error, bool) {
	if !errors.Is(err, UBClientcore.ErrNoConnectedPath) {
		return err, false
	}
	if errors.Is(err, ErrNoHelperConnected) {
		return err, true
	}
	return fmt.Errorf("%w: %w", ErrNoHelperConnected, err), true
}

var _ lbAdapter.HelperPathReporter = (*Outbound)(nil)

// helperPathSource is what a started consumer's HelperPath reads: broflake's
// BroflakeEngine.ConsumerConnected, and when Start began, which is when a
// consumer that never connects started looking for its helper. Each
// outbound starts once; radiance restarts a consumer by recreating it.
type helperPathSource struct {
	connected func() (bool, time.Time)
	started   time.Time
}

// HelperPath reports a rooms-only (helper) consumer's WebRTC path to its
// helper, which is unavailable once no slot has been connected for
// lbAdapter.HelperPathGrace, whether one was and dropped or none has been
// since Start: then broflake resets its open streams and, unlike a pool
// consumer, nothing will offer it another peer. The grace delays only that
// reset and the "unavailable" report: new dials fail at once whenever no
// slot is connected (checkHelperConnected), so a slot that drops and
// reconnects within the grace still fails the flows dialed meanwhile, and
// Available stays true through it only as a UI debounce. ok is
// false for a pool consumer and before Start. It takes one mutex in
// broflake, so a status poll may call it freely.
func (o *Outbound) HelperPath() (lbAdapter.HelperPathStatus, bool) {
	if !o.rtcOpt.ConsumerRoomsOnly {
		return lbAdapter.HelperPathStatus{}, false
	}
	src := o.path.Load()
	if src == nil {
		return lbAdapter.HelperPathStatus{}, false
	}
	up, since := src.connected()
	return lbAdapter.NewHelperPathStatus(up, since, src.started, time.Now()), true
}

// checkHelperConnected fails a rooms-only consumer's dial at once while no
// slot is connected, including while one is still connecting. Broflake's
// QUIC dial would otherwise wait for a peer until the caller's context ends,
// and route dials have no deadline: a url-test group that picked this
// outbound would hang instead of trying its other members. A pool consumer
// keeps waiting, since the pool eventually provides a peer.
//
// A direct exit slot doesn't count: it carries no QUIC, so broflake's
// no-path guard ignores it too, and a dial gets here only once dialExit
// found no live exit path. HelperPath still counts it as connected.
func (o *Outbound) checkHelperConnected() error {
	if !o.rtcOpt.ConsumerRoomsOnly || o.consumerSlots == nil {
		return nil
	}
	for _, slot := range o.consumerSlots() {
		if slot.Connected && !slot.DirectExit {
			return nil
		}
	}
	return ErrNoHelperConnected
}

// recordWatchdog feeds a successful dial's elapsed time into the per-outbound
// dialWatchdog and surfaces any verdict change at the appropriate log level.
// Failed dials are deliberately NOT recorded: they conflate destination
// availability with peer quality and would noise up the trip heuristic.
func (o *Outbound) recordWatchdog(ctx context.Context, elapsed time.Duration) {
	if o.watchdog == nil {
		return
	}
	ev := o.watchdog.record(elapsed)
	switch {
	case ev.tripped:
		o.logger.WarnContext(ctx, "unbounded peer flagged unhealthy",
			"reason", ev.reason,
			"median_slow", ev.medianSlow,
			"trips_total", ev.tripsTotal,
			"window_size", ev.sampleCount,
		)
	case ev.rearmed:
		o.logger.InfoContext(ctx, "unbounded peer recovered (fast dial seen)",
			"elapsed", elapsed,
			"trips_total", ev.tripsTotal,
		)
	}
}

// signalingClient returns the HTTP client broflake uses to reach freddie.
// Preference order:
//  1. A direct-transport RoundTripper registered on ctx by the tunnel process
//     (typically a kindling-backed transport that dials via sing-box's direct
//     outbound, applying socket protection automatically). This is the path
//     for production VPN operation.
//  2. Fall back to a plain transport that dials via the outbound's own dialer.
//     This does NOT bypass the tunnel, so it's only suitable for standalone
//     sing-box use and tests — not on-device production.
//
// Either way the client refuses redirects to another origin (see
// checkSignalingRedirect), for every outbound: only helper outbounds carry
// room tickets, but no outbound has a reason to follow freddie elsewhere.
func signalingClient(ctx context.Context, fallback N.Dialer, insecureSkipDiscoveryVerify bool) *http.Client {
	if rt := lbAdapter.DirectTransportFromContext(ctx); rt != nil {
		return &http.Client{Transport: rt, CheckRedirect: checkSignalingRedirect}
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return fallback.DialContext(ctx, network, M.ParseSocksaddr(addr))
		},
	}
	if insecureSkipDiscoveryVerify {
		// Test/dev escape hatch: the standalone/test signaling path accepts a
		// self-signed freddie cert. Production operation prefers the direct
		// transport returned above and never reaches this branch, so this
		// is not a general-purpose TLS relaxation.
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec
	}
	return &http.Client{Transport: tr, CheckRedirect: checkSignalingRedirect}
}

// maxSignalingRedirects matches net/http's default redirect limit.
const maxSignalingRedirects = 10

// checkSignalingRedirect is the signaling client's CheckRedirect. It follows
// a redirect only within the origin (scheme, host and port) of the request
// it came from. net/http would otherwise forward broflake's custom headers,
// among them the room tickets header, to whatever another origin names, even
// over plain HTTP.
func checkSignalingRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxSignalingRedirects {
		return fmt.Errorf("unbounded: signaling: stopped after %d redirects", maxSignalingRedirects)
	}
	if len(via) > 0 && !sameOrigin(via[len(via)-1].URL, req.URL) {
		return errors.New("unbounded: signaling: refusing a redirect to another origin")
	}
	return nil
}

// sameOrigin reports whether a and b share scheme, host and port, with each
// scheme's default port made explicit.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return "443"
	case "http", "ws":
		return "80"
	}
	return ""
}

// randomSTUNBatch returns a batch-sampler closure over the given pool. Each
// call picks `size` servers uniformly at random from the pool so we don't
// expose a static list ordering on the wire.
//
// Returns an empty batch (no error) when the pool is empty — broflake tolerates
// that; nothing fingerprintable leaks.
func randomSTUNBatch(pool []string) func(size uint32) ([]string, error) {
	// Copy so callers mutating the options slice post-construction don't race.
	servers := make([]string, len(pool))
	copy(servers, pool)
	return func(size uint32) ([]string, error) {
		if len(servers) == 0 || size == 0 {
			return nil, nil
		}
		// Take min(size, len(servers)) random unique entries. Use crypto/rand
		// for the selection — a static pseudo-random stream would itself be
		// fingerprintable. The cost (a handful of calls) is irrelevant next to
		// STUN-server latency.
		n := int(size)
		if n > len(servers) {
			n = len(servers)
		}
		chosen := make([]string, 0, n)
		remaining := make([]string, len(servers))
		copy(remaining, servers)
		for i := 0; i < n; i++ {
			idx, err := cryptoRandIntN(len(remaining))
			if err != nil {
				return nil, fmt.Errorf("unbounded: pick STUN server: %w", err)
			}
			chosen = append(chosen, remaining[idx])
			remaining[idx] = remaining[len(remaining)-1]
			remaining = remaining[:len(remaining)-1]
		}
		return chosen, nil
	}
}

// cryptoRandIntN returns a uniform random int in [0, n). Delegates to
// crypto/rand.Int, which uses rejection sampling to avoid modulo bias —
// important for a small pool where a naive `% n` would skew toward the
// lower end of the range when n doesn't divide 2^64 evenly.
func cryptoRandIntN(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("n must be positive, got %d", n)
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}

// uotDialer adapts the broflake SOCKS5 dialer to N.Dialer so uot.Client can use
// it. We keep it as a type alias around *Outbound rather than a stored field
// so there's no cycle to watch.
type uotDialer Outbound

func (d *uotDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if d.dial == nil {
		return nil, fmt.Errorf("unbounded: not started")
	}
	return d.dial(ctx, network, destination.String())
}

func (d *uotDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	// uot.Client's Dialer only dials TCP for the UoT tunnel — the PacketConn
	// case here should be unreachable, but return a clear error if it isn't.
	return nil, fmt.Errorf("unbounded: uotDialer does not support ListenPacket: %w", os.ErrInvalid)
}

// Helpers — keep NewOutbound readable by pushing the zero-check logic out.

func setIfNonZero[T int](dst *T, v T) {
	if v != 0 {
		*dst = v
	}
}

func setStringIfNonEmpty(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

func setDurationSeconds(dst *time.Duration, seconds int) {
	if seconds != 0 {
		*dst = time.Duration(seconds) * time.Second
	}
}
