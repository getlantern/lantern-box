package metrics

import (
	"context"
	"hash/maphash"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getlantern/geo"
	semconv "github.com/getlantern/semconv"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/sagernet/sing-box/adapter"
	tun "github.com/sagernet/sing-tun"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	lbAdapter "github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/tracker/admission"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

const (
	rx ioAttr = "receive"
	tx ioAttr = "transmit"

	ccNa = "n/a"
)

type ioAttr string

var _ (adapter.ConnectionTracker) = (*MetricsTracker)(nil)

type MetricsTracker struct {
	ctx      context.Context
	cancel   context.CancelFunc
	interval time.Duration
	loopDone chan struct{}

	// live holds the attributes of every open identified connection, whose
	// byte counts the flush loop moves to proxy.io and proxy.destination.io.
	liveMu sync.Mutex
	live   map[*attributes]struct{}
	// releasing counts releases taken off live but not yet flushed, so
	// Close can wait for them; closed is set once Close has started waiting.
	releasing sync.WaitGroup
	closed    bool
}

// flushInterval is how often the bytes counted on open connections are added
// to proxy.io and proxy.destination.io. A connection's last bytes are added
// when it closes. Bytes reach the metrics at most this much later than with
// an add per read or write, well inside the OTel export interval.
var flushInterval = 5 * time.Second

func NewTracker(ctx context.Context) *MetricsTracker {
	ctx, cancel := context.WithCancel(ctx)
	t := &MetricsTracker{
		ctx:      ctx,
		cancel:   cancel,
		interval: flushInterval,
		loopDone: make(chan struct{}),
		live:     map[*attributes]struct{}{},
	}
	go t.flushLoop()
	return t
}

// Close stops the flush loop and adds the bytes counted on connections still
// open, and on connections closing, before it returns: call it after the
// connections' box has closed and before the meter provider shuts down.
func (t *MetricsTracker) Close() error {
	if t.cancel != nil {
		t.cancel()
		<-t.loopDone
	}
	t.liveMu.Lock()
	t.closed = true
	t.liveMu.Unlock()
	t.releasing.Wait()
	// The final sweep holds the lock, so a release that started after the
	// gate either published before it or finds its bytes added by it.
	t.liveMu.Lock()
	for a := range t.live {
		a.flush()
	}
	t.liveMu.Unlock()
	return nil
}

// TrackIO counts n bytes moved in direction d on the connection with attrs.
// It only adds to the connection's counter: the flush loop, or the
// connection's close, adds the counts to the metrics. Adding to the metrics
// on every read and write, through a channel to a single goroutine, cost a
// goroutine wakeup per packet and could stall the relay when that goroutine
// fell behind.
func (t *MetricsTracker) TrackIO(d ioAttr, n int, attrs *attributes) {
	attrs.pending[dirIndex(d)].Add(int64(n))
	// Bytes counted after the connection's final flush (a write finishing as
	// it closes) are added here; release sets released before it flushes, so
	// one of the two sees them.
	if attrs.released.Load() {
		attrs.flush()
	}
}

func dirIndex(d ioAttr) int {
	if d == tx {
		return 1
	}
	return 0
}

// register makes the flush loop add attrs' counts until release.
func (t *MetricsTracker) register(attrs *attributes) {
	t.liveMu.Lock()
	if t.live == nil {
		t.live = map[*attributes]struct{}{}
	}
	t.live[attrs] = struct{}{}
	t.liveMu.Unlock()
}

// release adds attrs' remaining counts and stops the flush loop adding them.
// Close waits for a release that started before it; one that starts after
// Close has stopped waiting publishes holding the live map's lock, which
// Close's final sweep takes, so whichever runs second finds the bytes
// already added and Close returns only after they are.
func (t *MetricsTracker) release(attrs *attributes) {
	t.liveMu.Lock()
	if t.closed {
		attrs.released.Store(true)
		attrs.flush()
		delete(t.live, attrs)
		t.liveMu.Unlock()
		return
	}
	delete(t.live, attrs)
	t.releasing.Add(1)
	t.liveMu.Unlock()
	attrs.released.Store(true)
	attrs.flush()
	t.releasing.Done()
}

func (t *MetricsTracker) flushLoop() {
	defer close(t.loopDone)
	tick := time.NewTicker(t.interval)
	defer tick.Stop()
	for {
		select {
		case <-t.ctx.Done():
			// Cancelled with the box's context rather than closed: add what
			// open connections have counted, so a shutdown that never reaches
			// Close loses nothing the meter provider can still export.
			t.flushAll()
			return
		case <-tick.C:
			t.flushAll()
		}
	}
}

func (t *MetricsTracker) flushAll() {
	t.liveMu.Lock()
	live := make([]*attributes, 0, len(t.live))
	for a := range t.live {
		live = append(live, a)
	}
	t.liveMu.Unlock()
	for _, a := range live {
		a.flush()
	}
}

// flush adds the bytes counted since the last flush to proxy.io and
// proxy.destination.io. The attribute sets are the connection's at flush
// time, as they were when the IO loop handled a report: a country looked up
// since counts for the bytes before it, and a packet connection that sent
// elsewhere counts as n/a.
func (a *attributes) flush() {
	for i, d := range [2]ioAttr{rx, tx} {
		n := a.pending[i].Swap(0)
		if n == 0 {
			continue
		}
		metrics.ProxyIO.Add(context.Background(), n, metric.WithAttributeSet(a.ioSet(d)))
		metrics.destinationIO.Add(context.Background(), n, metric.WithAttributeSet(a.destinationIOSet(d)))
	}
}

const (
	// deviceSpanTTL is how long a device's first connection suppresses the
	// device_id.connected span for its later connections.
	deviceSpanTTL = time.Hour
	// deviceSpanMaxDevices bounds the devices remembered; past it the least
	// recently seen are forgotten, and their next connection emits again.
	deviceSpanMaxDevices = 65536
)

// deviceSpans lets the device_id.connected span through once per device per
// deviceSpanTTL. The span marks a device's initial connection, which the API
// correlates with its proxy assignment; emitting it on every connection sent
// the collector one span per connection (~1,600/s on a busy phost), almost all
// of which were discarded downstream.
var deviceSpans = newDeviceSpanGate(deviceSpanMaxDevices, deviceSpanTTL)

// deviceSpanGate keys devices by a hash of their ID, because the ID comes from
// the client: storing it as is would let long IDs grow each entry without
// bound. A collision only suppresses one span.
type deviceSpanGate struct {
	mu   sync.Mutex
	seed maphash.Seed
	seen *expirable.LRU[uint64, struct{}]
}

func newDeviceSpanGate(size int, ttl time.Duration) *deviceSpanGate {
	return &deviceSpanGate{seed: maphash.MakeSeed(), seen: expirable.NewLRU[uint64, struct{}](size, nil, ttl)}
}

// first reports whether deviceID has not been seen within the TTL, and records
// it, so concurrent first connections from one device emit a single span. Get,
// unlike Contains, treats an expired entry as absent before the background
// cleanup removes it, and marks a returning device recently used (without
// extending its TTL) so it is not the next one evicted.
func (g *deviceSpanGate) first(deviceID string) bool {
	key := maphash.String(g.seed, deviceID)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, seen := g.seen.Get(key); seen {
		return false
	}
	g.seen.Add(key, struct{}{})
	return true
}

// emitDeviceConnectedSpan emits a correlation span for a
// device_id's connection to the proxy, to be correlated with the
// client's API proxy assignment to assess connectivity success rate
// and time-to-connect differences across connections.
func emitDeviceConnectedSpan(ctx context.Context, info clientcontext.ClientInfo) {
	tracer := otel.Tracer("lantern-box")
	_, span := tracer.Start(ctx, "device_id.connected")
	span.SetAttributes(
		semconv.ClientDeviceIDKey.String(info.DeviceID),
		semconv.ClientPlatformKey.String(info.Platform),
		semconv.ClientIsProKey.Bool(info.IsPro),
		semconv.GeoCountryISOCodeKey.String(info.CountryCode),
		semconv.ClientVersionKey.String(info.Version),
	)
	span.End()
}

func (t *MetricsTracker) RoutedConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) net.Conn {
	attrs, ok := connected(ctx, conn, metadata)
	if !ok {
		if admission.Refused(conn) {
			return conn
		}
		return newUnidentifiedConn(conn, metadata)
	}
	return NewConn(conn, attrs, t)
}

