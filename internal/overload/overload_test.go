package overload

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const testBudget = 10_000

// fakeSource reports a container whose limit is testBudget, so a used value
// of 7000 is pressure 0.70.
type fakeSource struct {
	smp    sample
	err    error
	closed bool
}

func (s *fakeSource) read() (sample, error) { return s.smp, s.err }
func (s *fakeSource) close()                { s.closed = true }

func (s *fakeSource) set(used uint64) {
	s.smp = sample{container: true, used: used, limit: testBudget}
}

type fakeController struct {
	flows int
	modes []AdmitMode // every SetAdmitMode call, in order
	// admit is each change between admitting every flow (true) and
	// restricting new ones (false), in order.
	admit []bool
	shed  []int // every Shed argument, in order
}

func (c *fakeController) SetAdmitMode(mode AdmitMode) {
	all := mode == AdmitAll
	if was := len(c.modes) == 0 || c.modes[len(c.modes)-1] == AdmitAll; was != all {
		c.admit = append(c.admit, all)
	}
	c.modes = append(c.modes, mode)
}

func (c *fakeController) Flows() int { return c.flows }
func (c *fakeController) Shed(n int) int {
	c.shed = append(c.shed, n)
	n = min(n, c.flows)
	c.flows -= n
	return n
}

// rig is a Manager on a fake source, controller and clock, with pressure
// scripted by the test. tick samples once and advances the clock by the
// interval the manager asked for.
type rig struct {
	m      *Manager
	src    *fakeSource
	ctl    *fakeController
	clock  time.Time
	frees  []freeCall  // every FreeOSMemory call
	shedAt []time.Time // the clock at every Shed call
	modeAt []time.Time // the clock at every SetAdmitMode call

	// afterFree, when not zero, is what the source reads once FreeOSMemory
	// has been called: the memory left when the garbage is gone.
	afterFree uint64
	// garbage is what the Go heap has grown by since its last collection.
	garbage uint64
	// idle is the heap the runtime holds without using it, stacks what it
	// has given to goroutine stacks; onFree, when set, runs in FreeOSMemory.
	idle, stacks uint64
	onFree       func()
}

type freeCall struct {
	at    time.Time
	sheds int // Shed calls made before it
}

func newRig(th Thresholds) *rig {
	r := &rig{src: &fakeSource{}, ctl: &fakeController{}, clock: time.Unix(1_700_000_000, 0)}
	r.m = New(r.ctl, th, log.NewNOPFactory().Logger())
	r.m.src = r.src
	r.m.now = func() time.Time { return r.clock }
	r.m.collect = func() {}
	r.m.freeOSMemory = func() {
		r.frees = append(r.frees, freeCall{at: r.clock, sheds: len(r.ctl.shed)})
		if r.onFree != nil {
			r.onFree()
		}
		if r.afterFree != 0 {
			r.src.set(r.afterFree)
		}
	}
	r.m.heapGrowth = func() uint64 { return r.garbage }
	r.m.heapStats = func() (idle, stacks uint64) { return r.idle, r.stacks }
	return r
}

func (r *rig) tick(used uint64) time.Duration {
	r.src.set(used)
	return r.tickRead()
}

func (r *rig) tickRead() time.Duration {
	sheds, modes := len(r.ctl.shed), len(r.ctl.modes)
	next, _ := r.m.step(context.Background())
	for range len(r.ctl.shed) - sheds {
		r.shedAt = append(r.shedAt, r.clock)
	}
	for range len(r.ctl.modes) - modes {
		r.modeAt = append(r.modeAt, r.clock)
	}
	r.clock = r.clock.Add(next)
	return next
}

// tickFor samples the same pressure for at least d of the fake clock.
func (r *rig) tickFor(used uint64, d time.Duration) {
	for end := r.clock.Add(d); r.clock.Before(end); {
		r.tick(used)
	}
}

// ladder is the thresholds the scripted tests are written against: levels at
// 0.70, 0.80 and 0.90, on the first sample that reaches them. A stay at
// Shedding sizes its sheds for 0.85 and ends, at Refusing, below 0.86 (the
// exit point and its slack); Refusing ends below 0.75 and Full below 0.65. One
// episode sheds at most a tenth and settles for 3 to 30 seconds, and the
// emergency line is at 0.97.
func ladder() Thresholds {
	return Thresholds{
		Full:         0.70,
		Refuse:       0.80,
		Shed:         0.90,
		ExitMargin:   0.05,
		ShedFraction: 0.10,
		IntervalMS:   1000,
		HostReserve:  0.08,
		SettleMS:     3000,
		SettleMaxMS:  30_000,
		Emergency:    0.97,
		ShedSamples:  1,
	}
}

func enabled() Thresholds {
	th := ladder()
	th.Enabled = true
	return th
}

func TestLadderHysteresis(t *testing.T) {
	steps := []struct {
		used uint64
		want Level
	}{
		{5000, Normal},
		{6900, Normal},
		{7000, Full},     // enters at the threshold itself
		{6600, Full},     // above 0.65: held
		{6400, Normal},   // below 0.65: left
		{8000, Refusing}, // skips Full
		{7600, Refusing}, // above 0.75: held
		{7400, Full},     // below 0.75, above 0.65
		{8900, Refusing},
		{9000, Shedding},
		{8700, Shedding}, // above 0.85 by more than the slack: held
		{8550, Refusing}, // the stay at Shedding is over; refusing goes on
		{7700, Refusing},
		{9100, Shedding},
		{7400, Full}, // under both exit points at once
		{6400, Normal},
		{9500, Shedding}, // straight from Normal
		{3000, Normal},   // and straight back
	}
	r := newRig(enabled())
	for i, s := range steps {
		r.tick(s.used)
		got := r.m.State()
		require.Equalf(t, s.want, got.Level, "step %d: used %d", i, s.used)
		assert.Equal(t, s.used, got.UsedBytes)
		assert.Equal(t, uint64(testBudget), got.BudgetBytes)
		assert.InDelta(t, float64(s.used)/testBudget, got.Pressure, 1e-12)
	}
}

func TestAdmissionTogglesOncePerCrossing(t *testing.T) {
	r := newRig(enabled())
	for _, used := range []uint64{5000, 7500, 8100, 8300, 9200, 9600, 8200, 7700, 7650} {
		r.tick(used)
	}
	assert.Equal(t, []bool{false}, r.ctl.admit, "refused once on the way up, through Refusing and Shedding")

	for _, used := range []uint64{7400, 7000, 5000} {
		r.tick(used)
	}
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "restored once on the way down")

	r.tick(9500)
	r.tick(1000)
	assert.Equal(t, []bool{false, true, false, true}, r.ctl.admit)
}

func TestAdmitModeFollowsTheLevel(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 1000
	r.tick(5000)
	r.tick(7500)
	assert.Empty(t, r.ctl.modes, "Full admits every flow, as Normal does")

	r.tick(8100)
	assert.Equal(t, []AdmitMode{AdmitByReplacement}, r.ctl.modes, "Refusing admits a flow for an idle one")
	r.tick(8300)
	assert.Equal(t, []AdmitMode{AdmitByReplacement}, r.ctl.modes)

	r.tick(9200)
	assert.Equal(t, []AdmitMode{AdmitByReplacement, AdmitNone}, r.ctl.modes, "Shedding refuses clients with no open flow")
	r.tick(9800)
	assert.Equal(t, []AdmitMode{AdmitByReplacement, AdmitNone}, r.ctl.modes, "and so does an emergency")

	// Shedding that frees nothing stops; the level and the mode stay.
	r.tickFor(9200, 2*time.Minute)
	require.Equal(t, Shedding, r.m.State().Level)
	assert.Equal(t, []AdmitMode{AdmitByReplacement, AdmitNone}, r.ctl.modes, "a stalled ladder keeps refusing")

	// A stay at Shedding ends at Full.
	r.tick(7400)
	require.Equal(t, Full, r.m.State().Level)
	assert.Equal(t, []AdmitMode{AdmitByReplacement, AdmitNone, AdmitAll}, r.ctl.modes)

	// Straight to Shedding skips the exchange.
	r.tick(9200)
	assert.Equal(t, []AdmitMode{AdmitByReplacement, AdmitNone, AdmitAll, AdmitNone}, r.ctl.modes)
}

