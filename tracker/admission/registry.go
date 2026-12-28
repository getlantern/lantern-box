// Package admission bounds what one client holds on a proxy. Its Registry is
// a sing-box connection tracker that registers every routed flow under the
// client's device ID, when the flow's client info names one, and under its
// source address. It caps the flows of one device, of one source address and
// of the clients that name no device, refuses new clients on demand and sheds
// the least recently active flows when asked to free memory.
//
// A flow is identified if its client info holds a device ID that is not
// empty. Every other flow is unidentified, also one whose client info says
// only what platform or version the client is: that names no client.
//
// A flow is stalled while its data has nowhere to go: what its client sent
// has been read and its destination has not taken it, or a write to its
// client has not returned. Such a flow is what holds a proxy's memory when a
// peer stops reading, and wherever the registry chooses a flow to end, among
// the flows it chooses from one that has been stalled for five seconds goes
// before any other. Which flows those are differs: see Limits for the caps,
// AdmitMode and Shed. A packet flow is seen as stalled only on some of the
// paths the router relays it by: see Limits.StallTimeoutSeconds.
//
// The registry reaches a flow until its client's connection is closed, and
// only a full close removes the flow: one the router half-closes, as it does
// at the clean end of a download where the connection can be half-closed,
// stays registered. Where the connection cannot be, the router closes it,
// and what is left of the relay, which may still hold data of the client's
// for a destination that has stopped reading, is the router's, as it is
// without the registry.
//
// Add the Registry to the router last, after the clientcontext Manager, whose
// client info it reads, and after the trackers that account for a flow's
// traffic. Its wrapper is then the outermost: the one the router reports the
// flow's destination connection to, and the one from which closing the
// client's connection runs through every other tracker's wrapper.
package admission

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	F "github.com/sagernet/sing/common/format"
	N "github.com/sagernet/sing/common/network"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

var _ adapter.ConnectionTracker = (*Registry)(nil)

// Limits bounds what one client may hold. A flow whose client info names a
// device (a ClientInfo.DeviceID that is not empty) is identified and belongs
// to that device; any other flow, with client info or without, is
// unidentified and belongs to its source: its IPv4 address or the /64 of its
// IPv6 address. Zero for a count means unlimited.
//
// A new flow that takes its device, its source, its address or the process
// past a cap that is enforced has that cap end a flow already open, whatever
// the admit mode: one new flow can end one flow for each cap it meets full.
// The cap of a device or of a source ends a flow of that device or source.
// MaxFlowsPerAddress and MaxUnidentifiedFlows end a flow of whichever client
// holds the one they pick, which need not be the new flow's.
//
// Each cap picks among certain flows only:
//
//   - MaxFlowsPerDevice among the device's stream flows, and
//     MaxPacketFlowsPerDevice among its packet flows;
//   - MaxFlowsPerSource among the source's unidentified flows of the new
//     flow's kind, stream or packet, and among those of the other kind only
//     if it has none of that kind;
//   - MaxFlowsPerAddress likewise among the address's flows of the new
//     flow's kind, identified or not, before those of the other kind;
//   - MaxUnidentifiedFlows among the flows of one source of those that hold
//     about the most unidentified flows, and of a source holding more than
//     64 among 64 of them. If every flow it looks at there is already being
//     ended, it takes one of the first source it finds that has one to end.
//
// The sources that hold about the most, there and in AdmitByReplacement, as
// the devices do there, are those in the highest group that has any, the
// sources being grouped by how many flows they hold: one, two or three,
// four to seven, and so on by powers of two. Any source of that group can be
// the one a flow is taken from, so a source of two flows can lose one while
// a source of three is left alone, and beside a source of four one of three
// loses none. A source in that group holds more than half as many flows as
// the one that holds the most.
//
// MaxUnidentifiedFlows, enforced, is exact for a process that is within it:
// while it is set unidentified flows are admitted one at a time, and each
// one that takes the process past it has one flow ended, so the process
// stays within it. A process already past it, the cap having been lowered
// below what is open or not having been enforced, is taken no further past
// it by a new flow. It can be brought nearer: a new flow for which its
// source's cap or its address's ends an unidentified flow has the process's
// cap end another, if the process is still past it. It is the one cap that
// can refuse the new flow instead: it does when there is no other flow to
// end, which is so only while every one of them is already being ended by
// something else and is still counted. That refusal is counted under
// proxy.admission.refusals with the cap's reason.
//
// Among those it picks one that has been stalled for five seconds, if there
// is one, the longest stalled first, and otherwise the least recently
// active. So a stream in use can be ended for a new stream while a packet
// flow of the same client sits idle or stalled.
//
// The two timeouts end a flow only while it is registered, which it is until
// its client's connection is fully closed: a connection the router
// half-closes at the clean end of a download keeps its flow, and one it has
// to close there, for want of a half-close, takes the flow with it, though
// the relay may still hold data of the client's for a destination that has
// stopped reading, and is then the router's alone.
//
// IdleTimeoutSeconds ends a flow that has moved no data to or from its
// client for that long, zero for never. It is what ends a flow whose client
// has gone while the router's relay waits on a destination that neither
// reads nor answers, which nothing else does. Activity is what the client
// sent that reached the destination and what was written to the client: a
// flow whose destination has stopped reading shows none, though its client
// keeps its window full, and ends; a flow downloading slowly shows its
// writes and stays. A flow that is open and quiet by design, such as a push
// connection between two heartbeats, ends too, so the timeout must not be
// shorter than the longest interval at which the clients' applications are
// expected to send or receive something. It is at least 60 when set.
//
// StallTimeoutSeconds ends a flow whose data has had nowhere to go for that
// long, zero for never: data the client sent that the destination has not
// taken, or a write to the client that has not returned, without a break.
// That is a destination or a client that has stopped reading while the other
// side goes on sending, and it is the flow that holds memory: what the
// sender has sent since queues up in the proxy. Unlike IdleTimeoutSeconds it
// never ends a quiet connection, which has no data waiting, whatever the
// time since it last moved any. Nor does it end a transfer that moves, at
// whatever rate: every write that returns ends the stall, and the next write
// begins a new one. It is at least 30 when set.
//
// It sees every stream flow. A packet flow it sees only while the router's
// relay reads and writes the flow through the registry's wrapper, and that
// is not up to the registry: the relay does so when it has a wrapper of its
// own above the registry's that it does not unwrap, as the one it puts on a
// flow to give it a UDP timeout, where the flow's connection does not
// already keep that timeout itself. A relay that reaches the registry's
// wrapper directly unwraps it and goes to the connection beneath, where the
// registry is told of a packet when it has been written and of nothing
// before. Such a packet flow is never stalled, for this timeout, for the
// gauge proxy.admission.stalled_flows or for the choice of a flow to end,
// and is left to IdleTimeoutSeconds; nothing reports which packet flows are
// relayed which way.
//
// What it does end is a receiver so slow that one write does not return in
// that time. The relay writes what one read gave it, up to 64 KiB (32 KiB at
// the start of a flow), so with the timeout at its minimum that is a
// receiver taking less than 1 or 2 KiB a second for half a minute, with its
// buffers and the proxy's full the whole time.
//
// A write that the datacap tracker holds back, for a device over its data
// cap, is not a stall, however long the throttle holds it: the registry is
// told of the wait by the tracker's wrapper, and does not count it. The
// client of such a device that stops reading is still found: for a stream,
// whose write is held back after the client has taken it, in the next
// write; for a packet, which is held back first, from the moment the
// throttle lets it go.
type Limits struct {
	Enforce                 bool `json:"enforce"`                     // false: count and report only
	MaxFlowsPerDevice       int  `json:"max_flows_per_device"`        // stream flows
	MaxPacketFlowsPerDevice int  `json:"max_packet_flows_per_device"` // packet (UDP) flows
	MaxFlowsPerSource       int  `json:"max_flows_per_source"`        // unidentified flows per source, stream+packet
	MaxFlowsPerAddress      int  `json:"max_flows_per_address"`       // all flows per source address (IPv4 address or IPv6 /64), identified or not, stream+packet
	MaxUnidentifiedFlows    int  `json:"max_unidentified_flows"`      // unidentified flows, whole process
	IdleTimeoutSeconds      int  `json:"idle_timeout_s"`              // seconds without client-side data after which a flow is ended; 0: never, otherwise 60 to 86400
	StallTimeoutSeconds     int  `json:"stall_timeout_s"`             // seconds for which a flow's data has had nowhere to go after which it is ended; 0: never, otherwise 30 to 86400. Stream flows, and packet flows relayed through the registry's wrapper
}

