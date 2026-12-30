// Package admission keeps a proxy that is short of memory for the clients it
// has. Its Tracker watches memory and, when little is left, refuses the flows
// of clients that are not on the proxy yet. It never ends a flow it admitted:
// it counts flows and holds none.
package admission

import (
	"context"
	"hash/maphash"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	tun "github.com/sagernet/sing-tun"
	N "github.com/sagernet/sing/common/network"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

const (
	// maxFlowsPerDevice is how many flows one device may have open.
	maxFlowsPerDevice = 512
	// stayFor is how long a client still counts as on the proxy after its
	// last flow closed, so that one that reconnects gets in. lantern-cloud
	// goes on giving a device its proxy for up to an hour after it was last
	// seen (bandit.FullRouteStay); it must not be refused there meanwhile.
	stayFor = time.Hour
	// maxClients is how many clients are remembered before those without an
	// open flow are forgotten early: the names are the clients' to choose.
	maxClients = 100_000
)

// client is a device or a source address with a flow open, or one closed
// within stayFor.
type client struct {
	flows int
	left  time.Time // when flows became zero
}

func (c *client) gone(now time.Time) bool { return c.flows == 0 && now.Sub(c.left) > stayFor }

// Tracker counts the open flows of each client and refuses new ones. Add it to
// the router after the clientcontext Manager, whose client info it reads, and
// before the trackers that must not count a refused flow as a client's.
type Tracker struct {
	enabled  func() bool
	log      log.ContextLogger
	refusals metric.Int64Counter

	enforce  atomic.Bool  // enabled, as of the last sample
	door     atomic.Int32 // the doorState flows are admitted by
	reported atomic.Int32 // the doorState lantern-cloud is told

	mu      sync.Mutex
	seed    maphash.Seed
	clients map[uint64]*client // by the hash of their name
}

var _ adapter.ConnectionTracker = (*Tracker)(nil)

// New returns a Tracker that runs until ctx is done. It refuses nothing while
// enabled returns false.
func New(ctx context.Context, enabled func() bool, logger log.ContextLogger) *Tracker {
	if err := disableHugePages(); err != nil {
		logger.Warn("admission: could not turn huge pages off; the proxy may stay closed to new clients after its load is gone: ", err)
	}
	t := newTracker(enabled, logger)
	go t.watch(ctx)
	return t
}

func newTracker(enabled func() bool, logger log.ContextLogger) *Tracker {
	t := &Tracker{enabled: enabled, log: logger, refusals: noop.Int64Counter{}, seed: maphash.MakeSeed(), clients: make(map[uint64]*client)}
	if c, err := otel.Meter("lantern-box").Int64Counter("proxy.admission.refusals", metric.WithDescription("New flows refused, by reason")); err == nil {
		t.refusals = c
	}
	return t
}

// admit counts a flow in under each of its names, or refuses it.
//
// A flow belongs to the device its client info names or, without one, to its
// source address. A device keeps its address on the proxy too, and its address
// keeps it there: an idle client's connectivity checks carry no client info.
func (t *Tracker) admit(ctx context.Context, conn any, metadata adapter.InboundContext, now time.Time) (release func(), ok bool) {
	names := []uint64{maphash.String(t.seed, sourceName(metadata.Source.Addr))}
	info, _ := clientcontext.InfoFromConn(conn)
	if info.DeviceID != "" {
		names = append(names, maphash.String(t.seed, "device:"+info.DeviceID))
	}
	state := doorState(t.door.Load())

	t.mu.Lock()
	c := t.clients[names[len(names)-1]]
	known := slices.ContainsFunc(names, func(name uint64) bool {
		c := t.clients[name]
		return c != nil && !c.gone(now)
	})
	refused := ""
	switch {
	case state == closedToAll:
		refused = "full"
	case state == closedToNew && !known:
		refused = "door_closed"
	case t.enforce.Load() && info.DeviceID != "" && c != nil && c.flows >= maxFlowsPerDevice:
		refused = "device_limit"
	default:
		for _, name := range names {
			if t.clients[name] == nil {
				t.clients[name] = &client{}
			}
			t.clients[name].flows++
		}
	}
	t.mu.Unlock()

	if refused != "" {
		t.refusals.Add(ctx, 1, metric.WithAttributes(attribute.String("proxy.admission.reason", refused)))
		return nil, false
	}
	// Once: the router closes a relayed connection more than once.
	return sync.OnceFunc(func() { t.release(names, time.Now()) }), true
}

func (t *Tracker) release(names []uint64, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range names {
		c := t.clients[name]
		c.flows--
		c.left = now
	}
}

// forgetGone drops the clients that have left.
func (t *Tracker) forgetGone(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	crowded := len(t.clients) > maxClients
	for name, c := range t.clients {
		if c.gone(now) || crowded && c.flows == 0 {
			delete(t.clients, name)
		}
	}
}

// sourceName is an IPv4 address, or the /64 of an IPv6 one, which is one
// client's to choose addresses from.
func sourceName(addr netip.Addr) string {
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		prefix, _ := addr.Prefix(64)
		addr = prefix.Addr()
	}
	return "source:" + addr.String()
}

// RoutedConnection counts a stream flow in, or closes conn and returns a
// connection on which the relay ends at once.
func (t *Tracker) RoutedConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) net.Conn {
	release, ok := t.admit(ctx, conn, metadata, time.Now())
	if !ok {
		go conn.Close() // it can wait for the client
		return &refusedConn{conn}
	}
	return &flowConn{conn, release}
}

// RoutedPacketConnection is RoutedConnection for a packet flow.
func (t *Tracker) RoutedPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) N.PacketConn {
	release, ok := t.admit(ctx, conn, metadata, time.Now())
	if !ok {
		go conn.Close()
		return &refusedPacketConn{conn}
	}
	return &flowPacketConn{conn, release}
}

// RoutedFlow returns nil: L3-forwarded TUN flows never reach a proxy server.
func (t *Tracker) RoutedFlow(context.Context, adapter.InboundContext, adapter.Rule, adapter.Outbound) tun.FlowTracker {
	return nil
}