func TestShedSizeFollowsOvershoot(t *testing.T) {
	// Shedding ends below 0.85, so a shed at pressure p aims at p-0.85 and
	// takes that share of what the flows hold, p-floor.
	tests := []struct {
		name         string
		floor        uint64 // idle pressure sampled first; 0 for none
		used         uint64
		shedFraction float64
		want         int // of 1000 flows
	}{
		{"overshoot over what the flows hold", 2000, 9000, 0.25, 72}, // 0.05/0.70
		{"a larger overshoot", 4000, 9500, 0.25, 182},                // 0.10/0.55
		{"capped at shed_fraction", 8000, 9500, 0.25, 250},           // 0.10/0.15
		{"no floor below the pressure: the cap", 0, 9500, 0.25, 250},
		{"shed_fraction below the 2% floor wins", 2000, 9000, 0.01, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			th := enabled()
			th.ShedFraction = tt.shedFraction
			r := newRig(th)
			if tt.floor != 0 {
				r.tick(tt.floor)
			}
			r.ctl.flows = 1000
			r.tick(tt.used)
			assert.Equal(t, []int{tt.want}, r.ctl.shed)
		})
	}

	t.Run("a small overshoot sheds the 2% floor", func(t *testing.T) {
		th := enabled()
		th.ShedFraction = 0.25
		r := newRig(th)
		r.tick(500)
		r.ctl.flows = 1000
		r.tick(9000)
		require.Len(t, r.ctl.shed, 1)
		// Still Shedding at 0.862, and no longer falling: 0.012/0.812 is
		// 1.5%.
		r.ctl.flows = 1000
		r.tickFor(8620, 5*time.Second)
		require.Len(t, r.ctl.shed, 2)
		assert.Equal(t, 20, r.ctl.shed[1])
	})

	t.Run("at least one flow", func(t *testing.T) {
		r := newRig(enabled())
		r.ctl.flows = 3
		r.tick(9500)
		assert.Equal(t, []int{1}, r.ctl.shed)
	})
}

func TestFloorFollowsLowsAtOnceAndRisesSlowly(t *testing.T) {
	th := enabled()
	th.ShedFraction = 0.5
	r := newRig(th)

	// An hour at 0.60 after a low of 0.20 closes 1-0.99^60 = 45% of the gap:
	// the floor is 0.381.
	r.tick(2000)
	r.tickFor(6000, time.Hour)
	r.ctl.flows = 1000
	r.tick(9000)
	require.Len(t, r.ctl.shed, 1)
	assert.InDelta(t, 97, r.ctl.shed[0], 1) // 0.05/(0.90-0.381); 72 with the floor still at 0.20

	// A new low is the floor at once.
	r.tick(1000)
	r.tickFor(1000, 5*time.Second)
	r.ctl.flows = 1000
	r.tick(9000)
	require.Len(t, r.ctl.shed, 2)
	assert.InDelta(t, 63, r.ctl.shed[1], 1) // 0.05/0.80
}

func TestNeverShedsWithoutFlows(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.tickFor(9500, 20*time.Minute)
	assert.Empty(t, r.ctl.shed)
	assert.Equal(t, Shedding, r.m.State().Level)
}

func TestShedSettlesBeforeTheNext(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 10_000
	r.tick(9200)
	require.Len(t, r.ctl.shed, 1)

	// Pressure stays put, above the Shed threshold, and samples come more
	// than once a second at first: still nothing before settle_ms.
	r.tickFor(9200, 5*time.Second)
	require.Len(t, r.ctl.shed, 2)
	wait := r.shedAt[1].Sub(r.shedAt[0])
	assert.GreaterOrEqual(t, wait, 3*time.Second)
	assert.Less(t, wait, 4*time.Second+500*time.Millisecond)
}

func TestShedWaitsWhilePressureFalls(t *testing.T) {
	fall := func(r *rig, from uint64, perTick uint64, ticks int) {
		for i := range ticks {
			r.tick(from - uint64(i+1)*perTick)
		}
	}

	// With a margin of 0.15 the stay at Shedding ends at the Refuse
	// threshold, 0.80: room for a long fall.
	wide := enabled()
	wide.ExitMargin = 0.15

	t.Run("until it stops falling", func(t *testing.T) {
		r := newRig(wide)
		r.tick(4000)
		r.ctl.flows = 10_000
		r.tick(9200)
		// 0.01 a second down to 0.82: well past settle_ms, still Shedding.
		fall(r, 9200, 100, 10)
		require.Equal(t, Shedding, r.m.State().Level)
		require.Len(t, r.ctl.shed, 1, "the shed is still paying off")

		r.tick(8200)
		assert.Len(t, r.ctl.shed, 2, "stalled above the exit point: shed again")
	})

	t.Run("but not past settle_max_ms", func(t *testing.T) {
		th := wide
		th.SettleMaxMS = 8000
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 10_000
		r.tick(9200)
		fall(r, 9200, 100, 10)
		require.Len(t, r.ctl.shed, 2)
		wait := r.shedAt[1].Sub(r.shedAt[0])
		assert.GreaterOrEqual(t, wait, 8*time.Second)
		assert.Less(t, wait, 9*time.Second+500*time.Millisecond)
	})

	t.Run("and not while pressure is back at the shed threshold", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.ctl.flows = 10_000
		r.tick(9600)
		// Falling just as fast, but from 0.96: flows keep arriving and the
		// box is still past the threshold when settle_ms is over.
		fall(r, 9600, 100, 5)
		require.Len(t, r.ctl.shed, 2)
		assert.Less(t, r.shedAt[1].Sub(r.shedAt[0]), 4*time.Second+500*time.Millisecond)
	})
}

func TestEmergencyShedsEveryIntervalWhateverCameBefore(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 1000

	// Stuck at 0.92: two futile episodes, and shedding has stopped.
	r.tickFor(9200, 20*time.Second)
	require.Equal(t, []int{100, 45}, r.ctl.shed)

	// At 0.98 neither the stall nor the settle time counts: a tenth of the
	// flows goes every second, and not faster though the samples do.
	r.tickFor(9800, 4*time.Second+500*time.Millisecond)
	require.Equal(t, []int{100, 45, 86, 77, 70, 63, 56}, r.ctl.shed)
	for i := 3; i < len(r.shedAt); i++ {
		gap := r.shedAt[i].Sub(r.shedAt[i-1])
		assert.GreaterOrEqual(t, gap, time.Second)
		assert.LessOrEqual(t, gap, 1250*time.Millisecond)
	}

	// Below the line again and stuck there: the run is judged as one
	// episode, futile, and the ladder is back where it was, shedding
	// nothing but its spaced retries.
	sheds := len(r.ctl.shed)
	r.tickFor(9600, 25*time.Second)
	assert.Len(t, r.ctl.shed, sheds)
	r.tickFor(9600, 10*time.Minute)
	assert.LessOrEqual(t, len(r.ctl.shed)-sheds, 5)
	assert.Equal(t, Shedding, r.m.State().Level)
}

func TestEmergencyNeverShedsWithoutFlows(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.tickFor(9900, time.Minute)
	assert.Empty(t, r.ctl.shed)
}

func TestEmergencyRunIsJudgedOnWhatItFreed(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 1000
	r.tickFor(9200, 20*time.Second) // stalled
	require.Len(t, r.ctl.shed, 2)
	r.tickFor(9800, 2*time.Second)
	sheds := len(r.ctl.shed)
	require.Greater(t, sheds, 2)

	// The run closed some 160 flows, which held 0.08 of the budget, and
	// pressure is down by 0.04. That is far from the stay's exit point at
	// 0.85, but it is the run working: ordinary episodes go on, at full
	// size.
	r.tickFor(9400, 5*time.Second)
	require.Greater(t, len(r.ctl.shed), sheds)
	flows := r.ctl.flows + r.ctl.shed[sheds]
	assert.InDelta(t, 0.10*float64(flows), r.ctl.shed[sheds], 1, "not halved")
}

// freesBetween counts the FreeOSMemory calls from after seconds after a shed
// up to before seconds after it.
func (r *rig) freesBetween(shed int, after, before time.Duration) (n int) {
	for _, f := range r.frees {
		if d := f.at.Sub(r.shedAt[shed]); d >= after && d < before {
			n++
		}
	}
	return n
}

func TestCollectsBeforeAShedAndReleasesAfterIt(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 100_000

	r.tick(9500)
	require.Len(t, r.ctl.shed, 1)
	require.Len(t, r.frees, 1)
	assert.Zero(t, r.frees[0].sheds, "collected before the shed, not right after it")

	// The pressure does not move: a second episode, then a stall and one
	// retry. Each shed is followed by a release a second later, whatever
	// was collected just before it, and by no other before it is judged
	// two seconds after that.
	r.tickFor(9500, 45*time.Second)
	require.Len(t, r.ctl.shed, 3)
	for shed := range r.shedAt {
		assert.Zerof(t, r.freesBetween(shed, time.Nanosecond, time.Second), "shed %d: the closed flows are given a second to go", shed)
		assert.Equalf(t, 1, r.freesBetween(shed, time.Second, 1500*time.Millisecond), "shed %d", shed)
		assert.Zerof(t, r.freesBetween(shed, 1500*time.Millisecond, 3500*time.Millisecond), "shed %d", shed)
	}
	assert.Len(t, r.frees, 5, "two collections before a shed, three releases after one")
}

func TestReleasesAgainBeforeJudgingALongSettle(t *testing.T) {
	th := enabled()
	th.SettleMS = 6000
	r := newRig(th)
	r.tick(4000)
	r.ctl.flows = 100_000
	r.tick(9500)
	r.tickFor(9500, 10*time.Second)
	require.GreaterOrEqual(t, len(r.ctl.shed), 2)

	assert.Equal(t, 1, r.freesBetween(0, time.Second, 1500*time.Millisecond))
	assert.Zero(t, r.freesBetween(0, 1500*time.Millisecond, 6*time.Second))
	// The step that judges the first shed, and sheds again, starts with a
	// release: the one before is five seconds old.
	judged := r.shedAt[1].Sub(r.shedAt[0])
	assert.Equal(t, 1, r.freesBetween(0, judged, judged+time.Nanosecond))
}