// Validate reports a count below zero and a timeout that is set and outside
// its range.
func (l Limits) Validate() error {
	for _, c := range []struct {
		name  string
		value int
	}{
		{"max_flows_per_device", l.MaxFlowsPerDevice},
		{"max_packet_flows_per_device", l.MaxPacketFlowsPerDevice},
		{"max_flows_per_source", l.MaxFlowsPerSource},
		{"max_flows_per_address", l.MaxFlowsPerAddress},
		{"max_unidentified_flows", l.MaxUnidentifiedFlows},
	} {
		if c.value < 0 {
			return errors.New("admission: " + c.name + " must not be negative")
		}
	}
	if l.IdleTimeoutSeconds != 0 && (l.IdleTimeoutSeconds < minIdleTimeoutSeconds || l.IdleTimeoutSeconds > maxTimeoutSeconds) {
		return fmt.Errorf("admission: idle_timeout_s must be 0 or from %d to %d", minIdleTimeoutSeconds, maxTimeoutSeconds)
	}
	if l.StallTimeoutSeconds != 0 && (l.StallTimeoutSeconds < minStallTimeoutSeconds || l.StallTimeoutSeconds > maxTimeoutSeconds) {
		return fmt.Errorf("admission: stall_timeout_s must be 0 or from %d to %d", minStallTimeoutSeconds, maxTimeoutSeconds)
	}
	return nil
}

// ticks returns seconds of a timeout, which Validate has held to its range,
// in clock ticks.
func ticks(seconds int) int64 {
	return int64(seconds) * int64(time.Second/clockInterval)
}

// Stats is a snapshot of what the registry holds.
type Stats struct {
	Flows              int // open flows, stream and packet
	PacketFlows        int // open packet flows
	Devices            int // devices with an open flow
	UnidentifiedFlows  int // open flows that name no device, stream and packet
	Sources            int // source addresses with an open unidentified flow
	Addresses          int // source addresses with an open flow of any kind
	MaxFlowsOneKey     int // flows held by the busiest device or source
	MaxFlowsOneAddress int // flows from the busiest source address, identified or not
	StalledFlows       int // flows stalled for five seconds or more when the sweep last visited them, each within the last ten seconds; of packet flows only those relayed through the registry's wrapper (see Limits.StallTimeoutSeconds)
}

const (
	shardCount = 64

	// clockInterval is the resolution of a flow's activity time.
	clockInterval = time.Second

	// capLogInterval is the least time, in clock ticks, between two log
	// lines about one device or address at a cap.
	capLogInterval = int64(time.Minute / clockInterval)

	// capLogLines is how many such lines the process logs per
	// capLogInterval, whatever the number of devices and addresses.
	capLogLines = 10

	// minIdleTimeoutSeconds is the shortest idle timeout Validate accepts.
	minIdleTimeoutSeconds = 60

	// minStallTimeoutSeconds is the shortest stall timeout Validate accepts.
	minStallTimeoutSeconds = 30

	// maxTimeoutSeconds is the longest idle or stall timeout Validate
	// accepts: a day. A longer one is a mistake, not a setting.
	maxTimeoutSeconds = 24 * 60 * 60

	// idleSweepTicks is the number of clock ticks over which the sweep
	// visits every flow once, a part of them each tick. A flow is ended
	// within that long of reaching the idle timeout or the stall timeout.
	idleSweepTicks = 10
)

type flowKind uint8

const (
	streamFlow flowKind = iota
	packetFlow
)

// The classes of flow an address holds.
const (
	identifiedClass = iota
	unidentifiedClass
)

// capLogMark is when a device or address last had a log line about a cap.
type capLogMark struct {
	logged bool
	at     int64
}

// due reports whether a line is due now, and records it as written.
func (m *capLogMark) due(now int64) bool {
	if m.logged && now-m.at < capLogInterval {
		return false
	}
	m.logged, m.at = true, now
	return true
}

// deviceState is the open flows of one device, guarded by its shard's lock.
// It is in the shard's map exactly while it holds a flow.
type deviceState struct {
	sh     *devShard
	id     string
	flows  [2][]*flow // by flowKind
	capLog capLogMark
	scan   int      // where sampleLeastActive goes on among the flows
	rank   rankNode // the device's place among the devices ranked by flows
}

func (d *deviceState) total() int {
	return len(d.flows[streamFlow]) + len(d.flows[packetFlow])
}

func (d *deviceState) add(f *flow) {
	f.dev = d
	f.devIdx = int32(len(d.flows[f.kind]))
	d.flows[f.kind] = append(d.flows[f.kind], f)
}

func (d *deviceState) remove(f *flow) {
	s := d.flows[f.kind]
	last := len(s) - 1
	s[f.devIdx] = s[last]
	s[f.devIdx].devIdx = f.devIdx
	s[last] = nil
	d.flows[f.kind] = s[:last]
	f.devIdx = -1
}

// addrState is the open flows from one source address, guarded by its
// shard's lock. It is in the shard's map exactly while it holds a flow. Its
// unidentified flows are those of the source the address is.
type addrState struct {
	sh    *addrShard
	addr  netip.Addr
	flows [2][2][]*flow // by class, then flowKind

	sourceCapLog capLogMark
	addrCapLog   capLogMark
	scan         int // where sampleLeastActive goes on among the unidentified flows

	rank rankNode // the address's place among the sources ranked by unidentified flows
}

func (a *addrState) unidentified() int {
	return len(a.flows[unidentifiedClass][streamFlow]) + len(a.flows[unidentifiedClass][packetFlow])
}

func (a *addrState) total() int {
	return len(a.flows[identifiedClass][streamFlow]) + len(a.flows[identifiedClass][packetFlow]) + a.unidentified()
}

func (a *addrState) add(f *flow) {
	list := &a.flows[f.class()][f.kind]
	f.addr = a
	f.addrIdx = int32(len(*list))
	*list = append(*list, f)
}

