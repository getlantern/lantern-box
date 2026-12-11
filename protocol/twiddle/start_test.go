package twiddle

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/sagernet/sing-box/log"
	boxoption "github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"

	tw "github.com/getlantern/twiddle"
	"github.com/getlantern/twiddle/shapingmodel"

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
func TestProbeDialWaitsForTheStartSchedule(t *testing.T) {
	model, err := shapingmodel.Default()
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range []bool{true, false} {
		t.Run(map[bool]string{true: "probe", false: "traffic"}[probe], func(t *testing.T) {
			// A schedule can end before a dial that did not wait for it
			// returns, so a probe is tried more than once.
			for range map[bool]int{true: 3, false: 1}[probe] {
				probeDialOnce(t, model, probe)
			}
		})
	}
}

// probeDialOnce dials a new schedule-mode tunnel, as a probe or not, and
// checks whether the dial waited for the start schedule.
func probeDialOnce(t *testing.T, model tw.StartModel, probe bool) {
	outbound := scheduleOutbound(t, model)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if probe {
		ctx = lAdapter.ContextWithProbe(ctx)
	}
	stream, err := outbound.DialContext(ctx, "tcp", M.ParseSocksaddr("example.com:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	done, stop := context.WithCancel(context.Background())
	stop()
	ended := outbound.conn.WaitStart(done) == nil
	if probe && !ended {
		t.Fatal("a probe's dial returned during the start schedule")
	}
	if !probe && ended {
		t.Skip("the schedule ended before the dial returned, so this shows nothing")
	}
}

// scheduleOutbound is a schedule-mode twiddle2 outbound with a server that
// accepts its tunnel and reads each stream's destination.
func scheduleOutbound(t *testing.T, model tw.StartModel) *Outbound {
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
		conn, err := tw.Server(raw, tw.ServerConfig{
			TicketKey: key, Cover: cover, Replay: tw.NewReplayCache(8, 0),
			StartShaping: model, StartMode: tw.StartSchedule,
		})
		if err != nil {
			raw.Close()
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
		})
	if err != nil {
		t.Fatal(err)
	}
	outbound := created.(*Outbound)
	t.Cleanup(func() { outbound.Close() })
	return outbound
}