func (t *MetricsTracker) RoutedPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) N.PacketConn {
	attrs, ok := connected(ctx, conn, metadata)
	if !ok {
		if admission.Refused(conn) {
			return conn
		}
		return newUnidentifiedPacketConn(conn, metadata)
	}
	return NewPacketConn(conn, attrs, t)
}

// connected records a new connection from an identified client and returns its
// attributes. It reports false, recording nothing, if conn has no client info.
func connected(ctx context.Context, conn any, metadata adapter.InboundContext) (*attributes, bool) {
	info, ok := clientcontext.InfoFromConn(conn)
	if !ok {
		return nil, false
	}
	attrs := metadataToAttributes(metadata)
	attrs.client = &info
	if deviceSpans.first(info.DeviceID) {
		emitDeviceConnectedSpan(ctx, info)
	}
	metrics.conns.Add(context.Background(), 1, metric.WithAttributes(attrs.AsSlice()...))
	return attrs, true
}

func (t *MetricsTracker) Leave(duration int64, attrs *attributes) {
	a := attrs.AsSlice()
	metrics.duration.Record(context.Background(), duration, metric.WithAttributes(a...))
	metrics.conns.Add(context.Background(), -1, metric.WithAttributes(a...))
}

// recordGoodput records a session's download goodput (received bytes per
// second of connection lifetime) at close. It emits for every session that
// moved any bytes over a non-zero duration — there is NO byte floor.
//
// The floor used to be 1 MB, but the floored direction is the small
// client→proxy (upload / "receive") side, which averages ~22 KB/session in
// prod — ~45× under the old 1 MB floor. Only ~0.04% of sessions ever cleared
// it, so the floor erased the goodput signal for the ~99.96% of real (probe,
// connectivity-check, blocked-then-retry, small-page) traffic that dominates
// censored markets, and the bandit evaluator false-retired live challengers as
// "starved". Very short/tiny sessions do produce noisy per-second rates, but
// the evaluator compares per-(track, country) p50 medians, which are robust to
// that tail — so we keep the sample rather than drop, cap, or weight it.
//
// durationMs is the connection's open time; it includes idle periods, so this
// is a floor on true transfer speed — but both arms of a bandit experiment are
// measured identically, so it's a fair relative signal.
//
// The sample carries the track (point-attr key "track", not the resource attr
// "proxy.track") and network.io.direction='receive' as point (not resource)
// attributes, plus geo.country.iso_code via attrs.AsSlice(), so the evaluator
// can filter/group by track and country.
func (t *MetricsTracker) recordGoodput(rxBytes, durationMs int64, attrs *attributes) {
	if rxBytes <= 0 || durationMs <= 0 {
		return
	}
	goodput := float64(rxBytes) / (float64(durationMs) / 1000.0)
	metrics.sessionGoodput.Record(context.Background(), goodput, metric.WithAttributes(goodputAttrs(rx, attrs)...))
}

