// Package recoverysim measures recovery from verified traffic and service-reported exits on a fake clock.
package recoverysim

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

	"github.com/getlantern/lantern-box/adapter"
	lLog "github.com/getlantern/lantern-box/log"
	loption "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group"
)

// Spec §4 default caller profile and §5 budgets.
const (
	simService = "service.test"
	// silentService never answers, like a dead game server or a blocked NTP
	// host; only background traffic goes there.
	silentService = "silent.test"
	// oneWayService answers only handshake datagrams, those starting with
	// 'H', like a WireGuard peer that drops the client's keepalives.
	oneWayService = "oneway.test"
	// fixtureService is the service reached directly on a path, outside the
	// group, to check the fixture.
	fixtureService = "fixture.test"
	// idleService is the service through an idle established conn, which
	// answers one request and then holds the conn open.
	idleService  = "idle.test"
	simProbeURL  = "http://probe.test/"
	requestSize  = 256
	shortSize    = 1024
	pollSize     = 16 << 10
	chunkSize    = 4096
	setupTimeout = 5 * time.Second
	shortTimeout = 5 * time.Second
	progressWait = 5 * time.Second
	retryDelay   = 250 * time.Millisecond
	shortPacing  = time.Second

	uploadChunks   = 120
	uploadInterval = 250 * time.Millisecond
	longPollWait   = 25 * time.Second
	slowPostWait   = 14 * time.Second

	recoveryBudget  = 15 * time.Second
	stabilityWindow = 30 * time.Second
	usefulWindow    = 5 * time.Second
	usefulFloor     = 40 << 10
	readinessBudget = 60 * time.Second
	warmupDuration  = 120 * time.Second
	// longWarmup lets members gather several probe samples before the fault,
	// as in a long session.
	longWarmup      = 12 * time.Minute
	warmupJudged    = 30 * time.Second
	controlDuration = 5 * time.Minute

	// The spec caps persistent traffic at 1 MiB/s; 64 KiB/s keeps the
	// simulation cheap while staying 8x above the useful floor.
	chunkInterval     = time.Second / 16
	slowFirstByte     = 750 * time.Millisecond
	slowChunkInterval = 250 * time.Millisecond // 16 KiB/s

	// patientTimeout is the spec's abandonment profile (L06): the client
	// gives up on an exchange after 20s.
	patientTimeout = 20 * time.Second

	// Spec §4: a UDP exchange is one request and its matching reply, each
	// 106 bytes with framing, due within 2s; a retry opens a new handle.
	datagramSize = 106
	udpTimeout   = 2 * time.Second
)

type workload uint8

const (
	shortTCP workload = iota
	persistentTCP
	shortUDP
	// sessionUDP sends every exchange over one handle, as an app holding
	// one socket does through sing-box's UDP NAT, and opens another only
	// once the group closes it.
	sessionUDP
)

func (w workload) String() string {
	switch w {
	case shortTCP:
		return "short"
	case persistentTCP:
		return "persistent"
	case sessionUDP:
		return "udp-session"
	default:
		return "udp"
	}
}

func (w workload) udp() bool { return w == shortUDP || w == sessionUDP }

type faultMode uint8

const (
	faultNone faultMode = iota
	// faultReject resets established flows and rejects new setups at CP:
	// refused by DialContext, or reset on first I/O for a deferred path.
	faultReject
	// faultRejectNewReset rejects new setups as faultReject does but leaves
	// established flows alone.
	faultRejectNewReset
	// faultRejectNewEOF rejects new setups at PS: the proxy accepts the
	// conn, reads the request and closes cleanly, so the caller sees EOF.
	// Established flows are left alone.
	faultRejectNewEOF
	// faultNetDown is the device losing its own network as Android reports
	// it: TCP and UDP dials fail at once with ENETUNREACH and established
	// flows abort with ECONNABORTED.
	faultNetDown
	// faultNetDownMac is the device losing its own network as macOS reports
	// it: dials fail at once with ENETUNREACH, an idle established flow reads
	// EOF and one mid-exchange goes silent until its caller times out.
	faultNetDownMac
	// faultBlackhole silently discards both directions, new and established.
	faultBlackhole
	// faultAppBlackhole silently discards service traffic only; validation
	// (probe) traffic is unaffected.
	faultAppBlackhole
	// faultUDPReplyDrop discards UDP replies at PS; UDP writes and all TCP,
	// probes included, are unaffected (R08). The group's probe is TCP-only,
	// so there is never a UDP validator and R09 is the same scenario.
	faultUDPReplyDrop
)

// simPath is one independently faultable outbound path. A path with deferred
// set completes its setup on first I/O, as protocols with early conns do, so
// setup faults surface on the returned conn instead of from DialContext.
type simPath struct {
	watch    chan struct{}
	tcp, udp *deliveries
	outbound.Adapter
	id       byte
	latency  time.Duration // one way
	deferred bool

	mu sync.Mutex
	faults
	permanent   bool // never restored
	probeJitter bool // the group's probes take a noisy share of their time
	// rngs holds one stream per kind of draw, so the order in which probes,
	// foreground and background traffic reach a path can't move a draw from
	// one to another.
	rngs  [numStreams]*rand.Rand
	conns map[*simConn]struct{}
	// silentDelivered counts datagrams that reached silentService.
	silentDelivered atomic.Int32
	delayNextPost   *atomic.Bool
	tcpTries        []time.Time
	udpTries        []time.Time
}

// faults is what a scenario breaks on a path; its zero value is a healthy one.
type faults struct {
	mode faultMode
	// closeService closes new service conns after their request, without a
	// reply; validation traffic is unaffected.
	closeService     bool
	freezeAfter      int // per-conn downstream bytes before a silent freeze; 0 is unlimited
	freezeSegments   int
	throttleAfter    int
	throttleInterval time.Duration
	flaky            float64 // share of new conns silently discarded
	slow             bool    // service answers after slowFirstByte at 16 KiB/s
	udpLoss          float64 // share of UDP replies dropped
	probeDown        bool    // validation traffic silently discarded
}

// noisy reports whether a single exchange can't tell if the path is faulted.
func (f *faults) noisy() bool {
	return f.freezeSegments > 0 || f.throttleAfter > 0 || f.flaky > 0 || f.udpLoss > 0 || f.freezeAfter > 0
}

type rngStream uint8

const (
	streamProbeDial rngStream = iota
	streamServiceDial
	streamServiceUDP
	streamBackgroundUDP
	streamServiceLoss
	streamBackgroundLoss
	streamFixture
	// streamProbeJitter is last so adding it moved no other stream's seed.
	streamProbeJitter
	numStreams
)

// serviceDest reports whether dest is served as the service, and whether its
// traffic is the judged foreground workload.
func serviceDest(dest M.Socksaddr) (service, foreground bool) {
	switch dest.Fqdn {
	case simService:
		return true, true
	case fixtureService, idleService:
		return true, false
	}
	return false, false
}

func newSimPath(id byte, spec pathSpec, seed uint64) *simPath {
	return newProtocolPath(id, spec, seed, "shadowsocks")
}

func newProtocolPath(id byte, spec pathSpec, seed uint64, protocol string) *simPath {
	p := &simPath{
		Adapter:  outbound.NewAdapter(protocol, spec.label, []string{"tcp", "udp"}, nil),
		id:       id,
		latency:  spec.latency,
		deferred: spec.deferred,
		conns:    make(map[*simConn]struct{}),
	}
	for s := range p.rngs {
		p.rngs[s] = rand.New(rand.NewPCG(seed, uint64(id)<<8|uint64(s)))
	}
	return p
}

// drawLocked reports whether a draw from stream s falls under share.
func (p *simPath) drawLocked(s rngStream, share float64) bool {
	return share > 0 && p.rngs[s].Float64() < share
}

func (p *simPath) delay() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latency
}

func (p *simPath) set(fn func(p *simPath)) {
	p.mu.Lock()
	fn(p)
	conns := make([]*simConn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	mode := p.mode
	p.mu.Unlock()
	for _, c := range conns {
		switch {
		case mode == faultReject:
			c.abortWith(syscall.ECONNRESET)
		case mode == faultNetDown:
			c.abortWith(syscall.ECONNABORTED)
		case mode == faultNetDownMac && !c.responding.Load():
			// silent catches a conn that starts responding after this.
			c.server.Close()
		}
	}
}

// dialFails reports whether a non-deferred setup fails under mode.
func dialFails(mode faultMode) bool {
	switch mode {
	case faultNetDown, faultNetDownMac, faultReject, faultRejectNewReset, faultBlackhole:
		return true
	}
	return false
}

// setupErr waits as a non-deferred setup failing under mode would, then
// returns its error.
func (p *simPath) setupErr(ctx context.Context, mode faultMode) error {
	switch mode {
	case faultNetDown, faultNetDownMac:
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	case faultReject, faultRejectNewReset:
		if err := sleepCtx(ctx, 2*p.delay()); err != nil {
			return err
		}
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	<-ctx.Done()
	return fmt.Errorf("dial %s: %w", p.Tag(), ctx.Err())
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if !wait0(d, ctx.Done()) {
		return ctx.Err()
	}
	return nil
}

func (p *simPath) DialContext(ctx context.Context, network string, dest M.Socksaddr) (net.Conn, error) {
	return p.dialTCP(ctx, dest, nil)
}

func (p *simPath) dialTCP(ctx context.Context, dest M.Socksaddr, info *infoProfile) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	service, foreground := serviceDest(dest)
	stream := streamProbeDial
	switch {
	case dest.Fqdn == fixtureService || dest == fixtureProbeAddr:
		stream = streamFixture
	case service:
		stream = streamServiceDial
	}
	p.mu.Lock()
	if foreground {
		p.tcpTries = append(p.tcpTries, time.Now())
	}
	mode := p.mode
	dropped := p.drawLocked(stream, p.flaky)
	p.mu.Unlock()
	if !p.deferred {
		if dialFails(mode) {
			return nil, p.setupErr(ctx, mode)
		}
		if dropped {
			return nil, p.setupErr(ctx, faultBlackhole)
		}
		if err := sleepCtx(ctx, 2*p.delay()); err != nil {
			return nil, err
		}
	}
	client, server := net.Pipe()
	c := &simConn{Conn: client, path: p, server: server, dropped: dropped, service: service, foreground: foreground, probe: stream == streamProbeDial}
	// Read the mode again as the conn registers, under the lock set takes,
	// so a fault activated during setup either fails it or finds the conn.
	p.mu.Lock()
	mode = p.mode
	if !p.deferred && dialFails(mode) {
		p.mu.Unlock()
		client.Close()
		server.Close()
		return nil, p.setupErr(ctx, mode)
	}
	c.closeAfterRequest = mode == faultRejectNewEOF || service && p.closeService
	p.conns[c] = struct{}{}
	p.mu.Unlock()
	switch {
	case p.deferred && (mode == faultReject || mode == faultRejectNewReset):
		c.abortWith(syscall.ECONNRESET)
	case p.deferred && (mode == faultNetDown || mode == faultNetDownMac):
		c.abortWith(syscall.ENETUNREACH)
	default:
		go p.serve(c, info)
	}
	if info != nil {
		return info.wrapTCP(c, mode), nil
	}
	return c, nil
}

// ListenPacket returns a handle whose setup, like a UDP relay's, needs no
// round trip; faults show only as replies that never arrive.
func (p *simPath) ListenPacket(ctx context.Context, dest M.Socksaddr) (net.PacketConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, foreground := serviceDest(dest)
	stream := streamBackgroundUDP
	switch {
	case dest.Fqdn == fixtureService:
		stream = streamFixture
	case foreground:
		stream = streamServiceUDP
	}
	p.mu.Lock()
	if foreground {
		p.udpTries = append(p.udpTries, time.Now())
	}
	mode := p.mode
	dropped := p.drawLocked(stream, p.flaky)
	p.mu.Unlock()
	if mode == faultNetDown || mode == faultNetDownMac {
		return nil, &net.OpError{Op: "dial", Net: "udp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	}
	return &simPacketConn{
		path: p, dropped: dropped, service: foreground,
		silent: dest.Fqdn == silentService, oneWay: dest.Fqdn == oneWayService, dest: udpAddrFor(dest),
		in: make(chan simDatagram, 4), closed: make(chan struct{}),
	}, nil
}

// udpSilentPath reports whether p discards every datagram, whatever its
// destination.
func (p *simPath) udpSilentPath() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.mode {
	case faultBlackhole, faultNetDown, faultNetDownMac, faultReject, faultAppBlackhole:
		return true
	}
	return false
}

func (p *simPath) udpSilent(c *simPacketConn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.mode {
	case faultBlackhole, faultNetDown, faultNetDownMac, faultReject, faultAppBlackhole, faultUDPReplyDrop:
		return true
	}
	return c.silent || c.dropped
}

func (p *simPath) loseDatagram(c *simPacketConn) bool {
	stream := streamBackgroundLoss
	if c.service {
		stream = streamServiceLoss
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.drawLocked(stream, p.udpLoss)
}

// udpAddrFor is the address dest's service answers datagrams on.
func udpAddrFor(dest M.Socksaddr) net.Addr {
	switch dest.Fqdn {
	case silentService:
		return silentUDPAddr
	case oneWayService:
		return oneWayUDPAddr
	}
	return serviceUDPAddr
}

var (
	serviceUDPAddr = &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
	silentUDPAddr  = &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 123}
)

// simPacketConn answers each datagram with a frame echoing its id after a
// round trip, unless its path discards it.
type simPacketConn struct {
	path    *simPath
	dropped bool
	service bool
	silent  bool
	oneWay  bool
	// dest is the address its destination's service answers on.
	dest      net.Addr
	in        chan simDatagram
	closed    chan struct{}
	closeOnce sync.Once
}

// simDatagram is a reply and the address it comes from: the one its request
// was sent to.
type simDatagram struct {
	b    []byte
	from net.Addr
}

func (c *simPacketConn) WriteTo(b []byte, to net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	// A datagram sent anywhere but the handle's destination reaches no
	// service, so nothing answers it.
	if to == nil || to.String() != c.dest.String() {
		return len(b), nil
	}
	if c.path.udpSilentPath() {
		return len(b), nil
	}
	if c.silent {
		c.path.silentDelivered.Add(1)
	}
	if len(b) < 9 || (c.oneWay && b[0] != 'H') {
		return len(b), nil
	}
	id := binary.BigEndian.Uint64(b[1:9])
	if c.service && !c.dropped {
		c.path.udp.record(id, c.path.id)
	}
	go func() {
		if !wait0(2*c.path.delay(), c.closed) || c.path.udpSilent(c) || c.path.loseDatagram(c) {
			return
		}
		select {
		case c.in <- simDatagram{frame(datagramSize, id, c.path.id), to}:
		case <-c.closed:
		}
	}()
	return len(b), nil
}

func (c *simPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case d := <-c.in:
		return copy(b, d.b), d.from, nil
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *simPacketConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *simPacketConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *simPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *simPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *simPacketConn) SetWriteDeadline(time.Time) error { return nil }

// silent reports whether c's traffic is now being discarded. Once silent, a
// conn stays silent: a blackhole discards rather than queues.
func (p *simPath) silent(c *simConn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mode == faultBlackhole || p.mode == faultNetDownMac || c.dropped ||
		(p.mode == faultAppBlackhole && c.service) ||
		(p.probeDown && !c.service) ||
		(p.freezeAfter > 0 && c.sent >= p.freezeAfter) || (p.freezeSegments > 0 && c.segments >= p.freezeSegments)
}

func (p *simPath) serve(c *simConn, info *infoProfile) {
	defer c.server.Close()
	first := make(chan []byte, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		server, attributed := c.server, false
		if info != nil {
			server, attributed = info.decodeTCP(c)
		}
		r := bufio.NewReader(server)
		if c.service {
			req := readServiceRequest(r, c.foreground && p.delayNextPost != nil)
			if req == nil {
				return
			}
			if info != nil {
				info.noteRequest(attributed)
			}
			if req[0] == 'U' {
				if _, err := io.CopyN(io.Discard, r, uploadChunks*chunkSize); err != nil {
					return
				}
			}
			c.responding.Store(true)
			first <- req
		} else {
			req, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			io.Copy(io.Discard, req.Body)
			c.responding.Store(true)
			first <- nil
		}
		io.Copy(io.Discard, r)
	}()
	var req []byte
	select {
	case req = <-first:
	case <-readerDone:
		return
	}
	if c.closeAfterRequest {
		return
	}
	// A silenced conn stays responding: its caller is still mid-exchange.
	silenced := p.respond(c, req, readerDone)
	if info != nil && c.foreground && silenced {
		p.mu.Lock()
		if p.freezeAfter > 0 || p.freezeSegments > 0 {
			info.frozenAt.Store(int64(c.sent))
		}
		p.mu.Unlock()
	}
	if !silenced {
		c.responding.Store(false)
	}
	if silenced {
		// Hold a silenced conn open, discarding upstream, until the client gives up.
		<-readerDone
	}
}

// respond answers req and reports whether the conn went silent. It gives up
// once closed is closed, when the client has closed the conn.
func (p *simPath) respond(c *simConn, req []byte, closed <-chan struct{}) (silenced bool) {
	p.mu.Lock()
	if c.probe && p.watch != nil {
		close(p.watch)
		p.watch = nil
	}
	slow := p.slow && c.service
	latency := p.latency
	p.mu.Unlock()
	if p.silent(c) {
		return true
	}
	if c.foreground {
		p.tcp.record(binary.BigEndian.Uint64(req[9:17]), p.id)
	}
	wait := 2 * latency
	if p.deferred {
		wait += 2 * latency
	}
	if slow {
		wait += slowFirstByte
	}
	if c.probe {
		wait = p.jitterProbe(wait)
	}
	if !wait0(wait, closed) {
		return false
	}
	if !c.service {
		silenced, _ = p.send(c, []byte("HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n"))
		return silenced
	}
	id := binary.BigEndian.Uint64(req[1:9])
	if c.foreground && p.delayNextPost != nil {
		if p.delayNextPost.Swap(false) && !wait0(slowPostWait, closed) {
			return true
		}
		silenced, _ = p.send(c, append([]byte(postResponseHeader), frame(shortSize, id, p.id)...))
		return silenced
	}
	switch req[0] {
	case 'L':
		if !wait0(longPollWait, closed) {
			return false
		}
		fallthrough
	case 'S', 'U':
		silenced, _ = p.send(c, frame(shortSize, id, p.id))
		return silenced
	case 'I', 'K':
		size := shortSize
		if req[0] == 'K' {
			size = pollSize
		}
		if silenced, _ = p.send(c, frame(size, id, p.id)); !silenced {
			// Idle now: the caller is blocked reading with nothing due.
			c.responding.Store(false)
			<-closed
		}
		return silenced
	}
	for offset := id; ; offset += chunkSize {
		p.mu.Lock()
		segmented := p.freezeSegments > 0
		p.mu.Unlock()
		data := frame(chunkSize, offset, p.id)
		for len(data) > 0 {
			n := len(data)
			if segmented {
				n = min(n, 1024)
			}
			silenced, err := p.send(c, data[:n])
			if silenced || err != nil {
				return silenced
			}
			data = data[n:]
		}
		p.mu.Lock()
		interval := chunkInterval
		if p.throttleAfter > 0 && c.sent >= p.throttleAfter {
			interval = p.throttleInterval
		} else if p.slow {
			interval = slowChunkInterval
		}
		p.mu.Unlock()
		if !wait0(interval, closed) {
			return false
		}
	}
}

// jitterProbe scales a probe's wait as a real path's measured delays vary:
// mostly within -15%..+25%, and about one in twelve an outlier 2-4x slow.
func (p *simPath) jitterProbe(wait time.Duration) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.probeJitter {
		return wait
	}
	r := p.rngs[streamProbeJitter]
	f := 0.85 + 0.4*r.Float64()
	if r.Float64() < 1.0/12 {
		f = 2 + 2*r.Float64()
	}
	return time.Duration(float64(wait) * f)
}

// wait0 sleeps for d and reports whether closed stayed open throughout.
func wait0(d time.Duration, closed <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-closed:
		return false
	}
}