func TestSheddingEndsWithinReachOfTheExitPoint(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 1000
	r.tick(9200)
	require.Len(t, r.ctl.shed, 1)

	// Shedding ends below 0.85. At 0.857 an episode would aim at 0.007,
	// which a shed cannot be shown to have reached or missed.
	r.tickFor(8570, time.Minute)
	assert.Len(t, r.ctl.shed, 1)
	assert.Equal(t, Refusing, r.m.State().Level, "the stay is over; the count is held from here")
	assert.Equal(t, []AdmitMode{AdmitNone, AdmitByReplacement}, r.ctl.modes)

	// At 0.863 it is not.
	r.tick(9200)
	r.tickFor(8630, 2*time.Second)
	assert.Equal(t, Shedding, r.m.State().Level)

	t.Run("refusing ends at its own exit point", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.tick(9200)
		r.tick(7540)
		assert.Equal(t, Refusing, r.m.State().Level)
		r.tick(7490)
		assert.Equal(t, Full, r.m.State().Level)
	})

	t.Run("never below the refuse threshold", func(t *testing.T) {
		// Shed less the margin would be 0.75, under Refuse at 0.80.
		th := enabled()
		th.ExitMargin = 0.15
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tick(9200)
		assert.Equal(t, []int{100}, r.ctl.shed) // 0.12/0.52, capped at a tenth
		r.tickFor(8050, 10*time.Second)
		assert.Equal(t, Refusing, r.m.State().Level, "0.805 is within reach of 0.80")
		assert.Len(t, r.ctl.shed, 1)
	})
}

func TestSheddingNeedsTheThresholdOnSeveralSamples(t *testing.T) {
	th := enabled()
	th.ShedSamples = 3
	const base = time.Second

	t.Run("one sample over is not enough", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tick(9050)
		r.tickFor(8700, 10*time.Second)
		assert.Empty(t, r.ctl.shed)
		assert.Equal(t, []AdmitMode{AdmitByReplacement}, r.ctl.modes)
	})
	t.Run("nor are two", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tickFor(9050, base+500*time.Millisecond)
		require.Equal(t, Refusing, r.m.State().Level)
		r.tickFor(8700, 10*time.Second)
		assert.Empty(t, r.ctl.shed)
	})
	t.Run("the third sheds, two intervals after the first", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		first := r.clock
		r.tickFor(9050, 5*time.Second)
		require.Len(t, r.ctl.shed, 1)
		// The samples taken faster while pressure climbs do not count.
		assert.GreaterOrEqual(t, r.shedAt[0].Sub(first), 2*base)
		assert.Less(t, r.shedAt[0].Sub(first), 2*base+500*time.Millisecond)
		require.GreaterOrEqual(t, len(r.frees), 2)
		assert.Equal(t, first, r.frees[1].at, "collected on the first of the three, so the other two are measured after it")
		assert.Zero(t, r.frees[1].sheds)
	})
	t.Run("a sample below starts the count over", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		for range 5 {
			r.tickFor(9050, base+500*time.Millisecond)
			r.tick(8950)
		}
		assert.Empty(t, r.ctl.shed)
	})
	t.Run("the emergency threshold does not wait", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tick(9800)
		assert.Len(t, r.ctl.shed, 1)
		assert.Equal(t, Shedding, r.m.State().Level)
	})
	t.Run("a failed read starts the count over", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tickFor(9100, base+500*time.Millisecond) // two at 0.91
		r.src.err = errors.New("read /proc/meminfo: input/output error")
		for range maxReadFailures - 1 {
			r.tickRead()
		}
		require.Equal(t, Refusing, r.m.State().Level, "the level is held through the outage")
		r.src.err = nil
		r.tick(9100)
		assert.Empty(t, r.ctl.shed, "one sample since the outage, not the third")
		assert.Equal(t, Refusing, r.m.State().Level)
		r.tickFor(9100, 2*base+500*time.Millisecond)
		assert.Len(t, r.ctl.shed, 1)
	})
	t.Run("so does a single one", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tickFor(9100, base+500*time.Millisecond)
		r.src.err = errors.New("read /proc/meminfo: input/output error")
		r.tickRead()
		r.src.err = nil
		r.tickFor(9100, base+500*time.Millisecond)
		assert.Empty(t, r.ctl.shed, "two since")
		r.tick(9100)
		assert.Len(t, r.ctl.shed, 1)
	})
	t.Run("samples that met an earlier threshold do not count", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tickFor(9100, base+500*time.Millisecond) // two at 0.91, over 0.90
		raised := th
		raised.Shed, raised.Emergency = 0.93, 0.99
		r.m.SetThresholds(raised)
		r.tick(9400) // the first over 0.93
		assert.Empty(t, r.ctl.shed)
		assert.Equal(t, Refusing, r.m.State().Level)
		r.tickFor(9400, 2*base+500*time.Millisecond)
		assert.Len(t, r.ctl.shed, 1, "three over the new threshold")
	})
	t.Run("nor samples taken at an earlier interval", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tickFor(9100, base+500*time.Millisecond)
		slower := th
		slower.IntervalMS = 5000
		slower.SettleMS = 5000
		r.m.SetThresholds(slower)
		r.tick(9100)
		assert.Empty(t, r.ctl.shed, "one sample at the new interval")
		r.tick(9100)
		assert.Empty(t, r.ctl.shed)
		r.tick(9100)
		assert.Len(t, r.ctl.shed, 1)
	})
	t.Run("nor samples measured against another budget", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8700, 10*time.Second)
		r.tickFor(9100, base+500*time.Millisecond)
		// The container's limit is raised: 0.91 of the new one is one
		// sample, not the third.
		grown := func() { r.src.smp = sample{container: true, used: 18200, limit: 2 * testBudget}; r.tickRead() }
		grown()
		assert.Empty(t, r.ctl.shed)
		assert.Equal(t, uint64(2*testBudget), r.m.State().BudgetBytes)
		grown()
		assert.Empty(t, r.ctl.shed)
		grown()
		assert.Len(t, r.ctl.shed, 1)
	})
	t.Run("a stay already at Shedding is not asked again", func(t *testing.T) {
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(9050, 3*time.Second)
		require.Equal(t, Shedding, r.m.State().Level)
		// Below the threshold, above the exit point: still Shedding.
		r.tick(8800)
		assert.Equal(t, Shedding, r.m.State().Level)
	})
}

