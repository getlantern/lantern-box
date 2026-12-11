package twiddle

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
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

// A probe's dial on a new schedule-mode tunnel returns only once the start
// schedule has ended, so the probe's request does not wait for its turns, and
// its timing counts none of them. A dial that is not a probe does not wait.
//
// The server holds the schedule open: once it has sent the record carrying
// the credential, which is all the client's dial needs, its writes wait until
// the test releases them, so the client's schedule cannot end before then.
func TestProbeDialWaitsForTheStartSchedule(t *testing.T) {
	for _, probe := range []bool{true, false} {
		t.Run(map[bool]string{true: "probe", false: "traffic"}[probe], func(t *testing.T) {
			hold := newHeldWrites()
			outbound := scheduleOutbound(t, heldModel, hold)
			outbound.cfg.StartShaping = heldModel
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if probe {
				ctx = lAdapter.ContextWithProbe(ctx)
				time.AfterFunc(200*time.Millisecond, hold.release)
			} else {
				defer hold.release()
			}
			stream, err := outbound.DialContext(ctx, "tcp", M.ParseSocksaddr("example.com:443"))
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			done, stop := context.WithCancel(context.Background())
			stop()
			ended := outbound.conn.WaitStart(done) == nil
			switch {
			case probe && !hold.released():
				t.Fatal("a probe's dial returned while the server held the schedule")
			case probe && !ended:
				t.Fatal("a probe's dial returned during the start schedule")
			case !probe && ended:
				t.Fatal("a dial that is not a probe waited for the start schedule")
			}
		})
	}
}

// heldModel's schedule has the server send the whole credential in its first
// record, after the client's first packet, then take many more turns.
var heldModel = func() fixedSchedule {
	m := fixedSchedule{100, -1000}
	for range 10 {
		m = append(m, 100, -200)
	}
	return m
}()

// fixedSchedule is a StartModel whose schedule is always itself.
type fixedSchedule []int

func (m fixedSchedule) Schedule(*mrand.Rand, int, bool) []int { return slices.Clone(m) }
func (m fixedSchedule) Next(*mrand.Rand, int, int, bool) int  { return 0 }

// heldWrites holds a server's writes once it has sent the opening and one
// record more, until release.
type heldWrites struct {
	armed    atomic.Bool
	allowed  atomic.Int32
	free     chan struct{}
	freeOnce sync.Once
}

func newHeldWrites() *heldWrites { return &heldWrites{free: make(chan struct{})} }

// arm lets one more write through, the record carrying the credential, and
// holds the rest.
func (h *heldWrites) arm() {
	h.allowed.Store(1)
	h.armed.Store(true)
}

func (h *heldWrites) release() { h.freeOnce.Do(func() { close(h.free) }) }

func (h *heldWrites) released() bool {
	select {
	case <-h.free:
		return true
	default:
		return false
	}
}

type heldConn struct {
	net.Conn
	h *heldWrites
}

func (c heldConn) Write(b []byte) (int, error) {
	if c.h.armed.Load() && c.h.allowed.Add(-1) < 0 {
		<-c.h.free
	}
	return c.Conn.Write(b)
}

// scheduleOutbound is a schedule-mode twiddle2 outbound with a server that
// accepts its tunnel and reads each stream's destination.
func scheduleOutbound(t *testing.T, model tw.StartModel, hold *heldWrites) *Outbound {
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
		if hold != nil {
			hold.arm()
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
		})
	if err != nil {
		t.Fatal(err)
	}
	outbound := created.(*Outbound)
	t.Cleanup(func() { outbound.Close() })
	return outbound
}
