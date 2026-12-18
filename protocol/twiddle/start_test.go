package twiddle

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"io"
	mrand "math/rand/v2"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/sagernet/sing-box/log"
	boxoption "github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"

	tw "github.com/getlantern/twiddle"

	lAdapter "github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
)

// startPlanDigest pins the plans twiddle2's schedule mode exchanges with the
// model it ships, which both ends of a connection must agree on.
const startPlanDigest = "4afe97b0d395c65296a09a494946bf3b13f44bd4c5e312a68f0255fabd961ae7"

// TestStartPlanIsPinned fails when a twiddle update changes the records a
// schedule-mode twiddle2 connection exchanges, whether through the model, the
// sampler or the planner. Ends on either side of such an update disagree on
// the connections whose seeds plan differently, which looks intermittent since
// each connection has its own seed. Such an update needs a new type (see
// startModel), not a new digest. It samples 1,024 seeds, so a change confined
// to plans none of them reach can slip past it.
func TestStartPlanIsPinned(t *testing.T) {
	// The model and mode twiddle2's constructors get by default.
	m, mode, err := startModel(constant.TypeTwiddle2, "")
	if err != nil {
		t.Fatal(err)
	}
	if mode != tw.StartSchedule {
		t.Fatalf("twiddle2's default mode is %v, want StartSchedule", mode)
	}
	h := sha256.New()
	for i := range 1024 {
		var seed [32]byte
		binary.LittleEndian.PutUint32(seed[:], uint32(i))
		plan, err := tw.StartPlan(m, seed)
		if err != nil {
			t.Fatal(err)
		}
		binary.Write(h, binary.LittleEndian, int32(len(plan)))
		for _, r := range plan {
			binary.Write(h, binary.LittleEndian, int32(r))
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != startPlanDigest {
		t.Fatalf("twiddle2's start plans changed: digest %s, want %s", got, startPlanDigest)
	}
}

// A dial for a probe that leaves the dial out of its timing returns, on a new
// schedule-mode tunnel, only once the start schedule has ended, so the timed
// request does not wait for its turns. Any other dial does not wait.
//
// The server holds the schedule open: once it has written the record carrying
// the credential, which is all the client's dial needs, its writes wait until
// the test releases them, so the client's schedule cannot end before then.
func TestProbeDialWaitsForTheStartSchedule(t *testing.T) {
	for _, mux := range []string{"yamux", "tmux"} {
		t.Run(mux, func(t *testing.T) { testProbeDialWaits(t, mux) })
	}
}

func testProbeDialWaits(t *testing.T, mux string) {
	t.Run("probe", func(t *testing.T) {
		hold := newHeldWrites(t)
		outbound := scheduleOutbound(t, heldModel, hold, mux)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		dialed := make(chan error, 1)
		go func() {
			stream, err := outbound.DialContext(lAdapter.ContextWithUntimedDial(ctx), "tcp", M.ParseSocksaddr("example.com:443"))
			if err == nil {
				t.Cleanup(func() { stream.Close() })
			}
			dialed <- err
		}()
		select {
		case <-hold.holding:
		case <-time.After(10 * time.Second):
			t.Fatal("the server never reached the held part of the schedule")
		}
		// The client has its credential, so a dial that did not wait for the
		// schedule returns now.
		select {
		case err := <-dialed:
			t.Fatalf("a probe's dial returned while the server held the schedule: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		hold.release()
		if err := <-dialed; err != nil {
			t.Fatal(err)
		}
		done, stop := context.WithCancel(context.Background())
		stop()
		if tunnelConn(outbound).WaitStart(done) != nil {
			t.Fatal("a probe's dial returned during the start schedule")
		}
	})
	// A probe that times its dial, as url-test does, gains nothing from the
	// wait: the schedule is timed either way, and its request can ride it.
	for name, mark := range map[string]func(context.Context) context.Context{
		"traffic":     func(ctx context.Context) context.Context { return ctx },
		"timed probe": lAdapter.ContextWithProbe,
	} {
		t.Run(name, func(t *testing.T) { testDialDoesNotWait(t, mux, mark) })
	}
}

func testDialDoesNotWait(t *testing.T, mux string, mark func(context.Context) context.Context) {
	hold := newHeldWrites(t)
	outbound := scheduleOutbound(t, heldModel, hold, mux)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := outbound.DialContext(mark(ctx), "tcp", M.ParseSocksaddr("example.com:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	done, stop := context.WithCancel(context.Background())
	stop()
	if tunnelConn(outbound).WaitStart(done) == nil {
		t.Fatal("a dial not marked untimed waited for the start schedule")
	}
}

// tunnelConn is the twiddle conn under the outbound's tunnel, whichever mux
// it runs.
func tunnelConn(o *Outbound) *tw.Conn {
	o.sessMu.Lock()
	defer o.sessMu.Unlock()
	if o.tmConn != nil {
		return o.tmConn
	}
	return o.conn
}

// heldModel's schedule has the server send the whole credential in its first
// record, after the client's first packet, then take many more turns.
var heldModel = func() fixedSchedule {
	m := fixedSchedule{100, -heldRecord}
	for range 10 {
		m = append(m, 100, -200)
	}
	return m
}()

// heldRecord is the wire size of the server's record carrying the credential,
// after which heldWrites holds the server's writes. The opening writes no
// record this size.
const heldRecord = 1000

// fixedSchedule is a StartModel whose schedule is always itself.
type fixedSchedule []int

func (m fixedSchedule) Schedule(*mrand.Rand, int, bool) []int { return slices.Clone(m) }
func (m fixedSchedule) Next(*mrand.Rand, int, int, bool) int  { return 0 }

// heldWrites holds a server's writes after its first write of heldRecord
// bytes, until release. holding is closed once a write is being held.
type heldWrites struct {
	passed      atomic.Bool
	holding     chan struct{}
	holdingOnce sync.Once
	free        chan struct{}
	freeOnce    sync.Once
}

func newHeldWrites(t *testing.T) *heldWrites {
	h := &heldWrites{holding: make(chan struct{}), free: make(chan struct{})}
	t.Cleanup(h.release)
	return h
}

func (h *heldWrites) release() { h.freeOnce.Do(func() { close(h.free) }) }

type heldConn struct {
	net.Conn
	h *heldWrites
}

func (c heldConn) Write(b []byte) (int, error) {
	if c.h.passed.Load() {
		c.h.holdingOnce.Do(func() { close(c.h.holding) })
		<-c.h.free
	}
	n, err := c.Conn.Write(b)
	if len(b) == heldRecord {
		c.h.passed.Store(true)
	}
	return n, err
}

// scheduleOutbound is a schedule-mode twiddle2 outbound with a server that
// accepts its tunnel and reads each stream's destination.
// mux is the multiplexer both ends run. A tmux outbound starts out knowing
// the egress speaks tmux, as it does after its first tunnel: the first tunnel
// waits for the egress's preface, which a held schedule holds back.
func scheduleOutbound(t *testing.T, model tw.StartModel, hold *heldWrites, mux string) *Outbound {
	t.Helper()
	return stalledOutbound(t, model, hold, mux, nil)
}

// openingStall holds a test server's opening until release is closed;
// handshaking is closed once the server has the first byte of the client's
// ClientHello, so the client is in its handshake, past its TCP dial.
type openingStall struct {
	release     chan struct{}
	handshaking chan struct{}
}

// firstByteConn hands back first before reading on.
type firstByteConn struct {
	net.Conn
	first []byte
}

func (c *firstByteConn) Read(b []byte) (int, error) {
	if len(c.first) > 0 && len(b) > 0 {
		n := copy(b, c.first)
		c.first = c.first[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}

// stalledOutbound is scheduleOutbound whose server, accepting only one
// connection, starts the opening only once stall is released. A nil stall
// starts it at once.
func stalledOutbound(t *testing.T, model tw.StartModel, hold *heldWrites, mux string, stall *openingStall) *Outbound {
	t.Helper()
	cover, err := tw.CoverFor("www.cloudflare.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := key.Issue(1, cover.TicketLen)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		if stall != nil {
			first := make([]byte, 1)
			if _, err := io.ReadFull(raw, first); err != nil {
				raw.Close()
				return
			}
			raw = &firstByteConn{Conn: raw, first: first}
			close(stall.handshaking)
			<-stall.release
		}
		if hold != nil {
			raw = heldConn{raw, hold}
		}
		conn, err := tw.Server(raw, tw.ServerConfig{
			TicketKey: key, Cover: cover, Replay: tw.NewReplayCache(8, 0),
			StartShaping: model, StartMode: tw.StartSchedule,
		})
		if err != nil {
			raw.Close()
			return
		}
		if mux == "tmux" {
			var preface [4]byte
			if _, err := io.ReadFull(conn, preface[:]); err != nil {
				conn.Close()
				return
			}
			s := newTmServerSession(conn, conn, conn, tmClient{})
			t.Cleanup(func() { s.Close() })
			s.sendPreface()
			s.readLoop()
			return
		}
		session, err := yamux.Server(conn, muxConfig())
		if err != nil {
			conn.Close()
			return
		}
		t.Cleanup(func() { session.Close() })
		for {
			stream, err := session.Accept()
			if err != nil {
				return
			}
			go readDestination(stream)
		}
	}()
	host, portString, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	created, err := NewOutbound2(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: host, ServerPort: uint16(port)},
			Ticket:        base64.StdEncoding.EncodeToString(credential.Ticket),
			PSK:           hex.EncodeToString(credential.PSK[:]),
			CoverSNI:      cover.Host,
			HelloPool:     testPool(t),
			StartShaping:  "schedule",
			Mux:           mux,
		})
	if err != nil {
		t.Fatal(err)
	}
	outbound := created.(*Outbound)
	outbound.cfg.StartShaping = model
	if mux == "tmux" {
		outbound.muxState.Store(muxTmux)
	}
	t.Cleanup(func() { outbound.Close() })
	return outbound
}
