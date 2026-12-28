package admission

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

func TestReplacementAdmitsANewDeviceForAnIdleFlow(t *testing.T) {
	h := newHarness(t, Limits{})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")

	// At time 100: two flows of a device and one without client info, idle
	// for more than thirty seconds, and a flow in use.
	old1 := h.openAt(device("device-old"), src, 10)
	old2 := h.openAt(device("device-old"), src, 20)
	unidentified := h.openAt(none, from("198.51.100.1"), 60)
	busy := h.openAt(device("device-busy"), src, 99)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)

	// Each newcomer is admitted and the number of open flows stays.
	first, _ := h.stream(device("device-new-1"), src)
	assert.False(t, first.closed())
	assert.Equal(t, []bool{false, false, true}, closedOf(old1, old2, unidentified), "an idle flow without client info goes first")
	second, _ := h.packet(none, from("198.51.100.2"))
	assert.False(t, second.closed())
	assert.Equal(t, []bool{true, false}, closedOf(old1, old2), "then the least recently active")
	third, _ := h.stream(device("device-new-3"), src)
	assert.False(t, third.closed())
	assert.True(t, old2.closed())
	assert.Equal(t, 4, h.Flows())
	assert.EqualValues(t, 3, h.counted("proxy.admission.evictions", "replaced", true))

	// Nothing idle is left. A flow in use is never given up: the newcomer
	// is refused, and so is one more flow of a device that has flows.
	refused, conn := h.stream(device("device-new-4"), src)
	assert.True(t, refused.closed())
	_, err := conn.Read(make([]byte, 1))
	assert.Error(t, err)
	again, _ := h.stream(device("device-busy"), src)
	assert.True(t, again.closed(), "the count does not grow for a device that holds flows either")
	assert.False(t, busy.closed())
	assert.Equal(t, []bool{false, false}, closedOf(first, third))
	assert.Equal(t, 4, h.Flows())
	assert.EqualValues(t, 2, h.counted("proxy.admission.refusals", "admission_closed", true))
	assert.EqualValues(t, 3, h.counted("proxy.admission.evictions", "replaced", true))

	// Back at AdmitAll flows are admitted without an exchange.
	h.SetAdmitMode(AdmitAll)
	admitted, _ := h.stream(device("device-new-4"), src)
	assert.False(t, admitted.closed())
	assert.Equal(t, 5, h.Flows())
}

func TestReplacementTakesTheKeysOwnIdleFlowFirst(t *testing.T) {
	h := newHarness(t, Limits{})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")

	// The other device's flow has been idle far longer than any of the
	// device's or the source's own.
	other := h.openAt(device("device-other"), src, 10)
	own1 := h.openAt(device("device-a"), src, 90)
	own2 := h.openAt(device("device-a"), src, 99)
	source1 := h.openAt(none, from("198.51.100.1"), 95)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)

	h.stream(device("device-a"), src)
	assert.Equal(t, []bool{true, false}, closedOf(own1, own2), "the device's own flow, idle for five seconds, is given up")
	assert.False(t, other.closed(), "not another device's")
	h.packet(none, from("198.51.100.1"))
	assert.True(t, source1.closed(), "a source's own idle flow likewise")
	assert.False(t, other.closed())

	// The device's flows are now all in use, so its next flow costs the
	// longest idle flow on the proxy.
	h.stream(device("device-a"), src)
	assert.False(t, own2.closed())
	assert.True(t, other.closed())
	assert.Equal(t, 4, h.Flows())
	assert.EqualValues(t, 3, h.counted("proxy.admission.evictions", "replaced", true))
}

func TestReplacementLeavesAKeyAtItsCapToTheCap(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 2})
	src := from("203.0.113.1")
	idle := h.openAt(device("device-idle"), src, 10)
	a1 := h.openAt(device("device-a"), src, 98)
	a2 := h.openAt(device("device-a"), src, 99)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)

	a3, _ := h.stream(device("device-a"), src)
	assert.False(t, a3.closed())
	assert.Equal(t, []bool{true, false}, closedOf(a1, a2), "the cap turns over the device's least recently active flow, in use or not")
	assert.False(t, idle.closed(), "and that is the exchange: no other flow is given up")
	assert.Equal(t, 3, h.Flows())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "device_cap", true))
	assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true))
}

func TestAdmitNoneLeavesAKeyAtItsCapToTheCap(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 2})
	src := from("203.0.113.1")
	a1 := h.openAt(device("device-a"), src, 98)
	a2 := h.openAt(device("device-a"), src, 99)
	h.now.Store(100)
	h.SetAdmitMode(AdmitNone)

	a3, _ := h.stream(device("device-a"), src)
	assert.False(t, a3.closed(), "a device at its cap turns a flow over as at any time")
	assert.Equal(t, []bool{true, false}, closedOf(a1, a2))
	assert.Equal(t, 2, h.Flows())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "device_cap", true))
	assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true))
}