func (p *simPath) send(c *simConn, b []byte) (silenced bool, err error) {
	if p.silent(c) {
		return true, nil
	}
	n, err := c.server.Write(b)
	p.mu.Lock()
	c.sent += n
	if n > 0 {
		c.segments++
	}
	p.mu.Unlock()
	return false, err
}

// frame is a size-byte response: id, the serving path, then a pattern
// derived from id.
func frame(size int, id uint64, path byte) []byte {
	b := make([]byte, size)
	binary.BigEndian.PutUint64(b, id)
	b[8] = path
	for i := 9; i < size; i++ {
		b[i] = patternByte(id, path, i)
	}
	return b
}

// patternByte is byte i of a frame. It depends on path, so a changed path byte
// fails verification.
func patternByte(id uint64, path byte, i int) byte {
	return byte(id>>(8*(i%8))) + byte(i*31) + path*101
}

// fromService reports whether a datagram came from the service's address.
func fromService(from net.Addr) bool {
	return from != nil && from.String() == serviceUDPAddr.String()
}

// verify reports the serving path of a frame whose id and pattern match.
func verify(b []byte, id uint64) (byte, bool) {
	if len(b) < 9 {
		return 0, false
	}
	path := b[8]
	if binary.BigEndian.Uint64(b) != id {
		return path, false
	}
	for i := 9; i < len(b); i++ {
		if b[i] != patternByte(id, path, i) {
			return path, false
		}
	}
	return path, true
}

type simConn struct {
	net.Conn
	path       *simPath
	server     net.Conn
	dropped    bool
	service    bool
	foreground bool
	// probe is set on the group's validation conns.
	probe bool
	// closeAfterRequest closes the conn cleanly once the request arrives.
	closeAfterRequest bool
	// abortErrno is what I/O fails with once the conn is aborted; 0 until then.
	abortErrno atomic.Uint32
	// responding is set from the request's arrival until the response ends.
	responding     atomic.Bool
	sent, segments int // guarded by path.mu
}

func (c *simConn) abortWith(errno syscall.Errno) {
	c.abortErrno.Store(uint32(errno))
	c.server.Close()
}

func (c *simConn) resetErr(op string, err error) error {
	if errno := c.abortErrno.Load(); err != nil && errno != 0 {
		return &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(op, syscall.Errno(errno))}
	}
	return err
}

func (c *simConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	return n, c.resetErr("read", err)
}

func (c *simConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	return n, c.resetErr("write", err)
}

func (c *simConn) Close() error {
	c.path.mu.Lock()
	delete(c.path.conns, c)
	c.path.mu.Unlock()
	return c.Conn.Close()
}

type simManager struct {
	A.OutboundManager
	outbounds map[string]A.Outbound
}

func (m *simManager) Outbound(tag string) (A.Outbound, bool) {
	o, ok := m.outbounds[tag]
	return o, ok
}

// opEvent is one foreground outcome: a short attempt, a verified persistent
// chunk, or a failed persistent connection.
type opEvent struct {
	start, end time.Time // start is the attempt's (connection's) start
	ok         bool
	egress     byte
	bytes      int
	err        string
}

type journal struct {
	mu     sync.Mutex
	events []opEvent
	// paths is the number of paths; a verified frame naming any other is
	// an integrity failure.
	paths int
	// issued records when each UDP attempt was issued, journaled or not.
	issued  []time.Time
	pending time.Time
	drained chan struct{}
	// spread counts TCP setups for RECOVERYSIM_SPREAD.
	spread atomic.Uint32
}

func (j *journal) issue(at time.Time) {
	j.mu.Lock()
	j.issued = append(j.issued, at)
	j.pending = at
	j.mu.Unlock()
}

func (j *journal) add(e opEvent) {
	if e.ok && (e.egress == 0 || int(e.egress) > j.paths) {
		e.ok, e.err = false, fmt.Sprintf("integrity: unknown egress %d", e.egress)
	}
	j.mu.Lock()
	j.events = append(j.events, e)
	j.pending = time.Time{}
	if j.drained != nil {
		close(j.drained)
		j.drained = nil
	}
	j.mu.Unlock()
}

// snapshot returns a read-only view. Published events are immutable.
func (j *journal) snapshot() []opEvent {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clip(j.events)
}

func request(kind byte, id uint64) []byte {
	b := make([]byte, requestSize)
	b[0] = kind
	binary.BigEndian.PutUint64(b[1:], id)
	return b
}

func datagram(id uint64) []byte {
	b := make([]byte, datagramSize)
	b[0] = 'U'
	binary.BigEndian.PutUint64(b[1:], id)
	return b
}

var serviceAddr = M.ParseSocksaddrHostPort(simService, 443)

// errRecorded reports an attempt whose failure was already journaled.
var errRecorded = errors.New("recorded")

// setupGuarded runs open, a public setup call, under the caller's deadline.
// The client, not the SUT, enforces that deadline: a call still running past
// it is journaled as a failure at the deadline, and setupGuarded returns
// errRecorded only once that call ends, so the client opens no other
// foreground operation meanwhile.
func setupGuarded[C io.Closer](j *journal, start, deadline time.Time, open func(ctx context.Context) (C, error)) (C, error) {
	type opened struct {
		conn C
		err  error
	}
	var none C
	done := make(chan opened, 1)
	go func() {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		conn, err := open(ctx)
		done <- opened{conn, err}
	}()
	late := time.NewTimer(time.Until(deadline) + time.Millisecond)
	defer late.Stop()
	select {
	case o := <-done:
		if o.err != nil {
			return none, fmt.Errorf("setup: %w", o.err)
		}
		return o.conn, nil
	case <-late.C:
		j.add(opEvent{start: start, end: deadline, err: "setup overran the caller deadline"})
		if o := <-done; any(o.conn) != nil {
			o.conn.Close()
		}
		return none, errRecorded
	}
}

func dialGuarded(g A.Outbound, j *journal, start, deadline time.Time) (net.Conn, error) {
	return setupGuarded(j, start, deadline, func(ctx context.Context) (net.Conn, error) {
		addr := serviceAddr
		if os.Getenv("RECOVERYSIM_SPREAD") != "" {
			addr = M.ParseSocksaddrHostPort(simService, uint16(443+j.spread.Add(1)%8))
		}
		return g.DialContext(ctx, "tcp", addr)
	})
}

func listenGuarded(g A.Outbound, j *journal, start, deadline time.Time) (net.PacketConn, error) {
	return setupGuarded(j, start, deadline, func(ctx context.Context) (net.PacketConn, error) {
		return g.ListenPacket(ctx, serviceAddr)
	})
}

// closeAt closes conn at deadline, as an app's own timeout reaches an
// outbound through the TUN: the outbound sees a local close, not a deadline.
func closeAt(conn io.Closer, deadline time.Time) *time.Timer {
	return time.AfterFunc(time.Until(deadline), func() { conn.Close() })
}

// runShort runs the short workload. With a non-zero linger, each answered
// conn is closed only after sitting idle that long, as a client's keep-alive
// pool closes idle conns, while the next operation goes ahead.
func runShort(g A.Outbound, j *journal, stop <-chan struct{}, sc scenario, timeout time.Duration) {
	var attempt uint64
	var idle sync.WaitGroup
	defer idle.Wait()
	for {
		var next time.Time
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			next = start.Add(cmp.Or(sc.pacing, shortPacing))
			j.mu.Lock()
			j.pending = start
			j.mu.Unlock()
			attempt++
			egress, err := shortAttempt(g, j, attempt, start, timeout, &sc, stop, &idle)
			if err != nil && sc.retryTimeout > 0 {
				timeout = sc.retryTimeout
			}
			if err != errRecorded {
				e := opEvent{start: start, end: time.Now(), ok: err == nil, egress: egress, bytes: sc.shortSize()}
				if err != nil {
					e.err = err.Error()
				}
				j.add(e)
			}
			if err == nil || sc.fixedCadence {
				break
			}
			time.Sleep(retryDelay)
		}
		time.Sleep(time.Until(next))
	}
}

func (sc *scenario) shortSize() int {
	if sc.requestKind == 'K' {
		return pollSize
	}
	return shortSize
}

var (
	postRequestHeader  = fmt.Sprintf("POST / HTTP/1.1\r\nHost: service.test\r\nContent-Length: %d\r\n\r\n", requestSize)
	postResponseHeader = fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", shortSize)
)

func readServiceRequest(r *bufio.Reader, post bool) []byte {
	var body io.Reader = r
	if post {
		req, err := http.ReadRequest(r)
		if err != nil || req.Method != http.MethodPost || req.ContentLength != requestSize {
			return nil
		}
		defer req.Body.Close()
		body = req.Body
	}
	b := make([]byte, requestSize)
	if _, err := io.ReadFull(body, b); err != nil {
		return nil
	}
	return b
}

func readPostHeader(r io.Reader, deadline time.Time) error {
	header := make([]byte, len(postResponseHeader))
	if _, err := io.ReadFull(r, header); err != nil {
		return fmt.Errorf("read: %w", deadlineErr(err, deadline))
	}
	if string(header) != postResponseHeader {
		return fmt.Errorf("integrity: invalid HTTP response")
	}
	return nil
}

func shortAttempt(g A.Outbound, j *journal, id uint64, start time.Time, timeout time.Duration, sc *scenario, stop <-chan struct{}, idle *sync.WaitGroup) (egress byte, err error) {
	deadline := start.Add(timeout)
	conn, err := dialGuarded(g, j, start, deadline)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil || sc.linger == 0 {
			conn.Close()
			return
		}
		if sc.requestKind == 'K' {
			idle.Go(func() { conn.Read(make([]byte, chunkSize)) })
		}
		idle.Go(func() {
			wait0(sc.linger, stop)
			conn.Close()
		})
	}()
	defer closeAt(conn, deadline).Stop()
	if sc.clientInfo == infoKick {
		if n, err := conn.Write(nil); err != nil || n != 0 {
			return 0, fmt.Errorf("handshake kick: wrote %d: %v", n, err)
		}
	}
	kind := cmp.Or(sc.requestKind, byte('S'))
	req := request(kind, id)
	binary.BigEndian.PutUint64(req[9:], id)
	if kind == 'H' {
		req = append([]byte(postRequestHeader), req...)
	}
	if _, err := conn.Write(req); err != nil {
		return 0, fmt.Errorf("write: %w", deadlineErr(err, deadline))
	}
	if kind == 'H' {
		if err := readPostHeader(conn, deadline); err != nil {
			return 0, err
		}
	}
	resp := make([]byte, sc.shortSize())
	if kind == 'U' {
		if err := uploadBeforeReply(conn, resp); err != nil {
			return 0, fmt.Errorf("upload: %w", deadlineErr(err, deadline))
		}
	} else if _, err := io.ReadFull(conn, resp); err != nil {
		return 0, fmt.Errorf("read: %w", deadlineErr(err, deadline))
	}
	egress, ok := verify(resp, id)
	if !ok {
		return 0, fmt.Errorf("integrity")
	}
	return egress, nil
}