func (a *addrState) remove(f *flow) {
	list := &a.flows[f.class()][f.kind]
	s := *list
	last := len(s) - 1
	s[f.addrIdx] = s[last]
	s[f.addrIdx].addrIdx = f.addrIdx
	s[last] = nil
	*list = s[:last]
	f.addrIdx = -1
}

type devShard struct {
	mu      sync.Mutex
	devices map[string]*deviceState
}

type addrShard struct {
	mu        sync.Mutex
	addresses map[netip.Addr]*addrState
}

// flow is one registered flow. It is embedded in the connection wrapper the
// router relays through, so registering a flow allocates nothing else.
//
// An identified flow is listed under its device and under its address, an
// unidentified one under its address only. The two lists have their own
// locks, never held together: whoever sets claimed owns the flow's removal
// from both.
type flow struct {
	reg *Registry
	// closer is the client's connection as the registry got it: the
	// wrappers of the trackers before it, down to the inbound's connection.
	closer io.Closer
	// remote is the connection to the flow's destination, once the router
	// has reported it, guarded by remoteMu.
	remoteMu sync.Mutex
	remote   io.Closer
	// active is the registry clock when the flow last moved data.
	active atomic.Int64
	// claimed is set once, by whoever ends the flow.
	claimed atomic.Bool
	// settled is set once admit is done with the flow. A flow is listed
	// before that, so a cap can end it before that: it then ends a flow
	// for which nothing has given way yet, which makes no room for the
	// flow the cap ended it for.
	settled atomic.Bool
	// upload and download say whether the flow's data has somewhere to go,
	// in each direction: see stalledSince. Each is zero or, above zero, one
	// more than the registry clock when what it says began.
	//
	// upload is set while data read from the client has not gone on to the
	// destination: from the read that delivered it to the next read, which
	// the relay comes to only when it has written the data on.
	//
	// download is set while a write to the client has not returned. It is
	// below zero while the datacap tracker holds that write back, for a
	// device over its data cap: a write is not stalled while it is held
	// back, and when it is let go download starts over, because the time
	// the write took until then was not its client's doing.
	upload   atomic.Int64
	download atomic.Int64
	// flags holds the flag* bits.
	flags atomic.Uint32

	// Set before the flow is listed anywhere, then constant. seq orders
	// flows by admission.
	devSh      *devShard
	addrSh     *addrShard
	seq        uint64
	kind       flowKind
	identified bool

	// dev and devIdx are guarded by devSh.mu, addr and addrIdx by addrSh.mu.
	// An index is the flow's place in its list, or -1 while it is in none.
	dev     *deviceState
	addr    *addrState
	devIdx  int32
	addrIdx int32
}

func (f *flow) init(r *Registry, closer io.Closer, kind flowKind) {
	f.reg, f.closer, f.kind = r, closer, kind
	f.devIdx, f.addrIdx = -1, -1
}

func (f *flow) class() int {
	if f.identified {
		return identifiedClass
	}
	return unidentifiedClass
}

// touch records activity. The clock changes once a second, so all but the
// first call in a second only read.
func (f *flow) touch() {
	if now := f.reg.now.Load(); f.active.Load() != now {
		f.active.Store(now)
	}
}

// count is a sing count function: sing's copy loop calls it with the bytes it
// moved when it relays a packet flow through the connection beneath the
// wrapper.
func (f *flow) count(int64) { f.touch() }

// The four calls below are the flow's part in every read and write the relay
// does through its wrapper. Each is a few atomic operations.

// The bits of flow.flags.
const (
	// flagIdleCounted and flagStallCounted are set once the sweep has
	// counted the flow as one it would have ended, as idle or as stalled,
	// with the limits not enforced.
	flagIdleCounted uint32 = 1 << iota
	flagStallCounted
)

// flagOnce sets a bit of the flow's flags and reports whether it was this
// call that set it.
func (f *flow) flagOnce(bit uint32) bool {
	return f.flags.Load()&bit == 0 && f.flags.Or(bit)&bit == 0
}

// readBegins is called before a read from the client. The relay reads again
// only when it has written on what the last read gave it, so nothing of the
// client's is waiting for the destination any more.
func (f *flow) readBegins() {
	f.upload.Store(0)
}

// readReturned is called after a read from the client, with whether it
// returned data, which is from then on its way to the destination.
func (f *flow) readReturned(delivered bool) {
	if !delivered {
		return
	}
	now := f.reg.now.Load()
	if f.active.Load() != now {
		f.active.Store(now)
	}
	f.upload.Store(now + 1)
}

// writeBegins is called before a write to the client, and again whenever the
// write is known to have made progress.
func (f *flow) writeBegins() {
	f.download.Store(f.reg.now.Load() + 1)
}

// writeReturned is called after a write to the client, with whether it moved
// data.
func (f *flow) writeReturned(moved bool) {
	f.download.Store(0)
	if moved {
		f.touch()
	}
}

// throttleObserved is a connection that tells of the throttle waits of its
// writes, as the datacap tracker's wrappers do.
type throttleObserved interface {
	ObserveThrottle(observer func(waiting bool))
}

// observeThrottle has the flow told of the throttle waits of its writes, if
// a wrapper of conn, the client's connection as the registry got it, tells
// of them. It is called once, before the flow's connection is returned to
// the router.
func (f *flow) observeThrottle(conn any) {
	if observed, ok := common.Cast[throttleObserved](conn); ok {
		observed.ObserveThrottle(f.throttleWait)
	}
}

// throttleWait is called when a write to the client begins to wait on the
// datacap throttle, and when that wait is over. It does nothing for a write
// that did not go through the flow's wrapper, which has no time to keep.
func (f *flow) throttleWait(waiting bool) {
	down := f.download.Load()
	switch {
	case down == 0:
	case waiting:
		f.download.Store(-1)
	default:
		// The write goes on from here, or returns.
		f.download.Store(f.reg.now.Load() + 1)
	}
}

// notStalled is what stalledSince returns for a flow that is not stalled. It
// is later than any clock value.
const notStalled = math.MaxInt64

// stalledSince returns the registry clock since when the flow has been
// stalled: data of its client's has been waiting for its destination to take
// it, or a write to its client has not returned, without a break. It is the
// earlier of the two if both are so. It returns notStalled if neither is.
//
// A flow whose data moves, however slowly, is stalled for no longer than one
// write takes: each write that returns ends a stall and the next begins a
// new one. A flow that moves no data at all is idle, not stalled. Nor is a
// write stalled that the datacap throttle holds back: that one waits for
// the proxy, not for its client.
func (f *flow) stalledSince() int64 {
	since := int64(notStalled)
	if up := f.upload.Load(); up > 0 {
		since = up - 1
	}
	if down := f.download.Load(); down > 0 && down-1 < since {
		since = down - 1
	}
	return since
}

// stalledAge is how long, in clock ticks, a flow has been stalled when it
// is given up before the flows that are merely idle: by Shed, in exchange
// for a new flow, and by a cap.
const stalledAge = int64(5 * time.Second / clockInterval)

// standing is where a flow stands when one is to be given up: among the
// flows stalled for stalledAge, which go first, or among the rest, and at
// is since when it has been stalled or when it was last active.
type standing struct {
	stalled bool
	at      int64
}

