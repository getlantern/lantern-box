package overload

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	kib = 1 << 10
	mib = 1 << 20
)

// world is a proxy whose memory is a function of its flows: base bytes when
// idle and cost bytes for each open flow. It is the Manager's source and its
// controller at once, so what the ladder sheds changes what it reads next.
//
// Its admission is simpler than the flow registry's. Under
// AdmitByReplacement it gives up only idle flows (see burst and arrive) and
// refuses when none is left; the registry, with no idle flow to give up, goes
// on to a flow of the client holding the most, in use or not, and limits how
// many flows a second are exchanged. Under AdmitNone it refuses every flow of
// a client without one and does not model a client swapping its own idle
// flow. What these tests show of the ladder holds for both; what they show
// of who loses a flow at Refusing does not carry over.
type world struct {
	m     *Manager
	clock time.Time

	budget uint64
	base   uint64
	cost   uint64
	flows  int

	// A shed flow's memory comes back releaseDelay later, or never. With
	// reuse it never goes back to the OS either, but new flows take it
	// before they take fresh memory: a heap whose freed pages the kernel
	// does not reclaim.
	releaseDelay time.Duration
	neverRelease bool
	reuse        bool
	pending      []pendingRelease
	stuck        uint64
	pool         uint64

	// garbage is heap that is no longer in use and not yet collected. It
	// grows by garbageRate bytes a second and is gone, out of the process
	// and off the box, when the manager forces a collection.
	garbage     uint64
	garbageRate uint64
	collections int
	collectedAt []time.Time

	// With collectRelease a shed flow's memory comes back only when the
	// manager forces a collection no sooner than exitDelay after the shed.
	collectRelease bool
	exitDelay      time.Duration
	uncollected    []pendingRelease

	// drift is memory, in bytes a second, that builds up whatever the flows
	// do and that no shed gives back.
	drift float64

	// arrivals is the rate of new flows per second from a device that
	// already has flows, each of which then sits idle: the burst of the
	// staging benchmarks. Unless every flow is admitted, each of its flows
	// takes the place of an idle one, while there are any, and is refused
	// otherwise.
	arrivals float64
	carry    float64
	// idle is how many of the open flows are idle, and so can be replaced.
	// Sheds take them first.
	idle int
	// replaced and refused count what became of the burst's flows while not
	// every flow was admitted.
	replaced, refused int

	mode        AdmitMode
	modes       []modeCall
	sheds       []shedCall
	admits      []admitCall // each change between admitting every flow and not
	maxPressure float64
	minFlows    int // fewest open after the first shed
	maxLevel    Level
}

type pendingRelease struct {
	at    time.Time
	bytes uint64
}

type shedCall struct {
	at            time.Time
	asked, closed int
	pressure      float64 // of the flows alone, before the shed
	total         float64 // of everything, before the shed
}

type admitCall struct {
	at    time.Time
	admit bool
}

type modeCall struct {
	at   time.Time
	mode AdmitMode
}

func newWorld(th Thresholds, budget, base, cost uint64) *world {
	w := &world{clock: time.Unix(1_700_000_000, 0), budget: budget, base: base, cost: cost}
	w.m = New(w, th, log.NewNOPFactory().Logger())
	w.m.src = w
	w.m.now = func() time.Time { return w.clock }
	w.m.collect = func() {}
	w.m.freeOSMemory = func() {
		w.garbage = 0
		w.collections++
		w.collectedAt = append(w.collectedAt, w.clock)
		kept := w.uncollected[:0]
		for _, p := range w.uncollected {
			if p.at.After(w.clock) {
				kept = append(kept, p)
			}
		}
		w.uncollected = kept
	}
	w.m.heapGrowth = func() uint64 { return w.garbage }
	w.m.heapStats = func() (idle, stacks uint64) { return 0, 0 }
	return w
}

