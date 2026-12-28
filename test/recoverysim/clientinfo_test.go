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

func (i *infoProfile) check(tr *trial) {
	if tr.sc.cold {
		p := tr.incumbent
		p.mu.Lock()
		cutoff := p.freezeAfter + p.freezeSegments*1024
		p.mu.Unlock()
		if got := i.frozenAt.Load(); cutoff == 0 || got != int64(cutoff) {
			tr.fixtureFailed("ClientInfo freeze after %d downstream bytes, expected %d", got, cutoff)
		}
	}
	if !i.probe.Load() {
		tr.fixtureFailed("no anonymous ClientInfo probe")
	}
	if !i.user.Load() {
		tr.fixtureFailed("no ClientInfo service traffic")
	}
	if i.invalid.Load() {
		tr.fixtureFailed("incorrect ClientInfo framing or attribution")
	}
	if (i.mode == infoFail || i.mode == infoBlock || i.mode == infoDropUDP) && !i.fault.Load() {
		tr.fixtureFailed("ClientInfo fault did not occur")
	}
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

func (i *infoProfile) decodeTCP(c *simConn) net.Conn {
	conn := i.server.RoutedConnection(context.Background(), c.server, A.InboundContext{Inbound: "proxy"}, nil, c.path)
	if got, ok := clientcontext.InfoFromConn(conn); ok {
		if c.probe || got != simulatedInfo {
			i.invalid.Store(true)
		} else {
			i.user.Store(true)
		}
	}
	return conn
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