func (f *flow) standing(now int64) standing {
	if since := f.stalledSince(); now-since >= stalledAge {
		return standing{stalled: true, at: since}
	}
	return standing{at: f.active.Load()}
}

// before reports whether a flow that stands at s is given up before one that
// stands at o: a stalled flow before one that is not, and otherwise the one
// stalled, or without activity, for longer.
func (s standing) before(o standing) bool {
	if s.stalled != o.stalled {
		return s.stalled
	}
	return s.at < o.at
}

// spare reports whether a flow that stands at s is one its own device or
// source gives up for a new flow: stalled, or idle for replaceOwnIdleAge.
func (s standing) spare(now int64) bool {
	return s.stalled || now-s.at >= replaceOwnIdleAge
}

// setRemote records the connection to the flow's destination. It reports
// false, recording nothing, if the flow has already ended: whoever ended it
// can no longer be relied on to close remote.
func (f *flow) setRemote(remote io.Closer) bool {
	f.remoteMu.Lock()
	defer f.remoteMu.Unlock()
	if f.claimed.Load() {
		return false
	}
	f.remote = remote
	return true
}

// abort closes both sides of a flow the registry ended. The router's relay
// can have both of its goroutines waiting on the destination, one to write
// what the client sent and one to read, so closing the client's side alone
// would wake neither: the destination's side is closed first.
func (f *flow) abort() {
	f.remoteMu.Lock()
	remote := f.remote
	f.remote = nil
	f.remoteMu.Unlock()
	if remote != nil {
		abort(remote)
	}
	abort(f.closer)
}

// errFlowEnded is what the router is told of a destination connection that
// arrives for a stream flow the registry has ended.
var errFlowEnded = fmt.Errorf("admission: flow ended before its destination connected: %w", net.ErrClosed)

// storeMax sets v to x if v is less.
func storeMax(v *atomic.Int64, x int64) {
	for {
		cur := v.Load()
		if cur >= x || v.CompareAndSwap(cur, x) {
			return
		}
	}
}

// release removes the flow from the registry when its connection closes. It
// reports false if the flow was already removed.
func (f *flow) release() bool {
	if !f.claimed.CompareAndSwap(false, true) {
		return false
	}
	f.reg.unlink(f)
	return true
}

// leastActive returns the flow in lists to give up first, and where it
// stands, or nil if there is none: the one stalled for the longest, if any
// has been for stalledAge, and otherwise the least recently active, the
// oldest of those that tie. It passes over except and over claimed flows.
func leastActive(except *flow, now int64, lists ...[]*flow) (victim *flow, at standing) {
	for _, list := range lists {
		for _, f := range list {
			if f == except || f.claimed.Load() {
				continue
			}
			s := f.standing(now)
			if victim == nil || s.before(at) || s == at && f.seq < victim.seq {
				victim, at = f, s
			}
		}
	}
	return victim, at
}

// claimLeastActive claims and returns the flow leastActive chooses in lists,
// or nil if there is none to claim. It passes over except.
func claimLeastActive(except *flow, now int64, lists ...[]*flow) *flow {
	for {
		victim, _ := leastActive(except, now, lists...)
		if victim == nil || victim.claimed.CompareAndSwap(false, true) {
			return victim
		}
	}
}

// scanLimit is the most flows of one device or source that are looked at to
// choose the one to end where nothing bounds how many it holds: with no cap
// of its own, a device or source can hold most of the proxy's flows, and the
// choice is made under its shard's lock for every flow that arrives.
const scanLimit = 64

// sampleLeastActive is leastActive over at most scanLimit of the flows in
// lists: the ones from *scan on, in the order of the lists and around to
// their start. It moves *scan past them, so that successive calls go through
// all the flows.
func sampleLeastActive(except *flow, now int64, scan *int, lists ...[]*flow) (victim *flow, at standing) {
	total := 0
	for _, list := range lists {
		total += len(list)
	}
	if total <= scanLimit {
		return leastActive(except, now, lists...)
	}
	start := *scan % total
	*scan = (start + scanLimit) % total
	list, i := 0, start
	for i >= len(lists[list]) {
		i -= len(lists[list])
		list++
	}
	for range scanLimit {
		for i >= len(lists[list]) {
			list, i = (list+1)%len(lists), 0
		}
		f := lists[list][i]
		i++
		if f == except || f.claimed.Load() {
			continue
		}
		s := f.standing(now)
		if victim == nil || s.before(at) || s == at && f.seq < victim.seq {
			victim, at = f, s
		}
	}
	return victim, at
}

// claimSampled claims and returns the flow sampleLeastActive chooses, or nil
// if it finds none to claim.
func claimSampled(except *flow, now int64, scan *int, lists ...[]*flow) *flow {
	for {
		victim, _ := sampleLeastActive(except, now, scan, lists...)
		if victim == nil || victim.claimed.CompareAndSwap(false, true) {
			return victim
		}
	}
}

// claimSampledSpare is claimSampled for a flow its own device or source can
// spare: it returns nil if the flow sampleLeastActive chooses is neither
// stalled nor idle.
func claimSampledSpare(now int64, scan *int, lists ...[]*flow) *flow {
	for {
		victim, at := sampleLeastActive(nil, now, scan, lists...)
		if victim == nil || !at.spare(now) {
			return nil
		}
		if victim.claimed.CompareAndSwap(false, true) {
			return victim
		}
	}
}

// Registry is the tracker. Create it with New.
type Registry struct {
	// log has the registry's logger, which nothing else calls: see warn.
	log     *warnings
	limits  atomic.Pointer[Limits]
	mode    atomic.Int32 // an AdmitMode
	victims victimQueue
	now     atomic.Int64
	seq     atomic.Uint64
	seed    maphash.Seed
	devices [shardCount]devShard
	addrs   [shardCount]addrShard
	// The devices ranked by their flows, and the sources by their
	// unidentified flows.
	deviceRank keyRank
	sourceRank keyRank
	heaviest   heaviestLimiter
	counters   counters
	closers    closerPool

	flows       atomic.Int64
	packetFlows atomic.Int64
	// The most open flows, and the most flows of one device or source, seen
	// at an admission since the gauges were last collected.
	peakFlows    atomic.Int64
	peakKeyFlows atomic.Int64
	deviceCount  atomic.Int64
	unidentified atomic.Int64
	// processCapMu is held over the admission of an unidentified flow while
	// MaxUnidentifiedFlows is set: see admitUnidentified. It is taken
	// before every other lock of the registry, and by nothing that ends a
	// flow.
	processCapMu  sync.Mutex
	sourceCount   atomic.Int64
	addressCount  atomic.Int64
	capLogMu      sync.Mutex
	capLogWritten int // lines in the current interval
	capLogDropped int // lines the process-wide limit dropped in it

	shedMu sync.Mutex
	shed   shedScratch

	// The sweep's place among the shards and its working memory, used by
	// the clock's goroutine only.
	idleCursor  int
	idleVictims []*flow
	// stalledIn is how many flows of each shard the sweep last found
	// stalled for stalledAge and left open, and stalledFlows their sum.
	stalledIn    [shardCount]int32
	stalledFlows atomic.Int64

	cancel    context.CancelFunc
	clockDone chan struct{}
	closeOnce sync.Once
	gauges    func() error // unregisters the gauge callback
}