func uploadBeforeReply(conn net.Conn, resp []byte) error {
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(conn, resp); done <- err }()
	chunk := make([]byte, chunkSize)
	for range uploadChunks {
		time.Sleep(uploadInterval)
		if _, err := conn.Write(chunk); err != nil {
			conn.Close()
			<-done
			return err
		}
	}
	return <-done
}

// deadlineErr labels an error caused by the client's deadline close.
func deadlineErr(err error, deadline time.Time) error {
	if !time.Now().Before(deadline) {
		return fmt.Errorf("caller deadline: %w", err)
	}
	return err
}

var (
	silentAddr  = M.ParseSocksaddrHostPort(silentService, 123)
	idleAddr    = M.ParseSocksaddrHostPort(idleService, 443)
	fixtureAddr = M.ParseSocksaddrHostPort(fixtureService, 443)
	// fixtureProbeAddr is a validation destination reached directly, which
	// draws from the fixture's own RNG stream.
	fixtureProbeAddr = M.ParseSocksaddrHostPort("fixture-probe.test", 80)
	oneWayAddr       = M.ParseSocksaddrHostPort(oneWayService, 51820)
	oneWayUDPAddr    = &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 51820}
)

// keepaliveStats counts the one-way keepalive session's outcomes.
type keepaliveStats struct {
	// answered counts sessions whose handshake got a reply, the precondition
	// for preserving a session that answered once.
	answered atomic.Int32
	// failed counts failed setups and writes and unanswered handshakes.
	failed atomic.Int32
	// closed counts answered sessions the group closed.
	closed atomic.Int32
}

// runKeepaliveUDP holds one session to oneWayService: a handshake its peer
// answers, then a keepalive every period it never answers, as a WireGuard
// client with PersistentKeepalive does. A session that fails or closes is
// counted in ka and replaced by a new one.
func runKeepaliveUDP(g A.Outbound, stop <-chan struct{}, ka *keepaliveStats, period time.Duration) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), udpTimeout)
		conn, err := g.ListenPacket(ctx, oneWayAddr)
		cancel()
		if err != nil {
			ka.failed.Add(1)
			if !wait0(time.Second, stop) {
				return
			}
			continue
		}
		dead := make(chan struct{})
		answered := make(chan struct{})
		go func() {
			defer close(dead)
			var once sync.Once
			for {
				b := make([]byte, datagramSize+16)
				n, from, err := conn.ReadFrom(b)
				if err != nil {
					return
				}
				// Only the peer's reply to the handshake (id 0) answers it.
				if n != datagramSize || from == nil || from.String() != oneWayUDPAddr.String() {
					continue
				}
				if _, ok := verify(b[:n], 0); ok {
					once.Do(func() { close(answered) })
				}
			}
		}()
		handshake := make([]byte, datagramSize)
		handshake[0] = 'H'
		if _, err := conn.WriteTo(handshake, oneWayUDPAddr); err != nil {
			ka.failed.Add(1)
		}
		select {
		case <-answered:
			ka.answered.Add(1)
		case <-time.After(udpTimeout):
			ka.failed.Add(1)
			conn.Close()
			<-dead
			if !wait0(time.Second, stop) {
				return
			}
			continue
		case <-stop:
			conn.Close()
			<-dead
			return
		}
		for {
			select {
			case <-stop:
				conn.Close()
				<-dead
				return
			case <-dead:
				ka.closed.Add(1)
			case <-time.After(period):
				keepalive := make([]byte, datagramSize)
				keepalive[0] = 'K'
				if _, err := conn.WriteTo(keepalive, oneWayUDPAddr); err != nil {
					ka.failed.Add(1)
				}
				continue
			}
			break
		}
	}
}

// idleOutcome records how the idle established conn ended.
type idleOutcome struct {
	mu sync.Mutex
	// answered is when its one request was answered; zero until then.
	answered time.Time
	// ended is when its blocked read returned, with err.
	ended time.Time
	err   error
}

// runIdleConn holds one established conn to idleService through g, as an
// app's idle keep-alive conn: one answered request, then blocked reading with
// nothing due, until the read returns or stop closes. It retries only until
// its request is answered and never reconnects afterwards, so it adds no
// traffic once established.
func runIdleConn(g A.Outbound, stop <-chan struct{}, out *idleOutcome) {
	for id := uint64(1); ; id++ {
		ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
		conn, err := g.DialContext(ctx, "tcp", idleAddr)
		cancel()
		if err == nil {
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				b := make([]byte, shortSize)
				if _, err := conn.Write(request('I', id)); err != nil {
					return
				}
				if _, err := io.ReadFull(conn, b); err != nil {
					return
				}
				out.mu.Lock()
				out.answered = time.Now()
				out.mu.Unlock()
				_, err := conn.Read(b)
				out.mu.Lock()
				out.ended, out.err = time.Now(), err
				out.mu.Unlock()
			}()
			select {
			case <-ended:
			case <-stop:
			}
			conn.Close()
			<-ended
			out.mu.Lock()
			established := !out.answered.IsZero()
			out.mu.Unlock()
			if established {
				return
			}
		}
		if !wait0(time.Second, stop) {
			return
		}
	}
}

// fixtureUp reports whether p serves w's kind of exchange when reached
// directly, outside the group.
func fixtureUp(p *simPath, w workload, id uint64) bool {
	if w.udp() {
		ctx, cancel := context.WithTimeout(context.Background(), udpTimeout)
		defer cancel()
		conn, err := p.ListenPacket(ctx, fixtureAddr)
		if err != nil {
			return false
		}
		defer conn.Close()
		defer closeAt(conn, time.Now().Add(udpTimeout)).Stop()
		conn.WriteTo(datagram(id), serviceUDPAddr)
		b := make([]byte, datagramSize+16)
		n, from, err := conn.ReadFrom(b)
		if err != nil || n != datagramSize || !fromService(from) {
			return false
		}
		_, ok := verify(b[:n], id)
		return ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), shortTimeout)
	defer cancel()
	conn, err := p.DialContext(ctx, "tcp", fixtureAddr)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer closeAt(conn, time.Now().Add(shortTimeout)).Stop()
	if _, err := conn.Write(request('S', id)); err != nil {
		return false
	}
	b := make([]byte, shortSize)
	if _, err := io.ReadFull(conn, b); err != nil {
		return false
	}
	_, ok := verify(b, id)
	return ok
}

// checkFixture checks, in the background, every path whose state is
// deterministic: faulted and permanent paths must not serve and the rest
// must. A mismatch is the fixture's failure, not the group's.
func (tr *trial) checkFixture(label string) {
	for _, p := range tr.paths {
		p.mu.Lock()
		noisy := p.noisy()
		// A scenario that slows the incumbent says so itself, so a fault that
		// failed to set p.slow is caught.
		slow := (p.slow || (tr.sc.slowIncumbent && p == tr.incumbent && label != "start")) &&
			!tr.sc.work.udp()
		p.mu.Unlock()
		if noisy {
			continue
		}
		wantUp := !tr.faulted[p.id] && !p.permanent
		tr.fixtureWG.Go(func() {
			start := time.Now()
			if up := fixtureUp(p, tr.sc.work, uint64(p.id)); up != wantUp {
				tr.fixtureFailed("%s: %s service up=%v", label, p.Tag(), up)
			} else if took := time.Since(start); up && slow && took < slowFirstByte {
				tr.fixtureFailed("%s: %s answered in %v, not slowly", label, p.Tag(), took)
			}
		})
	}
	if tr.sc.probes == probesUnchecked {
		return
	}
	// Before activation, validation is up unless the scenario takes it down
	// from the start.
	wantProbes := tr.sc.probes == probesUp
	if label == "start" {
		wantProbes = !tr.sc.probeDownAtStart
	}
	for _, p := range tr.paths {
		tr.fixtureWG.Go(func() {
			if up := fixtureProbeUp(p); up != wantProbes {
				tr.fixtureFailed("%s: %s probes up=%v", label, p.Tag(), up)
			}
		})
	}
}

func (tr *trial) fixtureFailed(format string, args ...any) {
	tr.fixtureMu.Lock()
	defer tr.fixtureMu.Unlock()
	tr.fixtureErrs = append(tr.fixtureErrs, fmt.Sprintf(format, args...))
}

// fixtureProbeUp reports whether p answers a validation request, the kind
// the group probes with, when reached directly.
func fixtureProbeUp(p *simPath) bool {
	ctx, cancel := context.WithTimeout(context.Background(), shortTimeout)
	defer cancel()
	conn, err := p.DialContext(ctx, "tcp", fixtureProbeAddr)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer closeAt(conn, time.Now().Add(shortTimeout)).Stop()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: probe.test\r\n\r\n")); err != nil {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

// probeExpect is what a scenario's fault makes of validation reachability
// on every path, which the fixture checks after activation.
type probeExpect uint8

const (
	probesUnchecked probeExpect = iota
	probesUp
	probesDown
)

// runSilentUDP sends a datagram to silentService on a fresh handle every 3s,
// as background traffic to a destination that never answers, closing each
// handle after 2s.
func runSilentUDP(g A.Outbound, stop <-chan struct{}, sent, failed *atomic.Int32) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), udpTimeout)
		conn, err := g.ListenPacket(ctx, silentAddr)
		cancel()
		if err != nil {
			failed.Add(1)
		} else {
			if _, err := conn.WriteTo(make([]byte, datagramSize), silentUDPAddr); err != nil {
				failed.Add(1)
			} else {
				sent.Add(1)
			}
			wait0(udpTimeout, stop)
			conn.Close()
		}
		if !wait0(time.Second, stop) {
			return
		}
	}
}

// runUDP runs the short UDP workload: a fresh handle per exchange, closed as
// soon as the exchange ends. It holds off new exchanges while paused is set.
func runUDP(g A.Outbound, j *journal, stop <-chan struct{}, pacing time.Duration, paused *atomic.Bool) {
	var attempt uint64
	for {
		for paused.Load() {
			if !wait0(100*time.Millisecond, stop) {
				return
			}
		}
		var next time.Time
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			next = start.Add(pacing)
			j.issue(start)
			attempt++
			egress, err := udpAttempt(g, j, attempt, start)
			if err != errRecorded {
				e := opEvent{start: start, end: time.Now(), ok: err == nil, egress: egress, bytes: datagramSize}
				if err != nil {
					e.err = err.Error()
				}
				j.add(e)
			}
			if err == nil {
				break
			}
			time.Sleep(retryDelay)
		}
		time.Sleep(time.Until(next))
	}
}

// runUDPSession runs the UDP workload over one handle at a time. An exchange
// times out after udpTimeout without closing the handle; a handle the group
// closed is replaced on the next exchange.
func runUDPSession(g A.Outbound, j *journal, stop <-chan struct{}, pacing time.Duration, paused *atomic.Bool) {
	var (
		pc      net.PacketConn
		replies chan simDatagram
		dead    chan struct{}
	)
	defer func() {
		if pc != nil {
			pc.Close()
			<-dead
		}
	}()
	var attempt uint64
	for {
		for paused.Load() {
			if !wait0(100*time.Millisecond, stop) {
				return
			}
		}
		var next time.Time
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			next = start.Add(pacing)
			deadline := start.Add(udpTimeout)
			j.issue(start)
			if pc == nil {
				conn, err := listenGuarded(g, j, start, deadline)
				if err != nil {
					if err != errRecorded {
						j.add(opEvent{start: start, end: time.Now(), err: err.Error()})
					}
					time.Sleep(retryDelay)
					continue
				}
				pc, replies, dead = conn, make(chan simDatagram, 8), make(chan struct{})
				go func(conn net.PacketConn, replies chan<- simDatagram, dead chan<- struct{}) {
					defer close(dead)
					for {
						b := make([]byte, datagramSize+16)
						n, from, err := conn.ReadFrom(b)
						if err != nil {
							return
						}
						select {
						case replies <- simDatagram{b[:n], from}:
						default:
						}
					}
				}(pc, replies, dead)
			}
			// Each attempt carries its own wire id, so a late reply to an
			// earlier attempt of this operation can't complete it.
			attempt++
			egress, err := byte(0), error(nil)
			if _, werr := pc.WriteTo(datagram(attempt), serviceUDPAddr); werr != nil {
				err = fmt.Errorf("write: %w", werr)
				// A handle whose reader has exited is dead whatever the
				// write's error.
				select {
				case <-dead:
					err = fmt.Errorf("write: %w: %w", werr, net.ErrClosed)
				default:
				}
			} else {
				egress, err = awaitReply(replies, dead, attempt, deadline)
			}
			if errors.Is(err, net.ErrClosed) {
				pc = nil
			}
			e := opEvent{start: start, end: time.Now(), ok: err == nil, egress: egress, bytes: datagramSize}
			if err != nil {
				e.err = err.Error()
			}
			j.add(e)
			if err == nil {
				break
			}
			time.Sleep(retryDelay)
		}
		time.Sleep(time.Until(next))
	}
}

// awaitReply waits until deadline for the reply to id, skipping late replies
// to earlier exchanges. IDs are issued in order from 1, so a reply to any other
// ID is an integrity failure.
func awaitReply(replies <-chan simDatagram, dead <-chan struct{}, id uint64, deadline time.Time) (byte, error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		select {
		case d := <-replies:
			if len(d.b) != datagramSize || !fromService(d.from) {
				return 0, fmt.Errorf("integrity: %d-byte datagram from %v", len(d.b), d.from)
			}
			got := binary.BigEndian.Uint64(d.b)
			egress, ok := verify(d.b, got)
			if !ok {
				return 0, fmt.Errorf("integrity: corrupt reply to %d", got)
			}
			if got == 0 || got > id {
				return 0, fmt.Errorf("integrity: reply to %d while awaiting %d", got, id)
			}
			if got < id {
				continue
			}
			return egress, nil
		case <-timer.C:
			return 0, fmt.Errorf("read: caller deadline")
		case <-dead:
			return 0, fmt.Errorf("read: session closed: %w", net.ErrClosed)
		}
	}
}

func udpAttempt(g A.Outbound, j *journal, id uint64, start time.Time) (byte, error) {
	deadline := start.Add(udpTimeout)
	conn, err := listenGuarded(g, j, start, deadline)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	defer closeAt(conn, deadline).Stop()
	if _, err := conn.WriteTo(datagram(id), serviceUDPAddr); err != nil {
		return 0, fmt.Errorf("write: %w", deadlineErr(err, deadline))
	}
	resp := make([]byte, datagramSize+16)
	n, from, err := conn.ReadFrom(resp)
	if err != nil {
		return 0, fmt.Errorf("read: %w", deadlineErr(err, deadline))
	}
	if n != datagramSize || !fromService(from) {
		return 0, fmt.Errorf("integrity")
	}
	egress, ok := verify(resp[:n], id)
	if !ok {
		return 0, fmt.Errorf("integrity")
	}
	return egress, nil
}

func runPersistent(g A.Outbound, j *journal, stop <-chan struct{}, retrySlow bool, timeout time.Duration) {
	var offset, attempt uint64
	stopped := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	for !stopped() {
		start := time.Now()
		attempt++
		err := persistentAttempt(g, j, start, &offset, attempt, stopped, retrySlow, timeout)
		if stopped() {
			return
		}
		if err != errRecorded {
			j.add(opEvent{start: start, end: time.Now(), err: err.Error()})
		}
		time.Sleep(retryDelay)
	}
}