func (w *world) used() uint64 {
	held := w.stuck + w.pool + w.garbage
	for _, p := range w.uncollected {
		held += p.bytes
	}
	kept := w.pending[:0]
	for _, p := range w.pending {
		if p.at.After(w.clock) {
			held += p.bytes
			kept = append(kept, p)
		}
	}
	w.pending = kept
	return w.base + uint64(w.flows)*w.cost + held
}

func (w *world) pressure() float64 { return float64(w.used()) / float64(w.budget) }

func (w *world) read() (sample, error) {
	return sample{container: true, used: w.used(), limit: w.budget}, nil
}

func (w *world) close() {}

func (w *world) Flows() int { return w.flows }

func (w *world) SetAdmitMode(mode AdmitMode) {
	if (mode == AdmitAll) != (w.mode == AdmitAll) {
		w.admits = append(w.admits, admitCall{w.clock, mode == AdmitAll})
	}
	w.mode = mode
	w.modes = append(w.modes, modeCall{w.clock, mode})
}

func (w *world) Shed(n int) int {
	closed := min(n, w.flows)
	flowPressure := float64(w.base+uint64(w.flows)*w.cost) / float64(w.budget)
	total := w.pressure()
	w.flows -= closed
	w.idle -= min(w.idle, closed)
	w.release(closed)
	w.sheds = append(w.sheds, shedCall{w.clock, n, closed, flowPressure, total})
	return closed
}

// release gives back the memory of closed flows the way this world does.
func (w *world) release(closed int) {
	bytes := uint64(closed) * w.cost
	switch {
	case w.collectRelease:
		w.uncollected = append(w.uncollected, pendingRelease{w.clock.Add(w.exitDelay), bytes})
	case w.reuse:
		w.pool += bytes
	case w.neverRelease:
		w.stuck += bytes
	case w.releaseDelay > 0:
		w.pending = append(w.pending, pendingRelease{w.clock.Add(w.releaseDelay), bytes})
	}
}

// burst is arrived flows of the device whose burst this is.
func (w *world) burst(arrived int) {
	if w.mode != AdmitAll {
		// Each takes the place of an idle flow and sits idle in its turn.
		// The count stays; the memory of the flows given up comes back as
		// that of any closed flow does.
		replaced := min(arrived, w.idle)
		w.release(replaced)
		w.pool -= min(w.pool, uint64(replaced)*w.cost)
		w.replaced += replaced
		w.refused += arrived - replaced
		return
	}
	w.flows += arrived
	w.idle += arrived
	w.pool -= min(w.pool, uint64(arrived)*w.cost)
}

// arrive is the first flow of a device that has none, a flow in use. It
// reports whether the flow was admitted.
func (w *world) arrive() bool {
	switch w.mode {
	case AdmitNone:
		return false
	case AdmitByReplacement:
		if w.idle == 0 {
			return false
		}
		w.idle--
		w.release(1)
	default:
		w.flows++
	}
	w.pool -= min(w.pool, w.cost)
	return true
}

// run lets d of the fake clock pass, sampling whenever the manager asks to.
func (w *world) run(d time.Duration) {
	for end := w.clock.Add(d); w.clock.Before(end); {
		next, _ := w.m.step(context.Background())
		w.clock = w.clock.Add(next)
		w.carry += w.arrivals * next.Seconds()
		arrived := int(w.carry)
		w.carry -= float64(arrived)
		w.burst(arrived)
		w.garbage += uint64(float64(w.garbageRate) * next.Seconds())
		w.stuck += uint64(w.drift * next.Seconds())
		w.maxLevel = max(w.maxLevel, w.m.State().Level)
		w.maxPressure = max(w.maxPressure, w.pressure())
		if len(w.sheds) > 0 && (w.minFlows == 0 || w.flows < w.minFlows) {
			w.minFlows = w.flows
		}
	}
}

func (w *world) shedTotal() (flows int) {
	for _, s := range w.sheds {
		flows += s.closed
	}
	return flows
}