// New returns a Registry enforcing limits. It runs a clock, and the
// goroutines that close the flows it ends, until ctx is done or Close is
// called. Whatever calls Shed must have stopped by then: once those
// goroutines have, a flow the registry ends is closed on the goroutine that
// ended it, which waits for as long as the close takes.
//
// It writes to logger from a goroutine of its own, which ends when it has
// logged what the others left it: see warn.
func New(ctx context.Context, limits Limits, logger log.ContextLogger) *Registry {
	return start(ctx, limits, logger, otel.GetMeterProvider().Meter(meterName))
}

// start is New with the meter the registry's metrics are recorded under.
func start(ctx context.Context, limits Limits, logger log.ContextLogger, meter metric.Meter) *Registry {
	r := newRegistry(limits, logger, meter)
	ctx, r.cancel = context.WithCancel(ctx)
	r.clockDone = make(chan struct{})
	r.gauges = r.registerGauges(meter)
	r.closers.start()
	go r.runClock(ctx)
	go r.log.run(r.clockDone)
	return r
}

// newRegistry returns a Registry whose clock does not run, whose gauges are
// not registered and which closes the flows it ends on the calling goroutine.
func newRegistry(limits Limits, logger log.ContextLogger, meter metric.Meter) *Registry {
	r := &Registry{
		log:      &warnings{logger: logger, lines: make(chan string, logQueue)},
		seed:     maphash.MakeSeed(),
		counters: newCounters(meter),
	}
	r.limits.Store(&limits)
	for i := range r.devices {
		r.devices[i].devices = make(map[string]*deviceState)
	}
	for i := range r.addrs {
		r.addrs[i].addresses = make(map[netip.Addr]*addrState)
	}
	return r
}

func (r *Registry) runClock(ctx context.Context) {
	defer close(r.clockDone)
	// The closers finish what is queued before the clock is done, unless
	// that takes too long to hold a shutdown up for.
	defer func() {
		if left := r.closers.stop(); left > 0 {
			r.warn("admission: stopped with ", left, " flows it ended still to be closed, which goes on in the background")
		}
	}()
	tick := time.NewTicker(clockInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if r.now.Add(1)%capLogInterval == 0 {
				r.rollCapLog()
			}
			r.sweepIdle()
			r.closers.check()
		}
	}
}

// logQueue is how many lines can wait to be logged.
const logQueue = 64

// warn has a warning logged, and returns at once. A logger can take as long
// over a line as whatever it writes to, and nothing that admits, ends or
// closes a flow waits for one: the line is queued for the registry's logging
// goroutine. A line that finds the queue full is dropped and counted.
func (r *Registry) warn(args ...any) {
	select {
	case r.log.lines <- F.ToString(args...):
	default:
		r.log.dropped.Add(1)
	}
}

// warnings is the registry's logger with the lines that wait to be written
// to it. It is apart from the Registry, of which it knows nothing, so that
// the goroutine that logs holds on to no more than this when its logger
// keeps it after the registry is closed.
type warnings struct {
	// logger is called by write and by nothing else.
	logger  log.ContextLogger
	lines   chan string
	dropped atomic.Int64
}

// write logs a line. A line written after others were dropped says how
// many were, since the last line that said so.
func (w *warnings) write(line string) {
	if dropped := w.dropped.Swap(0); dropped > 0 {
		line = F.ToString(line, " (", dropped, " lines were not logged since the last note of this: the log did not take them in time)")
	}
	w.logger.Warn(line)
}

// writeQueued logs the lines that are queued, and returns when there are no
// more.
func (w *warnings) writeQueued() {
	for {
		select {
		case line := <-w.lines:
			w.write(line)
		default:
			return
		}
	}
}

// run logs the lines as they are queued until stopped is closed, as it is
// when the registry's clock has stopped, and then what is left in the queue.
// Nothing waits for it, Registry.Close included: a logger that never returns
// holds up this goroutine alone.
func (w *warnings) run(stopped <-chan struct{}) {
	for {
		select {
		case line := <-w.lines:
			w.write(line)
		case <-stopped:
			w.writeQueued()
			return
		}
	}
}

// Close stops the registry's clock and its gauges, and returns once the
// flows the registry ended are closed, or after a few seconds if closing
// them takes longer. It ends no other flow: those end with the box that
// relays them. It does not wait for the lines still to be logged.
func (r *Registry) Close() error {
	var err error
	r.closeOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
			<-r.clockDone
		}
		if r.gauges != nil {
			err = r.gauges()
		}
	})
	return err
}

// SetLimits replaces the limits for flows admitted from now on. Lowering a
// cap closes nothing by itself: a client above it loses one flow for each
// flow it opens.
func (r *Registry) SetLimits(limits Limits) {
	r.limits.Store(&limits)
}

// Limits returns the limits in force.
func (r *Registry) Limits() Limits {
	return *r.limits.Load()
}

// AdmitMode is how the registry takes new flows, apart from the caps.
//
// The caps of Limits hold in every mode, and work in every mode as they do
// under AdmitAll. A new flow for which a cap ended a flow has been paid for,
// and the mode asks no exchange of it: the mode's own exchange is made only
// for a flow that no cap ended one for. So the number of open flows does not
// grow under AdmitByReplacement or AdmitNone, and what AdmitNone promises is
// about its own exchange, which never takes a flow of another client. The
// cap of an address and the cap on unidentified flows can, under AdmitNone
// as under any mode: that is what those caps are.
type AdmitMode int32

const (
	// AdmitAll admits every flow.
	AdmitAll AdmitMode = iota
	// AdmitByReplacement admits a flow only in exchange for another, which
	// it ends, so the number of open flows does not grow. The flow given up
	// is the first there is of:
	//
	//   - a flow of the new flow's own device or source that has been
	//     stalled for five seconds, or has moved nothing for five;
	//   - a flow on the proxy that has been stalled for five seconds, the
	//     longest stalled that the last scan of the registry found;
	//   - a flow on the proxy that has moved nothing for thirty, the longest
	//     idle that the scan found, unidentified ones first;
	//   - a flow, in use or not, of a device or source among those that hold
	//     about the most, if it holds at least two more than the new flow's
	//     own: a client is not kept out by one holding many flows, and the
	//     exchange never just moves a flow between equals.
	//
	// The flows of the scan, stalled and idle together, are limited to 256 a
	// second, and so are those of the last step. With no flow to give up
	// the new one is refused.
	//
	// A stalled flow is one whose data has nowhere to go: its destination
	// does not take what its client sent, or its client does not take what
	// was sent to it. It is given up before any flow that is merely idle,
	// here and among the flows a cap picks from (see Limits): it holds
	// memory, and is of no use to its client.
	//
	// The search is bounded, so it can miss a flow that qualifies: of a
	// device or source holding more than 64 flows it looks at 64 a time,
	// other ones each time, and takes the one stalled for the longest, or
	// with none stalled the least recently active of those. A device with
	// hundreds of flows and one idle among them can so be refused a few
	// times before that flow is found.
	AdmitByReplacement
	// AdmitNone refuses the flows of a device or source that has no open
	// flow. One that holds flows is admitted a new one only in exchange for
	// a flow of its own that has been stalled for five seconds or has moved
	// nothing for five, found by the same bounded search: the mode gives up
	// no flow of another device or source, and the number of open flows
	// does not grow.
	AdmitNone
)