// The caps do in every mode what they do under AdmitAll: each cap a new flow
// meets full ends a flow of its own choosing, and the mode adds nothing.
func TestEveryFullCapEndsItsOwnFlowWhateverTheMode(t *testing.T) {
	for _, mode := range []AdmitMode{AdmitAll, AdmitByReplacement, AdmitNone} {
		h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 1, MaxFlowsPerAddress: 1})
		old, here := from("203.0.113.1"), from("203.0.113.2")
		own := h.openAt(device("device-a"), old, 100)
		other := h.openAt(device("device-b"), here, 100)
		idle := h.openAt(device("device-c"), from("203.0.113.3"), 10)
		h.now.Store(100)
		h.SetAdmitMode(mode)

		// The device moves to an address that is full.
		roamed, _ := h.stream(device("device-a"), here)
		assert.False(t, roamed.closed(), "mode %d", mode)
		assert.True(t, own.closed(), "mode %d: the device's cap ends the device's flow", mode)
		assert.True(t, other.closed(), "mode %d: the address's cap ends the address's flow, another client's", mode)
		assert.False(t, idle.closed(), "mode %d: and no flow is given up besides", mode)
		assert.Equal(t, 2, h.Flows(), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "device_cap", true), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "address_cap", true), "mode %d", mode)
		assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true), "mode %d", mode)
		assert.Zero(t, h.counted("proxy.admission.refusals", "admission_closed", true), "mode %d", mode)
	}
}

// What AdmitNone promises is about its own exchange. The cap of an address
// ends the flow it picks, as in any mode, and then there is no exchange.
func TestAddressCapIsTheExchangeAndTheModeMakesNoneOfItsOwn(t *testing.T) {
	for _, mode := range []AdmitMode{AdmitByReplacement, AdmitNone} {
		h := newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 1})
		old, here := from("203.0.113.1"), from("203.0.113.2")
		idle := h.openAt(device("device-a"), old, 10)
		other := h.openAt(device("device-b"), here, 100)
		h.now.Store(100)
		h.SetAdmitMode(mode)

		roamed, _ := h.stream(device("device-a"), here)
		assert.False(t, roamed.closed(), "mode %d", mode)
		assert.True(t, other.closed(), "mode %d: the cap's flow", mode)
		assert.False(t, idle.closed(), "mode %d: one flow gives way, not also the device's idle one", mode)
		assert.Equal(t, 2, h.Flows(), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "address_cap", true), "mode %d", mode)
		assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true), "mode %d", mode)

		// With no cap full the mode's exchange is the device's own idle
		// flow, wherever that is.
		elsewhere, _ := h.stream(device("device-a"), from("203.0.113.3"))
		assert.False(t, elsewhere.closed(), "mode %d", mode)
		assert.True(t, idle.closed(), "mode %d", mode)
		assert.False(t, roamed.closed(), "mode %d", mode)
		assert.Equal(t, 2, h.Flows(), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "replaced", true), "mode %d", mode)
	}
}

func TestAdmitNonesOwnExchangeNeverTakesAnotherClientsFlow(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 4, MaxUnidentifiedFlows: 4})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")
	// Nothing is full, and other clients hold flows idle for a long time.
	idleDevice := h.openAt(device("device-idle"), src, 10)
	idleSource := h.openAt(none, from("198.51.100.1"), 10)
	busy := h.openAt(device("device-a"), src, 100)
	h.now.Store(100)
	h.SetAdmitMode(AdmitNone)
	before := h.Stats()

	more, _ := h.stream(device("device-a"), src)
	newDevice, _ := h.stream(device("device-new"), src)
	newSource, _ := h.stream(none, from("198.51.100.2"))
	assert.Equal(t, []bool{true, true, true}, closedOf(more, newDevice, newSource), "refused: none of them has an idle flow of its own")
	assert.Equal(t, []bool{false, false, false}, closedOf(idleDevice, idleSource, busy))
	assert.EqualValues(t, 3, h.counted("proxy.admission.refusals", "admission_closed", true))
	assert.Equal(t, before, h.Stats(), "a refused flow leaves nothing behind: no device, no source, no address")
}

// A cap that is not enforced ends nothing, so it does not stand in for the
// mode's exchange.
func TestACapThatEndsNothingLeavesTheFlowToTheMode(t *testing.T) {
	h := newHarness(t, Limits{MaxFlowsPerDevice: 1, MaxFlowsPerAddress: 1, MaxUnidentifiedFlows: 1})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")
	busy := h.openAt(device("device-a"), src, 100)
	unidentified := h.openAt(none, from("198.51.100.1"), 100)
	h.now.Store(100)
	h.SetAdmitMode(AdmitNone)

	more, _ := h.stream(device("device-a"), src)
	moreUnidentified, _ := h.stream(none, from("198.51.100.1"))
	assert.Equal(t, []bool{true, true}, closedOf(more, moreUnidentified), "refused: the caps only count")
	assert.Equal(t, []bool{false, false}, closedOf(busy, unidentified))
	assert.Equal(t, 2, h.Flows())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "device_cap", false))
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "address_cap", false))
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "unidentified_cap", false))
	assert.EqualValues(t, 2, h.counted("proxy.admission.refusals", "admission_closed", true))
}