func (w *world) shedsBetween(from, to time.Time) (calls int) {
	for _, s := range w.sheds {
		if !s.at.Before(from) && s.at.Before(to) {
			calls++
		}
	}
	return calls
}

func defaultsEnabled() Thresholds {
	th := DefaultThresholds()
	th.Enabled = true
	return th
}

func TestOneOffOvershootShedsOnce(t *testing.T) {
	// Idle at 0.30; 5,700 flows of 100 KiB put it at 0.857, past Shed (0.85).
	w := newWorld(defaultsEnabled(), 1000*mib, 300*mib, 100*kib)
	w.run(5 * time.Second)
	w.flows = 5700
	start := w.clock
	w.run(5 * time.Minute)

	require.Len(t, w.sheds, 1, "one episode brings it to the exit point")
	assert.InDelta(t, 2, w.sheds[0].at.Sub(start).Seconds(), 0.5, "on the third sample at the threshold")
	// (0.857-0.80)/(0.857-0.30) of the flows.
	assert.InDelta(t, 581, w.sheds[0].closed, 5)
	assert.InDelta(t, 0.80, w.pressure(), 0.002)
	// From there the count is held; nothing sheds further down.
	assert.Equal(t, Refusing, w.m.State().Level)
	assert.Equal(t, AdmitByReplacement, w.mode)
}

// The ss2022 run s1-c3 of the last staging round: a full route flat at 0.82,
// at Refusing, 0.03 under the Shed threshold, and one sample at 0.851 while
// something else on the box (an ssh login) held a few megabytes. That one
// sample shed 4,807 flows in five episodes.
func TestOneSampleOverTheShedThresholdShedsNothing(t *testing.T) {
	const budget, base, cost = 862*mib + 512*kib, 370 * mib, 34 * kib
	blip := uint64(budget * 31 / 1000)
	for _, lasts := range []time.Duration{time.Millisecond, 700 * time.Millisecond, 1500 * time.Millisecond} {
		t.Run("for "+lasts.String(), func(t *testing.T) {
			w := newWorld(defaultsEnabled(), budget, base, cost)
			w.run(5 * time.Second)
			w.flows = 10_150 // 0.82
			w.run(14 * time.Second)
			require.Equal(t, Refusing, w.m.State().Level)
			require.InDelta(t, 0.82, w.pressure(), 0.001)

			w.stuck = blip
			require.InDelta(t, 0.851, w.pressure(), 0.001)
			w.run(lasts)
			w.stuck = 0
			w.run(time.Minute)

			assert.Empty(t, w.sheds)
			assert.Equal(t, Refusing, w.maxLevel)
			assert.Equal(t, 10_150, w.flows)
		})
	}

	t.Run("three samples shed one episode, down to 0.80", func(t *testing.T) {
		th := defaultsEnabled()
		w := newWorld(th, budget, base, cost)
		w.run(5 * time.Second)
		w.flows = 10_150
		w.run(14 * time.Second)

		// 0.854 that stays: flows, not a visitor.
		w.flows = 11_040
		require.InDelta(t, 0.854, w.pressure(), 0.001)
		start := w.clock
		w.run(time.Minute)

		require.Len(t, w.sheds, 1)
		assert.InDelta(t, 2, w.sheds[0].at.Sub(start).Seconds(), 0.5)
		// (0.854-0.80)/(0.854-0.429) of the flows.
		assert.InDelta(t, 1405, w.sheds[0].closed, 15)
		assert.InDelta(t, 0.80, w.pressure(), 0.002)
		assert.Equal(t, Refusing, w.m.State().Level)
		assert.Equal(t, AdmitByReplacement, w.mode)
	})
}

