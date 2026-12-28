package recoverysim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

type infoMode uint8

const (
	infoNormal infoMode = iota + 1
	infoKick
	infoFail
	infoBlock
	infoDropUDP
)

func withClientInfo(controls []scenario) []scenario {
	all := controls
	for _, sc := range controls {
		switch sc.id {
		case "control-short", "R02-short.dial", "R02-short.deferred",
			"F11-short.deadline-probes-up", "R08-udp", "R08-udp.session",
			"K20-plaintext.long-poll", "K30-plaintext.upload",
			"X03-persistent.freeze-16k", "X04-persistent.freeze-25-segments":
			sc.id = "CI-" + sc.id
			sc.clientInfo = infoNormal
			all = append(all, sc)
			if sc.work == persistentTCP {
				sc.id += ".cold"
				sc.cold = true
				all = append(all, sc)
			}
		}
	}
	return append(all,
		scenario{id: "CI-kick", clientInfo: infoKick, work: shortTCP, paths: pair(true), activate: noFault, control: controlDuration, strict: true},
		scenario{id: "CI-write.failed", clientInfo: infoFail, work: shortTCP, paths: pair(false), activate: appBlackholeInc, probes: probesUp},
		scenario{id: "CI-write.deferred-failed", clientInfo: infoFail, work: shortTCP, paths: pair(true), activate: appBlackholeInc, probes: probesUp},
		scenario{id: "CI-write.blocked-500ms", clientInfo: infoBlock, work: shortTCP, paths: pair(false), activate: appBlackholeInc, clientTimeout: 500 * time.Millisecond, probes: probesUp},
		scenario{id: "CI-udp.metadata-lost", clientInfo: infoDropUDP, work: shortUDP, paths: pair(true), activate: noFault, control: controlDuration, strict: true},
	)
}

var simulatedInfo = clientcontext.ClientInfo{DeviceID: "recoverysim", Platform: "test", CountryCode: "ZZ", Version: "1.0"}

type infoProfile struct {
	mode                        infoMode
	server                      *clientcontext.Manager
	probe, user, fault, invalid atomic.Bool
	frozenAt                    atomic.Int64
}

func installClientInfo(t *testing.T, ctx context.Context, mgr *simManager, paths []*simPath, mode infoMode) *infoProfile {
	t.Helper()
	logger := log.NewNOPFactory().NewLogger("recoverysim")
	info := &infoProfile{mode: mode, server: clientcontext.NewManager(clientcontext.MatchBounds{Inbound: []string{"any"}, Outbound: []string{"any"}}, logger)}
	registry := outbound.NewRegistry()
	outbound.Register(registry, "sim", func(_ context.Context, _ A.Router, _ log.ContextLogger, _ string, p infoPath) (A.Outbound, error) {
		return &p, nil
	})
	ctx = service.ContextWith[A.OutboundRegistry](ctx, registry)
	injector := clientcontext.NewInjector(func() clientcontext.ClientInfo { return simulatedInfo })
	if err := injector.Install(ctx); err != nil {
		t.Fatal(err)
	}
	wrapped := service.FromContext[A.OutboundRegistry](ctx)
	for _, p := range paths {
		injector.AddOutboundTags(p.Tag())
		member, err := wrapped.CreateOutbound(ctx, nil, logger, p.Tag(), "sim", &infoPath{p, info})
		if err != nil {
			t.Fatal(err)
		}
		mgr.outbounds[p.Tag()] = member
	}
	return info
}

// check returns why the injector, server decoder or selector failed the trial,
// or "". An unrealized fault, an inexact freeze or a missing probe is recorded
// as a fixture failure instead.
func (i *infoProfile) check(tr *trial) string {
	// A selector that keeps off the frozen path leaves frozenAt unset.
	if got := i.frozenAt.Load(); tr.sc.cold && got != 0 {
		p := tr.incumbent
		p.mu.Lock()
		cutoff := p.freezeAfter + p.freezeSegments*1024
		p.mu.Unlock()
		if got != int64(cutoff) {
			tr.fixtureFailed("ClientInfo freeze after %d downstream bytes, expected %d", got, cutoff)
		}
	}
	// A trial that failed before activation needn't have exercised either.
	if tr.measured {
		if !i.probe.Load() {
			tr.fixtureFailed("no anonymous ClientInfo probe")
		}
		if (i.mode == infoFail || i.mode == infoBlock || i.mode == infoDropUDP) && !i.fault.Load() {
			tr.fixtureFailed("ClientInfo fault did not occur")
		}
	}
	switch {
	case i.invalid.Load():
		return "incorrect ClientInfo framing or attribution"
	case tr.measured && !i.user.Load():
		return "no ClientInfo service traffic"
	}
	return ""
}

// infoPath keeps injected selector traffic separate from direct fixture checks.
type infoPath struct {
	*simPath
	info *infoProfile
}

func (p *infoPath) DialContext(ctx context.Context, network string, dest M.Socksaddr) (net.Conn, error) {
	return p.dialTCP(ctx, dest, p.info)
}