// SetAdmitMode sets how new flows are taken from now on. The mode holds
// whatever Limits.Enforce says: it is the overload ladder's, which has its
// own switch.
func (r *Registry) SetAdmitMode(mode AdmitMode) {
	r.mode.Store(int32(mode))
	if mode != AdmitByReplacement {
		r.victims.reset()
	}
}

// Flows returns the number of open flows, stream and packet.
func (r *Registry) Flows() int {
	return int(r.flows.Load())
}

// Stats returns what the registry holds now. It visits every device and
// address.
func (r *Registry) Stats() Stats {
	s := Stats{
		Flows:             int(r.flows.Load()),
		PacketFlows:       int(r.packetFlows.Load()),
		Devices:           int(r.deviceCount.Load()),
		UnidentifiedFlows: int(r.unidentified.Load()),
		Sources:           int(r.sourceCount.Load()),
		Addresses:         int(r.addressCount.Load()),
		StalledFlows:      int(r.stalledFlows.Load()),
	}
	for i := range r.devices {
		sh := &r.devices[i]
		sh.mu.Lock()
		for _, d := range sh.devices {
			s.MaxFlowsOneKey = max(s.MaxFlowsOneKey, d.total())
		}
		sh.mu.Unlock()
	}
	for i := range r.addrs {
		sh := &r.addrs[i]
		sh.mu.Lock()
		for _, a := range sh.addresses {
			s.MaxFlowsOneKey = max(s.MaxFlowsOneKey, a.unidentified())
			s.MaxFlowsOneAddress = max(s.MaxFlowsOneAddress, a.total())
		}
		sh.mu.Unlock()
	}
	return s
}

func (r *Registry) RoutedConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) net.Conn {
	c := &flowConn{Conn: conn}
	c.flow.init(r, conn, streamFlow)
	if !r.admit(&c.flow, conn, metadata) {
		// The router has no way to be told of a refusal, so it still opens
		// the flow's destination connection, which the wrapper returned here
		// closes when the router reports it.
		r.closers.close(orphan{conn})
		return &refusedConn{Conn: conn, reg: r}
	}
	c.observeThrottle(conn)
	if wc, ok := conn.(N.WriteCloser); ok {
		return &duplexFlowConn{flowConn: c, closeWriter: wc}
	}
	return c
}

func (r *Registry) RoutedPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) N.PacketConn {
	c := &flowPacketConn{PacketConn: conn}
	c.flow.init(r, conn, packetFlow)
	if !r.admit(&c.flow, conn, metadata) {
		r.closers.close(orphan{conn})
		return &refusedPacketConn{PacketConn: conn, reg: r}
	}
	c.observeThrottle(conn)
	return c
}

// RoutedFlow returns nil: an L3-forwarded flow has no connection to close.
func (r *Registry) RoutedFlow(ctx context.Context, metadata adapter.InboundContext, matchedRule adapter.Rule, matchOutbound adapter.Outbound) tun.FlowTracker {
	return nil
}

// sourceOf returns the address a flow is held to: its source's IPv4 address,
// or the /64 of its IPv6 address, one client's to choose from. An unknown
// source gives the zero Addr.
func sourceOf(metadata adapter.InboundContext) netip.Addr {
	addr := metadata.Source.Addr.Unmap().WithZone("")
	if addr.Is6() {
		prefix, _ := addr.Prefix(64)
		return prefix.Addr()
	}
	return addr
}

func (r *Registry) devShard(id string) *devShard {
	return &r.devices[maphash.String(r.seed, id)%shardCount]
}

func (r *Registry) addrShard(addr netip.Addr) *addrShard {
	return &r.addrs[maphash.Comparable(r.seed, addr)%shardCount]
}

// admit registers f, the flow of conn, unless it must be refused. Where that
// takes its device, its source, its address or the process past a cap, admit
// ends a flow already open for each, in every admit mode: a client at a cap
// is not refused, unless the process's cap finds no flow to end. Only a flow
// for which no cap ended one comes under the mode, which is why the caps go
// first: by then f is listed, each cap has decided under its own lock, and
// the mode's exchange is neither skipped for a cap that then ends nothing
// nor made besides one that does.
//
// A flow that a cap ended counts as given up for f only if it was settled:
// one still in admit may yet be refused, or be given up for nothing itself.
func (r *Registry) admit(f *flow, conn any, metadata adapter.InboundContext) bool {
	info, _ := clientcontext.InfoFromConn(conn)
	addr := sourceOf(metadata)
	lim := r.limits.Load()
	now := r.now.Load()
	mode := AdmitMode(r.mode.Load())
	f.identified = info.DeviceID != ""
	f.addrSh = r.addrShard(addr)
	f.seq = r.seq.Add(1)
	f.active.Store(now)

	// The flow is counted before it is listed: once it is listed, whatever
	// ends it takes it out of the counts.
	r.flows.Add(1)
	if f.kind == packetFlow {
		r.packetFlows.Add(1)
	}
	var (
		evicted bool // a cap ended a flow for f
		held    int  // the flows of f's device or source, f among them
	)
	if f.identified {
		evicted, held = r.admitDevice(f, info, lim, now)
		// The address's cap can end another flow of the same device.
		byAddress, addrHeld, rest := r.admitAddress(f, addr, lim, now, held)
		r.finish(rest)
		evicted, held = evicted || byAddress, addrHeld
	} else {
		var refused bool
		if evicted, held, refused = r.admitUnidentified(f, addr, lim, now); refused {
			return false
		}
	}
	if mode != AdmitAll && !evicted {
		switch r.exchange(f, mode, now) {
		case exchangeRefused:
			return false
		case exchangeMoot:
			// Not settled: no flow gave way for f.
			return true
		case exchangedOwn:
			held--
		}
	}
	f.settled.Store(true)
	storeMax(&r.peakKeyFlows, int64(held))
	storeMax(&r.peakFlows, r.flows.Load())
	return true
}