// A level stands for what was measured under the settings in force, by a
// ladder that acts. When the thresholds, the budget or the switch change,
// what stood before decides nothing: the level is derived from the current
// sample, and Shedding has to be confirmed again before a flow is closed.
func TestChangedSettingsStartTheLadderOver(t *testing.T) {
	watching := ladder()
	watching.ShedSamples = 3
	acting := watching
	acting.Enabled = true

	// watch is a ladder that has only observed, for ten seconds at 0.92,
	// over its Shed threshold of 0.90.
	watch := func(t *testing.T) *rig {
		r := newRig(watching)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(9200, 10*time.Second)
		require.Equal(t, Shedding, r.m.State().Level)
		require.Empty(t, r.ctl.modes)
		return r
	}

	t.Run("enabled with a higher shed threshold: no shed without a reading at it", func(t *testing.T) {
		r := watch(t)
		raised := acting
		raised.Shed, raised.Emergency = 0.95, 0.99
		r.m.SetThresholds(raised)
		r.tickFor(9200, 30*time.Second)
		assert.Empty(t, r.ctl.shed, "0.92 is under 0.95, whatever it was over before")
		assert.Equal(t, Refusing, r.m.State().Level)
		assert.Equal(t, []AdmitMode{AdmitByReplacement}, r.ctl.modes)
	})
	t.Run("enabled as it is: the level is confirmed anew", func(t *testing.T) {
		r := watch(t)
		r.m.SetThresholds(acting)
		enabled := r.clock
		r.tick(9200)
		assert.Empty(t, r.ctl.shed, "the first acting step does not shed on what was only watched")
		assert.Equal(t, Refusing, r.m.State().Level)
		r.tickFor(9200, 3*time.Second)
		require.Len(t, r.ctl.shed, 1)
		assert.GreaterOrEqual(t, r.shedAt[0].Sub(enabled), 2*time.Second, "three samples under the acting ladder")
	})
	t.Run("a failed read on the way does not carry the old level through", func(t *testing.T) {
		r := watch(t)
		r.m.SetThresholds(acting)
		r.src.err = errors.New("read /proc/meminfo: input/output error")
		r.tickRead()
		r.src.err = nil
		r.tick(9200)
		assert.Empty(t, r.ctl.shed)
		assert.Equal(t, Refusing, r.m.State().Level)
	})
	for name, sampledBetween := range map[string]bool{
		"switched off and on again while the reads fail": true,
		"switched off and on again between two samples":  false,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(acting)
			r.tick(4000)
			r.ctl.flows = 1000
			r.tickFor(9200, 3*time.Second)
			require.Len(t, r.ctl.shed, 1)
			r.tick(8800) // held at Shedding, above the exit point
			require.Equal(t, Shedding, r.m.State().Level)

			// The settings end as they began, and no sample was read
			// under any other.
			r.src.err = errors.New("read /proc/meminfo: input/output error")
			r.tickRead()
			r.m.SetThresholds(watching)
			if sampledBetween {
				r.tickRead()
				require.Equal(t, AdmitAll, r.ctl.modes[len(r.ctl.modes)-1])
			}
			r.m.SetThresholds(acting)
			r.tickRead()
			r.src.err = nil

			r.tick(8800)
			assert.Equal(t, Refusing, r.m.State().Level, "0.88 enters Refusing; only a stay keeps Shedding there")
			assert.Equal(t, AdmitByReplacement, r.ctl.modes[len(r.ctl.modes)-1])
			r.tickFor(8800, 30*time.Second)
			assert.Len(t, r.ctl.shed, 1)
			assert.Equal(t, Refusing, r.m.State().Level)
		})
	}
	t.Run("garbage is collected before the first act, whatever level was watched", func(t *testing.T) {
		r := newRig(watching)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8100, 10*time.Second)
		require.Equal(t, Refusing, r.m.State().Level)
		require.Empty(t, r.frees, "a ladder that only watches collects nothing")

		// 0.81 is over Refuse, 0.80, by garbage alone.
		r.afterFree = 7900
		r.m.SetThresholds(acting)
		r.tick(8100)
		require.Len(t, r.frees, 1)
		assert.Equal(t, Full, r.m.State().Level)
		assert.Empty(t, r.ctl.modes, "nothing was refused for it")
	})
	t.Run("a stay at Shedding does not outlive its threshold", func(t *testing.T) {
		r := newRig(acting)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(9200, 3*time.Second)
		require.Len(t, r.ctl.shed, 1)
		require.Equal(t, Shedding, r.m.State().Level)

		// 0.92 is above the stay's exit point, 0.86, and the shed is
		// still settling. Under a Shed threshold of 0.95 neither counts.
		raised := acting
		raised.Shed, raised.Emergency = 0.95, 0.99
		r.m.SetThresholds(raised)
		r.tickFor(9200, time.Minute)
		assert.Len(t, r.ctl.shed, 1)
		assert.Equal(t, Refusing, r.m.State().Level)
		assert.Equal(t, AdmitByReplacement, r.ctl.modes[len(r.ctl.modes)-1])
	})
	t.Run("nor a change of budget", func(t *testing.T) {
		r := newRig(acting)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(9200, 3*time.Second)
		require.Len(t, r.ctl.shed, 1)
		r.tick(8800) // held at Shedding, above the exit point
		require.Equal(t, Shedding, r.m.State().Level)

		// The container's limit is doubled and so is what is in use: the
		// same 0.88, of another budget.
		r.src.smp = sample{container: true, used: 17600, limit: 2 * testBudget}
		r.tickRead()
		assert.Equal(t, Refusing, r.m.State().Level, "0.88 enters Refusing, not Shedding")
		assert.Len(t, r.ctl.shed, 1)
	})
	// refusing is a ladder that has refused at 0.81 for ten seconds, long
	// enough for a collection to be allowed again.
	refusing := func(t *testing.T) *rig {
		r := newRig(acting)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tickFor(8100, 10*time.Second)
		require.Equal(t, Refusing, r.m.State().Level)
		require.Equal(t, AdmitByReplacement, r.ctl.modes[len(r.ctl.modes)-1])
		return r
	}
	t.Run("a change of budget comes before the collection for its sample", func(t *testing.T) {
		r := refusing(t)
		frees := len(r.frees)

		// Twice the limit and twice the use: 0.81 still, of which 0.02
		// is garbage. A ladder that starts at 0.81 collects before it
		// refuses; one that was refusing already would not.
		r.src.smp = sample{container: true, used: 16200, limit: 2 * testBudget}
		r.onFree = func() { r.src.smp.used = 15800 }
		r.tickRead()
		require.Len(t, r.frees, frees+1)
		assert.Equal(t, Full, r.m.State().Level)
		assert.Equal(t, AdmitAll, r.ctl.modes[len(r.ctl.modes)-1])
	})
	t.Run("and one that shows only in the sample after the collection counts too", func(t *testing.T) {
		r := refusing(t)
		frees := len(r.frees)

		// The heap has grown enough to be collected, and the sample taken
		// after that is of another cgroup: 0.77 of twice the limit. From
		// Refusing that is above the way out, 0.75; from nothing it is
		// Full.
		r.garbage = testBudget
		r.onFree = func() {
			r.garbage = 0
			r.src.smp = sample{container: true, used: 15400, limit: 2 * testBudget}
		}
		r.tick(8100)
		require.Len(t, r.frees, frees+1)
		assert.Equal(t, uint64(2*testBudget), r.m.State().BudgetBytes)
		assert.Equal(t, Full, r.m.State().Level)
		assert.Equal(t, AdmitAll, r.ctl.modes[len(r.ctl.modes)-1])
	})
	t.Run("the emergency threshold still acts at once", func(t *testing.T) {
		r := watch(t)
		r.m.SetThresholds(acting)
		r.tick(9800)
		assert.Len(t, r.ctl.shed, 1)
	})
}

// Starting over forgets the verdict on the last shed, not when it was: the
// flows it closed are still giving their memory back. A change of settings
// right after a shed does not bring the next one forward.
func TestStartingOverKeepsTheDistanceFromTheLastShed(t *testing.T) {
	changed := enabled()
	changed.ShedFraction = 0.2

	shedThenChange := func(t *testing.T) *rig {
		r := newRig(enabled())
		r.tick(4000)
		r.ctl.flows = 1000
		next := r.tick(9200)
		require.Len(t, r.ctl.shed, 1)
		require.Less(t, next, time.Second, "the next sample comes within the interval")
		r.m.SetThresholds(changed)
		return r
	}

	t.Run("settle_ms before an ordinary shed", func(t *testing.T) {
		r := shedThenChange(t)
		r.tick(9200)
		require.Len(t, r.ctl.shed, 1)
		r.tickFor(9200, 4*time.Second)
		require.Len(t, r.ctl.shed, 2)
		assert.GreaterOrEqual(t, r.shedAt[1].Sub(r.shedAt[0]), 3*time.Second)
		assert.Greater(t, r.ctl.shed[1], 100, "sized as a first shed under the new settings: the one before it, which moved nothing, was not judged")
	})
	t.Run("an interval before one at the emergency threshold", func(t *testing.T) {
		r := shedThenChange(t)
		r.tick(9800)
		require.Len(t, r.ctl.shed, 1)
		r.tickFor(9800, 2*time.Second)
		require.GreaterOrEqual(t, len(r.ctl.shed), 2)
		gap := r.shedAt[1].Sub(r.shedAt[0])
		assert.GreaterOrEqual(t, gap, time.Second)
		assert.Less(t, gap, 3*time.Second, "and no longer")
		assert.Equal(t, 180, r.ctl.shed[1], "shed_fraction of the 900 flows left")
	})
}

// Pressure that touches the emergency threshold within an interval of a shed
// sheds nothing more, and must not make the shed that is settling disappear:
// spikes that keep coming would otherwise have every episode start as the
// first, never judged, and never stall.
func TestEmergencyWithoutAShedLeavesTheSettlingEpisodeToBeJudged(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 1000

	// sampleAfter samples once and lets the given time pass, whatever
	// interval the manager asked for: the spikes are samples it did not
	// plan.
	sampleAfter := func(used uint64, wait time.Duration) {
		r.src.set(used)
		r.m.step(context.Background())
		r.clock = r.clock.Add(wait)
	}
	const quarter = 250 * time.Millisecond

	// A shed at 0.92, a spike to 0.98 a quarter second later, and 0.92
	// again: the memory does not move.
	sampleAfter(9200, quarter)
	require.Equal(t, []int{100}, r.ctl.shed)
	sampleAfter(9800, quarter)
	require.Equal(t, []int{100}, r.ctl.shed, "within an interval of the last shed")
	for range 3 {
		sampleAfter(9200, time.Second)
	}
	// Three and a half seconds after the shed it is judged, futile, and
	// the next is half its size. Then the same again.
	sampleAfter(9200, quarter)
	require.Equal(t, []int{100, 45}, r.ctl.shed)
	sampleAfter(9800, quarter)
	require.Equal(t, []int{100, 45}, r.ctl.shed)
	for range 25 {
		sampleAfter(9200, time.Second)
	}
	assert.Equal(t, []int{100, 45}, r.ctl.shed, "the second was judged futile too: stalled")
}