// The ss2022 burst from the staging benchmark: a 937 MiB box idle at 370 MiB,
// 85 KiB a flow, 167 new flows a second for two minutes (20,000 flows, 14 MiB
// a second), then nothing. Unchecked it is past the budget after 35 seconds.
func TestContinuingBurstIsHeldUnderTheBudget(t *testing.T) {
	for _, delay := range []time.Duration{0, 2 * time.Second, 5 * time.Second} {
		t.Run("release after "+delay.String(), func(t *testing.T) {
			w := newWorld(defaultsEnabled(), 862*mib+512*kib, 370*mib, 85*kib)
			w.releaseDelay = delay
			w.run(10 * time.Second)

			w.arrivals = 167
			start := w.clock
			w.run(2 * time.Minute)
			w.arrivals = 0
			stop := w.clock
			w.run(3 * time.Minute)

			t.Logf("max pressure %.3f, %d sheds closed %d flows, %d flows open at the end, %d flows replaced and %d refused",
				w.maxPressure, len(w.sheds), w.shedTotal(), w.flows, w.replaced, w.refused)
			assert.Less(t, w.maxPressure, 1.0, "the kill line")
			assert.Less(t, w.maxPressure, 0.95)
			assert.Less(t, w.shedsBetween(start, stop), 60, "episodes, not a shed a second")

			// Once the arrivals stop, so does the shedding, and what is
			// open then stays. The level is wherever the burst left it:
			// under the Shed threshold nothing brings pressure down, so a
			// burst that stops between Refuse and Shed leaves the box
			// refusing.
			assert.Zero(t, w.shedsBetween(stop.Add(15*time.Second), w.clock))
			assert.Greater(t, w.flows, 2700)
			assert.Less(t, w.m.State().Level, Shedding)
		})
	}
}

// The S2 hold of the second staging run: flows constant, nothing arriving,
// and the Go heap growing by garbage that no collection is due for yet, here
// 2 MiB a second on top of flows that sit at 0.76 of the budget, just under
// Refuse (0.78). Left alone it is past Shed in under a minute.
func TestGarbageAloneNeitherRefusesNorSheds(t *testing.T) {
	w := newWorld(defaultsEnabled(), 862*mib+512*kib, 370*mib, 85*kib)
	w.run(5 * time.Second)
	w.flows = 3440
	w.garbageRate = 2 * mib
	w.run(10 * time.Minute)

	assert.Equal(t, Full, w.maxLevel, "the level never rises")
	assert.Empty(t, w.admits)
	assert.Empty(t, w.sheds)
	assert.Equal(t, 3440, w.flows)
	// 0.02 under Refuse, garbage is collected when it is a third of that
	// (as much again is then left to the threshold, and half of it is the
	// limit): 5.8 MiB, three seconds' worth, so every five seconds.
	assert.InDelta(t, 120, w.collections, 6)
}

// The capacity hold of the third staging run: 34 KiB a flow, flows constant
// at 0.835 of the budget, in Refusing and 0.015 under Shed, and 0.35 MiB of
// garbage a second. Left to the runtime it reached 0.845 in 92 seconds with
// no collection.
func TestGarbageJustUnderShedIsCollectedInTime(t *testing.T) {
	th := defaultsEnabled()
	w := newWorld(th, 862*mib+512*kib, 370*mib, 34*kib)
	w.run(5 * time.Second)
	w.flows = 10_547
	w.garbageRate = 358 * kib
	start := w.clock
	w.maxPressure = 0
	w.run(10 * time.Minute)

	assert.Empty(t, w.sheds)
	assert.Equal(t, Refusing, w.maxLevel)
	// Collected at 0.005, a third of the way to Shed: 4.3 MiB, 12 seconds.
	assert.Less(t, w.maxPressure, 0.835+0.007)
	last := start
	for _, at := range w.collectedAt {
		if at.Before(start) {
			continue
		}
		assert.LessOrEqual(t, at.Sub(last), 15*time.Second, "collection at %s", at.Sub(start))
		last = at
	}
	assert.Less(t, w.clock.Sub(last), 15*time.Second)
}