// downloadGoodputMinBytes is the least a session must send the client for a
// download goodput sample. A write returns once its bytes are buffered, in the
// protocol layers and the kernel's send buffer (several MiB once autotuned),
// so a session not much larger than those buffers reads faster than it was
// delivered; past them, writes wait on delivery and the rate follows it.
// Shapers also commonly let a connection burst at full speed before holding
// it to a lower rate, and a session that ends inside the burst says nothing
// about the rate a sustained download gets.
const downloadGoodputMinBytes = 8 << 20

// recordDownloadGoodput records the session's download goodput: bytes the proxy
// sent the client per second from the start of its first write to the end of
// its last, so idle time
// before and after (a keepalive, a multiplexed session waiting for requests)
// doesn't dilute it. It goes in the same histogram as recordGoodput, as
// network.io.direction='transmit', and only for sessions that sent at least
// downloadGoodputMinBytes; consumers filtering on 'receive' see no change.
func (t *MetricsTracker) recordDownloadGoodput(txBytes, windowNs int64, attrs *attributes) {
	if txBytes < downloadGoodputMinBytes || windowNs <= 0 {
		return
	}
	goodput := float64(txBytes) / (float64(windowNs) / float64(time.Second))
	metrics.sessionGoodput.Record(context.Background(), goodput, metric.WithAttributes(goodputAttrs(tx, attrs)...))
}

// goodputAttrs returns the goodput sample's attributes for direction d.
func goodputAttrs(d ioAttr, attrs *attributes) []attribute.KeyValue {
	// Copy into a slice sized for the extra elements rather than appending onto
	// AsSlice()'s result in place, so we never share a backing array with a
	// concurrent reporter.
	base := attrs.AsSlice()
	a := make([]attribute.KeyValue, 0, len(base)+2)
	a = append(a, base...)
	a = append(a,
		semconv.NetworkIODirectionKey.String(string(d)),
		// The evaluator filters `track IN [...]` and groups by `track` on the
		// bare, literal point-attribute key "track" (lantern-cloud
		// GoodputByStratum: filter + queryScalar groupKeys{"track", ...} +
		// series label s.labels["track"]). track is ALSO an OTEL resource attr,
		// but keyed "proxy.track" (semconv.ProxyTrackKey) and the metrics
		// pipeline doesn't expose resource attrs as queryable labels — so the
		// point attr must use the bare "track" key, NOT semconv.ProxyTrackKey.
		// (Mirrors http-proxy #675's attribute.String("track", ...).)
		attribute.String("track", metrics.track),
	)
	return a
}