// Memory that no shed moves, at a plateau anywhere above the Shedding exit
// point (0.85): there is no pressure at which the ladder goes on closing flows
// without either ending the stay or stalling. Within 0.01 of the exit point
// the stay ends, at Refusing, where a new flow is admitted in exchange for
// another; above that every shed is judged, two futile ones stall it, and the
// stall re-admits new clients ten minutes on.
func TestShedsThatMoveNothingEndOrStallAtEveryPlateau(t *testing.T) {
	for _, plateau := range []uint64{8510, 8540, 8570, 8590, 8610, 8650, 8700, 8800, 8950} {
		t.Run(fmt.Sprintf("%.3f", float64(plateau)/testBudget), func(t *testing.T) {
			r := newRig(enabled())
			r.tick(4000)
			r.ctl.flows = 1000
			r.tick(9200) // the stay's first shed: 100 flows
			start := r.clock
			r.tickFor(plateau, 15*time.Minute)

			last := len(r.ctl.modes) - 1
			restored := r.modeAt[last].Sub(start)
			t.Logf("%d sheds %v, %d flows left, %v after %s", len(r.ctl.shed), r.ctl.shed, r.ctl.flows, r.ctl.modes[last], restored)
			if float64(plateau)/testBudget < 0.86 {
				assert.Len(t, r.ctl.shed, 1, "the stay is over")
				assert.Equal(t, AdmitByReplacement, r.ctl.modes[last])
				assert.Less(t, restored, 5*time.Second)
				return
			}
			require.Equal(t, AdmitAll, r.ctl.modes[last], "admission is restored")
			// Two futile episodes, then retries 30, 60, 120, 240 and 300
			// seconds apart.
			assert.LessOrEqual(t, len(r.ctl.shed), 8)
			assert.GreaterOrEqual(t, r.ctl.flows, 600)
			assert.InDelta(t, (10 * time.Minute).Seconds(), restored.Seconds(), 15)
		})
	}
}

func TestStallEndsWhenPressureClimbsPastTheLastShed(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 1000
	r.tickFor(9200, 20*time.Second)
	require.Equal(t, []int{100, 45}, r.ctl.shed, "stalled")

	// 0.015 above the last shed is not yet a climb.
	r.tickFor(9350, 5*time.Second)
	require.Len(t, r.ctl.shed, 2)

	// 0.025 above it, at the Shed threshold or over: an ordinary episode,
	// at once and at full size, well before the first retry is due.
	r.tick(9450)
	require.Len(t, r.ctl.shed, 3)
	assert.Equal(t, 86, r.ctl.shed[2], "a tenth of 855")

	t.Run("not below the shed threshold", func(t *testing.T) {
		th := enabled()
		th.Shed = 0.95
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tick(9600)
		r.tickFor(9200, 12*time.Second) // held at Shedding, two futile sheds at 0.92
		require.Len(t, r.ctl.shed, 3)
		// 0.025 above the last shed, but under the Shed threshold: the
		// retry, 30 seconds after the stall, is the next shed.
		r.tickFor(9450, 15*time.Second)
		assert.Len(t, r.ctl.shed, 3)
	})
}

func TestActsOnTheSampleTakenAfterACollection(t *testing.T) {
	t.Run("garbage does not refuse", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.afterFree = 7600
		r.tick(8200)
		assert.Empty(t, r.ctl.admit)
		st := r.m.State()
		assert.Equal(t, Full, st.Level)
		assert.Equal(t, uint64(7600), st.UsedBytes)
		require.Len(t, r.frees, 1)

		// Within five seconds of a collection the sample is taken as it is.
		r.afterFree = 0
		r.tick(8200)
		assert.Equal(t, []bool{false}, r.ctl.admit)
		assert.Len(t, r.frees, 1)
	})
	t.Run("garbage does not shed", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.ctl.flows = 1000
		r.afterFree = 8400
		r.tick(9200)
		assert.Empty(t, r.ctl.shed)
		assert.Equal(t, Refusing, r.m.State().Level)
		assert.Equal(t, []bool{false}, r.ctl.admit)
	})
	t.Run("nor in a later episode", func(t *testing.T) {
		th := enabled()
		th.SettleMS = 6000
		r := newRig(th)
		r.tick(4000)
		r.ctl.flows = 1000
		r.tick(9200)
		r.tickFor(8600, 5*time.Second)
		require.Len(t, r.ctl.shed, 1)
		require.Len(t, r.frees, 2, "before the shed and after it")
		// The shed worked, and at 0.86 another is due once it has settled;
		// the collection ahead of that one finds 0.74.
		r.afterFree = 7400
		for range 3 {
			if r.tick(8600); len(r.frees) == 3 {
				break
			}
		}
		require.Len(t, r.frees, 3)
		assert.Len(t, r.ctl.shed, 1)
		assert.Equal(t, Full, r.m.State().Level)
	})
	t.Run("real memory still does both", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.ctl.flows = 1000
		r.afterFree = 9100
		r.tick(9200)
		assert.Equal(t, []bool{false}, r.ctl.admit)
		assert.Len(t, r.ctl.shed, 1)
		assert.Equal(t, uint64(9100), r.m.State().UsedBytes)
	})
}

func TestEmergencyDoesNotWaitForACollection(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 1000
	r.afterFree = 5000
	r.tick(9800)
	require.Len(t, r.ctl.shed, 1)
	assert.Empty(t, r.frees)
}

func TestGarbageIsCollectedWhileFullOrAbove(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.tick(8500)
	require.Len(t, r.frees, 1, "the collection before refusing")

	// At 0.85 the Shed threshold is 0.05 away: the limit is 2% of the
	// budget.
	r.garbage = 150
	r.tickFor(8500, time.Minute)
	require.Len(t, r.frees, 1)
	r.garbage = 250
	r.tick(8500)
	require.Len(t, r.frees, 2)
	// The fake's garbage stays: again, but not within five seconds.
	r.tickFor(8500, 4*time.Second)
	require.Len(t, r.frees, 2)
	r.tickFor(8500, 2*time.Second)
	require.Len(t, r.frees, 3)

	// At 0.89 it is 0.01 away: half of that is the limit.
	r.garbage = 40
	r.tickFor(8900, time.Minute)
	require.Len(t, r.frees, 3)
	r.garbage = 60
	r.tickFor(8900, 2*time.Second)
	assert.Len(t, r.frees, 4)

	t.Run("not below Full", func(t *testing.T) {
		r := newRig(enabled())
		r.garbage = 5000
		r.tickFor(5000, 5*time.Minute)
		assert.Empty(t, r.frees)
	})
}

func TestIdleReleaseAfterFlowsDrop(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 1000
	r.tickFor(5000, 5*time.Minute)
	require.Empty(t, r.frees, "nothing changes on a steady proxy, at any level")

	r.ctl.flows = 700 // 30% down, at Normal
	r.tick(5000)
	require.Len(t, r.frees, 1)

	// Another 40% down a few seconds later waits out the thirty.
	r.ctl.flows = 400
	r.tickFor(5000, 28*time.Second)
	require.Len(t, r.frees, 1)
	r.tickFor(5000, 3*time.Second)
	require.Len(t, r.frees, 2)
	assert.GreaterOrEqual(t, r.frees[1].at.Sub(r.frees[0].at), idleReleaseEvery)

	// 15% down is not enough, nor is half of a handful.
	r.ctl.flows = 340
	r.tickFor(5000, 5*time.Minute)
	r.ctl.flows = 40
	r.tickFor(5000, time.Minute)
	r.ctl.flows = 80
	r.tickFor(5000, time.Minute)
	r.ctl.flows = 30
	r.tickFor(5000, 5*time.Minute)
	assert.Len(t, r.frees, 3, "one for 340 to 40; none for 80 to 30")
}

func TestIdleReleaseOfHeapTheRuntimeHoldsUnused(t *testing.T) {
	r := newRig(enabled())
	r.idle = 200 // 2% of the budget
	r.tickFor(5000, 5*time.Minute)
	require.Empty(t, r.frees)

	// 4%, and the release does not bring it down: one release, and no
	// other for as long as it stays where the release left it.
	r.idle = 400
	r.tickFor(5000, 31*time.Second)
	require.Len(t, r.frees, 1)
	r.tickFor(5000, 10*time.Minute)
	require.Len(t, r.frees, 1)

	// Another 4% on top.
	r.idle = 800
	r.tickFor(5000, 31*time.Second)
	assert.Len(t, r.frees, 2)
}

func TestIdleReleaseRepeatsWhileStacksShrink(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 20_000
	r.stacks = 4000 // 40% of the budget
	r.tick(5000)
	// A collection shrinks stacks that are larger than needed by half.
	r.onFree = func() { r.stacks /= 2 }

	r.ctl.flows = 0
	r.tickFor(5000, 20*time.Minute)
	// 4000 -> 2000 -> 1000 -> 500 -> 250 -> 125 -> 62: the sixth release
	// gave back 0.6% of the budget, and there is no seventh.
	require.Len(t, r.frees, 6)
	for i := 1; i < len(r.frees); i++ {
		assert.GreaterOrEqual(t, r.frees[i].at.Sub(r.frees[i-1].at), idleReleaseEvery)
		assert.Less(t, r.frees[i].at.Sub(r.frees[i-1].at), idleReleaseEvery+2*time.Second)
	}
}

// countedRig is a rig whose forced collections can be read back from the
// proxy.overload.collections counter, by reason.
func countedRig(t *testing.T, th Thresholds) (r *rig, counts func() map[string]int64) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	r = newRig(th)
	r.m.tel = newTelemetry(provider.Meter(meterName))
	return r, func() map[string]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		got := map[string]int64{}
		for _, scope := range rm.ScopeMetrics {
			for _, metric := range scope.Metrics {
				if metric.Name != metricCollections {
					continue
				}
				for _, point := range metric.Data.(metricdata.Sum[int64]).DataPoints {
					why, _ := point.Attributes.Value(reasonKey)
					got[why.AsString()] = point.Value
				}
			}
		}
		return got
	}
}