func TestProcessCapIsTheExchangeInARestrictedMode(t *testing.T) {
	for _, mode := range []AdmitMode{AdmitByReplacement, AdmitNone} {
		h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: 3})
		none := clientcontext.ClientInfo{}
		// Three flows of two sources in use, and an identified flow idle
		// long enough to be given up for a newcomer.
		heavy1 := h.openAt(none, from("198.51.100.1"), 99)
		heavy2 := h.openAt(none, from("198.51.100.1"), 100)
		single := h.openAt(none, from("198.51.100.2"), 100)
		idle := h.openAt(device("device-idle"), from("203.0.113.1"), 10)
		h.now.Store(100)
		h.SetAdmitMode(mode)

		newcomer, _ := h.stream(none, from("198.51.100.3"))
		assert.False(t, newcomer.closed(), "mode %d", mode)
		assert.Equal(t, []bool{true, false, false}, closedOf(heavy1, heavy2, single), "mode %d: the process's cap ends a flow of the source holding the most", mode)
		assert.False(t, idle.closed(), "mode %d: and that is the exchange", mode)
		assert.Equal(t, 4, h.Flows(), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "unidentified_cap", true), "mode %d", mode)
		assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true), "mode %d", mode)

		// A cap lowered while the flows are open: the source's next flow
		// has the address's cap end one, and gives up no idle flow too.
		h.SetLimits(Limits{Enforce: true, MaxUnidentifiedFlows: 3, MaxFlowsPerAddress: 1})
		h.now.Store(110)
		next, _ := h.stream(none, from("198.51.100.2"))
		assert.False(t, next.closed(), "mode %d", mode)
		assert.True(t, single.closed(), "mode %d", mode)
		assert.Equal(t, 4, h.Flows(), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "address_cap", true), "mode %d", mode)
		assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "unidentified_cap", true), "mode %d", mode)
		assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true), "mode %d", mode)
	}
}

// Whether a cap ends a flow for a new one is decided where the cap ends it,
// so flows admitted at the same moment cannot each count on the other's cap:
// however they interleave, the number of open flows does not grow.
func TestOpenFlowsDoNotGrowUnderConcurrentAdmissionsInARestrictedMode(t *testing.T) {
	for _, mode := range []AdmitMode{AdmitByReplacement, AdmitNone} {
		h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 3, MaxFlowsPerSource: 3, MaxFlowsPerAddress: 4, MaxUnidentifiedFlows: 6})
		none := clientcontext.ClientInfo{}
		addresses := []adapter.InboundContext{from("203.0.113.1"), from("203.0.113.2"), from("203.0.113.3")}
		// Every flow is in use, so the mode has nothing to exchange, and
		// some of the caps are full and some are not.
		for i, addr := range addresses {
			for range 2 {
				h.openAt(device(fmt.Sprintf("device-%d", i)), addr, 100)
			}
			h.openAt(none, addr, 100)
		}
		h.now.Store(100)
		h.SetAdmitMode(mode)
		open := h.Flows()

		var wg sync.WaitGroup
		for worker := range 8 {
			wg.Go(func() {
				for i := range 500 {
					addr := addresses[(worker+i)%len(addresses)]
					switch i % 3 {
					case 0:
						h.stream(device(fmt.Sprintf("device-%d", (worker+i/3)%len(addresses))), addr)
					case 1:
						h.stream(none, addr)
					default:
						h.packet(device(fmt.Sprintf("device-new-%d-%d", worker, i)), addr)
					}
				}
			})
		}
		wg.Wait()
		assert.LessOrEqual(t, h.Flows(), open, "mode %d", mode)
		stats := h.Stats()
		assert.LessOrEqual(t, stats.MaxFlowsOneAddress, 4, "mode %d", mode)
		assert.LessOrEqual(t, stats.MaxFlowsOneKey, 3, "mode %d", mode)
		assert.LessOrEqual(t, stats.UnidentifiedFlows, 6, "mode %d", mode)
	}
}

