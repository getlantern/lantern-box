package overload

import (
	"context"
	"math"
	runtimemetrics "runtime/metrics"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// Metric and attribute names. The proxy.overload.* names are Lantern-specific;
// the go.* names follow the OpenTelemetry Go runtime conventions where one
// exists (go.memory.used, go.goroutine.count).
const (
	// meterName is the meter the proxy's other trackers record under.
	meterName = "lantern-box"

	metricPressure    = "proxy.overload.pressure"
	metricPressureMax = "proxy.overload.pressure.max"
	metricLevel       = "proxy.overload.level"
	metricLevelMax    = "proxy.overload.level.max"
	metricBudget      = "proxy.overload.budget"
	metricUsed        = "proxy.overload.used"
	metricCgroupSock  = "proxy.overload.cgroup.sock"
	metricCgroupAnon  = "proxy.overload.cgroup.anon"
	metricTransitions = "proxy.overload.transitions"
	metricFlowsShed   = "proxy.overload.flows_shed"
	metricReadErrors  = "proxy.overload.read_errors"
	metricCollections = "proxy.overload.collections"

	metricGoMemoryUsed = "go.memory.used"
	metricGoHeapLive   = "go.memory.heap.live"
	metricGoGoroutines = "go.goroutine.count"

	// levelKey is the level a transition entered.
	levelKey attribute.Key = "proxy.overload.level"
	// reasonKey is why a collection was forced.
	reasonKey attribute.Key = "proxy.overload.reason"
)

// reason is why the manager forced a collection.
type reason uint8

const (
	reasonBeforeRefuse reason = iota // the sample would have refused new clients
	reasonBeforeShed                 // the sample would have shed flows
	reasonGarbage                    // the heap had grown, at Full or above
	reasonIdleRelease                // flows fell, or the runtime held heap or stacks it no longer used
	reasonAfterShed                  // flows were shed
	reasonDescent                    // the level fell to Normal
	reasonCount
)

// followsDrop reports whether the collection is a release after the proxy has
// let go of memory, flows having ended, and not one that precedes an action.
func (r reason) followsDrop() bool {
	return r == reasonIdleRelease || r == reasonAfterShed || r == reasonDescent
}

var reasonNames = [reasonCount]string{
	reasonBeforeRefuse: "before_refuse",
	reasonBeforeShed:   "before_shed",
	reasonGarbage:      "garbage",
	reasonIdleRelease:  "idle_release",
	reasonAfterShed:    "after_shed",
	reasonDescent:      "descent",
}

// track is the proxy's experiment track, set by SetTrack.
var track string

// SetTrack makes the metrics of managers created afterwards carry the proxy's
// track as the point attribute "track", the key the proxy's other metrics
// carry it under: the metrics pipeline does not expose the "proxy.track"
// resource attribute as a queryable label.
func SetTrack(name string) {
	track = name
}

func trackAttrs() []attribute.KeyValue {
	if track == "" {
		return nil
	}
	return []attribute.KeyValue{attribute.String("track", track)}
}

const (
	rtTotal = iota
	rtReleased
	rtHeapLive
	rtGoroutines
)

type telemetry struct {
	meter metric.Meter

	transitions metric.Int64Counter
	flowsShed   metric.Int64Counter
	readErrors  metric.Int64Counter
	collections metric.Int64Counter
	collectedBy [reasonCount]metric.AddOption
	// attrs is the attribute set of every measurement but transitions;
	// entered adds the level a transition entered. Both are built once.
	attrs   metric.MeasurementOption
	entered [Shedding + 1]metric.AddOption

	pressure    metric.Float64ObservableGauge
	pressureMax metric.Float64ObservableGauge
	// peak holds the bits of the highest pressure sampled since the gauges
	// were last collected, noPeak when there was no sample. The collection
	// interval is far longer than the sampling one, so the gauge of the
	// latest sample alone misses the pressure the ladder acted on.
	peak atomic.Uint64

	levelMax metric.Int64ObservableGauge
	// peakLevel is the highest level since the gauges were last collected,
	// noPeakLevel when there was no sample: stays at Refusing or Shedding
	// are often shorter than the collection interval.
	peakLevel atomic.Int64

	level      metric.Int64ObservableGauge
	budget     metric.Int64ObservableGauge
	used       metric.Int64ObservableGauge
	cgroupSock metric.Int64ObservableGauge
	cgroupAnon metric.Int64ObservableGauge
	goUsed     metric.Int64ObservableGauge
	goHeapLive metric.Int64ObservableGauge
	goroutines metric.Int64ObservableGauge
	// gaugeErr is the first error creating a gauge; with one set, no
	// callback is registered.
	gaugeErr error

	runtimeMu      sync.Mutex
	runtimeSamples []runtimemetrics.Sample
}

// noPeak marks telemetry.peak as empty; pressure is never negative.
const noPeak = -1.0

// noPeakLevel marks telemetry.peakLevel as empty.
const noPeakLevel = -1

// collected counts a forced collection, or the two of one release as one.
func (t *telemetry) collected(why reason) {
	t.collections.Add(context.Background(), 1, t.collectedBy[why])
}

// noteLevel records the level of a sample for the peak level gauge.
func (t *telemetry) noteLevel(level Level) {
	for {
		old := t.peakLevel.Load()
		if int64(level) <= old || t.peakLevel.CompareAndSwap(old, int64(level)) {
			return
		}
	}
}

// notePressure records a sample for the peak gauge. It may race with a
// collection.
func (t *telemetry) notePressure(pressure float64) {
	for {
		old := t.peak.Load()
		if pressure <= math.Float64frombits(old) || t.peak.CompareAndSwap(old, math.Float64bits(pressure)) {
			return
		}
	}
}

// takePeak returns the highest pressure noted since the last call and starts
// over; ok is false when none was.
func (t *telemetry) takePeak() (peak float64, ok bool) {
	peak = math.Float64frombits(t.peak.Swap(math.Float64bits(noPeak)))
	return peak, peak >= 0
}

func newTelemetry(meter metric.Meter) *telemetry {
	t := &telemetry{
		meter:       meter,
		transitions: noop.Int64Counter{},
		flowsShed:   noop.Int64Counter{},
		readErrors:  noop.Int64Counter{},
		collections: noop.Int64Counter{},
		attrs:       metric.WithAttributeSet(attribute.NewSet(trackAttrs()...)),
		runtimeSamples: []runtimemetrics.Sample{
			rtTotal:      {Name: "/memory/classes/total:bytes"},
			rtReleased:   {Name: "/memory/classes/heap/released:bytes"},
			rtHeapLive:   {Name: "/gc/heap/live:bytes"},
			rtGoroutines: {Name: "/sched/goroutines:goroutines"},
		},
	}
	t.peak.Store(math.Float64bits(noPeak))
	t.peakLevel.Store(noPeakLevel)
	for r := range reasonCount {
		t.collectedBy[r] = metric.WithAttributeSet(attribute.NewSet(append(trackAttrs(), reasonKey.String(reasonNames[r]))...))
	}
	if c, err := meter.Int64Counter(metricCollections,
		metric.WithDescription("Collections the overload ladder forced, returning free heap to the OS, by what asked for them. The releases after memory was let go of (after_shed, idle_release, descent) collect twice, to empty the buffer pools, and count once")); err == nil {
		t.collections = c
	}
	for l := Normal; l <= Shedding; l++ {
		t.entered[l] = metric.WithAttributeSet(attribute.NewSet(append(trackAttrs(), levelKey.String(l.String()))...))
	}

	if c, err := meter.Int64Counter(metricTransitions,
		metric.WithDescription("Overload ladder level changes, by the level entered")); err == nil {
		t.transitions = c
	}
	if c, err := meter.Int64Counter(metricFlowsShed,
		metric.WithDescription("Flows closed by the overload ladder to bring memory back under budget")); err == nil {
		t.flowsShed = c
	}
	if c, err := meter.Int64Counter(metricReadErrors,
		metric.WithDescription("Samples of memory usage that failed or were implausible; the ladder holds its level on each, until 30 in a row or 60 s without a good one make it drop to normal and admit every flow")); err == nil {
		t.readErrors = c
	}

	intGauge := func(name, unit, description string) metric.Int64ObservableGauge {
		g, err := meter.Int64ObservableGauge(name, metric.WithUnit(unit), metric.WithDescription(description))
		if err != nil && t.gaugeErr == nil {
			t.gaugeErr = err
		}
		return g
	}
	var err error
	t.pressure, err = meter.Float64ObservableGauge(metricPressure, metric.WithUnit("1"),
		metric.WithDescription("Memory used as a fraction of the budget; above 1 the process is past its budget"))
	if err != nil {
		t.gaugeErr = err
	}
	t.pressureMax, err = meter.Float64ObservableGauge(metricPressureMax, metric.WithUnit("1"),
		metric.WithDescription("Highest memory pressure sampled since the previous collection"))
	if err != nil && t.gaugeErr == nil {
		t.gaugeErr = err
	}
	t.level = intGauge(metricLevel, "1", "Overload ladder level, from memory pressure alone: 0 normal, 1 full, 2 refusing, 3 shedding. It says what the ladder does only while the ladder is enabled: at 2 a new flow is admitted in exchange for another, stalled, idle or of the client holding the most; at 3 flows are shed, stalled ones first, and clients with no open flow refused. The flow registry's caps are apart from this and act at every level. A disabled ladder reports the level and does nothing, and an enabled one may shed nothing or admit every flow at 2 or 3, once shedding has freed nothing for ten minutes or hardly a flow is left")
	t.levelMax = intGauge(metricLevelMax, "1", "Highest overload ladder level since the previous collection; see the level gauge for what a level does and does not say")
	t.budget = intGauge(metricBudget, "bytes", "Memory budget: budget_bytes if configured, else the limit of the fullest cgroup that confines the process (the one last reported stays until another is fuller by more than 0.01 of its limit), else host RAM less the reserve")
	t.used = intGauge(metricUsed, "bytes", "Memory counted against the budget: usage of the cgroup the budget is taken from less its inactive file cache, or host MemTotal less MemAvailable")
	t.cgroupSock = intGauge(metricCgroupSock, "bytes", "Kernel socket buffer memory charged to the cgroup")
	t.cgroupAnon = intGauge(metricCgroupAnon, "bytes", "Anonymous memory charged to the cgroup")
	t.goUsed = intGauge(metricGoMemoryUsed, "By", "Memory the Go runtime holds from the OS: total mapped less heap released")
	t.goHeapLive = intGauge(metricGoHeapLive, "By", "Heap memory occupied by live objects at the last GC")
	t.goroutines = intGauge(metricGoGoroutines, "{goroutine}", "Live goroutines")
	return t
}

// register starts reporting the gauges and returns a function that stops it.
func (t *telemetry) register(m *Manager) (unregister func(), err error) {
	if t.gaugeErr != nil {
		return func() {}, t.gaugeErr
	}
	reg, err := t.meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		t.observeRuntime(o)
		if peak, ok := t.takePeak(); ok {
			o.ObserveFloat64(t.pressureMax, peak, t.attrs)
		}
		if level := t.peakLevel.Swap(noPeakLevel); level != noPeakLevel {
			o.ObserveInt64(t.levelMax, level, t.attrs)
		}

		m.mu.Lock()
		state, sampled, container, sock, anon := m.state, m.sampled, m.container, m.sock, m.anon
		m.mu.Unlock()
		if !sampled {
			return nil
		}
		o.ObserveFloat64(t.pressure, state.Pressure, t.attrs)
		o.ObserveInt64(t.level, int64(state.Level), t.attrs)
		o.ObserveInt64(t.budget, int64(state.BudgetBytes), t.attrs)
		o.ObserveInt64(t.used, int64(state.UsedBytes), t.attrs)
		if container {
			o.ObserveInt64(t.cgroupSock, int64(sock), t.attrs)
			o.ObserveInt64(t.cgroupAnon, int64(anon), t.attrs)
		}
		return nil
	}, t.pressure, t.pressureMax, t.level, t.levelMax, t.budget, t.used, t.cgroupSock, t.cgroupAnon, t.goUsed, t.goHeapLive, t.goroutines)
	if err != nil {
		return func() {}, err
	}
	return func() { _ = reg.Unregister() }, nil
}

func (t *telemetry) observeRuntime(o metric.Observer) {
	t.runtimeMu.Lock()
	defer t.runtimeMu.Unlock()
	runtimemetrics.Read(t.runtimeSamples)
	value := func(i int) (int64, bool) {
		v := t.runtimeSamples[i].Value
		if v.Kind() != runtimemetrics.KindUint64 {
			return 0, false
		}
		return int64(v.Uint64()), true
	}
	total, okTotal := value(rtTotal)
	released, okReleased := value(rtReleased)
	if okTotal && okReleased {
		o.ObserveInt64(t.goUsed, total-released, t.attrs)
	}
	if v, ok := value(rtHeapLive); ok {
		o.ObserveInt64(t.goHeapLive, v, t.attrs)
	}
	if v, ok := value(rtGoroutines); ok {
		o.ObserveInt64(t.goroutines, v, t.attrs)
	}
}