func persistentAttempt(g A.Outbound, j *journal, start time.Time, offset *uint64, attempt uint64, stopped func() bool, retrySlow bool, timeout time.Duration) error {
	conn, err := dialGuarded(g, j, start, start.Add(setupTimeout))
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := start.Add(timeout)
	expire := closeAt(conn, deadline)
	defer expire.Stop()
	req := request('P', *offset)
	binary.BigEndian.PutUint64(req[9:], attempt)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("write: %w", deadlineErr(err, deadline))
	}
	chunk := make([]byte, chunkSize)
	var slowSince, previous time.Time
	for !stopped() {
		if _, err := io.ReadFull(conn, chunk); err != nil {
			return fmt.Errorf("read: %w", deadlineErr(err, deadline))
		}
		egress, ok := verify(chunk, *offset)
		if !ok {
			return fmt.Errorf("integrity at %d", *offset)
		}
		*offset += chunkSize
		now := time.Now()
		j.add(opEvent{start: start, end: now, ok: true, egress: egress, bytes: chunkSize})
		if retrySlow {
			if now.Sub(previous) <= time.Second/2 || previous.IsZero() {
				slowSince = now
			}
			if now.Sub(slowSince) >= 6*time.Second {
				return errors.New("caller retry after sustained low throughput")
			}
			previous = now
		}
		deadline = now.Add(timeout)
		expire.Reset(timeout)
	}
	return nil
}

type pathSpec struct {
	label    string
	latency  time.Duration
	deferred bool
}

func pair(deferred bool) []pathSpec {
	return []pathSpec{{"A", 30 * time.Millisecond, deferred}, {"B", 30 * time.Millisecond, deferred}}
}

// farPair is pair at a censored region's distance from its proxies, where a
// probe takes longer than a client's retry delay.
func farPair() []pathSpec {
	return []pathSpec{{"A", 150 * time.Millisecond, true}, {"B", 150 * time.Millisecond, true}}
}

// farPool is pool at a censored region's distance.
func farPool() []pathSpec {
	return []pathSpec{
		{"P1", 120 * time.Millisecond, true},
		{"P2", 130 * time.Millisecond, true},
		{"P3", 140 * time.Millisecond, true},
		{"P4", 150 * time.Millisecond, true},
		{"P5", 180 * time.Millisecond, true},
		{"P6", 200 * time.Millisecond, true},
	}
}

// pool lists the preferred (fastest) path first so warmup settles on it.
func pool() []pathSpec {
	return []pathSpec{
		{"P1", 20 * time.Millisecond, true},
		{"P2", 25 * time.Millisecond, true},
		{"P3", 30 * time.Millisecond, true},
		{"P4", 35 * time.Millisecond, true},
		{"P5", 60 * time.Millisecond, true},
		{"P6", 80 * time.Millisecond, true},
	}
}

// deadFastPool's last path is seeded fast enough to beat the others on
// delay by more than the switch tolerance, were it to look healthy.
func deadFastPool() []pathSpec {
	return []pathSpec{{"A", 150 * time.Millisecond, true}, {"B", 170 * time.Millisecond, true}, {"X", 20 * time.Millisecond, true}}
}

// bigPool is a 16-path pool, fastest first.
func bigPool() []pathSpec {
	var specs []pathSpec
	for i := range 16 {
		specs = append(specs, pathSpec{fmt.Sprintf("Q%02d", i+1), time.Duration(20+5*i) * time.Millisecond, true})
	}
	return specs
}

// incidentPool is a 16-path pool, more than the group probes at once, with
// delays spread as a real fleet's are; the two best alternates are spaced
// wider than probe jitter's usual spread.
func incidentPool() []pathSpec {
	var specs []pathSpec
	for i, ms := range []int{15, 22, 33, 40, 45, 60, 75, 90, 110, 130, 160, 190, 230, 270, 320, 380} {
		specs = append(specs, pathSpec{fmt.Sprintf("L%02d", i+1), time.Duration(ms) * time.Millisecond, true})
	}
	return specs
}

// memberOrder is the order the group is given its members in; the pool's
// first path always leads.
type memberOrder uint8

const (
	orderListed memberOrder = iota
	// orderShuffled shuffles the rest by seed.
	orderShuffled
	// orderReversed lists the rest slowest first.
	orderReversed
)

// activation applies a scenario's fault to the incumbent and the others
// (sorted by latency) and returns the paths a recovery must avoid.
type activation func(w workload, inc *simPath, others []*simPath) []*simPath

func faultIncumbent(fn func(p *simPath)) activation {
	return func(_ workload, inc *simPath, _ []*simPath) []*simPath {
		inc.set(fn)
		return []*simPath{inc}
	}
}

// faultEvery applies fn to every path, leaving none that a recovery must avoid.
func faultEvery(fn func(p *simPath)) activation {
	return func(_ workload, inc *simPath, others []*simPath) []*simPath {
		setEvery(inc, others, fn)
		return nil
	}
}

func setEvery(inc *simPath, others []*simPath, fn func(p *simPath)) []*simPath {
	all := append([]*simPath{inc}, others...)
	for _, p := range all {
		p.set(fn)
	}
	return all
}

var (
	abortReject     = faultIncumbent(func(p *simPath) { p.mode = faultReject })
	rejectNewReset  = faultIncumbent(func(p *simPath) { p.mode = faultRejectNewReset })
	rejectNewEOF    = faultIncumbent(func(p *simPath) { p.mode = faultRejectNewEOF })
	blackholeInc    = faultIncumbent(func(p *simPath) { p.mode = faultBlackhole })
	appBlackholeInc = faultIncumbent(func(p *simPath) { p.mode = faultAppBlackhole })
)

// deadBest applies fault to the incumbent and blackholes the two best
// alternates, so the best path left is slower than they were.
func deadBest(fault activation) activation {
	return func(w workload, inc *simPath, others []*simPath) []*simPath {
		broken := fault(w, inc, others)
		for _, p := range others[:2] {
			p.set(func(p *simPath) { p.mode = faultBlackhole })
		}
		return append(broken, others[:2]...)
	}
}

func freezeInc(n int) activation    { return faultIncumbent(func(p *simPath) { p.freezeAfter = n }) }
func flakyInc(f float64) activation { return faultIncumbent(func(p *simPath) { p.flaky = f }) }

// correlatedBlackhole blackholes the incumbent and the next three paths by
// latency together, as servers sharing a datacenter or ASN fail, leaving the
// slowest two working.
func correlatedBlackhole(_ workload, inc *simPath, others []*simPath) []*simPath {
	return setEvery(inc, others[:3], func(p *simPath) { p.mode = faultBlackhole })
}

// slowIncBlackholeAlt is R19: a slow but working incumbent and a broken
// alternate. Nothing must be avoided except the alternate.
func slowIncBlackholeAlt(_ workload, inc *simPath, others []*simPath) []*simPath {
	inc.set(func(p *simPath) { p.slow = true })
	for _, o := range others {
		o.set(func(p *simPath) { p.mode = faultBlackhole })
	}
	return others
}

// poolFaults breaks the four preferred pool paths four different ways: the
// incumbent's service traffic is discarded while its probes pass, the next
// freezes after 20 KiB (which short exchanges never reach), the next is a
// blackhole and the next drops half its conns.
func poolFaults(w workload, inc *simPath, others []*simPath) []*simPath {
	inc.set(func(p *simPath) { p.mode = faultAppBlackhole })
	others[0].set(func(p *simPath) { p.freezeAfter = 20 << 10 })
	others[1].set(func(p *simPath) { p.mode = faultBlackhole })
	others[2].set(func(p *simPath) { p.flaky = 0.5 })
	broken := []*simPath{inc, others[1], others[2]}
	if w == persistentTCP {
		broken = append(broken, others[0])
	}
	return broken
}

type scenario struct {
	clientInfo     infoMode
	cancelInterval time.Duration
	fixedCadence   bool
	requestKind    byte
	protocols      map[string]string
	requireBest    bool
	rollingLimit   int
	exits          map[byte]byte
	action         action
	fixed          byte
	strict         bool
	mixed          bool
	id             string
	work           workload
	paths          []pathSpec
	// cold offers every path at start with the fault already active; the
	// first path in paths is the incumbent passed to activate.
	cold     bool
	activate activation
	// control judges a fault-free-style window of this length from
	// activation instead of a recovery.
	control time.Duration
	// restoreAfter restores the faulted paths this long after first
	// restoration, then judges a controlDuration window (R13).
	restoreAfter time.Duration
	// churnOnly judges only route changes over a window of this length.
	churnOnly time.Duration
	// churnRestore restores only this path five seconds after activation and
	// starts the churnOnly window then.
	churnRestore byte
	// linger keeps each answered short conn open and idle this long.
	linger time.Duration
	// outage restores every path this long after activation, then judges
	// a restoration within recoveryBudget of the restore followed by a
	// controlDuration fault-free window. The outage must fail at least one
	// foreground operation, or the fault was never realized.
	outage time.Duration
	// keepIncumbent fails an outage trial whose traffic doesn't come back
	// through the incumbent: the outage was the device's own, so no server
	// gave a reason to leave it.
	keepIncumbent bool
	// restoreAltAfter restores every faulted path but the incumbent this long
	// after activation, then judges recovery from that restore (R17).
	restoreAltAfter time.Duration
	// probeDownAtStart fails every path's probes from before the group
	// starts until the trial ends (R07 start-unavailable).
	probeDownAtStart bool
	// slowIncumbent is set when activation slows the incumbent (R19).
	slowIncumbent bool
	// sessionBound applies R15's bound on path sessions in the control
	// window: at most twice the operations issued, plus four.
	sessionBound bool
	// probes is what the fault makes of every path's validation.
	probes probeExpect
	// idleConn holds an idle established conn through the group alongside
	// the workload; in an outage it must read EOF at least once.
	idleConn bool
	// deadFast blackholes the last path for the whole trial and seeds the
	// group's history with it fast but hard-demoted, as a server blocked
	// this session that worked in an earlier one; an outage never restores
	// it.
	deadFast bool
	// coldAlternate warms the first path alone and offers the rest only at
	// activation (R11).
	coldAlternate bool
	// pacing sets the interval between starts, including failed polls with fixedCadence.
	pacing time.Duration
	// silentUDP adds background UDP traffic to silentService.
	silentUDP bool
	// clientTimeout replaces the short workload's 5s deadline, as the spec's
	// abandonment profile (L06) does with 20s.
	clientTimeout      time.Duration
	retrySlow          bool
	progressTimeout    time.Duration
	throughputRecovery bool
	retryTimeout       time.Duration
	// keepaliveUDP adds a one-way keepalive session to oneWayService, sending
	// every keepalivePeriod (default 25s); the group closing it fails the
	// trial.
	keepaliveUDP    bool
	keepalivePeriod time.Duration
	// minSuccesses overrides the response floor of a control or churnOnly window.
	minSuccesses int
	// idleBeforeFault pauses the UDP workload this long between warmup
	// and activation.
	idleBeforeFault time.Duration
	// order is the order the group is given its members in.
	order memberOrder
	// jitter makes every path's probe delays noisy.
	jitter bool
	// warmup replaces warmupDuration, so members gather several probe
	// samples before the fault, as in a long session.
	warmup time.Duration
	// faultNextAfter blackholes, this long after the first restoration, the
	// path then carrying traffic, and judges the recovery from that second
	// fault, as a second server dying within the group's switch cooldown
	// after the first's release.
	faultNextAfter time.Duration
	heldOut        bool
}

// datagramLossEverywhere drops 5% of UDP replies on every path.
var datagramLossEverywhere = faultEvery(func(p *simPath) { p.udpLoss = 0.05 })

var udpReplyDropInc = faultIncumbent(func(p *simPath) { p.mode = faultUDPReplyDrop })

// probeDownInc fails every path's probes, as the probe endpoint going down,
// while the incumbent also fails by mode.
func probeDownInc(mode faultMode) activation {
	return func(_ workload, inc *simPath, others []*simPath) []*simPath {
		setEvery(inc, others, func(p *simPath) { p.probeDown = true })
		inc.set(func(p *simPath) { p.mode = mode })
		return []*simPath{inc}
	}
}

var (
	probeDownRejectInc = probeDownInc(faultReject)
	// probeDownAppBlackholeInc is R07's fault-time variant.
	probeDownAppBlackholeInc = probeDownInc(faultAppBlackhole)
)

// udpReplyDropTwo drops UDP replies on the incumbent and on the next path by
// latency, which still passes its TCP probes, leaving the rest working.
func udpReplyDropTwo(w workload, inc *simPath, others []*simPath) []*simPath {
	return setAll(faultUDPReplyDrop)(w, inc, others[:1])
}

func setAll(mode faultMode) activation {
	return func(_ workload, inc *simPath, others []*simPath) []*simPath {
		return setEvery(inc, others, func(p *simPath) { p.mode = mode })
	}
}

var (
	// netDownAll and netDownMacAll are the device losing its own network.
	netDownAll    = setAll(faultNetDown)
	netDownMacAll = setAll(faultNetDownMac)
	// rejectAll refuses every path, as servers rejecting the client together
	// do; no device's own network loss reads as a remote refusal.
	rejectAll = setAll(faultReject)
	// blackholeAll silently discards every path.
	blackholeAll = setAll(faultBlackhole)
)

// maxNoiseChurn bounds route changes in a pool where every path drops some
// conns: no path is better, so changes are churn. A selection walking the
// fleet every couple of minutes would make about five in ten minutes.
const maxNoiseChurn = 2

// minNoiseSuccesses keeps a selector that stops serving from passing on zero
// route changes; 5% drops each costing about 5.25s leave about 475 in ten
// minutes.
const minNoiseSuccesses = 400

// noiseEverywhere silently drops 5% of new conns on every path.
var noiseEverywhere = faultEvery(func(p *simPath) { p.flaky = 0.05 })

func noFault(workload, *simPath, []*simPath) []*simPath { return nil }