// The devices' rank and the sources' can have the same highest bucket, in
// which a key of one holds enough to give a flow and the keys of the other
// do not.
func TestReplacementLooksAtDevicesAndSourcesWhenTheirHeaviestAreAlike(t *testing.T) {
	h := newHarness(t, Limits{})
	none := clientcontext.ClientInfo{}
	// A requester with one flow needs a key holding three. The source
	// holds two, the device three: the same bucket.
	requester := h.openAt(device("device-a"), from("203.0.113.1"), 100)
	source := []*stubConn{h.openAt(none, from("198.51.100.1"), 100), h.openAt(none, from("198.51.100.1"), 100)}
	holder := h.busyDevice("device-three", 3, 100)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)

	more, _ := h.stream(device("device-a"), from("203.0.113.1"))
	assert.False(t, more.closed(), "the device holding three gives a flow")
	assert.Equal(t, 1, closedCount(holder))
	assert.Zero(t, closedCount(source))
	assert.False(t, requester.closed())
	assert.Equal(t, 6, h.Flows())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "replaced_heaviest", true))

	// And the other way round: a source holding three, a device two.
	h = newHarness(t, Limits{})
	requester = h.openAt(none, from("203.0.113.1"), 100)
	holder = []*stubConn{h.openAt(none, from("198.51.100.1"), 100), h.openAt(none, from("198.51.100.1"), 100), h.openAt(none, from("198.51.100.1"), 100)}
	two := h.busyDevice("device-two", 2, 100)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)
	more, _ = h.stream(none, from("203.0.113.1"))
	assert.False(t, more.closed(), "the source holding three gives a flow")
	assert.Equal(t, 1, closedCount(holder))
	assert.Zero(t, closedCount(two))
	assert.False(t, requester.closed())
}

// An admission that read the clock before it ticked must not start a tick's
// count over, nor scan the registry again.
func TestStaleClockReadingsDoNotResetWhatATickAllows(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	heavy := h.busyDevice("device-heavy", 2000, 101)
	h.now.Store(101)
	h.SetAdmitMode(AdmitByReplacement)

	admitted := 0
	attempt := func(now int64, id string) (*stubConn, net.Conn) {
		h.now.Store(now)
		under, conn := h.stream(device(id), src)
		if !under.closed() {
			admitted++
		}
		return under, conn
	}
	// The first of them scans the registry, and finds no idle flow.
	late, lateConn := attempt(101, "device-late")
	for i := 1; i < heaviestPerTick; i++ {
		attempt(101, fmt.Sprintf("device-early-%d", i))
	}
	require.Equal(t, heaviestPerTick, admitted)

	// A flow idle enough for the queue, were the registry scanned again.
	h.activeAt(0, lateConn)
	for i := range 100 {
		attempt(100, fmt.Sprintf("device-stale-%d", i))
		attempt(101, fmt.Sprintf("device-current-%d", i))
	}
	assert.Equal(t, heaviestPerTick, admitted, "arrivals in the order T+1, T, T+1 get no more than T+1 allows")
	assert.Equal(t, heaviestPerTick, closedCount(heavy))
	assert.False(t, late.closed(), "and cause no second scan")

	attempt(102, "device-next")
	assert.Equal(t, heaviestPerTick+1, admitted)
	assert.True(t, late.closed(), "the next tick scans and finds the idle flow")
}

// The queue holds what one scan found, which can outlast the tick.
func TestIdleReplacementsAreLimitedPerClockTick(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	var idle []*stubConn
	for i := range 3 * victimQueueSize {
		idle = append(idle, h.openAt(device(fmt.Sprintf("device-idle-%d", i)), src, 0))
	}
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)

	// One flow of the first tick's scan is used in it.
	h.stream(device("device-new"), src)
	require.Equal(t, 1, closedCount(idle))

	// The next tick has the 255 left over and a scan of its own.
	h.now.Store(101)
	admitted := 0
	for i := range 1000 {
		if c, _ := h.stream(device(fmt.Sprintf("device-new-%d", i)), src); !c.closed() {
			admitted++
		}
	}
	assert.Equal(t, victimQueueSize, admitted)
	assert.Equal(t, 1+victimQueueSize, closedCount(idle))
	assert.EqualValues(t, 1+victimQueueSize, h.counted("proxy.admission.evictions", "replaced", true))
}

// A flood of new flows with nothing to replace must not scan the registry for
// each of them.
func TestReplacementScansAtMostOnceAClockTick(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	_, conn := h.stream(device("device-a"), src)
	late := conn.(*flowConn)
	h.now.Store(100)
	h.activeAt(100, conn)
	h.SetAdmitMode(AdmitByReplacement)

	// The first attempt scans and finds nothing idle.
	refused, _ := h.stream(device("device-new"), src)
	require.True(t, refused.closed())
	// A flow that would be found by another scan in this tick.
	late.active.Store(0)
	for range 10_000 {
		refused, _ := h.stream(device("device-new"), src)
		require.True(t, refused.closed())
	}
	require.Equal(t, 1, h.Flows())

	h.now.Store(101)
	admitted, _ := h.stream(device("device-new"), src)
	assert.False(t, admitted.closed(), "the next tick's scan finds the idle flow")
	assert.Equal(t, 1, h.Flows())
	assert.EqualValues(t, 10_001, h.counted("proxy.admission.refusals", "admission_closed", true))
}