// What ended flows leave in sync.Pools is freed by the second collection
// after, so the releases that follow a drop in what the proxy holds collect
// twice; the collections before the ladder acts collect once. The collection
// that returns memory to the OS is the last, when the pools are empty. Each
// is one release in the counter.
func TestReleasesAfterADropCollectTwice(t *testing.T) {
	twice, once := []string{"collect", "free"}, []string{"free"}
	for why, want := range map[reason][]string{
		reasonAfterShed:    twice,
		reasonIdleRelease:  twice,
		reasonDescent:      twice,
		reasonGarbage:      once,
		reasonBeforeRefuse: once,
		reasonBeforeShed:   once,
	} {
		t.Run(reasonNames[why], func(t *testing.T) {
			r, counts := countedRig(t, enabled())
			var calls []string
			r.m.collect = func() { calls = append(calls, "collect") }
			r.m.freeOSMemory = func() { calls = append(calls, "free") }
			r.m.free(r.clock, 0, why)
			assert.Equal(t, want, calls)
			assert.Equal(t, map[string]int64{reasonNames[why]: 1}, counts())
		})
	}
}

// Close under a threshold the garbage rule collects as often as it may, every
// five seconds, so when the threshold is crossed a collection has nearly
// always just run. The one before refusing (or shedding) is then skipped, not
// run uncounted: the sample was taken after a collection that is seconds old,
// and it is acted on as it is.
func TestCollectionBeforeActingIsSkippedRightAfterAnother(t *testing.T) {
	approach := func(t *testing.T) (*rig, func() map[string]int64) {
		r, counts := countedRig(t, enabled())
		r.ctl.flows = 1000
		r.tick(4000)
		r.tick(7700) // Full, 0.03 under Refuse: the limit is 1.5% of the budget
		r.garbage = 200
		r.tick(7700)
		r.garbage = 0
		require.Len(t, r.frees, 1)
		require.Equal(t, map[string]int64{"garbage": 1}, counts())
		return r, counts
	}

	t.Run("a second later: skipped, and nothing is counted", func(t *testing.T) {
		r, counts := approach(t)
		r.afterFree = 7000 // what a collection would leave, were one run
		r.tick(8100)
		assert.Len(t, r.frees, 1)
		assert.Equal(t, map[string]int64{"garbage": 1}, counts())
		st := r.m.State()
		assert.Equal(t, Refusing, st.Level)
		assert.Equal(t, uint64(8100), st.UsedBytes, "the sample, taken a second after the last collection, is the one acted on")
		assert.Equal(t, []AdmitMode{AdmitByReplacement}, r.ctl.modes)

		r.tick(9200)
		assert.Len(t, r.frees, 1, "the same before a shed")
		assert.Len(t, r.ctl.shed, 1)
		assert.Equal(t, map[string]int64{"garbage": 1}, counts())
	})
	t.Run("five seconds later: run, counted, and the sample after it is the one acted on", func(t *testing.T) {
		r, counts := approach(t)
		r.tickFor(7700, 5*time.Second)
		r.afterFree = 7900
		r.tick(8100)
		assert.Len(t, r.frees, 2)
		assert.Equal(t, map[string]int64{"garbage": 1, "before_refuse": 1}, counts())
		st := r.m.State()
		assert.Equal(t, Full, st.Level)
		assert.Equal(t, uint64(7900), st.UsedBytes)
		assert.Empty(t, r.ctl.modes)
	})
}

func TestCollectionsAreCountedByReason(t *testing.T) {
	r, counts := countedRig(t, enabled())

	r.ctl.flows = 1000
	r.tick(4000)
	r.tick(8500) // before_refuse
	r.garbage = 300
	r.tickFor(8500, 6*time.Second) // garbage
	r.garbage = 0
	r.tickFor(8500, 5*time.Second)
	r.tick(9200)                    // before_shed, then the shed
	r.tickFor(9200, 2*time.Second)  // after_shed
	r.tickFor(7000, 2*time.Second)  // Full
	r.tick(5000)                    // Normal
	r.tickFor(5000, 12*time.Second) // descent
	r.ctl.flows = 500
	r.tickFor(5000, 31*time.Second) // idle_release

	assert.Equal(t, map[string]int64{
		"before_refuse": 1,
		"garbage":       1,
		"before_shed":   1,
		"after_shed":    1,
		"descent":       1,
		"idle_release":  1,
	}, counts())
	assert.Len(t, r.frees, 6)
}

func TestReleasesOnceMoreAfterTheLevelFallsToNormal(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.tickFor(7500, 20*time.Second)
	require.Equal(t, Full, r.m.State().Level)
	require.Empty(t, r.frees)

	r.tick(5000)
	descent := r.clock.Add(-time.Second)
	require.Equal(t, Normal, r.m.State().Level)
	r.tickFor(5000, 8*time.Second)
	require.Empty(t, r.frees, "the burst's garbage is given time to become garbage")
	r.tickFor(5000, 3*time.Second)
	require.Len(t, r.frees, 1)
	assert.InDelta(t, descentRelease.Seconds(), r.frees[0].at.Sub(descent).Seconds(), 1)

	r.tickFor(5000, 5*time.Minute)
	assert.Len(t, r.frees, 1, "once per descent")
}

func TestFreeOSMemoryWhenFlowsDropWhileFull(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 20_000
	r.tick(7500) // Full; nothing is shed at this level
	r.tick(7500)

	r.ctl.flows = 17_000 // 15% down
	r.tick(7500)
	require.Empty(t, r.frees)

	r.ctl.flows = 15_000 // 25% down from the most seen
	r.tick(7500)
	require.Len(t, r.frees, 1)

	r.ctl.flows = 14_000 // 7% down from the last call
	r.tick(7500)
	require.Len(t, r.frees, 1)

	// The burst ends: one more call, once five seconds have passed since
	// the last, and none after it.
	r.ctl.flows = 0
	r.tick(7500)
	require.Len(t, r.frees, 1)
	r.tickFor(7500, time.Minute)
	require.Len(t, r.frees, 2)
	assert.GreaterOrEqual(t, r.frees[1].at.Sub(r.frees[0].at), freeOSMemoryEvery)
	assert.Empty(t, r.ctl.shed)

}

func TestDisabledMeasuresButDoesNotAct(t *testing.T) {
	r := newRig(ladder())
	r.ctl.flows = 100
	for _, used := range []uint64{7500, 8500, 9500, 12000} {
		r.tick(used)
	}
	r.tickFor(9500, 20*time.Minute)
	r.ctl.flows = 10
	r.tickFor(9500, time.Minute)
	r.tick(5000)
	assert.Empty(t, r.ctl.admit)
	assert.Empty(t, r.ctl.shed)
	assert.Empty(t, r.frees)

	r.tick(9500)
	st := r.m.State()
	assert.Equal(t, Shedding, st.Level)
	assert.InDelta(t, 0.95, st.Pressure, 1e-12)
}

func TestRefusingEndsWhenFewFlowsAreLeft(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 100
	r.tick(8500)
	require.Equal(t, []bool{false}, r.ctl.admit)

	// Ten minutes on, the level is unchanged and 3 of the 100 flows remain.
	r.ctl.flows = 3
	r.tickFor(8500, 10*time.Minute-2*time.Second)
	require.Equal(t, []bool{false}, r.ctl.admit)
	r.tickFor(8500, 5*time.Second)
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "new clients are admitted again")
	assert.Equal(t, Refusing, r.m.State().Level, "the level still reports the pressure")

	r.ctl.flows = 500
	r.tickFor(8500, 10*time.Minute)
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "for the rest of this stay")

	// The next crossing refuses again.
	r.tick(5000)
	r.tick(8500)
	assert.Equal(t, []bool{false, true, false}, r.ctl.admit)
}

func TestRefusingStaysWhileFlowsRemain(t *testing.T) {
	r := newRig(enabled())
	r.tick(4000)
	r.ctl.flows = 100
	r.tick(8500)
	r.ctl.flows = 50
	r.tickFor(8500, time.Hour)
	assert.Equal(t, []bool{false}, r.ctl.admit)
}

func TestReadErrorHoldsLevelAndNeverSheds(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 100
	r.tick(9500)
	require.Equal(t, []int{10}, r.ctl.shed)
	before := r.m.State()

	r.src.err = errors.New("read /sys/fs/cgroup/memory.current: input/output error")
	for range 5 {
		assert.Equal(t, time.Second, r.tickRead(), "sampling continues")
	}
	assert.Equal(t, []int{10}, r.ctl.shed, "no shedding on a missing reading")
	assert.Equal(t, []bool{false}, r.ctl.admit, "admission is not flapped either")
	assert.Equal(t, before, r.m.State())

	r.src.err = nil
	r.tick(9500)
	assert.Len(t, r.ctl.shed, 2, "shedding resumes with the next good reading")
}