func TestRealGrowthUnderTheGarbageStillActs(t *testing.T) {
	const budget, base, cost = 862*mib + 512*kib, 370 * mib, 85 * kib
	w := newWorld(defaultsEnabled(), budget, base, cost)
	w.garbageRate = 2 * mib
	w.run(10 * time.Second)

	// The burst is past the Shed threshold (at 0.86) when the ladder first
	// samples it, so flows are shed while it goes on.
	w.flows, w.idle = 4480, 4480
	w.arrivals = 167
	w.run(2 * time.Minute)
	w.arrivals = 0
	w.run(3 * time.Minute)

	t.Logf("max pressure %.3f, %d sheds closed %d flows, %d flows open at the end, %d collections",
		w.maxPressure, len(w.sheds), w.shedTotal(), w.flows, w.collections)
	require.NotEmpty(t, w.admits)
	require.NotEmpty(t, w.sheds)
	assert.False(t, w.admits[0].admit)
	assert.Less(t, w.maxPressure, 1.0)
	assert.Greater(t, w.flows, 3500)
	// Each shed was decided on memory the flows hold: the garbage of at
	// most the five seconds between two collections is 10 MiB.
	th := defaultsEnabled()
	for _, s := range w.sheds {
		assert.GreaterOrEqual(t, s.pressure+float64(10*mib)/budget, th.Refuse-th.ExitMargin, "shed at %s", s.at)
	}
}

// The same burst when a closed flow's memory comes back too late for episodes
// to show an effect in their settle time. From Refusing on the burst's flows
// take the place of idle ones, so the count is held, but the memory of the
// flows given up is in flight for one lag, as that of shed flows is. Two
// things are then forced by the lag alone, whatever is shed: pressure climbs
// at the arrival rate (1.6% of the budget a second) for one lag after the
// Shed threshold, and the flows closed but not yet released take the place of
// open ones. The emergency rule is what keeps the ladder at those bounds
// instead of stalling under the burst; where pressure reaches its threshold
// it sheds a share of the flows every interval for as long as the lag hides
// the effect, and with the count held nothing fills the gap it leaves until
// the level is back under Refusing.
func TestContinuingBurstWithLateReleaseStaysAtWhatTheLagForces(t *testing.T) {
	const (
		budget   = 862*mib + 512*kib
		base     = 370 * mib
		cost     = 85 * kib
		arrivals = 167
	)
	th := defaultsEnabled()
	for _, lag := range []time.Duration{8 * time.Second, 15 * time.Second} {
		t.Run("release after "+lag.String(), func(t *testing.T) {
			w := newWorld(th, budget, base, cost)
			w.releaseDelay = lag
			w.run(10 * time.Second)

			w.arrivals = arrivals
			w.run(2 * time.Minute)
			minDuringBurst := w.minFlows
			w.arrivals = 0
			w.run(3 * time.Minute)

			inFlight := arrivals * lag.Seconds() // flows closed and not yet released
			forcedPeak := th.Shed + inFlight*cost/budget
			fits := (shedExit(th)*budget-base)/cost - inFlight // open flows that fit under the exit point during the burst

			t.Logf("max pressure %.3f (the lag forces %.3f); fewest flows open during the burst %d, at the end %d (%.0f fit beside the %.0f in flight); %d sheds closed %d",
				w.maxPressure, forcedPeak, minDuringBurst, w.flows, fits, inFlight, len(w.sheds), w.shedTotal())
			assert.Less(t, w.maxPressure, forcedPeak+0.01)
			if w.maxPressure < th.Emergency {
				assert.Greater(t, float64(minDuringBurst), 0.8*fits, "not shed below what the lag forces")
			}
			assert.Greater(t, float64(w.flows), 0.8*fits)
			assert.Less(t, w.m.State().Level, Shedding)
		})
	}
}