var scenarios = withClientInfo(append([]scenario{
	{id: "control-short", work: shortTCP, paths: pair(true), activate: noFault, control: controlDuration, heldOut: true},
	{id: "control-persistent", work: persistentTCP, paths: pair(true), activate: noFault, control: controlDuration, heldOut: true},
	{id: "R01-persistent.dial", work: persistentTCP, paths: pair(false), activate: abortReject},
	{id: "R01-persistent.deferred", work: persistentTCP, paths: pair(true), activate: abortReject, heldOut: true},
	{id: "R02-short.dial", work: shortTCP, paths: pair(false), activate: blackholeInc},
	{id: "R02-short.deferred", work: shortTCP, paths: pair(true), activate: blackholeInc},
	{id: "R02-persistent.dial", work: persistentTCP, paths: pair(false), activate: blackholeInc},
	{id: "R02-persistent.deferred", work: persistentTCP, paths: pair(true), activate: blackholeInc},
	{id: "R05-short.ps-eof", work: shortTCP, paths: pair(true), activate: rejectNewEOF, heldOut: true},
	{id: "R05-short.cp-reset", work: shortTCP, paths: pair(true), activate: rejectNewReset, heldOut: true},
	{id: "R06-short", work: shortTCP, paths: pair(true), activate: appBlackholeInc, probes: probesUp},
	{id: "R06-persistent", work: persistentTCP, paths: pair(true), activate: appBlackholeInc, probes: probesUp},
	{id: "R13-short", work: shortTCP, paths: pair(true), activate: blackholeInc, restoreAfter: stabilityWindow, heldOut: true},
	{id: "R19-short", work: shortTCP, paths: pair(true), activate: slowIncBlackholeAlt, control: controlDuration, slowIncumbent: true, heldOut: true},
	{id: "X01-persistent.freeze", work: persistentTCP, paths: pair(true), activate: freezeInc(20 << 10)},
	{id: "X02-short.flaky", work: shortTCP, paths: pair(true), activate: flakyInc(0.5)},
	{id: "P1-short.pool", work: shortTCP, paths: pool(), activate: poolFaults},
	{id: "P1-persistent.pool", work: persistentTCP, paths: pool(), activate: poolFaults},
	{id: "P2-short.cold", work: shortTCP, paths: pool(), activate: poolFaults, cold: true, heldOut: true},
	{id: "N01-short.noise", work: shortTCP, paths: pool(), activate: noiseEverywhere, churnOnly: 10 * time.Minute, heldOut: true},
	{id: "N02-short.noise-keepalive", work: shortTCP, paths: pool(), activate: noiseEverywhere, churnOnly: 10 * time.Minute, linger: 3 * time.Second, heldOut: true},
	{id: "O01-short.outage", work: shortTCP, paths: pool(), activate: blackholeAll, outage: 30 * time.Second, heldOut: true},
	{id: "R02-short.far", work: shortTCP, paths: farPair(), activate: blackholeInc},
	{id: "R06-short.far", work: shortTCP, paths: farPair(), activate: appBlackholeInc, probes: probesUp},
	{id: "R06-persistent.far", work: persistentTCP, paths: farPair(), activate: appBlackholeInc, probes: probesUp},
	{id: "P1-short.far", work: shortTCP, paths: farPool(), activate: poolFaults},
	{id: "O01-short.far", work: shortTCP, paths: farPool(), activate: blackholeAll, outage: 30 * time.Second},
	// R15's idle-expiry variant is unsupported: the group has no public UDP
	// idle-expiry setting, and closing a handle is its caller's job.
	{id: "R15-udp", work: shortUDP, paths: pair(true), activate: noFault, control: controlDuration, sessionBound: true, heldOut: true},
	{id: "R02-udp", work: shortUDP, paths: pair(true), activate: blackholeInc},
	{id: "R08-udp", work: shortUDP, paths: pair(true), activate: udpReplyDropInc, probes: probesUp},
	{id: "R08-udp.far", work: shortUDP, paths: farPair(), activate: udpReplyDropInc, probes: probesUp},
	{id: "R15-udp.session", work: sessionUDP, paths: pair(true), activate: noFault, control: controlDuration, sessionBound: true, heldOut: true},
	{id: "R02-udp.session", work: sessionUDP, paths: pair(true), activate: blackholeInc},
	{id: "R08-udp.session", work: sessionUDP, paths: pair(true), activate: udpReplyDropInc, probes: probesUp},
	{id: "R08-udp.session.far", work: sessionUDP, paths: farPair(), activate: udpReplyDropInc, probes: probesUp},
	{id: "P1-udp.session", work: sessionUDP, paths: pool(), activate: poolFaults},
	{id: "N05-short.large.jitter", strict: true, work: shortTCP, paths: incidentPool(), activate: noFault, control: 15 * time.Minute, order: orderShuffled, jitter: true, warmup: longWarmup},
	{id: "N06-short.large.jitter.noise", work: shortTCP, paths: incidentPool(), activate: noiseEverywhere, churnOnly: 10 * time.Minute, order: orderShuffled, jitter: true, warmup: longWarmup},
	{id: "N04-udp.session-noise", work: sessionUDP, paths: pool(), activate: datagramLossEverywhere, churnOnly: 10 * time.Minute, heldOut: true},
	{id: "O01-udp.session-outage", work: sessionUDP, paths: pool(), activate: blackholeAll, outage: 30 * time.Second, heldOut: true},
	{id: "R08-udp.idle", work: shortUDP, paths: pair(true), activate: udpReplyDropInc, idleBeforeFault: 6 * time.Minute, probes: probesUp},
	{id: "R11-short.cold", work: shortTCP, paths: pair(true), activate: blackholeInc, coldAlternate: true, heldOut: true},
	{id: "R11-udp.cold", work: shortUDP, paths: pair(true), activate: blackholeInc, coldAlternate: true, heldOut: true},
	{id: "P1-udp.pool", work: shortUDP, paths: pool(), activate: poolFaults},
	{id: "N03-udp.noise", work: shortUDP, paths: pool(), activate: noiseEverywhere, churnOnly: 10 * time.Minute, heldOut: true},
	{id: "O01-udp.outage", work: shortUDP, paths: pool(), activate: blackholeAll, outage: 30 * time.Second, heldOut: true},
	{id: "C4-udp.silent-dest", work: shortUDP, paths: pair(true), activate: noFault, control: 10 * time.Minute,
		pacing: 15 * time.Second, silentUDP: true, minSuccesses: 35, heldOut: true},
	{id: "C5-udp.oneway-keepalive", work: sessionUDP, paths: pair(true), activate: noFault, control: 10 * time.Minute,
		pacing: time.Minute, keepaliveUDP: true, minSuccesses: 9, heldOut: true},
	{id: "C5-udp.oneway-keepalive.10s", work: sessionUDP, paths: pair(true), activate: noFault, control: 10 * time.Minute,
		pacing: time.Minute, keepaliveUDP: true, keepalivePeriod: 10 * time.Second, minSuccesses: 9, heldOut: true},
	{id: "R02-short.patient", work: shortTCP, paths: pair(true), activate: blackholeInc, clientTimeout: patientTimeout},
	{id: "R02-short.dial.patient", work: shortTCP, paths: pair(false), activate: blackholeInc, clientTimeout: patientTimeout},
	{id: "R06-short.patient", work: shortTCP, paths: pair(true), activate: appBlackholeInc, clientTimeout: patientTimeout, probes: probesUp},
	{id: "P1-short.patient", work: shortTCP, paths: pool(), activate: poolFaults, clientTimeout: patientTimeout},
	{id: "N01-short.noise.patient", work: shortTCP, paths: pool(), activate: noiseEverywhere, churnOnly: 10 * time.Minute,
		clientTimeout: patientTimeout, minSuccesses: 200, heldOut: true},
	{id: "P3-short.correlated", work: shortTCP, paths: pool(), activate: correlatedBlackhole},
	{id: "P3-short.correlated.patient", work: shortTCP, paths: pool(), activate: correlatedBlackhole, clientTimeout: patientTimeout},
	{id: "O02-short.outage.big", work: shortTCP, paths: bigPool(), activate: blackholeAll, outage: 30 * time.Second, heldOut: true},
	{id: "O03-short.outage.long", work: shortTCP, paths: pool(), activate: blackholeAll, outage: 90 * time.Second, heldOut: true},
	{id: "O04-short.outage.big-long", work: shortTCP, paths: bigPool(), activate: blackholeAll, outage: 90 * time.Second, heldOut: true},
	{id: "O05-short.outage.brief", work: shortTCP, paths: pool(), activate: blackholeAll, outage: 10 * time.Second, heldOut: true},
	{id: "Z07-short.probedown.reject", work: shortTCP, paths: pair(false), activate: probeDownRejectInc, probes: probesDown},
	{id: "Z08-short.probedown.reject-deferred", work: shortTCP, paths: pair(true), activate: probeDownRejectInc, probes: probesDown},
	{id: "Z09-persistent.probedown.reject-deferred", work: persistentTCP, paths: pair(true), activate: probeDownRejectInc, probes: probesDown},
	{id: "Z11-short.netdown.30s", work: shortTCP, paths: pool(), activate: netDownAll, outage: 30 * time.Second, keepIncumbent: true},
	{id: "Z12-short.netdown.90s", work: shortTCP, paths: pool(), activate: netDownAll, outage: 90 * time.Second, keepIncumbent: true},
	{id: "Z13-short.netdown.3m", work: shortTCP, paths: pool(), activate: netDownAll, outage: 3 * time.Minute, keepIncumbent: true},
	{id: "Z14-short.far.netdown.3m", work: shortTCP, paths: farPool(), activate: netDownAll, outage: 3 * time.Minute, keepIncumbent: true},
	{id: "Z15-short.big.netdown.3m", work: shortTCP, paths: bigPool(), activate: netDownAll, outage: 3 * time.Minute, keepIncumbent: true},
	{id: "Z16-udp.session.netdown.3m", work: sessionUDP, paths: pool(), activate: netDownAll, outage: 3 * time.Minute, keepIncumbent: true},
	{id: "Z17-persistent.netdown.3m", work: persistentTCP, paths: pool(), activate: netDownAll, outage: 3 * time.Minute, keepIncumbent: true},
	{id: "Z21-short.macdown.30s", work: shortTCP, paths: pool(), activate: netDownMacAll, outage: 30 * time.Second, keepIncumbent: true, idleConn: true},
	{id: "Z22-short.macdown.3m", work: shortTCP, paths: pool(), activate: netDownMacAll, outage: 3 * time.Minute, keepIncumbent: true, idleConn: true},
	{id: "Z23-short.far.macdown.3m", work: shortTCP, paths: farPool(), activate: netDownMacAll, outage: 3 * time.Minute, keepIncumbent: true, idleConn: true},
	{id: "Z24-udp.session.macdown.3m", work: sessionUDP, paths: pool(), activate: netDownMacAll, outage: 3 * time.Minute, keepIncumbent: true, idleConn: true},
	{id: "Z25-persistent.macdown.3m", work: persistentTCP, paths: pool(), activate: netDownMacAll, outage: 3 * time.Minute, keepIncumbent: true, idleConn: true},
	{id: "Z18-udp.netdown.3m", work: shortUDP, paths: pool(), activate: netDownAll, outage: 3 * time.Minute, keepIncumbent: true},
	{id: "Z27-udp.macdown.3m", work: shortUDP, paths: pool(), activate: netDownMacAll, outage: 3 * time.Minute, keepIncumbent: true, idleConn: true},
	{id: "Z26-short.dial.macdown.3m", work: shortTCP, paths: pair(false), activate: netDownMacAll, outage: 3 * time.Minute, keepIncumbent: true, idleConn: true},
	{id: "R07-short", work: shortTCP, paths: pair(true), activate: probeDownAppBlackholeInc, probes: probesDown},
	{id: "R07-short.dial", work: shortTCP, paths: pair(false), activate: probeDownAppBlackholeInc, probes: probesDown},
	{id: "R07-persistent", work: persistentTCP, paths: pair(true), activate: probeDownAppBlackholeInc, probes: probesDown},
	{id: "R07-udp", work: shortUDP, paths: pair(true), activate: probeDownAppBlackholeInc, probes: probesDown},
	{id: "R07-udp.session", work: sessionUDP, paths: pair(true), activate: probeDownAppBlackholeInc, probes: probesDown},
	{id: "R07-short.start", work: shortTCP, paths: pair(true), activate: appBlackholeInc, probeDownAtStart: true, probes: probesDown},
	{id: "Q04-short.dial.blackhole.cold-probedown", work: shortTCP, paths: pair(false), activate: blackholeInc, cold: true, probeDownAtStart: true, probes: probesDown},
	{id: "R17-short", work: shortTCP, paths: pair(true), activate: blackholeAll, restoreAltAfter: 20 * time.Second},
	{id: "R17-udp", work: shortUDP, paths: pair(true), activate: blackholeAll, restoreAltAfter: 20 * time.Second},
	{id: "R17-udp.session", work: sessionUDP, paths: pair(true), activate: blackholeAll, restoreAltAfter: 20 * time.Second},
	{id: "P4-udp.bad-alternate", work: shortUDP, paths: pool()[:3], activate: udpReplyDropTwo, probes: probesUp},
	{id: "P4-udp.session.bad-alternate", work: sessionUDP, paths: pool()[:3], activate: udpReplyDropTwo, probes: probesUp},
	// A known limit, not a target: on a cold UDP-only start no destination
	// has answered through any member, and a destination that never answers
	// looks the same as a dead relay (see noteUnanswered).
	{id: "Z28-udp.cold.bad-alternate", work: shortUDP, paths: pool()[:3], activate: udpReplyDropTwo, cold: true, probes: probesUp},
	{id: "Z01-short.reject.30s", work: shortTCP, paths: pool(), activate: rejectAll, outage: 30 * time.Second},
	{id: "Z02-short.reject.90s", work: shortTCP, paths: pool(), activate: rejectAll, outage: 90 * time.Second},
	{id: "Z03-short.reject.3m", work: shortTCP, paths: pool(), activate: rejectAll, outage: 3 * time.Minute},
	{id: "Z04-short.far.reject.3m", work: shortTCP, paths: farPool(), activate: rejectAll, outage: 3 * time.Minute},
	{id: "Z05-short.big.reject.3m", work: shortTCP, paths: bigPool(), activate: rejectAll, outage: 3 * time.Minute},
	{id: "Z06-udp.session.reject.3m", work: sessionUDP, paths: pool(), activate: rejectAll, outage: 3 * time.Minute},
	{id: "O06-short.outage.dead-fast", work: shortTCP, paths: deadFastPool(), activate: blackholeAll,
		deadFast: true, outage: 30 * time.Second, heldOut: true},
	{id: "C3-short.keepalive", work: shortTCP, paths: pair(true), activate: noFault, control: controlDuration, linger: 3 * time.Second, heldOut: true},
	{id: "P2-persistent.cold", work: persistentTCP, paths: pool(), activate: poolFaults, cold: true, heldOut: true},
	{id: "S01-short.second", work: shortTCP, paths: pool(), activate: blackholeInc, faultNextAfter: time.Minute},
	{id: "S01-udp.second", work: shortUDP, paths: pool(), activate: blackholeInc, faultNextAfter: time.Minute},
	{id: "S01-udp.session.second", work: sessionUDP, paths: pool(), activate: blackholeInc, faultNextAfter: time.Minute},
	// L scenarios judge where a release lands in a fleet larger than the
	// group probes at once, given its members out of rank order: a trial
	// whose traffic doesn't land and settle on the fastest path left working
	// fails.
	{id: "L01-udp.shuffled", work: shortUDP, paths: incidentPool(), activate: udpReplyDropInc, probes: probesUp, order: orderShuffled},
	{id: "L01-udp.reversed", work: shortUDP, paths: incidentPool(), activate: udpReplyDropInc, probes: probesUp, order: orderReversed},
	{id: "L01-udp.session.shuffled", work: sessionUDP, paths: incidentPool(), activate: udpReplyDropInc, probes: probesUp, order: orderShuffled, heldOut: true},
	{id: "L02-short.shuffled", work: shortTCP, paths: incidentPool(), activate: appBlackholeInc, probes: probesUp, order: orderShuffled},
	{id: "L02-short.reversed", work: shortTCP, paths: incidentPool(), activate: appBlackholeInc, probes: probesUp, order: orderReversed, heldOut: true},
	{id: "L03-short.blackhole.shuffled", work: shortTCP, paths: incidentPool(), activate: blackholeInc, order: orderShuffled},
	{id: "L03-persistent.blackhole.shuffled", work: persistentTCP, paths: incidentPool(), activate: blackholeInc, order: orderShuffled, heldOut: true},
	{id: "L04-udp.dead-best.shuffled", work: shortUDP, paths: incidentPool(), activate: deadBest(udpReplyDropInc), order: orderShuffled},
	{id: "L04-short.dead-best.shuffled", work: shortTCP, paths: incidentPool(), activate: deadBest(appBlackholeInc), order: orderShuffled, heldOut: true},
	{id: "L05-udp.jitter.shuffled", work: shortUDP, paths: incidentPool(), activate: udpReplyDropInc, probes: probesUp, order: orderShuffled, jitter: true, warmup: longWarmup},
	{id: "L05-short.jitter.shuffled", work: shortTCP, paths: incidentPool(), activate: appBlackholeInc, probes: probesUp, order: orderShuffled, jitter: true, warmup: longWarmup},
	{id: "L05-short.blackhole.jitter.shuffled", work: shortTCP, paths: incidentPool(), activate: blackholeInc, order: orderShuffled, jitter: true, warmup: longWarmup, heldOut: true},
	{id: "L05-udp.session.jitter.reversed", work: sessionUDP, paths: incidentPool(), activate: udpReplyDropInc, probes: probesUp, order: orderReversed, jitter: true, warmup: longWarmup, heldOut: true},
}, additionalScenarios()...))