func (p *infoPath) ListenPacket(ctx context.Context, dest M.Socksaddr) (net.PacketConn, error) {
	c, err := p.simPath.ListenPacket(ctx, dest)
	if err != nil {
		return nil, err
	}
	return &infoPacket{PacketConn: c, path: p, first: true}, nil
}

type infoConn struct {
	*simConn
	info      *infoProfile
	fault     infoMode
	sent      atomic.Bool
	done      chan struct{}
	closeOnce sync.Once
}

func (i *infoProfile) wrapTCP(c *simConn, mode faultMode) net.Conn {
	w := &infoConn{simConn: c, info: i, done: make(chan struct{})}
	if c.service && mode == faultAppBlackhole {
		w.fault = i.mode
	}
	return w
}

func (c *infoConn) NeedHandshake() bool { return c.path.deferred && !c.sent.Load() }

func (c *infoConn) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.simConn.Close()
}

func (c *infoConn) Write(b []byte) (int, error) {
	if c.sent.Swap(true) {
		return c.simConn.Write(b)
	}
	data, ok := bytes.CutPrefix(b, []byte("CLIENTINFO2 "))
	if !ok {
		c.info.invalid.Store(true)
	}
	if c.probe {
		if !bytes.HasPrefix(data, []byte("{}")) {
			c.info.invalid.Store(true)
		}
		c.info.probe.Store(true)
	} else {
		frameOnly := !c.path.deferred || c.info.mode == infoKick
		if json.Valid(data) != frameOnly {
			c.info.invalid.Store(true)
		}
	}
	switch c.fault {
	case infoBlock:
		c.info.fault.Store(true)
		<-c.done
		return 0, net.ErrClosed
	case infoFail:
		c.info.fault.Store(true)
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}
	}
	return c.simConn.Write(b)
}

// decodeTCP returns c's server side past any metadata, and whether it carried
// client info.
func (i *infoProfile) decodeTCP(c *simConn) (conn net.Conn, attributed bool) {
	conn = i.server.RoutedConnection(context.Background(), c.server, A.InboundContext{Inbound: "proxy"}, nil, c.path)
	got, attributed := clientcontext.InfoFromConn(conn)
	if attributed && (c.probe || got != simulatedInfo) {
		i.invalid.Store(true)
	}
	return conn, attributed
}

// noteRequest records a complete service request and whether it arrived with
// client info, as every one must.
func (i *infoProfile) noteRequest(attributed bool) {
	if attributed {
		i.user.Store(true)
	} else {
		i.invalid.Store(true)
	}
}

// packetInput supplies one datagram synchronously to the server's packet reader.
type packetInput struct {
	N.PacketConn
	data []byte
	dest M.Socksaddr
}

func (p *packetInput) ReadPacket(b *buf.Buffer) (M.Socksaddr, error) {
	if p.data == nil {
		return M.Socksaddr{}, io.EOF
	}
	_, err := b.Write(p.data)
	p.data = nil
	return p.dest, err
}

type infoPacket struct {
	net.PacketConn
	path   *infoPath
	mu     sync.Mutex
	first  bool
	input  packetInput
	server N.PacketConn
}

func (c *infoPacket) WriteTo(b []byte, to net.Addr) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	profile := c.path.info
	metadata := c.first
	c.first = false
	if metadata {
		if !bytes.HasPrefix(b, []byte("CLIENTINFO2 ")) {
			profile.invalid.Store(true)
		}
		if profile.mode == infoDropUDP {
			profile.fault.Store(true)
			return len(b), nil
		}
	}
	c.input.data, c.input.dest = b, M.SocksaddrFromNet(to)
	if c.server == nil {
		c.server = profile.server.RoutedPacketConnection(context.Background(), &c.input, A.InboundContext{Inbound: "proxy"}, nil, c.path)
		got, ok := clientcontext.InfoFromConn(c.server)
		if ok != metadata || ok && got != simulatedInfo {
			profile.invalid.Store(true)
		}
		if metadata {
			return len(b), nil
		}
	}
	packet := buf.NewPacket()
	defer packet.Release()
	dest, err := c.server.ReadPacket(packet)
	if err != nil {
		return 0, err
	}
	if dest != c.input.dest || !bytes.Equal(packet.Bytes(), b) {
		profile.invalid.Store(true)
	}
	profile.user.Store(true)
	return c.PacketConn.WriteTo(packet.Bytes(), to)
}