// The same burst on a box where shedding makes room for the flows that arrive
// but used memory does not fall: what the staging box did with transparent
// huge pages on. Pressure that stays level while flows pour in is the shed
// working, and stopping it would let the burst through.
func TestContinuingBurstIsHeldWhenFreedMemoryIsOnlyReused(t *testing.T) {
	w := newWorld(defaultsEnabled(), 862*mib+512*kib, 370*mib, 85*kib)
	w.reuse = true
	w.run(10 * time.Second)

	// The burst is past the Shed threshold (at 0.86) when the ladder first
	// samples it, so flows are shed while it goes on, each of its flows
	// taking the memory an idle one gave up.
	w.flows, w.idle = 4480, 4480
	w.arrivals = 167
	w.run(2 * time.Minute)
	w.arrivals = 0
	stop := w.clock
	w.run(3 * time.Minute)

	t.Logf("max pressure %.3f, %d sheds closed %d flows, %d flows open at the end",
		w.maxPressure, len(w.sheds), w.shedTotal(), w.flows)
	assert.Less(t, w.maxPressure, 1.0, "the kill line")
	// With the arrivals gone nothing shows an effect any more, and the
	// shedding stops instead of closing what is left.
	assert.Less(t, w.shedsBetween(stop.Add(15*time.Second), w.clock), 5)
	assert.Greater(t, w.flows, 3000)
}

// The burst of one device stops growing at Refusing: each of its flows is
// admitted in exchange for one of the idle flows it opened before, and with
// memory that comes back at once the box stays where it was.
func TestBurstDoesNotGrowAtRefusing(t *testing.T) {
	th := defaultsEnabled()
	w := newWorld(th, 862*mib+512*kib, 370*mib, 85*kib)
	w.run(10 * time.Second)

	w.arrivals = 167
	w.run(2 * time.Minute)
	require.Equal(t, Refusing, w.m.State().Level)
	require.Equal(t, AdmitByReplacement, w.mode)
	refusingSince := w.modes[0].at
	atRefusing := w.flows
	w.run(2 * time.Minute)

	t.Logf("%d flows open, %d replaced, %d refused, max pressure %.3f", w.flows, w.replaced, w.refused, w.maxPressure)
	assert.Equal(t, atRefusing, w.flows, "the count is where it was two minutes ago")
	// What arrived in the seconds before the level was sampled is all that
	// is above the Refuse threshold.
	assert.Less(t, w.maxPressure, th.Refuse+0.02)
	assert.Empty(t, w.sheds)
	assert.Equal(t, Refusing, w.maxLevel)
	assert.InDelta(t, 167*w.clock.Sub(refusingSince).Seconds(), w.replaced, 167*2, "every flow of the burst since took an idle flow's place")
	assert.Zero(t, w.refused)

	// Flows in use only: nothing to give up, and the burst is refused.
	w.idle = 0
	w.run(time.Minute)
	assert.Equal(t, atRefusing, w.flows)
	assert.InDelta(t, 167*60, w.refused, 167*2)
}

// A device with no open flow is served at Refusing as long as an idle flow is
// left to give up for it, and refused at Shedding.
func TestLateDeviceIsAdmittedAtRefusingWhileIdleFlowsAreLeft(t *testing.T) {
	const budget, base, cost = 1000 * mib, 300 * mib, 100 * kib
	w := newWorld(defaultsEnabled(), budget, base, cost)
	w.run(5 * time.Second)
	require.True(t, w.arrive(), "below Refusing every flow is admitted")

	// 0.80: at Refusing, with 1,000 of the flows idle.
	w.flows, w.idle = 5120, 1000
	w.run(5 * time.Second)
	require.Equal(t, Refusing, w.m.State().Level)
	for i := range 1000 {
		require.True(t, w.arrive(), "late device %d", i)
	}
	assert.Equal(t, 5120, w.flows, "one in, one out")
	assert.False(t, w.arrive(), "with only flows in use left, a late device is refused")

	// 0.86 for three samples: at Shedding nobody new is admitted, idle
	// flows or not.
	w.flows, w.idle = 5740, 1000
	for range 10 {
		if w.run(time.Millisecond); w.m.State().Level == Shedding {
			break
		}
	}
	require.Equal(t, Shedding, w.m.State().Level)
	assert.Equal(t, AdmitNone, w.mode)
	assert.False(t, w.arrive())
}