type attributes struct {
	attrs   []attribute.KeyValue
	country atomic.Value                  // string
	network atomic.Pointer[clientNetwork] // proxy.io only; nil until looked up
	client  *clientcontext.ClientInfo
	// ioSets caches the proxy.io attribute set for each direction (rx, tx).
	// Building a set sorts and deduplicates its attributes, which is too
	// costly to repeat on every read and write.
	ioSets [2]atomic.Pointer[ioAttrSet]
	// destinationCountry is the destination's country (string), n/a until
	// looked up; destinationSets caches the proxy.destination.io sets.
	destinationCountry atomic.Value
	destinationSets    [2]atomic.Pointer[destinationAttrSet]
	// destination and destinationAddresses are the connection's destination as
	// routed, and destinationMixed is set once a packet connection sends to
	// another one (notePacketDestination).
	destination          M.Socksaddr
	destinationAddresses []netip.Addr
	destinationMixed     atomic.Bool
	// pending is the bytes counted in each direction (rx, tx) since the last
	// flush, and released is set once the connection has closed.
	pending  [2]atomic.Int64
	released atomic.Bool
}

// ioAttrSet is a cached proxy.io attribute set and the lookup results it was
// built from. The country and network are filled in asynchronously after the
// connection starts, so a set built before they land is rebuilt once they do.
type ioAttrSet struct {
	country string
	network *clientNetwork
	set     attribute.Set
}

// ioSet returns the proxy.io attribute set for direction d.
func (a *attributes) ioSet(d ioAttr) attribute.Set {
	i := 0
	if d == tx {
		i = 1
	}
	country, _ := a.country.Load().(string)
	network := a.network.Load()
	if c := a.ioSets[i].Load(); c != nil && c.country == country && c.network == network {
		return c.set
	}
	attrs := append(a.AsSlice(), semconv.NetworkIODirectionKey.String(string(d)))
	if a.client != nil {
		attrs = append(attrs, semconv.ClientDeviceIDKey.String(a.client.DeviceID))
	}
	// Left off when unknown, so a proxy without the ISP database
	// emits exactly the series it did before.
	if network != nil {
		if network.asn != "" {
			attrs = append(attrs, semconv.ClientAsnKey.String(network.asn))
		}
		if network.isp != "" {
			attrs = append(attrs, semconv.ClientISPKey.String(network.isp))
		}
	}
	set := attribute.NewSet(attrs...)
	a.ioSets[i].Store(&ioAttrSet{country: country, network: network, set: set})
	return set
}

func (a *attributes) AsSlice() []attribute.KeyValue {
	s := append(a.attrs,
		semconv.GeoCountryISOCodeKey.String(a.country.Load().(string)),
	)
	if a.client != nil {
		s = append(s,
			semconv.ClientPlatformKey.String(a.client.Platform),
			semconv.ClientIsProKey.Bool(a.client.IsPro),
			semconv.ClientVersionKey.String(a.client.Version),
		)
	}
	return s
}

func metadataToAttributes(metadata adapter.InboundContext) *attributes {
	attrs := &attributes{
		attrs: []attribute.KeyValue{
			semconv.NetworkProtocolNameKey.String(metadata.Protocol),
			semconv.ProxyInboundKey.String(lbAdapter.RedactHelperTags(metadata.Inbound)),
			semconv.ProxyInboundTypeKey.String(metadata.InboundType),
			semconv.ProxyOutboundKey.String(lbAdapter.RedactHelperTags(metadata.Outbound)),
		},
	}
	attrs.country.Store(ccNa)
	if _, ok := metrics.countryLookup.(geo.NoLookup); !ok {
		lookupClient(attrs, metadata.Source.IPAddr().IP)
	}
	requestDestinationCountry(attrs, metadata)
	return attrs
}

// lookupClient resolves the client's country, ASN and ISP into attrs before
// the connection carries any bytes. proxy.io labels each report with the
// country stored when it is counted, so a lookup that lands later counts the
// connection's first bytes as n/a.
func lookupClient(attrs *attributes, ip net.IP) {
	attrs.country.Store(metrics.countryLookup.CountryCode(ip))
	if _, ok := metrics.ispLookup.(geo.NoLookup); !ok {
		attrs.network.Store(&clientNetwork{
			asn: metrics.ispLookup.ASN(ip),
			isp: metrics.ispLookup.ISP(ip),
		})
	}
}

// RoutedFlow returns nil: L3-forwarded TUN flows carry no stream to wrap
// and never reach a proxy server.
func (t *MetricsTracker) RoutedFlow(ctx context.Context, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) tun.FlowTracker {
	return nil
}