func TestReplacementSkipsQueuedFlowsThatMovedOrEnded(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	var conns []*stubConn
	var wrapped []*flowConn
	for i := range 4 {
		under, conn := h.stream(device(fmt.Sprintf("device-%d", i)), src)
		h.activeAt(int64(10+i), conn)
		conns = append(conns, under)
		wrapped = append(wrapped, conn.(*flowConn))
	}
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)

	// The first exchange queues all four, in order of idleness.
	h.stream(device("device-new-1"), src)
	require.Equal(t, []bool{true, false, false, false}, closedOf(conns...))
	// The next in the queue moves data again, the one after it closes.
	_, err := wrapped[1].Read(make([]byte, 1))
	require.NoError(t, err)
	require.NoError(t, wrapped[2].Close())

	h.stream(device("device-new-2"), src)
	assert.False(t, conns[1].closed(), "a flow in use again is passed over")
	assert.True(t, conns[3].closed())
	assert.Equal(t, 3, h.Flows())
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "replaced", true))
}

// A flow that began to be admitted under AdmitByReplacement can reach the
// queue after the mode has changed. It must not fill a queue nobody will
// empty.
func TestVictimQueueStaysEmptyOutsideReplacement(t *testing.T) {
	h := newHarness(t, Limits{})
	idle := h.openAt(device("device-idle"), from("203.0.113.1"), 0)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)
	h.SetAdmitMode(AdmitAll)

	assert.Nil(t, h.victims.take(h.Registry, 100))
	assert.Empty(t, h.victims.entries, "the queue refers to no flow")
	assert.False(t, idle.closed())

	// And a queue filled under the mode is emptied by leaving it.
	more := h.openAt(device("device-idle"), from("203.0.113.1"), 0)
	h.now.Store(100)
	h.SetAdmitMode(AdmitByReplacement)
	h.stream(device("device-new"), from("203.0.113.1"))
	require.True(t, idle.closed())
	require.NotEmpty(t, h.victims.entries)
	h.SetAdmitMode(AdmitNone)
	assert.Empty(t, h.victims.entries)
	assert.False(t, more.closed())
}

// A device or source with no cap can hold thousands of flows. Choosing the
// one it gives up looks at 64 of them at a time, others each time.
func TestOwnIdleFlowIsFoundAmongManyWithinAFewAttempts(t *testing.T) {
	const held = 1000
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	var conns []*stubConn
	for i := range held {
		activeAt := int64(100)
		if i == 700 {
			activeAt = 10
		}
		conns = append(conns, h.openAt(device("device-a"), src, activeAt))
	}
	h.now.Store(100)
	h.SetAdmitMode(AdmitNone)

	attempts := 0
	for !conns[700].closed() {
		attempts++
		require.LessOrEqual(t, attempts, held/scanLimit+1, "every flow has been looked at")
		h.stream(device("device-a"), src)
	}
	assert.Greater(t, attempts, 1, "not by a scan of all the device's flows")
	assert.Equal(t, held, h.Flows(), "one in, one out")
	closed := 0
	for _, c := range conns {
		if c.closed() {
			closed++
		}
	}
	assert.Equal(t, 1, closed, "no flow in use was given up")
}

func TestProcessCapTakesFromAHeavySourceWithoutScanningIt(t *testing.T) {
	const held = 1000
	h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: held + 1})
	none := clientcontext.ClientInfo{}
	single := h.openAt(none, from("198.51.100.2"), 0)
	var conns []*stubConn
	for i := range held {
		// The first flows are the least recently active.
		conns = append(conns, h.openAt(none, from("198.51.100.1"), int64(1+i/scanLimit)))
	}
	h.now.Store(100)

	// Each newcomer costs the heavy source the least recently active of
	// the 64 flows looked at, which move on through its flows.
	for i := range 3 {
		newcomer, _ := h.stream(none, from(fmt.Sprintf("198.51.100.%d", 10+i)))
		require.False(t, newcomer.closed())
	}
	closed := 0
	for i, c := range conns {
		if c.closed() {
			closed++
			assert.Zero(t, i%scanLimit, "flow %d was the oldest of the least active among those looked at", i)
		}
	}
	assert.Equal(t, 3, closed)
	assert.False(t, single.closed())
	assert.Equal(t, held+1, h.Stats().UnidentifiedFlows)
}

// fillActive opens flows flows that are all in use: a fifth of them without
// client info, the rest twenty to a device.
func fillActive(r *Registry, flows int) {
	const perDevice = 20
	ctx := context.Background()
	for i := range flows {
		var (
			info     clientcontext.ClientInfo
			metadata adapter.InboundContext
		)
		if i%5 == 0 {
			metadata = adapter.InboundContext{Source: M.SocksaddrFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i / perDevice)}), 1)}
		} else {
			info = clientcontext.ClientInfo{DeviceID: fmt.Sprintf("device-%d", i/perDevice)}
		}
		r.RoutedConnection(ctx, &stubConn{info: info}, metadata, nil, nil)
	}
}

// busyDevice opens flows flows in use at clock time now for a device, and
// returns their connections.
func (h *harness) busyDevice(id string, flows int, now int64) []*stubConn {
	conns := make([]*stubConn, 0, flows)
	for range flows {
		conns = append(conns, h.openAt(device(id), from("203.0.113.1"), now))
	}
	return conns
}

func closedCount(conns []*stubConn) (closed int) {
	for _, c := range conns {
		if c.closed() {
			closed++
		}
	}
	return closed
}