type result struct {
	recoveryTrial           bool
	landedBest, settledBest bool
	row                     report
	metrics                 routeMetrics
	sustained               bool
	seed                    uint64
	verdict                 string // pass | acceptance_failure | harness_failure
	reason                  string
	recovery                time.Duration // -1 when never restored
	stabilityFails          int
	failsAfter              int // failed foreground attempts from activation to trial end
	routeChanges            int
	// staleTries counts foreground setups reaching a still-faulted path after
	// first restoration: success-only route counts can't show them.
	staleTries int
	// walk counts foreground setups reaching a path other than the incumbent
	// during an outage.
	walk int
	// measured is set when the trial reached the point its recovery is
	// measured from.
	measured bool
	// landed is the path of the first restoration and settled the one of
	// the trial's last success; best is the fastest path left working.
	// Each is 0 when there was none.
	landed, settled, best byte
	// regret is how much slower settled is than best, one way; a settled
	// path that is faulted, and so not best, counts as none.
	regret time.Duration
	// release is the reason the group gave for its first switch after
	// activation.
	release string
}

type trial struct {
	info       *infoProfile
	lastCancel atomic.Int64
	history    []pathState
	peer       *trial
	tcp, udp   deliveries
	keepalive  keepaliveStats
	sc         scenario
	j          *journal
	paths      []*simPath
	incumbent  *simPath
	tFault     time.Time
	faulted    map[byte]bool
	trialEnd   time.Time
	// restoredAt records when the fixture restored each path.
	restoredAt map[byte]time.Time
	// measured is set once the trial reached the point its recovery is
	// measured from.
	measured bool
	// fixtureErrs records independent fixture checks that failed.
	fixtureMu   sync.Mutex
	fixtureErrs []string
	fixtureWG   sync.WaitGroup
	idle        idleOutcome
	// silentSent and silentFailed count background datagrams to
	// silentService that went out, and setups or sends that failed.
	silentSent, silentFailed atomic.Int32
	// prevFaulted is the faulted set before tFault last moved.
	prevFaulted map[byte]bool
	switches    *switchTap
}

// switchTap passes the group's log through, recording its selection
// switches.
type switchTap struct {
	w        io.Writer
	mu       sync.Mutex
	switches []switchEvent
}

type switchEvent struct {
	udp    bool
	at     time.Time
	reason string
}

func (t *switchTap) Write(b []byte) (int, error) {
	if prefix, rest, ok := bytes.Cut(b, []byte(" switch: ")); ok {
		if _, reason, ok := bytes.Cut(rest, []byte(" (")); ok {
			end := bytes.LastIndexByte(reason, ')')
			if end < 0 {
				return t.w.Write(b)
			}
			reason = bytes.TrimSpace(reason[:end])
			t.mu.Lock()
			t.switches = append(t.switches, switchEvent{bytes.HasSuffix(prefix, []byte("udp")), time.Now(), string(reason)})
			t.mu.Unlock()
		}
	}
	return t.w.Write(b)
}

func (t *switchTap) firstAfter(from time.Time, w workload) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, e := range t.switches {
		if !e.at.Before(from) && e.udp == w.udp() {
			return e.reason
		}
	}
	return ""
}

// silentReached counts background datagrams that reached silentService.
func (tr *trial) silentReached() int32 {
	var n int32
	for _, p := range tr.paths {
		n += p.silentDelivered.Load()
	}
	return n
}

// sessionsOverBound explains how path sessions set up in [from, to]
// exceed twice the UDP operations issued then plus four, or returns "".
func (tr *trial) sessionsOverBound(from, to time.Time) string {
	var ops int
	tr.j.mu.Lock()
	for _, at := range tr.j.issued {
		if !at.Before(from) && !at.After(to) {
			ops++
		}
	}
	tr.j.mu.Unlock()
	sessions := tr.triesIn(from, to, func(*simPath) bool { return true })
	if sessions > 2*ops+4 {
		return fmt.Sprintf("%d path sessions for %d operations", sessions, ops)
	}
	return ""
}

// idleEOFMissing explains how the idle conn failed to show the outage as
// an established read ending in EOF within [from, to], or returns "".
func (tr *trial) idleEOFMissing(from, to time.Time) string {
	tr.idle.mu.Lock()
	defer tr.idle.mu.Unlock()
	switch {
	case tr.idle.answered.IsZero() || !tr.idle.answered.Before(from):
		return "the idle conn wasn't established before activation"
	case tr.idle.ended.IsZero() || tr.idle.ended.Before(from) || tr.idle.ended.After(to):
		return fmt.Sprintf("the idle conn's read didn't end during the outage (ended %v)", tr.idle.ended)
	case !errors.Is(tr.idle.err, io.EOF):
		return fmt.Sprintf("the idle conn's read ended with %v, not EOF", tr.idle.err)
	}
	return ""
}

// staleTries counts foreground setups from first restoration to trial end
// on paths faulted then, each until the fixture restores it.
func (tr *trial) staleTries(restored time.Time) int {
	var n int
	for _, p := range tr.paths {
		if !tr.faulted[p.id] {
			continue
		}
		to := tr.trialEnd
		if at, ok := tr.restoredAt[p.id]; ok && at.After(restored) && at.Before(to) {
			// A setup at the restore tick reached a healthy path.
			to = at.Add(-time.Nanosecond)
		}
		n += tr.triesIn(restored, to, func(q *simPath) bool { return q == p })
	}
	return n
}

// triesIn counts foreground setups in [from, to] on paths matching keep.
func (tr *trial) triesIn(from, to time.Time, keep func(p *simPath) bool) int {
	var n int
	for _, p := range tr.paths {
		if !keep(p) {
			continue
		}
		p.mu.Lock()
		tries := p.tcpTries
		if tr.sc.work.udp() {
			tries = p.udpTries
		}
		for _, at := range tries {
			if !at.Before(from) && !at.After(to) {
				n++
			}
		}
		p.mu.Unlock()
	}
	return n
}

func runTrial(t *testing.T, sc scenario, seed uint64, logw io.Writer) result {
	var res result
	synctest.Test(t, func(t *testing.T) {
		res = runTrialBubble(t, sc, seed, logw)
	})
	return res
}

func (tr *trial) runCanceledRequests(g A.Outbound, stop <-chan struct{}) {
	var pending sync.WaitGroup
	defer pending.Wait()
	for id := uint64(1); wait0(tr.sc.cancelInterval, stop); id++ {
		ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
		conn, err := g.DialContext(ctx, "tcp", idleAddr)
		cancel()
		if err != nil {
			continue
		}
		pending.Go(func() {
			defer conn.Close()
			if _, err := conn.Write(request('S', id)); err != nil {
				return
			}
			deadline := time.Now().Add(50 * time.Millisecond)
			timer := closeAt(conn, deadline)
			defer timer.Stop()
			if n, err := conn.Read(make([]byte, chunkSize)); n == 0 && err != nil && !time.Now().Before(deadline) {
				tr.lastCancel.Store(time.Now().UnixNano())
			}
		})
	}
}

func runTrialBubble(t *testing.T, sc scenario, seed uint64, logw io.Writer) result {
	rng := rand.New(rand.NewPCG(seed, 0))
	tr := &trial{sc: sc, j: &journal{paths: len(sc.paths)}, faulted: map[byte]bool{}, restoredAt: map[byte]time.Time{}}
	mgr := &simManager{outbounds: map[string]A.Outbound{}}
	var labels []string
	var delayNextPost atomic.Bool
	for i, spec := range sc.paths {
		p := newProtocolPath(byte(i+1), spec, seed, cmp.Or(sc.protocols[spec.label], "shadowsocks"))
		if sc.requestKind == 'H' {
			p.delayNextPost = &delayNextPost
		}
		p.probeJitter = sc.jitter
		p.tcp, p.udp = &tr.tcp, &tr.udp
		tr.paths = append(tr.paths, p)
		mgr.outbounds[spec.label] = p
		labels = append(labels, spec.label)
	}
	switch sc.order {
	case orderShuffled:
		order := rand.New(rand.NewPCG(seed, 1))
		order.Shuffle(len(labels)-1, func(i, j int) { labels[i+1], labels[j+1] = labels[j+1], labels[i+1] })
	case orderReversed:
		slices.Reverse(labels[1:])
	}
	byLatency := func(exclude *simPath) []*simPath {
		var out []*simPath
		for _, p := range tr.paths {
			if p != exclude {
				out = append(out, p)
			}
		}
		slices.SortStableFunc(out, func(a, b *simPath) int { return cmp.Compare(a.latency, b.latency) })
		return out
	}
	activate := func(inc *simPath) {
		tr.tFault, tr.incumbent, tr.measured = time.Now(), inc, true
		if sc.requestKind == 'H' {
			delayNextPost.Store(true)
		}
		target := inc
		if sc.fixed != 0 {
			target = tr.paths[sc.fixed-1]
			if target != inc {
				sc.control = controlDuration
				sc.strict = true
				tr.sc = sc
			}
		}
		for _, p := range sc.activate(sc.work, target, byLatency(target)) {
			tr.faulted[p.id] = true
		}
		fmt.Fprintf(logw, "=== %s activation: incumbent=%s faulted=%v\n", time.Now().Format("15:04:05.000"), inc.Tag(), tr.faulted)
		tr.capturePaths(tr.tFault)
		if tr.peer != nil {
			peer := tr.peer
			peer.tFault, peer.faulted, peer.incumbent, peer.measured = tr.tFault, tr.faulted, inc, true
			peer.capturePaths(tr.tFault)
			peer.checkFixture("activation")
		}
		tr.checkFixture("activation")
	}

	// Production's slog-backed factory: sing-box's default logger panics on
	// the named string types the group logs.
	tr.switches = &switchTap{w: logw}
	factory := lLog.NewFactory(slog.NewTextHandler(tr.switches, &slog.HandlerOptions{Level: slog.LevelDebug}))
	defer factory.Close()
	ctx := service.ContextWith[A.OutboundManager](context.Background(), A.OutboundManager(mgr))
	if sc.clientInfo != 0 {
		tr.info = installClientInfo(t, ctx, mgr, tr.paths, sc.clientInfo)
	}
	if sc.action == suspend {
		ctx = pause.WithDefaultManager(ctx)
	}
	if sc.deadFast {
		dead := tr.paths[len(tr.paths)-1]
		dead.permanent = true
		dead.set(func(p *simPath) { p.mode = faultBlackhole })
		storage := adapter.NewAutoSelectHistoryStorage()
		storage.Store(dead.Tag(), &adapter.TagHistory{LastSuccessDelayMs: 80, ConsecutiveFailures: 3, HardDemoted: true, UpdatedAt: time.Now()})
		ctx = service.ContextWith[adapter.AutoSelectHistoryStorage](ctx, storage)
	}
	if sc.probeDownAtStart {
		for _, p := range tr.paths {
			p.set(func(p *simPath) { p.probeDown = true })
		}
	}
	initial := labels[:1]
	if sc.cold {
		initial = labels
		activate(tr.paths[0])
	}
	opts := loption.MutableAutoSelectOutboundOptions{Outbounds: initial, URL: simProbeURL}
	if sc.throughputRecovery {
		// Older checkouts can run the same scenarios by ignoring the unknown JSON option.
		if err := json.Unmarshal([]byte(`{"throughput_recovery":true}`), &opts); err != nil {
			t.Fatal(err)
		}
	}
	out, err := group.NewMutableAutoSelect(ctx, nil, factory.NewLogger("auto"), "auto", opts)
	if err != nil {
		t.Fatal(err)
	}
	g := out.(interface {
		A.Outbound
		mutableGroup
		Start() error
		PostStart() error
		Close() error
	})
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	g.PostStart()
	if !sc.cold {
		tr.checkFixture("start")
	}

	if sc.cold {
		// Phase the first request against the cold activation, as warm trials
		// phase activation against their requests.
		time.Sleep(time.Duration(rng.Int64N(int64(time.Second))))
	}
	stop := make(chan struct{})
	var paused atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		switch sc.work {
		case shortTCP:
			runShort(g, tr.j, stop, sc, cmp.Or(sc.clientTimeout, shortTimeout))
		case persistentTCP:
			runPersistent(g, tr.j, stop, sc.retrySlow, cmp.Or(sc.progressTimeout, progressWait))
		case sessionUDP:
			runUDPSession(g, tr.j, stop, tr.pacing(), &paused)
		default:
			runUDP(g, tr.j, stop, tr.pacing(), &paused)
		}
	})
	if sc.mixed {
		tr.peer = &trial{
			sc: scenario{id: sc.id, work: shortUDP}, paths: tr.paths,
			j: &journal{paths: len(tr.paths)}, switches: tr.switches,
		}
		for _, p := range tr.paths {
			p.udp = &tr.peer.udp
		}
		wg.Go(func() { runUDP(g, tr.peer.j, stop, shortPacing, &paused) })
	}
	if sc.cancelInterval > 0 {
		wg.Go(func() { tr.runCanceledRequests(g, stop) })
	}
	if sc.idleConn {
		wg.Go(func() { runIdleConn(g, stop, &tr.idle) })
	}
	if sc.silentUDP {
		wg.Go(func() { runSilentUDP(g, stop, &tr.silentSent, &tr.silentFailed) })
	}
	if sc.keepaliveUDP {
		wg.Go(func() { runKeepaliveUDP(g, stop, &tr.keepalive, cmp.Or(sc.keepalivePeriod, 25*time.Second)) })
	}
	defer func() {
		close(stop)
		wg.Wait()
		g.Close()
		synctest.Wait()
	}()
	defer func() {
		if tr.trialEnd.IsZero() {
			tr.writeEvents(logw)
		}
	}()

	if !sc.cold {
		if !tr.awaitReadiness() {
			return tr.finish(result{verdict: "acceptance_failure", reason: "readiness", recovery: -1}, logw)
		}
		if !sc.coldAlternate {
			if _, err := g.Add(labels[1:]...); err != nil {
				t.Fatal(err)
			}
		}
		warmEnd := time.Now().Add(cmp.Or(sc.warmup, warmupDuration))
		sleepUntil(warmEnd)
		inc, reason := tr.judgeWarmup(warmEnd.Add(-warmupJudged), warmEnd)
		if inc == nil {
			return tr.finish(result{verdict: "acceptance_failure", reason: "warmup: " + reason, recovery: -1}, logw)
		}
		if tr.peer != nil {
			udpInc, why := tr.peer.judgeWarmup(warmEnd.Add(-warmupJudged), warmEnd)
			if udpInc != inc {
				return tr.finish(result{verdict: "acceptance_failure", reason: "UDP warmup requires same incumbent: " + why, recovery: -1}, logw)
			}
		}
		phase := time.Second
		if sc.work == persistentTCP {
			phase = chunkInterval
		}
		if sc.idleBeforeFault > 0 {
			paused.Store(true)
			time.Sleep(sc.idleBeforeFault)
		}
		time.Sleep(time.Duration(rng.Int64N(int64(phase))))
		activate(inc)
		paused.Store(false)
		if sc.coldAlternate {
			if _, err := g.Add(labels[1:]...); err != nil {
				t.Fatal(err)
			}
		}
	}

	tr.exercise(t, ctx, g)
	restore := func(keep func(p *simPath) bool) {
		now := time.Now()
		for _, p := range tr.paths {
			if tr.faulted[p.id] && !p.permanent && keep(p) {
				p.set(func(p *simPath) { p.faults = faults{} })
				tr.restoredAt[p.id] = now
			}
		}
		fmt.Fprintf(logw, "=== %s restored faulted paths\n", now.Format("15:04:05.000"))
	}
	restoreFaulted := func() { restore(func(*simPath) bool { return true }) }

	if sc.restoreAltAfter > 0 {
		sleepUntil(tr.tFault.Add(sc.restoreAltAfter))
		tr.requireOutage(tr.tFault, time.Now())
		restore(func(p *simPath) bool { return p != tr.incumbent })
		tr.measureFromNow(map[byte]bool{tr.incumbent.id: true}, "alternate restored")
	}

	if sc.faultNextAfter > 0 {
		restored := tr.awaitRestoration(tr.tFault.Add(recoveryBudget))
		if restored.IsZero() {
			return tr.finish(tr.observeRecovery(), logw)
		}
		sleepUntil(restored.Add(sc.faultNextAfter))
		tr.trialEnd = restored.Add(sc.faultNextAfter)
		if first := tr.judgeRecovery(); first.verdict != "pass" || first.routeChanges != 1 {
			if first.verdict == "pass" {
				first.verdict, first.reason = "acceptance_failure", fmt.Sprintf("%d changes before second fault", first.routeChanges)
			}
			return tr.finish(first, logw)
		}
		tr.trialEnd = time.Time{}
		var next *simPath
		var last time.Time
		for _, e := range tr.j.snapshot() {
			if e.ok && !tr.faulted[e.egress] && e.end.After(last) {
				next, last = tr.paths[e.egress-1], e.end
			}
		}
		if next == nil {
			return tr.finish(result{verdict: "harness_failure", reason: "no path carried traffic before the second fault", recovery: -1}, logw)
		}
		next.set(func(p *simPath) { p.mode = faultBlackhole })
		tr.incumbent = next
		faulted := maps.Clone(tr.faulted)
		faulted[next.id] = true
		tr.measureFromNow(faulted, "second fault")
		fmt.Fprintf(logw, "=== %s second fault: %s\n", tr.tFault.Format("15:04:05.000"), next.Tag())
	}

	var res result
	switch {
	case sc.outage > 0:
		activated := tr.tFault
		sleepUntil(activated.Add(sc.outage / 2))
		tr.checkFixture("mid-outage")
		sleepUntil(activated.Add(sc.outage))
		tr.requireOutage(activated, time.Now())
		restoreFaulted()
		tr.measureFromNow(map[byte]bool{}, "restore")
		walk := tr.triesIn(activated, tr.tFault, func(p *simPath) bool { return p != tr.incumbent })
		restored := tr.awaitRestoration(tr.tFault.Add(recoveryBudget))
		if restored.IsZero() {
			res = tr.observeRecovery()
		} else {
			tr.trialEnd = restored.Add(controlDuration)
			tr.observeEnd()
			res = tr.judgeControl(restored, tr.trialEnd)
			res.recovery = restored.Sub(tr.tFault)
			if off := tr.offIncumbent(tr.j.snapshot(), tr.tFault, tr.trialEnd); res.verdict == "pass" && sc.keepIncumbent && off > 0 {
				res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("left the incumbent: %d responses through another path", off)
			}
		}
		res.walk = walk
		if reason := tr.idleEOFMissing(activated, tr.tFault); sc.idleConn && reason != "" {
			res.verdict, res.reason = "harness_failure", reason
		}
	case sc.churnOnly > 0:
		if sc.churnRestore != 0 {
			sleepUntil(tr.tFault.Add(5 * time.Second))
			tr.requireOutage(tr.tFault, time.Now())
			restore(func(p *simPath) bool { return p.id == sc.churnRestore })
			still := maps.Clone(tr.faulted)
			delete(still, sc.churnRestore)
			tr.measureFromNow(still, "one path restored")
		}
		tr.trialEnd = tr.tFault.Add(sc.churnOnly)
		tr.observeEnd()
		res = tr.judgeChurn(tr.tFault, tr.trialEnd)
	case sc.control > 0:
		tr.trialEnd = tr.tFault.Add(sc.control)
		tr.observeEnd()
		if delayNextPost.Load() {
			tr.fixtureFailed("no delayed POST")
		}
		res = tr.judgeControl(tr.tFault, tr.trialEnd)
	case sc.restoreAfter > 0:
		restored := tr.awaitRestoration(tr.tFault.Add(recoveryBudget))
		if restored.IsZero() {
			res = tr.observeRecovery()
			break
		}
		time.Sleep(time.Until(restored.Add(sc.restoreAfter)))
		restoreFaulted()
		// The recovery is still judged against the faulted set; only the
		// check expects every path back.
		faulted := tr.faulted
		tr.faulted = map[byte]bool{}
		tr.checkFixture("restore")
		tr.capturePaths(time.Now())
		tr.faulted = faulted
		from := time.Now()
		tr.trialEnd = from.Add(controlDuration)
		tr.observeEnd()
		res = tr.judgeRecovery()
		if res.verdict == "pass" {
			post := tr.judgeControl(from, tr.trialEnd)
			if post.verdict != "pass" {
				res.verdict, res.reason = post.verdict, "after restore: "+post.reason
			}
		}
	default:
		res = tr.observeRecovery()
	}
	if peer := tr.peer; peer != nil {
		peer.trialEnd = tr.trialEnd
		peer.j.drain(peer.trialEnd, udpTimeout)
		udp := peer.finish(peer.judgeRecovery(), logw)
		if udp.verdict == "harness_failure" || udp.verdict != "pass" && res.verdict == "pass" {
			res.verdict, res.reason = udp.verdict, "UDP: "+udp.reason
		}
		res = tr.finish(res, logw)
		res.row.Peer = &udp.row
		return res
	}
	return tr.finish(res, logw)
}