// admitUnidentified counts and lists the unidentified flow f, under the caps
// of its source and of its address as admitAddress holds them and under the
// process's cap. It reports whether a cap ended a flow for f and returns how
// many flows f's source then holds, or reports that it refused f: took it
// out of the registry again, and left it to the caller to close.
//
// While the process's cap is set, all of it is done under one lock: counting
// f, listing it, and taking out of the lists and of the count the flow that
// gives way. Unidentified flows are then admitted one at a time, and with
// the cap enforced none leaves the process further past it than it was: a
// flow that leaves it past the cap takes one out, another unidentified flow
// or, with none to be had, itself. So a process within its cap stays within
// it. One past it, after its cap was lowered below what is open or was not
// enforced, is taken no further, and comes one nearer with each flow for
// which the source's cap or the address's has ended an unidentified flow as
// well: an identified flow that the address's cap ends is not in this count.
// What else ends a flow takes it out of the count without the lock, which
// only lowers the count.
//
// The flows taken out are handed to the closers after the lock is released,
// which every unidentified flow waits for: with the closers stopped, the
// close is made by the caller, and can wait on a peer.
func (r *Registry) admitUnidentified(f *flow, addr netip.Addr, lim *Limits, now int64) (evicted bool, held int, refused bool) {
	limit := int64(lim.MaxUnidentifiedFlows)
	if limit <= 0 {
		r.unidentified.Add(1)
		var rest aftermath
		evicted, held, rest = r.admitAddress(f, addr, lim, now, 0)
		r.finish(rest)
		return evicted, held, false
	}

	r.processCapMu.Lock()
	r.unidentified.Add(1)
	// The source's cap and the address's can end an unidentified flow for
	// f. The process's cap ends another only if the process is past it all
	// the same.
	evicted, held, rest := r.admitAddress(f, addr, lim, now, 0)
	var (
		over   = r.unidentified.Load() > limit
		victim *flow
	)
	if over {
		victim = r.unidentifiedVictim(f, now, lim.Enforce)
		// With no other flow to end it is f that goes, unless something
		// else is ending f already.
		refused = victim == nil && lim.Enforce && f.claimed.CompareAndSwap(false, true)
		switch {
		case refused:
			r.unlink(f)
		case victim != nil && lim.Enforce:
			r.unlink(victim)
		}
	}
	r.processCapMu.Unlock()

	// A flow that is out of the registry is handed to the closers before
	// anything else is done.
	if victim != nil && victim != f && lim.Enforce {
		r.closers.close(victim)
	}
	r.finish(rest)
	switch {
	case !over:
	case !lim.Enforce:
		// What enforcing the cap would have done.
		if victim != nil {
			r.counters.evicted(reasonUnidentifiedCap, false, 1)
		} else {
			r.counters.refused(reasonUnidentifiedCap, false)
		}
	case refused:
		r.counters.refused(reasonUnidentifiedCap, true)
	case victim != nil:
		r.counters.evicted(reasonUnidentifiedCap, true, 1)
		evicted = evicted || victim.settled.Load()
		if victim.addr == f.addr {
			held--
		}
	}
	return evicted, held, refused
}

// admitDevice lists f under its device, ending one of the device's flows for
// it where the device is at its cap. It reports whether it ended one, and
// returns how many flows the device then holds.
func (r *Registry) admitDevice(f *flow, info clientcontext.ClientInfo, lim *Limits, now int64) (evicted bool, held int) {
	sh := r.devShard(info.DeviceID)
	f.devSh = sh
	limit := lim.MaxFlowsPerDevice
	if f.kind == packetFlow {
		limit = lim.MaxPacketFlowsPerDevice
	}

	sh.mu.Lock()
	d := sh.devices[info.DeviceID]
	if d == nil {
		d = &deviceState{sh: sh, id: info.DeviceID}
		d.rank.device = d
		sh.devices[d.id] = d
		r.deviceCount.Add(1)
	}
	var (
		victim *flow
		atCap  = limit > 0 && len(d.flows[f.kind]) >= limit
		logCap = atCap && d.capLog.due(now)
	)
	if atCap && lim.Enforce {
		if victim = claimLeastActive(nil, now, d.flows[f.kind]); victim != nil {
			d.remove(victim)
		}
	}
	d.add(f)
	held = d.total()
	r.deviceRank.update(&d.rank, held)
	sh.mu.Unlock()

	if atCap {
		r.counters.evicted(reasonDeviceCap, lim.Enforce, 1)
	}
	// The victim leaves its address before f is counted there.
	r.end(victim)
	if logCap && r.capLogAllowed() {
		kind := "stream"
		if f.kind == packetFlow {
			kind = "packet"
		}
		r.warn("admission: a device reached its cap of ", limit, " ", kind, " flows, ", capAction(lim.Enforce),
			": platform=", logField(info.Platform), " version=", logField(info.Version), " country=", logField(info.CountryCode), " is_pro=", info.IsPro)
	}
	return victim != nil && victim.settled.Load(), held
}

// aftermath is what admitAddress leaves its caller to do, with finish, once
// the caller holds no lock.
type aftermath struct {
	// The flows the caps ended, out of the registry and still to be closed.
	victims [2]*flow
	// The limits of the caps whose being reached is to be logged, or zero.
	sourceLimit, addrLimit int
	enforce                bool
}

// finish hands the flows that admitAddress left to the closers, which close
// them in their own time, and then has its lines logged.
func (r *Registry) finish(rest aftermath) {
	for _, victim := range rest.victims {
		if victim != nil {
			r.closers.close(victim)
		}
	}
	if rest.sourceLimit > 0 && r.capLogAllowed() {
		r.warn("admission: a source address reached its cap of ", rest.sourceLimit, " unidentified flows, ", capAction(rest.enforce))
	}
	if rest.addrLimit > 0 && r.capLogAllowed() {
		r.warn("admission: a source address reached its cap of ", rest.addrLimit, " flows, ", capAction(rest.enforce))
	}
}

// admitAddress lists f under its source address, ending a flow for it where
// its source or its address is at its cap. It reports whether it ended one,
// and returns how many flows f's device or source then holds: for an
// identified flow deviceHeld, what its device held before, less the flow of
// that device the address's cap ended; for an unidentified one the
// unidentified flows of the address. The flows it ended are out of the
// registry when it returns; closing them, and logging, it leaves to finish.
func (r *Registry) admitAddress(f *flow, addr netip.Addr, lim *Limits, now int64, deviceHeld int) (evicted bool, held int, rest aftermath) {
	sh := f.addrSh
	other := 1 - f.kind

	sh.mu.Lock()
	a := sh.addresses[addr]
	if f.claimed.Load() {
		// The flow was ended through its device before it got here.
		sh.mu.Unlock()
		return false, deviceHeld, rest
	}
	if a == nil {
		a = &addrState{sh: sh, addr: addr}
		a.rank.source = a
		sh.addresses[addr] = a
		r.addressCount.Add(1)
	}
	r.addrAdd(a, f)

	var (
		sourceVictim, addrVictim *flow
		sourceLimit              = lim.MaxFlowsPerSource
		atSourceCap              = !f.identified && sourceLimit > 0 && a.unidentified() > sourceLimit
		logSourceCap             = atSourceCap && a.sourceCapLog.due(now)
	)
	if atSourceCap && lim.Enforce {
		unidentified := &a.flows[unidentifiedClass]
		sourceVictim = claimLeastActive(f, now, unidentified[f.kind])
		if sourceVictim == nil {
			// A source at its cap with no other flow of this kind gives up
			// one of the other.
			sourceVictim = claimLeastActive(f, now, unidentified[other])
		}
		if sourceVictim != nil {
			r.addrRemove(a, sourceVictim)
		}
	}
	// An unknown source is not one address, so it is not held to the cap of
	// one.
	var (
		addrLimit  = lim.MaxFlowsPerAddress
		atAddrCap  = addr.IsValid() && addrLimit > 0 && a.total() > addrLimit
		logAddrCap = atAddrCap && a.addrCapLog.due(now)
	)
	if atAddrCap && lim.Enforce {
		addrVictim = claimLeastActive(f, now, a.flows[identifiedClass][f.kind], a.flows[unidentifiedClass][f.kind])
		if addrVictim == nil {
			addrVictim = claimLeastActive(f, now, a.flows[identifiedClass][other], a.flows[unidentifiedClass][other])
		}
		if addrVictim != nil {
			r.addrRemove(a, addrVictim)
		}
	}
	if held = a.unidentified(); f.identified {
		held = deviceHeld
		// A flow listed under an address has its device set for good.
		if addrVictim != nil && addrVictim.identified && addrVictim.dev == f.dev {
			held--
		}
	}
	sh.mu.Unlock()

	if atSourceCap {
		r.counters.evicted(reasonSourceCap, lim.Enforce, 1)
	}
	if atAddrCap {
		r.counters.evicted(reasonAddressCap, lim.Enforce, 1)
	}
	rest = aftermath{victims: [2]*flow{sourceVictim, addrVictim}, enforce: lim.Enforce}
	for _, victim := range rest.victims {
		if victim != nil {
			r.unlink(victim)
		}
	}
	if logSourceCap {
		rest.sourceLimit = sourceLimit
	}
	if logAddrCap {
		rest.addrLimit = addrLimit
	}
	return sourceVictim != nil && sourceVictim.settled.Load() || addrVictim != nil && addrVictim.settled.Load(), held, rest
}