// What staging met: one device holding thousands of flows, all in use, and a
// newcomer kept out for minutes.
func TestReplacementTakesFromADeviceHoldingThousands(t *testing.T) {
	const held = 10_000
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	heavy := h.busyDevice("device-heavy", held, 100)
	h.SetAdmitMode(AdmitByReplacement)

	newcomer, _ := h.stream(device("device-new"), src)
	assert.False(t, newcomer.closed(), "the newcomer is admitted at once")
	assert.Equal(t, 1, closedCount(heavy), "for one of the heavy device's flows, in use as they all are")
	assert.Equal(t, held, h.Flows(), "the count is unchanged")
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "replaced_heaviest", true))
	assert.Zero(t, h.counted("proxy.admission.evictions", "replaced", true))

	// The heavy device holds the most: nobody gives up a flow for it.
	more, _ := h.stream(device("device-heavy"), src)
	assert.True(t, more.closed())
	assert.Equal(t, 1, closedCount(heavy))

	// A source without client info is served the same way, and a newcomer
	// goes on getting flows until it is two short of the heavy device.
	unidentified, _ := h.packet(clientcontext.ClientInfo{}, from("198.51.100.9"))
	assert.False(t, unidentified.closed())
	for range 5 {
		next, _ := h.stream(device("device-new"), src)
		assert.False(t, next.closed())
	}
	assert.Equal(t, 7, closedCount(heavy))
	assert.Equal(t, held, h.Flows())

	// Where only a key's own idle flow counts, the heavy device is no help.
	h.SetAdmitMode(AdmitNone)
	late, _ := h.stream(device("device-late"), src)
	assert.True(t, late.closed())
}

func TestReplacementNarrowsTheGapAndNeverMovesAFlowBetweenEquals(t *testing.T) {
	const devices, each = 400, 40
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	held := make([][]*stubConn, devices)
	for i := range held {
		held[i] = h.busyDevice(fmt.Sprintf("device-%d", i), each, 100)
	}
	h.SetAdmitMode(AdmitByReplacement)

	newcomer, _ := h.stream(device("device-new"), src)
	require.False(t, newcomer.closed(), "the newcomer is admitted")
	require.Equal(t, devices*each, h.Flows())
	giver := -1
	for i, conns := range held {
		if n := closedCount(conns); n > 0 {
			require.Equal(t, 1, n)
			require.Equal(t, -1, giver, "one device gave up one flow")
			giver = i
		}
	}
	require.NotEqual(t, -1, giver)

	// The device now at 39 flows would need one holding 41, and one at 40
	// one holding 42.
	at39, _ := h.stream(device(fmt.Sprintf("device-%d", giver)), src)
	assert.True(t, at39.closed(), "a device one flow short of the others is refused")
	at40, _ := h.stream(device(fmt.Sprintf("device-%d", (giver+1)%devices)), src)
	assert.True(t, at40.closed(), "a device holding as many as the others is refused")
	assert.Equal(t, devices*each, h.Flows())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "replaced_heaviest", true))
	assert.EqualValues(t, 2, h.counted("proxy.admission.refusals", "admission_closed", true))
}

func TestReplacementAmongKeysHoldingOneOrTwoFlows(t *testing.T) {
	h := newHarness(t, Limits{})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")
	var one, two []*stubConn
	for i := range 20 {
		one = append(one, h.busyDevice(fmt.Sprintf("device-one-%d", i), 1, 100)...)
	}
	h.openAt(none, from("198.51.100.1"), 100)
	h.SetAdmitMode(AdmitByReplacement)

	// Every key holds one flow: a newcomer's flow would only move one.
	newcomer, _ := h.stream(device("device-new"), src)
	assert.True(t, newcomer.closed(), "refused among keys holding one flow each")
	source, _ := h.stream(none, from("198.51.100.2"))
	assert.True(t, source.closed())

	h.SetAdmitMode(AdmitAll)
	for i := range 20 {
		two = append(two, h.busyDevice(fmt.Sprintf("device-two-%d", i), 2, 100)...)
	}
	h.SetAdmitMode(AdmitByReplacement)

	// Those holding one or two get no flow from each other: a third flow
	// needs a key holding four, a second one a key holding three.
	third, _ := h.stream(device("device-two-0"), src)
	assert.True(t, third.closed())
	second, _ := h.stream(device("device-one-0"), src)
	assert.True(t, second.closed())
	assert.Zero(t, closedCount(one)+closedCount(two))

	// A key with no flow at all is two short of a key holding two.
	newcomer, _ = h.stream(device("device-new"), src)
	assert.False(t, newcomer.closed())
	assert.Zero(t, closedCount(one))
	assert.Equal(t, 1, closedCount(two))
	assert.Equal(t, 61, h.Flows())
}