func TestClientInfoFreeze(t *testing.T) {
	cutoffs := map[string]int{
		"CI-X03-persistent.freeze-16k.cold":         16 << 10,
		"CI-X04-persistent.freeze-25-segments.cold": 25 << 10,
	}
	var checked int
	for _, sc := range scenarios {
		if !sc.cold || sc.clientInfo == 0 {
			continue
		}
		checked++
		t.Run(sc.id, func(t *testing.T) {
			cutoff, ok := cutoffs[sc.id]
			if !ok {
				t.Fatal("no expected cutoff")
			}
			synctest.Test(t, func(t *testing.T) {
				path := newSimPath(1, sc.paths[0], 1)
				sc.activate(sc.work, path, nil)
				mgr := &simManager{outbounds: map[string]A.Outbound{}}
				info := installClientInfo(t, t.Context(), mgr, []*simPath{path}, sc.clientInfo)
				conn, err := mgr.outbounds[path.Tag()].DialContext(t.Context(), "tcp", serviceAddr)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err := conn.Write(request('P', 0)); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(conn, make([]byte, cutoff)); err != nil {
					t.Fatal(err)
				}
				defer closeAt(conn, time.Now().Add(2*time.Second)).Stop()
				if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
					t.Fatalf("got %d bytes and %v past the cutoff", n, err)
				}
				if got := info.frozenAt.Load(); got != int64(cutoff) {
					t.Fatalf("froze after %d bytes, want %d", got, cutoff)
				}
			})
		})
	}
	if checked != len(cutoffs) {
		t.Fatalf("checked %d cold scenarios, want %d", checked, len(cutoffs))
	}
}

func TestClientInfoEveryRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := newSimPath(1, pair(true)[0], 1)
		mgr := &simManager{outbounds: map[string]A.Outbound{}}
		info := installClientInfo(t, t.Context(), mgr, []*simPath{path}, infoNormal)
		exchange := func() {
			conn, err := mgr.outbounds[path.Tag()].DialContext(t.Context(), "tcp", serviceAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Write(request('S', 1)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(conn, make([]byte, shortSize)); err != nil {
				t.Fatal(err)
			}
		}
		exchange()
		if !info.user.Load() || info.invalid.Load() {
			t.Fatal("attributed request not accepted")
		}
		// A server matching no inbound leaves requests unattributed.
		info.server = clientcontext.NewManager(clientcontext.MatchBounds{}, log.NewNOPFactory().NewLogger("unmatched"))
		exchange()
		if !info.invalid.Load() {
			t.Fatal("unattributed request accepted after an attributed one")
		}
	})
}

func TestClientInfoVerdict(t *testing.T) {
	const pass, acceptance, harness = "pass", "acceptance_failure", "harness_failure"
	for _, tc := range []struct {
		name   string
		change func(tr *trial, info *infoProfile)
		before string
		want   string
	}{
		{"healthy", func(*trial, *infoProfile) {}, pass, pass},
		{"frozen path avoided", func(tr *trial, _ *infoProfile) { tr.sc.cold = true }, pass, pass},
		{"freeze at the cutoff", func(tr *trial, info *infoProfile) { tr.sc.cold = true; info.frozenAt.Store(16 << 10) }, pass, pass},
		{"early freeze", func(tr *trial, info *infoProfile) { tr.sc.cold = true; info.frozenAt.Store(4 << 10) }, pass, harness},
		{"incorrect framing", func(_ *trial, info *infoProfile) { info.invalid.Store(true) }, pass, acceptance},
		{"no metadata decoded", func(_ *trial, info *infoProfile) { info.user.Store(false) }, pass, acceptance},
		{"no probe", func(_ *trial, info *infoProfile) { info.probe.Store(false) }, pass, harness},
		{"fault not realized", func(_ *trial, info *infoProfile) { info.mode = infoFail }, pass, harness},
		{"failed before the fault", func(tr *trial, info *infoProfile) { info.mode = infoFail; tr.measured = false }, acceptance, acceptance},
		{"harness failure kept", func(_ *trial, info *infoProfile) { info.invalid.Store(true) }, harness, harness},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := testTrial()
			tr.sc.id = "CI-test"
			tr.measured = true
			tr.incumbent.freezeAfter = 16 << 10
			tr.info = &infoProfile{mode: infoNormal}
			tr.info.probe.Store(true)
			tr.info.user.Store(true)
			tc.change(tr, tr.info)
			if got := tr.finish(result{verdict: tc.before}, io.Discard); got.verdict != tc.want {
				t.Fatalf("got %s (%s), want %s", got.verdict, got.reason, tc.want)
			}
		})
	}
}

func TestClientInfoCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"cancel", context.Canceled}, {"deadline", context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := newSimPath(1, pair(false)[0], 1)
				path.mode = faultAppBlackhole
				mgr := &simManager{outbounds: map[string]A.Outbound{}}
				info := installClientInfo(t, t.Context(), mgr, []*simPath{path}, infoBlock)
				start := time.Now()
				const timeout = 500 * time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					conn, err := mgr.outbounds[path.Tag()].DialContext(ctx, "tcp", serviceAddr)
					if conn != nil {
						conn.Close()
					}
					done <- err
				}()
				time.Sleep(2*path.latency + time.Millisecond)
				synctest.Wait()
				if !info.fault.Load() {
					t.Fatal("frame write did not block")
				}
				if tc.want == context.Canceled {
					cancel()
				}
				if err := <-done; !errors.Is(err, tc.want) {
					t.Fatalf("frame write returned %v, want %v", err, tc.want)
				}
				if tc.want == context.DeadlineExceeded && time.Since(start) != timeout {
					t.Fatalf("deadline took %s", time.Since(start))
				}

				synctest.Wait()
				if len(path.conns) != 0 {
					t.Fatal("canceled dial retained its connection")
				}
			})
		})
	}
}