// addrAdd lists f under a, whose shard lock the caller holds.
func (r *Registry) addrAdd(a *addrState, f *flow) {
	a.add(f)
	if !f.identified {
		held := a.unidentified()
		if held == 1 {
			r.sourceCount.Add(1)
		}
		r.sourceRank.update(&a.rank, held)
	}
}

// addrRemove takes f off a, whose shard lock the caller holds, and forgets
// an address left with no flow.
func (r *Registry) addrRemove(a *addrState, f *flow) {
	a.remove(f)
	if !f.identified {
		held := a.unidentified()
		if held == 0 {
			r.sourceCount.Add(-1)
		}
		r.sourceRank.update(&a.rank, held)
	}
	if a.total() == 0 {
		delete(a.sh.addresses, a.addr)
		r.addressCount.Add(-1)
	}
}

// unidentifiedVictim returns the unidentified flow the process's cap ends
// for except, or nil if there is none: of a source among those holding about
// the most, as keyRank has them, the one stalled for the longest, or with
// none stalled the least recently active. Of a source holding more than
// scanLimit flows it looks at that many. With claim it returns the flow
// claimed and off its address. Without, it only says which flow that would
// be, and changes nothing that a later choice goes by: not which source is
// looked at next, nor where in a source's flows the next look begins.
//
// A source's flows can all be ending already, claimed by whatever ends them
// and still listed. After a few such sources it goes through every source
// for a flow that is not, so that it returns nil only when there is none.
func (r *Registry) unidentifiedVictim(except *flow, now int64, claim bool) *flow {
	// Both are called with a's shard locked.
	sampled := func(a *addrState) *flow {
		lists := &a.flows[unidentifiedClass]
		if !claim {
			scan := a.scan
			victim, _ := sampleLeastActive(except, now, &scan, lists[streamFlow], lists[packetFlow])
			return victim
		}
		victim := claimSampled(except, now, &a.scan, lists[streamFlow], lists[packetFlow])
		if victim != nil {
			r.addrRemove(a, victim)
		}
		return victim
	}
	unsampled := func(a *addrState) *flow {
		lists := &a.flows[unidentifiedClass]
		if !claim {
			victim, _ := leastActive(except, now, lists[streamFlow], lists[packetFlow])
			return victim
		}
		victim := claimLeastActive(except, now, lists[streamFlow], lists[packetFlow])
		if victim != nil {
			r.addrRemove(a, victim)
		}
		return victim
	}

	// Without claim the source looked at stays the next one, so there is
	// one look to take.
	looks, source := 4, r.sourceRank.heaviest
	if !claim {
		looks, source = 1, r.sourceRank.next
	}
	for range looks {
		n := source()
		if n == nil {
			return nil
		}
		a := n.source
		a.sh.mu.Lock()
		victim := sampled(a)
		a.sh.mu.Unlock()
		if victim != nil {
			return victim
		}
	}
	for i := range r.addrs {
		sh := &r.addrs[i]
		sh.mu.Lock()
		for _, a := range sh.addresses {
			if victim := unsampled(a); victim != nil {
				sh.mu.Unlock()
				return victim
			}
		}
		sh.mu.Unlock()
	}
	return nil
}

// end finishes a claimed flow the registry chose to end: it removes the flow
// from the lists it is still in and has both of its connections closed. A
// nil flow is no flow.
func (r *Registry) end(f *flow) {
	if f == nil {
		return
	}
	r.unlink(f)
	r.closers.close(f)
}

// devRemove takes f off its device d, whose shard sh the caller has locked,
// and forgets a device left with no flow.
func (r *Registry) devRemove(sh *devShard, d *deviceState, f *flow) {
	d.remove(f)
	r.deviceRank.update(&d.rank, d.total())
	if d.total() == 0 {
		delete(sh.devices, d.id)
		r.deviceCount.Add(-1)
	}
}

// unlink removes a claimed flow from the lists it is in and from the
// registry's counts.
func (r *Registry) unlink(f *flow) {
	if sh := f.devSh; sh != nil {
		sh.mu.Lock()
		if f.devIdx >= 0 {
			r.devRemove(sh, f.dev, f)
		}
		sh.mu.Unlock()
	}
	sh := f.addrSh
	sh.mu.Lock()
	if f.addrIdx >= 0 {
		r.addrRemove(f.addr, f)
	}
	sh.mu.Unlock()
	r.count(f, -1)
}

// count adds a flow to the registry's counts, or with -1 takes it out.
func (r *Registry) count(f *flow, n int64) {
	r.flows.Add(n)
	if f.kind == packetFlow {
		r.packetFlows.Add(n)
	}
	if !f.identified {
		r.unidentified.Add(n)
	}
}

// logFieldMax is the most bytes of a client's own description of itself
// that go into a log line.
const logFieldMax = 32

// logField makes a string a client sent fit for a log line: cut to
// logFieldMax bytes and quoted, so that it cannot hold a line break or a
// control character, or be taken for the fields around it.
func logField(s string) string {
	if len(s) > logFieldMax {
		s = s[:logFieldMax]
	}
	return strconv.Quote(s)
}

func capAction(enforce bool) string {
	if enforce {
		return "closing one of its flows for each new one"
	}
	return "not enforced"
}

// capLogAllowed reports whether the process may log one more line about a
// cap in this interval, and counts the line either way.
func (r *Registry) capLogAllowed() bool {
	r.capLogMu.Lock()
	defer r.capLogMu.Unlock()
	if r.capLogWritten < capLogLines {
		r.capLogWritten++
		return true
	}
	r.capLogDropped++
	return false
}

// rollCapLog starts a new interval for capLogAllowed, and logs how many
// lines the last one dropped.
func (r *Registry) rollCapLog() {
	r.capLogMu.Lock()
	dropped := r.capLogDropped
	r.capLogWritten, r.capLogDropped = 0, 0
	r.capLogMu.Unlock()
	if dropped > 0 {
		r.warn("admission: ", dropped, " more devices or source addresses reached a cap in the last minute, not logged")
	}
}