func TestReplacementFromTheHeaviestIsLimitedPerClockTick(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	heavy := h.busyDevice("device-heavy", 12_000, 100)
	h.SetAdmitMode(AdmitByReplacement)

	admitted := 0
	for i := range 10_000 {
		if c, _ := h.stream(device(fmt.Sprintf("device-new-%d", i)), src); !c.closed() {
			admitted++
		}
	}
	assert.Equal(t, heaviestPerTick, admitted, "of 10,000 newcomers in one second")
	assert.Equal(t, heaviestPerTick, closedCount(heavy))
	assert.EqualValues(t, 10_000-heaviestPerTick, h.counted("proxy.admission.refusals", "admission_closed", true))

	h.now.Store(101)
	for i := range 1000 {
		h.stream(device(fmt.Sprintf("device-next-%d", i)), src)
	}
	assert.Equal(t, 2*heaviestPerTick, closedCount(heavy), "and as many in the next")
	assert.Equal(t, 12_000, h.Flows())
}

func TestReplacementTakesFromTheHeavierOfDevicesAndSources(t *testing.T) {
	h := newHarness(t, Limits{})
	none := clientcontext.ClientInfo{}
	device40 := h.busyDevice("device-40", 40, 100)
	var source100 []*stubConn
	for range 100 {
		source100 = append(source100, h.openAt(none, from("198.51.100.1"), 100))
	}
	h.SetAdmitMode(AdmitByReplacement)

	newcomer, _ := h.stream(device("device-new"), from("203.0.113.1"))
	assert.False(t, newcomer.closed())
	assert.Equal(t, 1, closedCount(source100), "the source holds more than any device")
	assert.Zero(t, closedCount(device40))
}

// Newcomers taking flows from a heavy device while it opens and closes its
// own, the mode changes and the clock runs.
func TestConcurrentReplacementFromTheHeaviest(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	var open sync.Mutex
	var conns []net.Conn
	keep := func(conn net.Conn) {
		open.Lock()
		conns = append(conns, conn)
		open.Unlock()
	}
	for range 2000 {
		_, conn := h.stream(device("device-heavy"), src)
		keep(conn)
	}
	h.SetAdmitMode(AdmitByReplacement)

	var workers sync.WaitGroup
	for w := range 8 {
		workers.Go(func() {
			buffer := make([]byte, 16)
			for i := range 1000 {
				info := device(fmt.Sprintf("device-%d-%d", w, i%50))
				switch i % 4 {
				case 0:
					info = device("device-heavy")
				case 1:
					info = clientcontext.ClientInfo{}
				}
				_, conn := h.stream(info, from(fmt.Sprintf("198.51.100.%d", w)))
				conn.Read(buffer)
				if i%3 == 0 {
					conn.Close()
				} else {
					keep(conn)
				}
			}
		})
	}
	stop := make(chan struct{})
	var clock sync.WaitGroup
	clock.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				now := h.now.Add(1)
				if now%8 == 0 {
					h.SetAdmitMode(AdmitMode(now / 8 % 3))
				} else {
					h.SetAdmitMode(AdmitByReplacement)
				}
				h.Stats()
			}
		}
	})
	workers.Wait()
	close(stop)
	clock.Wait()

	for _, conn := range conns {
		conn.Close()
	}
	assert.Equal(t, Stats{}, h.Stats())
}

// benchmarkRefused is the cost of a flow that is refused with 50,000 flows
// open, after prepare has run.
func benchmarkRefused(b *testing.B, mode AdmitMode, prepare func(r *Registry)) {
	r := unmetered(Limits{})
	fillActive(r, 50_000)
	prepare(r)
	open := r.Flows()
	r.SetAdmitMode(mode)
	ctx, metadata := context.Background(), from("203.0.113.1")
	conn := &stubConn{info: device("device-new")}
	b.ReportAllocs()
	for b.Loop() {
		r.RoutedConnection(ctx, conn, metadata, nil, nil)
	}
	if r.Flows() != open {
		b.Fatalf("%d flows open, want %d", r.Flows(), open)
	}
}

// BenchmarkRefusedAtAdmitNone is a new device's flow where devices without
// flows are refused.
func BenchmarkRefusedAtAdmitNone(b *testing.B) {
	benchmarkRefused(b, AdmitNone, func(*Registry) {})
}

// BenchmarkRefusedAtAdmitByReplacement is a flood of new devices with no idle
// flow to give up, once the heaviest devices have given what a clock tick
// allows: a look at the empty queue and at the limit for each.
func BenchmarkRefusedAtAdmitByReplacement(b *testing.B) {
	benchmarkRefused(b, AdmitByReplacement, func(r *Registry) {
		r.SetAdmitMode(AdmitByReplacement)
		for i := range heaviestPerTick {
			r.RoutedConnection(context.Background(), &stubConn{info: device(fmt.Sprintf("device-early-%d", i))}, from("203.0.113.1"), nil, nil)
		}
	})
}

// BenchmarkRefusedAtAdmitByReplacementAmongEquals is a new flow of a device
// that holds 15 flows in use where the heaviest hold 16: it looks at a few of
// them and finds none that holds two more.
func BenchmarkRefusedAtAdmitByReplacementAmongEquals(b *testing.B) {
	benchmarkRefused(b, AdmitByReplacement, func(r *Registry) {
		heavyKey(r, device("device-new"), 15)
	})
}