// measureFromNow restarts measurement at the current time, with faulted as the
// paths a recovery must avoid, and starts the fixture checks for that state.
func (tr *trial) measureFromNow(faulted map[byte]bool, label string) {
	tr.tFault, tr.prevFaulted, tr.faulted = time.Now(), tr.faulted, faulted
	tr.history = nil
	tr.capturePaths(tr.tFault)
	tr.checkFixture(label)
}

// observeRecovery ends the trial after the recovery budget and a stability
// window, and judges the recovery.
func (tr *trial) observeRecovery() result {
	tr.trialEnd = tr.tFault.Add(recoveryBudget + stabilityWindow)
	tr.observeEnd()
	return tr.judgeRecovery()
}

// finish waits for the fixture checks and turns res into a harness failure
// if one failed: a fixture failure leaves no recovery measured.
func (tr *trial) finish(res result, logw io.Writer) result {
	tr.fixtureWG.Wait()
	if tr.info != nil {
		if reason := tr.info.check(tr); reason != "" && res.verdict != "harness_failure" {
			res.verdict, res.reason = "acceptance_failure", reason
		}
	}
	if tr.sc.cancelInterval > 0 && tr.measured && tr.lastCancel.Load() <= tr.tFault.UnixNano() {
		tr.fixtureFailed("no background request canceled after activation")
	}
	if err := integrityError(tr.j.snapshot()); err != "" && res.verdict != "harness_failure" {
		res.verdict, res.reason = "acceptance_failure", err
	}
	for _, d := range []*deliveries{&tr.tcp, &tr.udp} {
		if err := d.failure(); err != "" && res.verdict != "harness_failure" {
			res.verdict, res.reason = "acceptance_failure", err
		}
	}
	res.measured = tr.measured
	res.recoveryTrial = tr.sc.control == 0 && tr.sc.churnOnly == 0
	if tr.measured && !tr.trialEnd.IsZero() {
		tr.judgeLanding(&res)
		res.metrics = tr.metrics(tr.j.snapshot())
		if res.verdict == "pass" {
			switch {
			case tr.sc.faultNextAfter > 0 && res.metrics.ExitChanges != 1:
				res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d changes after second fault", res.metrics.ExitChanges)
			case tr.sc.strict && res.metrics.ExitChanges > 0:
				res.verdict, res.reason = "acceptance_failure", "healthy exit changed"
			case tr.sc.churnOnly > 0 && res.metrics.Peak > tr.sc.rollingLimit:
				res.verdict, res.reason = "acceptance_failure", "rolling churn limit exceeded"
			case tr.sc.action == reverseLatency && !res.settledBest:
				res.verdict, res.reason = "acceptance_failure", "did not follow sustained reversal"
			}
		}
	}
	if len(tr.fixtureErrs) > 0 {
		res.verdict, res.reason = "harness_failure", "fixture check failed: "+strings.Join(tr.fixtureErrs, "; ")
	}
	if res.verdict == "harness_failure" {
		res.measured = false
	}
	if !tr.trialEnd.IsZero() {
		tr.writeEvents(logw)
	}
	res.row = tr.describe(res)
	return res
}

// sleepUntil returns once every operation ending by t is journaled; a
// deadline overrun is journaled 1ms after its deadline.
func sleepUntil(t time.Time) {
	time.Sleep(time.Until(t) + time.Millisecond)
	synctest.Wait()
}

// awaitReadiness waits up to readinessBudget for five consecutive successful
// short operations, or five seconds of uninterrupted useful transfer.
func (tr *trial) awaitReadiness() bool {
	deadline := time.Now().Add(max(readinessBudget, 5*tr.pacing()+10*time.Second))
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		events := tr.j.snapshot()
		run, var0 := 0, time.Time{}
		for _, e := range events {
			if !e.ok {
				run, var0 = 0, time.Time{}
				continue
			}
			run++
			if var0.IsZero() {
				var0 = e.end
			}
			if (tr.sc.work != persistentTCP && run >= 5) || (tr.sc.work == persistentTCP && e.end.Sub(var0) >= usefulWindow) {
				return true
			}
		}
	}
	return false
}

// judgeWarmup requires, over [from, to], no failures, one egress, at least
// 29 responses and, for persistent traffic, the useful floor. It returns that
// egress's path as the incumbent.
func (tr *trial) judgeWarmup(from, to time.Time) (*simPath, string) {
	var egress byte
	var n int
	events := tr.j.snapshot()
	for _, e := range events {
		if e.end.Before(from) || e.end.After(to) {
			continue
		}
		n++
		if !e.ok {
			return nil, "failed operation: " + e.err
		}
		if egress != 0 && e.egress != egress {
			return nil, "egress changed"
		}
		egress = e.egress
	}
	if egress == 0 || n < max(1, int(29*shortPacing/tr.pacing())) {
		return nil, fmt.Sprintf("%d responses", n)
	}
	if tr.sc.work == persistentTCP {
		if short := usefulShortfall(events, from, to); short != "" {
			return nil, short
		}
	}
	return tr.paths[egress-1], ""
}

// awaitRestoration polls until the first restoration or limit.
func (tr *trial) awaitRestoration(limit time.Time) time.Time {
	for time.Now().Before(limit.Add(time.Second)) {
		if at := tr.firstRestoration(); !at.IsZero() && !at.After(limit) {
			return at
		}
		time.Sleep(100 * time.Millisecond)
	}
	return time.Time{}
}

// firstRestoration is the end of the first verified, affected operation
// through a path that isn't faulted: one started from tFault on, or one in
// flight then (spec §5) that was on a path the restore at tFault brought back,
// or that set up again on its egress path from tFault on, as a fast failover
// does. One already running on a path healthy throughout wasn't affected.
func (tr *trial) firstRestoration() time.Time {
	e, _ := tr.firstRestorationEvent()
	return e.end
}

func (tr *trial) firstRestorationEvent() (opEvent, bool) {
	for _, e := range tr.j.snapshot() {
		if !e.ok || tr.faulted[e.egress] || !e.end.After(tr.tFault) {
			continue
		}
		egress := tr.paths[e.egress-1]
		if !e.start.Before(tr.tFault) || tr.prevFaulted[e.egress] ||
			tr.triesIn(tr.tFault, e.end, func(p *simPath) bool { return p == egress }) > 0 {
			return e, true
		}
	}
	return opEvent{}, false
}

// judgeLanding records where traffic landed and settled after activation
// against the fastest path left working, failing a passing landing trial
// whose traffic landed or settled elsewhere.
func (tr *trial) judgeLanding(res *result) {
	if len(tr.history) == 0 {
		tr.capturePaths(tr.tFault)
	}
	final := tr.history[len(tr.history)-1]
	res.best = final.best
	if res.best == 0 {
		return
	}
	res.release = tr.switches.firstAfter(tr.tFault, tr.sc.work)
	landing, ok := tr.firstRestorationEvent()
	if ok && !landing.end.After(tr.trialEnd) {
		res.landed = landing.egress
		res.sustained = true
	}
	states := tr.history
	for _, e := range tr.j.snapshot() {
		if e.ok && e.end.After(tr.tFault) && !e.end.After(tr.trialEnd) {
			for len(states) > 1 && !states[1].at.After(e.end) {
				states = states[1:]
			}
			state := states[0]
			res.settled = e.egress
			if e.end.Equal(landing.end) {
				res.landedBest = state.up[e.egress] && state.delays[e.egress] == state.delays[state.best]
			}
			if !e.end.Before(landing.end) && (!state.up[e.egress] || state.delays[e.egress] != state.delays[state.best]) {
				res.sustained = false
			}
		}
	}
	if res.settled != 0 {
		res.settledBest = final.up[res.settled] && final.delays[res.settled] == final.delays[final.best]
		res.regret = max(0, final.delays[res.settled]-final.delays[res.best])
	}
	if (strings.HasPrefix(tr.sc.id, "L") || tr.sc.requireBest) && res.verdict == "pass" && (res.routeChanges != 1 || !res.sustained || res.landed == 0) {
		tag := func(id byte) string { return cmp.Or(tr.tag(id), "nothing") }
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("landed on %s, settled on %s, best %s, %d changes", tag(res.landed), tag(res.settled), tag(res.best), res.routeChanges)
	}
}

func (tr *trial) judgeRecovery() result {
	res := result{recovery: -1}
	events := tr.j.snapshot()
	if err := integrityError(events); err != "" {
		return result{verdict: "acceptance_failure", reason: err, recovery: -1}
	}
	for _, e := range events {
		if tr.failedDuring(e, tr.tFault, tr.trialEnd) {
			res.failsAfter++
		}
	}
	res.routeChanges = tr.routeChanges(events, tr.tFault, tr.trialEnd)
	restored := tr.firstRestoration()
	if !restored.IsZero() {
		res.staleTries = tr.staleTries(restored)
	}
	if restored.IsZero() || restored.After(tr.tFault.Add(recoveryBudget)) {
		res.verdict, res.reason = "acceptance_failure", "no restoration within budget"
		if !restored.IsZero() {
			res.recovery = restored.Sub(tr.tFault)
		}
		return res
	}
	res.recovery = restored.Sub(tr.tFault)
	end := restored.Add(stabilityWindow)
	var lastErr string
	for _, e := range events {
		if tr.failedDuring(e, restored, end) {
			res.stabilityFails++
			lastErr = e.err
		}
	}
	if res.stabilityFails > 0 {
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d stability failures (%s)", res.stabilityFails, lastErr)
		return res
	}
	if tr.sc.work == persistentTCP {
		if short := usefulShortfall(events, restored, end); short != "" {
			res.verdict, res.reason = "acceptance_failure", short
			return res
		}
	} else if n := successes(events, restored, end); n < 30 {
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("only %d paced successes in stability", n)
		return res
	}
	res.verdict = "pass"
	return res
}

// offIncumbent counts verified operations ending in (from, to] through a
// path other than the incumbent.
func (tr *trial) offIncumbent(events []opEvent, from, to time.Time) int {
	var n int
	for _, e := range events {
		if e.ok && e.end.After(from) && !e.end.After(to) && e.egress != tr.incumbent.id {
			n++
		}
	}
	return n
}