func TestDelayedReleaseDoesNotShedEverything(t *testing.T) {
	// Idle at 0.43; 5,000 flows of 88 KiB put it at 0.86. A shed flow's
	// memory comes back 45 seconds later.
	w := newWorld(defaultsEnabled(), 1000*mib, 430*mib, 88*kib)
	w.releaseDelay = 45 * time.Second
	w.run(5 * time.Second)
	w.flows = 5000
	start := w.clock
	w.run(10 * time.Minute)

	t.Logf("%d sheds closed %d flows: %+v", len(w.sheds), w.shedTotal(), w.sheds)
	assert.GreaterOrEqual(t, w.flows, 3750, "three quarters of the flows survive")
	assert.Equal(t, 2, w.shedsBetween(start, start.Add(30*time.Second)), "two episodes without effect, then it stops")
	assert.Less(t, w.m.State().Level, Shedding, "and the memory that was on its way ends the shedding")
	assert.Less(t, w.pressure(), 0.80)
}

func TestMemoryThatNeverComesBack(t *testing.T) {
	// As above, but what a shed flow held is never released: the stalled
	// destination of the hysteria2 benchmark.
	w := newWorld(defaultsEnabled(), 1000*mib, 430*mib, 88*kib)
	w.neverRelease = true
	w.run(5 * time.Second)
	w.flows = 5000
	start := w.clock
	w.run(30 * time.Second)

	require.Len(t, w.sheds, 2, "shedding stops after two futile episodes")
	assert.Equal(t, 695, w.sheds[0].closed, "(0.86-0.80)/(0.86-0.43) of the flows")
	assert.Equal(t, 300, w.sheds[1].closed, "half that share of the rest: the first showed nothing")
	stalled := w.sheds[1].at.Add(3 * time.Second)
	require.Len(t, w.admits, 1)
	require.False(t, w.admits[0].admit)

	// Single retries follow, 30 s after the verdict and then at doubling
	// distances up to 5 minutes, each smaller than the last.
	w.run(15*time.Minute - 30*time.Second)
	t.Logf("sheds: %+v", w.sheds)
	require.Len(t, w.sheds, 7)
	wantGap := []time.Duration{33 * time.Second, 63 * time.Second, 123 * time.Second, 243 * time.Second, 303 * time.Second}
	for i, want := range wantGap {
		gap := w.sheds[i+2].at.Sub(w.sheds[i+1].at)
		assert.InDeltaf(t, want.Seconds(), gap.Seconds(), 1.5, "retry %d", i+1)
		assert.Lessf(t, w.sheds[i+2].closed, w.sheds[i+1].closed, "retry %d", i+1)
	}
	assert.GreaterOrEqual(t, w.flows, 3500, "seven tenths of the flows survive fifteen minutes of it")

	// The level still reports the pressure, but after ten minutes of futile
	// shedding new clients are admitted again, once.
	assert.Equal(t, Shedding, w.m.State().Level)
	require.Len(t, w.admits, 2)
	assert.True(t, w.admits[1].admit)
	assert.InDelta(t, (10 * time.Minute).Seconds(), w.admits[1].at.Sub(stalled).Seconds(), 2)
	assert.Greater(t, w.admits[1].at.Sub(start), 10*time.Minute)
}