// BenchmarkReplacedFromHeaviest is new devices' flows admitted for flows of a
// device holding 10,000 in use, with 20,000 flows open: one clock tick's
// worth, 256 of them, an iteration. The cost of one is reported as ns/flow.
// The tick's scan for idle flows, which finds none, and putting the registry
// back as it was are not timed.
func BenchmarkReplacedFromHeaviest(b *testing.B) {
	const open = 20_000
	r := unmetered(Limits{})
	fillActive(r, open-10_000)
	heavyKey(r, device("device-heavy"), 10_000)
	r.SetAdmitMode(AdmitByReplacement)
	ctx, metadata := context.Background(), from("203.0.113.1")
	newcomers := make([]*stubConn, heaviestPerTick)
	for i := range newcomers {
		newcomers[i] = &stubConn{info: device(fmt.Sprintf("device-new-%d", i))}
	}
	admitted := make([]net.Conn, heaviestPerTick)
	// The clock stands still, so that no flow falls idle, and each iteration
	// is given a tick's worth of flows to take anew.
	if r.victims.take(r, r.now.Load()) != nil {
		b.Fatal("an idle flow was found")
	}
	nextTick := func() {
		r.heaviest.mu.Lock()
		r.heaviest.budget = tickBudget{}
		r.heaviest.mu.Unlock()
	}
	b.ReportAllocs()
	for b.Loop() {
		for i, conn := range newcomers {
			admitted[i] = r.RoutedConnection(ctx, conn, metadata, nil, nil)
		}
		b.StopTimer()
		// The mode is set past SetAdmitMode, which would have the next
		// flow scan for idle ones again.
		r.mode.Store(int32(AdmitAll))
		for _, conn := range admitted {
			conn.Close()
			r.RoutedConnection(ctx, &stubConn{info: device("device-heavy")}, metadata, nil, nil)
		}
		r.mode.Store(int32(AdmitByReplacement))
		if r.Flows() != open {
			b.Fatalf("%d flows open, want %d", r.Flows(), open)
		}
		nextTick()
		b.StartTimer()
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/heaviestPerTick, "ns/flow")
}

// heavyKey opens flows flows in use for one key: a device, or with no client
// info a source address.
func heavyKey(r *Registry, info clientcontext.ClientInfo, flows int) {
	ctx, metadata := context.Background(), from("198.51.100.1")
	for range flows {
		r.RoutedConnection(ctx, &stubConn{info: info}, metadata, nil, nil)
	}
}

// BenchmarkUnidentifiedCapWithOneHeavySource is a new unidentified flow at
// the process's cap when one source holds 45,000 flows and has no cap of its
// own: each one ends a flow of that source.
func BenchmarkUnidentifiedCapWithOneHeavySource(b *testing.B) {
	const flows = 45_000
	r := unmetered(Limits{Enforce: true, MaxUnidentifiedFlows: flows})
	heavyKey(r, clientcontext.ClientInfo{}, flows)
	ctx, metadata := context.Background(), from("198.51.100.1")
	b.ReportAllocs()
	for b.Loop() {
		r.RoutedConnection(ctx, &stubConn{}, metadata, nil, nil)
	}
	if r.Flows() != flows {
		b.Fatalf("%d flows open, want %d", r.Flows(), flows)
	}
}

// BenchmarkUnidentifiedCapWithOneHeavySourceParallel is the same from every
// processor at once: the admissions take their turns.
func BenchmarkUnidentifiedCapWithOneHeavySourceParallel(b *testing.B) {
	const flows = 45_000
	r := unmetered(Limits{Enforce: true, MaxUnidentifiedFlows: flows})
	heavyKey(r, clientcontext.ClientInfo{}, flows)
	ctx, metadata := context.Background(), from("198.51.100.1")
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r.RoutedConnection(ctx, &stubConn{}, metadata, nil, nil)
		}
	})
	if r.Flows() != flows {
		b.Fatalf("%d flows open, want %d", r.Flows(), flows)
	}
}

// BenchmarkRefusedAtAdmitNoneWithOneHeavyDevice is a new flow of a device
// that holds 45,000 flows in use, with no cap, where a flow is admitted only
// for one of the device's own idle flows.
func BenchmarkRefusedAtAdmitNoneWithOneHeavyDevice(b *testing.B) {
	const flows = 45_000
	r := unmetered(Limits{})
	heavyKey(r, device("device-heavy"), flows)
	r.SetAdmitMode(AdmitNone)
	ctx, metadata := context.Background(), from("198.51.100.1")
	conn := &stubConn{info: device("device-heavy")}
	b.ReportAllocs()
	for b.Loop() {
		r.RoutedConnection(ctx, conn, metadata, nil, nil)
	}
	if r.Flows() != flows {
		b.Fatalf("%d flows open, want %d", r.Flows(), flows)
	}
}