func TestPersistentReadFailureGivesTheLevelUp(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 100
	r.tick(9500)
	require.Equal(t, []int{10}, r.ctl.shed)
	require.Equal(t, []bool{false}, r.ctl.admit)

	failing := errors.New("read /proc/meminfo: input/output error")
	r.src.err = failing
	for range maxReadFailures - 1 {
		r.tickRead()
	}
	assert.Equal(t, []bool{false}, r.ctl.admit, "held up to the bound")
	assert.Equal(t, Shedding, r.m.State().Level)

	r.tickRead()
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "new clients are admitted again")
	assert.Equal(t, State{}, r.m.State())

	for range 3 * maxReadFailures {
		r.tickRead()
	}
	assert.Equal(t, []bool{false, true}, r.ctl.admit)
	assert.Equal(t, []int{10}, r.ctl.shed)

	// A good reading puts the ladder back to work, and the bound starts
	// over.
	r.src.err = nil
	r.tick(9500)
	assert.Equal(t, Shedding, r.m.State().Level)
	assert.Equal(t, []bool{false, true, false}, r.ctl.admit)
	assert.Equal(t, []int{10, 9}, r.ctl.shed)

	r.src.err = failing
	for range maxReadFailures - 1 {
		r.tickRead()
	}
	assert.Equal(t, []bool{false, true, false}, r.ctl.admit)
	r.tickRead()
	assert.Equal(t, []bool{false, true, false, true}, r.ctl.admit)
}

func TestReadOutageIsBoundedByTimeToo(t *testing.T) {
	th := enabled()
	th.IntervalMS = 5000
	th.SettleMS = 5000
	r := newRig(th)
	r.tick(8500)
	require.Equal(t, []bool{false}, r.ctl.admit)

	// Failures at 5s, 10s, ... after the last good sample.
	r.src.err = errors.New("gone")
	for range 11 {
		r.tickRead()
	}
	assert.Equal(t, []bool{false}, r.ctl.admit, "55s without a reading")
	assert.Equal(t, Refusing, r.m.State().Level)
	r.tickRead()
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "60s without a reading")
	assert.Equal(t, Normal, r.m.State().Level)
}

func TestOneFailedReadIsNotAnOutageAtTheLongestInterval(t *testing.T) {
	th := enabled()
	th.IntervalMS = 10_000
	th.SettleMS = 10_000
	r := newRig(th)
	r.tick(8500)
	require.Equal(t, Refusing, r.m.State().Level)

	r.src.err = errors.New("gone")
	for range 5 {
		r.tickRead()
	}
	assert.Equal(t, []bool{false}, r.ctl.admit, "50s without a reading")
	assert.Equal(t, Refusing, r.m.State().Level)
	r.tickRead()
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "60s without a reading")
	assert.Equal(t, Normal, r.m.State().Level)
}

// A budget_bytes of 900 megabytes written as 900000 passes no validation that
// could know better than 64 MiB, and a reader can break: usage at several
// times the budget is not load, and must not be shed for.
func TestImplausibleUsageIsNotActedOn(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 1000
	r.tick(5000)

	for range maxReadFailures - 1 {
		r.tick(4*testBudget + 1)
	}
	assert.Empty(t, r.ctl.shed)
	assert.Empty(t, r.ctl.modes)
	assert.Equal(t, State{Level: Normal, Pressure: 0.5, UsedBytes: 5000, BudgetBytes: testBudget}, r.m.State(), "the level is held")

	// It counts as a failed read, with the bound that those have.
	r.tick(4*testBudget + 1)
	assert.Equal(t, State{}, r.m.State())
	assert.Empty(t, r.ctl.shed)

	// Four times the budget is still a reading.
	r.tick(4 * testBudget)
	assert.Equal(t, Shedding, r.m.State().Level)
	assert.Len(t, r.ctl.shed, 1)
}

func TestFailedReadAfterACollectionSkipsTheStep(t *testing.T) {
	failing := errors.New("read /proc/meminfo: input/output error")

	t.Run("no refusing on the sample from before the collection", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.onFree = func() { r.src.err = failing }
		r.tick(8500)
		require.Len(t, r.frees, 1)
		assert.Empty(t, r.ctl.modes)
		assert.Equal(t, Normal, r.m.State().Level)
		assert.Equal(t, 1, r.m.failures, "counted as a failed read")

		// The next good sample is acted on as it is: a collection ran a
		// second ago.
		r.onFree, r.src.err = nil, nil
		r.tick(8500)
		assert.Equal(t, []AdmitMode{AdmitByReplacement}, r.ctl.modes)
		assert.Zero(t, r.m.failures)
	})
	t.Run("no shed either", func(t *testing.T) {
		r := newRig(enabled())
		r.tick(4000)
		r.ctl.flows = 1000
		r.onFree = func() { r.src.err = failing }
		r.tick(9200)
		assert.Empty(t, r.ctl.shed)
		assert.Empty(t, r.ctl.modes)
	})
}

func TestZeroBudgetIsAReadError(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 100
	r.src.smp = sample{container: true, used: 5000, limit: 0}
	r.tickRead()
	assert.Equal(t, State{}, r.m.State())
	assert.Empty(t, r.ctl.shed)
	assert.Empty(t, r.ctl.admit)
}

func TestUnsupportedSourceIdles(t *testing.T) {
	r := newRig(enabled())
	r.src.err = errUnsupported
	_, supported := r.m.step(context.Background())
	assert.False(t, supported)
	assert.Empty(t, r.ctl.admit)
}

func TestSetThresholdsAppliesOnNextTick(t *testing.T) {
	r := newRig(enabled())
	r.ctl.flows = 100
	r.tick(8500)
	require.Equal(t, Refusing, r.m.State().Level)
	require.Equal(t, []bool{false}, r.ctl.admit)

	// Disabling while refusing restores admission; the level is still
	// measured.
	r.m.SetThresholds(ladder())
	assert.Equal(t, []bool{false}, r.ctl.admit, "nothing happens outside a tick")
	r.tick(9500)
	assert.Equal(t, []bool{false, true}, r.ctl.admit)
	assert.Equal(t, Shedding, r.m.State().Level)
	assert.Empty(t, r.ctl.shed)

	// Enabling while over the thresholds acts at once.
	r.m.SetThresholds(enabled())
	r.tick(9500)
	assert.Equal(t, []bool{false, true, false}, r.ctl.admit)
	assert.Equal(t, []int{10}, r.ctl.shed)

	// Moved thresholds re-rank the same pressure.
	th := enabled()
	th.Full, th.Refuse, th.Shed, th.Emergency = 0.96, 0.97, 0.98, 1.2
	r.m.SetThresholds(th)
	r.tick(9000)
	assert.Equal(t, Normal, r.m.State().Level)
	assert.Equal(t, []bool{false, true, false, true}, r.ctl.admit)

	// An invalid set is ignored whole.
	th.Refuse = 0.5
	th.Enabled = false
	r.m.SetThresholds(th)
	r.tickFor(9900, 5*time.Second)
	assert.Equal(t, Shedding, r.m.State().Level)
	assert.Greater(t, len(r.ctl.shed), 1, "the ladder is still enabled")
}

func TestDisablingRestoresAdmissionDespiteReadError(t *testing.T) {
	r := newRig(enabled())
	r.tick(8500)
	require.Equal(t, []bool{false}, r.ctl.admit)

	r.src.err = errors.New("gone")
	r.m.SetThresholds(ladder())
	r.tickRead()
	assert.Equal(t, []bool{false, true}, r.ctl.admit)
}

func TestBudget(t *testing.T) {
	t.Run("host mode keeps the reserve out", func(t *testing.T) {
		r := newRig(enabled())
		r.src.smp = sample{used: 460, limit: 1000}
		r.tickRead()
		st := r.m.State()
		assert.Equal(t, uint64(920), st.BudgetBytes)
		assert.InDelta(t, 0.5, st.Pressure, 1e-12)
	})
	t.Run("host reserve is configurable", func(t *testing.T) {
		th := enabled()
		th.HostReserve = 0.2
		r := newRig(th)
		r.src.smp = sample{used: 400, limit: 1000}
		r.tickRead()
		assert.Equal(t, uint64(800), r.m.State().BudgetBytes)
	})
	t.Run("container mode uses the limit whole", func(t *testing.T) {
		r := newRig(enabled())
		r.src.smp = sample{container: true, used: 500, limit: 1000}
		r.tickRead()
		assert.Equal(t, uint64(1000), r.m.State().BudgetBytes)
	})
	t.Run("configured budget overrides detection", func(t *testing.T) {
		th := enabled()
		th.BudgetBytes = 100 << 20
		r := newRig(th)
		r.src.smp = sample{container: true, used: 90 << 20, limit: 200 << 20}
		r.tickRead()
		st := r.m.State()
		assert.Equal(t, uint64(100<<20), st.BudgetBytes)
		assert.Equal(t, Shedding, st.Level)
	})
	t.Run("the floor is rescaled when the budget changes", func(t *testing.T) {
		th := enabled()
		th.ShedFraction = 0.5
		r := newRig(th)
		r.tick(2000) // 0.20 of 10000
		// The limit is halved: the same idle memory is 0.40 of 5000.
		r.ctl.flows = 1000
		r.src.smp = sample{container: true, used: 4500, limit: 5000}
		r.tickRead()
		require.Len(t, r.ctl.shed, 1)
		assert.InDelta(t, 100, r.ctl.shed[0], 2) // 0.05/(0.90-0.40); 72 against a floor of 0.20
	})
}