func TestSheddingResumesWhenMemoryComesBackAgain(t *testing.T) {
	w := newWorld(defaultsEnabled(), 1000*mib, 430*mib, 88*kib)
	w.neverRelease = true
	w.run(5 * time.Second)
	w.flows = 5000
	w.run(20 * time.Second)
	require.Len(t, w.sheds, 2)

	// The flows release their memory again, but the first two sheds' stays
	// stuck: the retry shows an effect, and full episodes follow until the
	// pressure is under the exit point.
	w.neverRelease = false
	w.run(5 * time.Minute)
	assert.Greater(t, len(w.sheds), 2)
	assert.Equal(t, Refusing, w.m.State().Level)
	assert.Less(t, w.pressure(), 0.81)
	assert.Equal(t, AdmitByReplacement, w.mode)
}

// A shed flow's memory is on the heap until its goroutines have exited and a
// collection has run: it comes back when the manager forces one late enough
// after the shed, and not otherwise. A shed judged before that looks futile
// and is followed by another that was not needed.
func TestShedIsJudgedOnMemoryACollectionHasReturned(t *testing.T) {
	tests := []struct {
		name      string
		settleMS  int
		exitDelay time.Duration
	}{
		{"goroutines gone in half a second", 3000, 500 * time.Millisecond},
		{"in four seconds, with a six second settle", 6000, 4 * time.Second},
		{"the shortest settle and the fastest sampling there are", minSettleMS, 500 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			th := defaultsEnabled()
			th.SettleMS = tt.settleMS
			if tt.settleMS == minSettleMS {
				th.IntervalMS = minIntervalMS
			}
			// As in TestOneOffOvershootShedsOnce: one episode is enough.
			w := newWorld(th, 1000*mib, 300*mib, 100*kib)
			w.collectRelease = true
			w.exitDelay = tt.exitDelay
			w.run(5 * time.Second)
			w.flows = 5700
			w.run(5 * time.Minute)

			require.Len(t, w.sheds, 1)
			assert.Equal(t, Refusing, w.m.State().Level)
			assert.Less(t, w.pressure(), 0.81)
		})
	}
}

// The shape of the hysteria2 run h2-win-c3: a stay at Shedding has brought
// pressure to just above its exit point (0.805 against 0.80), and it sits
// there; then memory that no flow count explains climbs by 0.0013 of the
// budget a second. The stay must end at the plateau without sheds aimed at
// 0.005, and the climb must be met with sheds when it has stayed at the Shed
// threshold for three samples, long before the emergency line.
func TestPlateauAboveTheExitPointThenASteadyClimb(t *testing.T) {
	const budget, base, cost = 1000 * mib, 430 * mib, 88 * kib
	th := defaultsEnabled()
	w := newWorld(th, budget, base, cost)
	w.run(5 * time.Second)
	w.flows = 5000 // 0.86
	for range 10 {
		if w.run(time.Millisecond); len(w.sheds) > 0 {
			break
		}
	}
	require.Len(t, w.sheds, 1)
	require.Equal(t, Shedding, w.m.State().Level)

	// The shed leaves 0.80; flows come back until pressure is 0.805, and
	// nothing moves for a minute.
	w.flows = 4364
	require.InDelta(t, 0.805, w.pressure(), 0.0005)
	w.run(time.Minute)
	require.Len(t, w.sheds, 1, "no shed aimed at 0.005")
	assert.Equal(t, Refusing, w.m.State().Level, "the stay is over")

	w.maxPressure = 0
	w.drift = 0.0013 * budget
	climb := w.clock
	w.run(5 * time.Minute)

	t.Logf("max pressure %.3f, sheds %+v", w.maxPressure, w.sheds[1:])
	require.Greater(t, len(w.sheds), 1)
	first := w.sheds[1]
	// 0.045 at 0.0013 a second is 35 seconds, and two more for the three
	// samples.
	assert.InDelta(t, 37, first.at.Sub(climb).Seconds(), 3)
	assert.InDelta(t, th.Shed, first.total, 0.01, "shed again on reaching the Shed threshold")
	assert.Less(t, w.maxPressure, th.Shed+0.03)
	assert.Less(t, w.maxPressure, th.Emergency)
}