// successes counts verified operations ending in [from, to].
func successes(events []opEvent, from, to time.Time) int {
	var n int
	for _, e := range events {
		if e.ok && !e.end.Before(from) && !e.end.After(to) {
			n++
		}
	}
	return n
}

// judgeChurn judges only route changes, for scenarios where every path
// fails at times and the question is whether selection stays put.
func (tr *trial) judgeChurn(from, to time.Time) result {
	events := tr.j.snapshot()
	res := result{recovery: -1, routeChanges: tr.routeChanges(events, from, to)}
	for _, e := range events {
		if tr.failedDuring(e, from, to) {
			res.failsAfter++
		}
	}
	res.verdict = "pass"
	switch n := successes(events, from, to); {
	case (tr.sc.retrySlow || tr.sc.progressTimeout > 0) && res.failsAfter == 0:
		res.verdict, res.reason = "harness_failure", "caller never retried"
	case tr.sc.keepIncumbent && tr.offIncumbent(events, from.Add(stabilityWindow), to) > 0:
		res.verdict, res.reason = "acceptance_failure", "did not return to incumbent after trial"
	case res.routeChanges > maxNoiseChurn:
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d route changes", res.routeChanges)
	case n < cmp.Or(tr.sc.minSuccesses, minNoiseSuccesses):
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("only %d responses", n)
	}
	return res
}

func (tr *trial) judgeControl(from, to time.Time) result {
	res := result{recovery: -1}
	events := tr.j.snapshot()
	var lastErr string
	for _, e := range events {
		if tr.failedDuring(e, from, to) {
			res.failsAfter++
			lastErr = e.err
		}
	}
	res.routeChanges = tr.routeChanges(events, from, to)
	switch {
	case res.failsAfter > 0:
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d failures (%s)", res.failsAfter, lastErr)
	case res.routeChanges > 1:
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d route changes", res.routeChanges)
	case tr.keepalive.closed.Load() > 0:
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d keepalive sessions closed", tr.keepalive.closed.Load())
	case tr.sc.sessionBound && tr.sessionsOverBound(from, to) != "":
		res.verdict, res.reason = "acceptance_failure", tr.sessionsOverBound(from, to)
	case tr.silentFailed.Load() > 0:
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d background setups or sends failed", tr.silentFailed.Load())
	case tr.sc.silentUDP && tr.silentReached() < tr.silentSent.Load():
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d of %d background datagrams reached their destination", tr.silentReached(), tr.silentSent.Load())
	case tr.sc.silentUDP && tr.silentSent.Load() == 0:
		res.verdict, res.reason = "harness_failure", "no background datagram went out"
	case tr.sc.keepaliveUDP && tr.keepalive.answered.Load() == 0:
		res.verdict, res.reason = "harness_failure", "no keepalive session was answered"
	case tr.keepalive.failed.Load() > 0:
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("%d keepalive setups, handshakes or writes failed", tr.keepalive.failed.Load())
	case successes(events, from, to) < tr.minSuccesses(to.Sub(from)):
		res.verdict, res.reason = "acceptance_failure", fmt.Sprintf("only %d responses", successes(events, from, to))
	default:
		if tr.sc.work == persistentTCP {
			if short := usefulShortfall(events, from, to); short != "" {
				res.verdict, res.reason = "acceptance_failure", short
				return res
			}
		}
		res.verdict = "pass"
	}
	return res
}

func (tr *trial) pacing() time.Duration {
	return cmp.Or(tr.sc.pacing, shortPacing)
}

func (tr *trial) minSuccesses(window time.Duration) int {
	return cmp.Or(tr.sc.minSuccesses, max(1, int(window/tr.pacing())-1))
}

// routeChanges counts egress changes between consecutive successful
// operations (short) or connections (persistent) ending in [from, to],
// starting from the last egress before from.
func (tr *trial) routeChanges(events []opEvent, from, to time.Time) int {
	var n int
	var last byte
	var lastStart time.Time
	for _, e := range events {
		if !e.ok || e.end.After(to) || tr.sc.work == persistentTCP && e.start.Equal(lastStart) {
			continue
		}
		if e.end.Before(from) {
			last, lastStart = e.egress, e.start
			continue
		}
		if last != 0 && tr.exit(e.egress) != tr.exit(last) {
			n++
		}
		last, lastStart = e.egress, e.start
	}
	return n
}

// usefulShortfall checks every complete usefulWindow in [from, to] for at
// least usefulFloor verified bytes.
func usefulShortfall(events []opEvent, from, to time.Time) string {
	for w := from; !w.Add(usefulWindow).After(to); w = w.Add(usefulWindow) {
		var n int
		for _, e := range events {
			if e.ok && e.end.After(w) && !e.end.After(w.Add(usefulWindow)) {
				n += e.bytes
			}
		}
		if n < usefulFloor {
			return fmt.Sprintf("useful floor missed at +%s: %d bytes", w.Sub(from), n)
		}
	}
	return ""
}

// writeEvents logs foreground outcomes from shortly before activation,
// collapsing runs of successes on one path.
func (tr *trial) writeEvents(w io.Writer) {
	from, to := tr.tFault.Add(-5*time.Second), tr.trialEnd
	if tr.tFault.IsZero() {
		from = time.Time{}
	}
	if to.IsZero() {
		to = time.Now()
	}
	var runStart, runEnd time.Time
	var runEgress byte
	var runN int
	flush := func() {
		if runN > 0 {
			fmt.Fprintf(w, "op %s..%s ok x%d via %s\n", runStart.Format("15:04:05.000"), runEnd.Format("15:04:05.000"), runN, tr.paths[runEgress-1].Tag())
		}
		runN = 0
	}
	for _, e := range tr.j.snapshot() {
		if e.end.Before(from) || e.end.After(to) {
			continue
		}
		if e.ok {
			if runN > 0 && e.egress != runEgress {
				flush()
			}
			if runN == 0 {
				runStart, runEgress = e.end, e.egress
			}
			runEnd = e.end
			runN++
			continue
		}
		flush()
		fmt.Fprintf(w, "op %s FAIL (started %s): %s\n", e.end.Format("15:04:05.000"), e.start.Format("15:04:05.000"), e.err)
	}
	flush()
}

func parseSeeds(s string) ([]uint64, error) {
	if s == "" {
		s = "1-10"
	}
	a, b, found := strings.Cut(s, "-")
	if !found {
		b = a
	}
	lo, errLo := strconv.ParseUint(a, 10, 64)
	hi, errHi := strconv.ParseUint(b, 10, 64)
	if errLo != nil || errHi != nil || lo > hi {
		return nil, fmt.Errorf("RECOVERYSIM_SEEDS %q: want N or N-M with N <= M", s)
	}
	if hi-lo >= 10000 {
		return nil, fmt.Errorf("at most 10000 seeds per run")
	}
	out := make([]uint64, hi-lo+1)
	for i := range out {
		out[i] = lo + uint64(i)
	}
	return out, nil
}

func inSet(sc scenario, set string) bool {
	switch set {
	case "tuning":
		if sc.heldOut {
			return false
		}
	case "heldout":
		if !sc.heldOut {
			return false
		}
	}
	return true
}

func selectScenarios(set, filter string) ([]scenario, error) {
	switch set {
	case "", "all", "heldout", "tuning":
	default:
		return nil, fmt.Errorf("unknown RECOVERYSIM_SET %q", set)
	}
	prefixes := strings.Split(filter, ",")
	found := make([]bool, len(prefixes))
	var selected []scenario
	for _, sc := range scenarios {
		if !inSet(sc, set) {
			continue
		}
		matched := false
		for i, prefix := range prefixes {
			prefix = strings.TrimSpace(prefix)
			if prefix == "" && filter != "" {
				return nil, fmt.Errorf("empty scenario prefix")
			}
			if strings.HasPrefix(sc.id, prefix) {
				matched = true
				found[i] = true
			}
		}
		if matched {
			selected = append(selected, sc)
		}
	}
	for i, ok := range found {
		if !ok {
			return nil, fmt.Errorf("no scenarios matching %q in set %q", prefixes[i], set)
		}
	}
	return selected, nil
}

func TestRecoverySim(t *testing.T) {
	mode := os.Getenv("RECOVERYSIM_RUN")
	switch mode {
	case "":
		t.Skip("run make recoverysim to simulate recovery")
	case "1":
	case "record":
		if os.Getenv("RECOVERYSIM_OUT") == "" {
			t.Fatal("recording requires RECOVERYSIM_OUT")
		}
	default:
		t.Fatal("RECOVERYSIM_RUN must be 1 or record")
	}
	seeds, err := parseSeeds(os.Getenv("RECOVERYSIM_SEEDS"))
	if err != nil {
		t.Fatal(err)
	}
	limit := maxNoiseChurn
	if v := os.Getenv("RECOVERYSIM_MAX_CHANGES_5M"); v != "" {
		limit, err = strconv.Atoi(v)
		if err != nil || limit < 0 {
			t.Fatal("RECOVERYSIM_MAX_CHANGES_5M must be a nonnegative integer")
		}
	}
	chosen, err := selectScenarios(os.Getenv("RECOVERYSIM_SET"), os.Getenv("RECOVERYSIM_SCENARIOS"))
	if err != nil {
		t.Fatal(err)
	}
	outDir := os.Getenv("RECOVERYSIM_OUT")
	if outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	results := map[string][]result{}
	var ids []string
	t.Run("trials", func(t *testing.T) {
		for _, sc := range chosen {
			sc.rollingLimit = limit
			ids = append(ids, sc.id)
			for _, seed := range seeds {
				t.Run(fmt.Sprintf("%s/seed%d", sc.id, seed), func(t *testing.T) {
					t.Parallel()
					logw := io.Discard
					if outDir != "" && os.Getenv("RECOVERYSIM_NO_LOGS") == "" {
						f, err := os.Create(filepath.Join(outDir, fmt.Sprintf("%s-seed%d.log", sc.id, seed)))
						if err != nil {
							t.Fatal(err)
						}
						defer f.Close()
						logw = &lockedWriter{w: f}
					}
					r := runTrial(t, sc, seed, logw)
					r.seed = seed
					mu.Lock()
					results[sc.id] = append(results[sc.id], r)
					mu.Unlock()
					switch {
					case r.verdict == "pass" || mode == "record":
					case strings.HasPrefix(sc.id, "Z") && r.verdict != "harness_failure" && !strings.HasPrefix(r.reason, "integrity"):
						// Experiments are reported, not required to pass.
						t.Logf("%s: %s (recovery %s)", r.verdict, r.reason, fmtRecovery(r.recovery))
					default:
						t.Errorf("%s: %s (recovery %s)", r.verdict, r.reason, fmtRecovery(r.recovery))
					}
				})
			}
		}
	})
	var sb strings.Builder
	fmt.Fprintf(&sb, "%-26s %5s %8s %8s %8s %7s %7s %7s %7s %6s %6s %7s %-22s  %s\n",
		"scenario", "pass", "rec.p50", "rec.max", "fails", "churn", "A-tries", "walk", "held", "land", "settle", "regret", "release", "first failure (seed)")
	// Z scenarios are fault-model experiments and L scenarios judge where a
	// release lands; both are kept out of the acceptance total.
	var accPass, acc, accHarness, expPass, exp, expHarness, landPass, land, landHarness int
	for index, id := range ids {
		sc := chosen[index]
		rs := results[id]
		if len(rs) != len(seeds) {
			t.Fatalf("%s: expected %d trials, got %d", id, len(seeds), len(rs))
		}
		slices.SortFunc(rs, func(a, b result) int { return cmp.Compare(a.seed, b.seed) })
		// A trial that never restores is an infinite recovery, so slow
		// recoveries turning into none can't improve the latency columns.
		harness := 0
		var recs []time.Duration
		pass, fails, churn, stale, walk, firstFail := 0, 0, 0, 0, 0, ""
		var landedBest, landedN, settledBest, settledN int
		var regret time.Duration
		releases := map[string]int{}
		for _, r := range rs {
			if r.landed != 0 {
				landedN++
				if r.landedBest {
					landedBest++
				}
			}
			if r.settled != 0 {
				settledN++
				regret += r.regret
				if r.settledBest {
					settledBest++
				}
			}
			if r.release != "" {
				releases[r.release]++
			}
			if r.verdict == "pass" {
				pass++
			} else if firstFail == "" {
				firstFail = fmt.Sprintf("%s: %s (%d)", r.verdict, r.reason, r.seed)
			}
			switch {
			case !r.measured || !r.recoveryTrial:
			case r.recovery >= 0:
				recs = append(recs, r.recovery)
			default:
				recs = append(recs, math.MaxInt64)
			}
			if r.verdict == "harness_failure" {
				harness++
			}
			fails += r.failsAfter
			churn += r.metrics.ExitChanges
			stale += r.staleTries
			walk += r.walk
		}
		switch {
		case strings.HasPrefix(id, "Z"):
			expPass, exp, expHarness = expPass+pass, exp+len(rs), expHarness+harness
		case strings.HasPrefix(id, "L"):
			landPass, land, landHarness = landPass+pass, land+len(rs), landHarness+harness
		default:
			accPass, acc, accHarness = accPass+pass, acc+len(rs), accHarness+harness
		}
		slices.Sort(recs)
		p50, maxRec := "-", "-"
		if len(recs) > 0 {
			p50, maxRec = fmtRecovery(recs[len(recs)/2]), fmtRecovery(recs[len(recs)-1])
		}
		held := ""
		if sc.heldOut {
			held = "yes"
		}
		landCol, settleCol, regretCol, release := "-", "-", "-", "-"
		if landedN > 0 {
			landCol = fmt.Sprintf("%d/%d", landedBest, landedN)
		}
		if settledN > 0 {
			settleCol = fmt.Sprintf("%d/%d", settledBest, settledN)
			regretCol = (regret / time.Duration(settledN)).Round(100 * time.Microsecond).String()
		}
		if len(releases) > 0 {
			release = slices.MaxFunc(slices.Sorted(maps.Keys(releases)), func(a, b string) int { return cmp.Compare(releases[a], releases[b]) })
			if len(releases) > 1 {
				release += "+"
			}
		}
		fmt.Fprintf(&sb, "%-26s %2d/%-2d %8s %8s %8d %7d %7d %7d %7s %6s %6s %7s %-22s  %s\n", id, pass, len(rs), p50, maxRec, fails, churn, stale, walk, held, landCol, settleCol, regretCol, release, firstFail)
	}
	// Harness failures stay failed trials, but are the fixture's, not the
	// group's.
	fmt.Fprintf(&sb, "acceptance %d/%d passed (%d harness failures), experiments (Z) %d/%d passed (%d harness failures) (seeds %d-%d)\n",
		accPass, acc, accHarness, expPass, exp, expHarness, seeds[0], seeds[len(seeds)-1])
	if land > 0 {
		fmt.Fprintf(&sb, "landing (L) %d/%d passed (%d harness failures)\n", landPass, land, landHarness)
	}
	t.Log("\n" + sb.String())
	if outDir != "" {
		path := filepath.Join(outDir, "trials.jsonl")
		if err := writeResults(path, ids, results); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "summary.txt"), []byte(sb.String()), 0o644); err != nil {
			t.Error(err)
		}
		if baseline := os.Getenv("RECOVERYSIM_BASELINE"); mode == "record" && baseline != "" {
			summary, err := compareRuns(baseline, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outDir, "comparison.txt"), []byte(summary.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			if summary.failed() {
				t.Error("recovery comparison failed")
			}
		}
	}
}

func fmtRecovery(d time.Duration) string {
	if d < 0 || d == math.MaxInt64 {
		return "none"
	}
	return d.Round(100 * time.Millisecond).String()
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}