func TestSamplingSpeedsUpWhileRisingFast(t *testing.T) {
	th := enabled()
	th.IntervalMS = 1000
	r := newRig(th)
	const base, fast = time.Second, 250 * time.Millisecond

	assert.Equal(t, base, r.tick(3000), "first sample has no rate")
	// +0.01/s reaches 0.35 in four intervals, far from 0.70.
	assert.Equal(t, base, r.tick(3100))
	// +0.10/s reaches 0.81 in four intervals: past 0.70.
	assert.Equal(t, fast, r.tick(4100))
	// Still rising, however slowly: stay fast.
	assert.Equal(t, fast, r.tick(4101))
	// Flat: back to the base interval.
	assert.Equal(t, base, r.tick(4101))
	// Falling fast is no reason to hurry.
	assert.Equal(t, base, r.tick(2000))

	// Above every threshold the budget itself is the next mark.
	r.tick(9100)
	assert.Equal(t, base, r.tick(9100))
	assert.Equal(t, fast, r.tick(9400))
	assert.Equal(t, base, r.tick(9400))

	// A read error forgets the trend.
	r.tick(5000)
	r.src.err = errors.New("gone")
	assert.Equal(t, base, r.tickRead())
	r.src.err = nil
	assert.Equal(t, base, r.tick(6900))
}

func TestFastIntervalFloor(t *testing.T) {
	th := enabled()
	th.IntervalMS = 200
	r := newRig(th)
	r.tick(1000)
	assert.Equal(t, 100*time.Millisecond, r.tick(6000))
}

func TestPeakPressureGauge(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	r := newRig(enabled())
	r.m.tel = newTelemetry(provider.Meter(meterName))
	unregister, err := r.m.tel.register(r.m)
	require.NoError(t, err)
	defer unregister()

	// collect returns the latest and the peak pressure gauge, NaN for one
	// that reported nothing, and leaves the level gauges in levels.
	levels := map[string]int64{}
	collect := func() (latest, peak float64) {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		latest, peak = math.NaN(), math.NaN()
		clear(levels)
		for _, scope := range rm.ScopeMetrics {
			for _, metric := range scope.Metrics {
				if ints, ok := metric.Data.(metricdata.Gauge[int64]); ok && len(ints.DataPoints) == 1 {
					levels[metric.Name] = ints.DataPoints[0].Value
				}
				gauge, ok := metric.Data.(metricdata.Gauge[float64])
				if !ok || len(gauge.DataPoints) != 1 {
					continue
				}
				switch metric.Name {
				case metricPressure:
					latest = gauge.DataPoints[0].Value
				case metricPressureMax:
					peak = gauge.DataPoints[0].Value
				}
			}
		}
		return latest, peak
	}

	for _, used := range []uint64{5000, 9200, 8800, 6000} {
		r.tick(used)
	}
	latest, peak := collect()
	assert.InDelta(t, 0.60, latest, 1e-12)
	assert.InDelta(t, 0.92, peak, 1e-12, "the peak between two collections is not lost")
	assert.Equal(t, int64(Normal), levels[metricLevel])
	assert.Equal(t, int64(Shedding), levels[metricLevelMax], "nor is a stay at Shedding that began and ended between them")

	r.tick(3000)
	latest, peak = collect()
	assert.InDelta(t, 0.30, latest, 1e-12)
	assert.InDelta(t, 0.30, peak, 1e-12, "the peak starts over at each collection")
	assert.Equal(t, int64(Normal), levels[metricLevelMax])

	latest, peak = collect()
	assert.InDelta(t, 0.30, latest, 1e-12)
	assert.True(t, math.IsNaN(peak), "no sample since the last collection: got %v", peak)
	assert.NotContains(t, levels, metricLevelMax)
}

// fakeTimers hands Run a tick whenever the test sends one. A tick sent after
// another is received only once Run has finished acting on the first.
type fakeTimers struct {
	c         chan time.Time
	intervals chan time.Duration
}

func (f *fakeTimers) newTimer(d time.Duration) (<-chan time.Time, func()) {
	f.intervals <- d
	return f.c, func() {}
}

func TestRunRestoresAdmissionOnCancel(t *testing.T) {
	r := newRig(enabled())
	timers := &fakeTimers{c: make(chan time.Time), intervals: make(chan time.Duration, 16)}
	r.m.newTimer = timers.newTimer
	r.src.set(8500)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.m.Run(ctx)
	}()

	// Run samples before its first wait.
	<-timers.intervals
	timers.c <- time.Time{}
	<-timers.intervals
	require.Equal(t, Refusing, r.m.State().Level)

	cancel()
	<-done
	assert.Equal(t, []bool{false, true}, r.ctl.admit)
	assert.True(t, r.src.closed)
}

func TestRunSamplesAtOnceOnSetThresholds(t *testing.T) {
	r := newRig(enabled())
	timers := &fakeTimers{c: make(chan time.Time), intervals: make(chan time.Duration, 16)}
	r.m.newTimer = timers.newTimer
	r.src.set(8500)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.m.Run(ctx)
	}()
	<-timers.intervals

	// No tick is sent: the new thresholds alone make Run sample again.
	th := ladder()
	th.IntervalMS = 3000
	r.m.SetThresholds(th)
	assert.Equal(t, 3*time.Second, <-timers.intervals)

	cancel()
	<-done
	assert.Equal(t, []bool{false, true}, r.ctl.admit, "restored by the disable, not again on shutdown")
}

func TestValidate(t *testing.T) {
	require.NoError(t, DefaultThresholds().Validate())
	require.NoError(t, Thresholds{Enabled: true}.Validate(), "zero fields take their defaults")
	require.NoError(t, Thresholds{SettleMS: 60_000}.Validate(), "settle_max_ms defaults to no less than settle_ms")

	mod := func(f func(*Thresholds)) Thresholds {
		th := ladder()
		f(&th)
		return th
	}
	invalid := map[string]Thresholds{
		"full above refuse":          mod(func(t *Thresholds) { t.Full = 0.85 }),
		"full equals refuse":         mod(func(t *Thresholds) { t.Full = 0.80 }),
		"refuse above shed":          mod(func(t *Thresholds) { t.Refuse = 0.95 }),
		"refuse equals shed":         mod(func(t *Thresholds) { t.Shed = 0.80 }),
		"shed below refuse":          mod(func(t *Thresholds) { t.Shed = 0.75 }),
		"shed above the budget":      mod(func(t *Thresholds) { t.Shed = 1.2 }),
		"negative full":              mod(func(t *Thresholds) { t.Full = -0.1 }),
		"NaN refuse":                 mod(func(t *Thresholds) { t.Refuse = math.NaN() }),
		"margin reaches full":        mod(func(t *Thresholds) { t.ExitMargin = 0.70 }),
		"negative margin":            mod(func(t *Thresholds) { t.ExitMargin = -0.01 }),
		"shed fraction above one":    mod(func(t *Thresholds) { t.ShedFraction = 1.5 }),
		"negative shed fraction":     mod(func(t *Thresholds) { t.ShedFraction = -0.1 }),
		"interval too short":         mod(func(t *Thresholds) { t.IntervalMS = 10 }),
		"interval too long":          mod(func(t *Thresholds) { t.IntervalMS = 10_001; t.SettleMS = 20_000 }),
		"budget in megabytes":        mod(func(t *Thresholds) { t.BudgetBytes = 900 }),
		"budget under 64 MiB":        mod(func(t *Thresholds) { t.BudgetBytes = 64<<20 - 1 }),
		"negative interval":          mod(func(t *Thresholds) { t.IntervalMS = -1000 }),
		"host reserve too large":     mod(func(t *Thresholds) { t.HostReserve = 0.9 }),
		"negative host reserve":      mod(func(t *Thresholds) { t.HostReserve = -0.1 }),
		"settle too short":           mod(func(t *Thresholds) { t.SettleMS = 10 }),
		"settle before the release":  mod(func(t *Thresholds) { t.SettleMS = 1499 }),
		"negative settle":            mod(func(t *Thresholds) { t.SettleMS = -3000 }),
		"settle max below settle":    mod(func(t *Thresholds) { t.SettleMaxMS = 2000 }),
		"settle max beyond the cap":  mod(func(t *Thresholds) { t.SettleMaxMS = 3_600_000 }),
		"no shed samples":            mod(func(t *Thresholds) { t.ShedSamples = -1 }),
		"too many shed samples":      mod(func(t *Thresholds) { t.ShedSamples = 11 }),
		"emergency at shed":          mod(func(t *Thresholds) { t.Emergency = 0.90 }),
		"emergency below shed":       mod(func(t *Thresholds) { t.Emergency = 0.85 }),
		"emergency beyond the cap":   mod(func(t *Thresholds) { t.Emergency = 1.6 }),
		"NaN emergency":              mod(func(t *Thresholds) { t.Emergency = math.NaN() }),
		"default emergency at shed":  {Shed: 0.97},
		"default refuse above shed":  {Shed: 0.75},
		"default shed below refuse":  {Refuse: 0.90},
		"default full above refuse ": {Refuse: 0.60},
	}
	for name, th := range invalid {
		assert.Error(t, th.Validate(), name)
	}
}
