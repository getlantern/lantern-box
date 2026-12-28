// Package overload keeps the process inside a memory budget. It samples how
// much of the budget is used and drives a ladder on a Controller: report full,
// admit a new flow only in exchange for another, then refuse the flows of new
// clients and close flows until memory is back under the shedding threshold by
// a margin.
//
// The exchange is not limited to idle flows. Which flow is given up for a new
// one is the controller's business, and the flow registry's rule (see
// AdmitByReplacement) ends with a flow in use, of a client that holds many
// more flows than the one asking. A session can therefore be ended from the
// Refusing level on, not only once flows are shed. Among the flows it looks
// at in one place, the registry takes a stalled one before an idle one: in a
// shed that is all flows, in an exchange first the flows of the client
// asking and only then everybody's. So a client's own idle flow is given up
// before another client's stalled one.
//
// The ladder sets the admission mode and nothing else about admission. The
// registry's caps, per device, per address and on unidentified flows, hold at
// every level and work at every level alike: a cap can end a flow, of
// another client too, whatever the mode.
//
// Flows are shed in episodes. One episode closes the share of the open flows
// that should bring pressure to the exit point, then waits for the memory to
// come back and judges whether it did. Episodes that free nothing stop the
// shedding, and after a while the refusing too: closing flows that release no
// memory, or turning clients away from a proxy that has none, only adds harm.
//
// Used memory includes whatever garbage the Go heap has gathered since its
// last collection, which is not load. So before the ladder refuses or sheds
// on a sample it forces a collection and samples again, with two exceptions:
// not within five seconds of the last forced collection, when the sample is
// acted on as it is, and not at or above the emergency threshold, where
// shedding does not wait.
//
// The budget is budget_bytes when that is configured. Otherwise it is the
// limit of the cgroup that confines the process: its own or an ancestor's,
// whichever is fullest. One that has been chosen stays until another is
// fuller by more than 0.01 of its limit, so two that are about equally full
// do not take turns, and the pressure reported can be up to 0.01 under that
// of the fullest. With no such limit the budget is the host's RAM less a
// reserve. Swap is never counted: by the time a host runs out of swap it has
// been thrashing for a while.
package overload

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"runtime/debug"
	runtimemetrics "runtime/metrics"
	"sync"
	"time"

	"github.com/sagernet/sing-box/log"
	"go.opentelemetry.io/otel"
)

// AdmitMode is how the controller takes new flows.
type AdmitMode int

const (
	// AdmitAll admits every flow.
	AdmitAll AdmitMode = iota
	// AdmitByReplacement admits a flow only in exchange for another, which
	// the controller ends, so the number of open flows does not grow. Which
	// one is the controller's choice; admission.AdmitMode in
	// tracker/admission is the authority on the registry's. In short it
	// gives up the first there is of:
	//
	//   - a flow of the new flow's own client that has been stalled for
	//     five seconds, or idle for five;
	//   - any flow that has been stalled for five seconds;
	//   - any flow that has been idle for thirty;
	//   - a flow, in use or not, of a client among those holding the most
	//     flows, if it holds at least two more than the new flow's client.
	//
	// A stalled flow is one whose data has nowhere to go: data read from
	// one side that the other has not taken, or a write to the client that
	// has not returned. A write held back by the datacap throttle is not
	// one. Stalled goes before idle within each step of the list, not
	// across them: the client's own flows, stalled or idle, are looked at
	// before any other client's. The same holds for the client's own
	// exchange under AdmitNone, and Shed takes stalled flows first among
	// all of them. The flows taken from other clients are limited: 256 a
	// second stalled and idle together, and 256
	// a second from the clients holding the most. So no client is locked
	// out by another that holds many flows, at the price of a flow of that
	// other client, which may be in use. With nothing to give up the new
	// flow is refused.
	AdmitByReplacement
	// AdmitNone refuses the flows of clients with no open flow. The flow
	// registry still admits a client that holds flows a new one in exchange
	// for a flow of its own that has been stalled or idle for five
	// seconds. That exchange gives up no flow of another client.
	//
	// The mode says nothing about the registry's caps, which work under it
	// as under any other: a new flow for which a cap ends one is admitted,
	// and the cap of an address or the cap on unidentified flows can end
	// the flow of another client to do so.
	AdmitNone
)

// Controller is what the ladder acts on.
type Controller interface {
	// SetAdmitMode sets how new flows are taken.
	SetAdmitMode(mode AdmitMode)
	// Shed closes up to n flows and returns how many it closed.
	Shed(n int) int
	// Flows returns the number of open flows, stream and packet together.
	// It is read on every sample.
	Flows() int
}

// Thresholds configures the ladder. Full, Refuse and Shed are fractions of the
// budget. A zero in any field but Enabled and BudgetBytes means its default.
type Thresholds struct {
	Enabled      bool    `json:"enabled"`       // false: measure and report, take no action
	BudgetBytes  uint64  `json:"budget_bytes"`  // 0: the cgroup limit, or host RAM less HostReserve
	Full         float64 `json:"full"`          // default 0.70: report full
	Refuse       float64 `json:"refuse"`        // default 0.78: admit a new flow only in exchange for another (see AdmitByReplacement: a stalled or idle one of the same client first, then another client's stalled one, then an idle one, then one of the client holding the most, in use or not)
	Shed         float64 `json:"shed"`          // default 0.85: once ShedSamples samples in a row reach it, shed flows, in episodes, down to Shed-ExitMargin (Refuse if that is higher)
	ExitMargin   float64 `json:"exit_margin"`   // default 0.05: leave a level at threshold-margin
	ShedFraction float64 `json:"shed_fraction"` // default 0.25: the most of the open flows one episode closes
	IntervalMS   int     `json:"interval_ms"`   // default 1000
	HostReserve  float64 `json:"host_reserve"`  // default 0.08: fraction of host RAM kept out of the budget when no cgroup limit applies
	SettleMS     int     `json:"settle_ms"`     // default 3000: the least wait after a shed before it is judged and another may follow
	SettleMaxMS  int     `json:"settle_max_ms"` // default 30000 (settle_ms if that is larger): the most a shed is waited on while pressure keeps falling
	Emergency    float64 `json:"emergency"`     // default 0.94: at or above it, shed ShedFraction every interval whatever the last shed did, except in an interval over which pressure fell by more than 0.005
	ShedSamples  int     `json:"shed_samples"`  // default 3: samples in a row, an interval apart, at or above Shed before shedding starts; Emergency does not wait
}

const (
	minIntervalMS = 100
	// minSettleMS keeps a shed from being judged before the collection
	// that follows it postShedRelease later has had its effect.
	minSettleMS    = 1500
	maxShedSamples = 10
	maxIntervalMS  = 10_000
	minBudgetBytes = 64 << 20

	// maxPlausiblePressure is the pressure above which a reading is taken
	// for a wrong budget or a broken reader, not for load: the process
	// would have been killed long before.
	maxPlausiblePressure = 4
	maxSettleMS          = 600_000
	maxHostReserve       = 0.5
	maxEmergency         = 1.5

	// fastDivisor and fastHorizon set the adaptive sampling: when pressure
	// would reach the next threshold within fastHorizon intervals, sample
	// fastDivisor times as often.
	fastDivisor = 4
	fastHorizon = 4

	// freeOSMemoryEvery is the least time between two forced collections,
	// and separately between two of those that follow a shed; freeFlowDrop
	// is the fall in open flows, while Full or above, that asks for one
	// without a shed.
	freeOSMemoryEvery = 5 * time.Second
	freeFlowDrop      = 0.20

	// While Full or above, heap that has grown since the runtime last
	// collected is collected once the growth is more than garbageShare of
	// the budget, or more than half of what separates pressure from the
	// next threshold the ladder acts on, whichever is less.
	garbageShare = 0.02

	// At any level, the heap is collected and released at most once in
	// idleReleaseEvery when the open flows fell by more than freeFlowDrop
	// (and by minFlowDrop flows at least) since the last collection, when
	// the heap the runtime holds without using it grew by more than
	// idleShare of the budget since then, or when the last collection
	// shrank the goroutine stacks by more than stackYieldShare of the
	// budget, which says the next one will shrink them further.
	idleReleaseEvery = 30 * time.Second
	minFlowDrop      = 64
	idleShare        = 0.03
	stackYieldShare  = 0.01

	// descentRelease is how long after the level falls to Normal the heap
	// is collected and released once more.
	descentRelease = 10 * time.Second

	// A shed's memory is collected and released postShedRelease after it,
	// which gives the closed flows' goroutines time to exit, and once more
	// before the shed is judged if that was more than judgeReleaseGap
	// earlier.
	postShedRelease = time.Second
	judgeReleaseGap = 2 * time.Second

	// shedExitSlack is how close to its exit point pressure has to come
	// for a stay at Shedding to end. An overshoot below it is within what
	// pressure moves by on its own, so a shed aimed at it could not be
	// judged; every episode therefore aims at this much or more.
	shedExitSlack = 0.01

	// stallRise is how far above the last shed's pressure, at or above the
	// Shed threshold, pressure has to be for a stall to end at once.
	stallRise = 0.02

	// minShedFraction is the least of the open flows one episode closes,
	// unless ShedFraction is lower still.
	minShedFraction = 0.02

	// shedProgress is how far pressure must fall over one base interval to
	// count as still falling, which keeps an episode settling.
	shedProgress = 0.005

	// An episode that moved pressure by less than futileShare of what it
	// aimed at (and in any case by less than shedProgress) was futile.
	// Each futile episode in a row halves the next one, up to
	// maxFutileHalvings times. After futileLimit of them in a row shedding
	// stops, and one episode is tried again after stallBackoff, doubling up
	// to stallBackoffMax.
	futileShare       = 0.25
	futileLimit       = 2
	maxFutileHalvings = 3
	stallBackoff      = 30 * time.Second
	stallBackoffMax   = 5 * time.Minute

	// New clients are admitted again, whatever the level, once shedding has
	// been stopped as futile for readmitAfter, or once the level has been
	// Refusing or above for longer than that with fewer than
	// readmitFlowShare of the flows open that were open when it began.
	readmitAfter     = 10 * time.Minute
	readmitFlowShare = 0.05

	// floorRisePerMinute is the share of the gap to the current pressure by
	// which the pressure floor rises each minute.
	floorRisePerMinute = 0.01

	// After maxReadFailures consecutive failed samples, or maxReadOutage
	// without a good one (three intervals, if that is longer), the ladder
	// stops acting on its last reading.
	maxReadFailures = 30
	maxReadOutage   = 60 * time.Second
)

// DefaultThresholds returns the defaults, with the ladder not acting.
func DefaultThresholds() Thresholds {
	return Thresholds{
		Full:         0.70,
		Refuse:       0.78,
		Shed:         0.85,
		ExitMargin:   0.05,
		ShedFraction: 0.25,
		IntervalMS:   1000,
		HostReserve:  0.08,
		SettleMS:     3000,
		SettleMaxMS:  30_000,
		Emergency:    0.94,
		ShedSamples:  3,
	}
}

// WithDefaults is t with every threshold left at zero set to its default:
// the values the ladder acts on.
func (t Thresholds) WithDefaults() Thresholds {
	d := DefaultThresholds()
	if t.Full == 0 {
		t.Full = d.Full
	}
	if t.Refuse == 0 {
		t.Refuse = d.Refuse
	}
	if t.Shed == 0 {
		t.Shed = d.Shed
	}
	if t.ExitMargin == 0 {
		t.ExitMargin = d.ExitMargin
	}
	if t.ShedFraction == 0 {
		t.ShedFraction = d.ShedFraction
	}
	if t.IntervalMS == 0 {
		t.IntervalMS = d.IntervalMS
	}
	if t.HostReserve == 0 {
		t.HostReserve = d.HostReserve
	}
	if t.SettleMS == 0 {
		t.SettleMS = d.SettleMS
	}
	if t.SettleMaxMS == 0 {
		t.SettleMaxMS = max(d.SettleMaxMS, t.SettleMS)
	}
	if t.Emergency == 0 {
		t.Emergency = d.Emergency
	}
	if t.ShedSamples == 0 {
		t.ShedSamples = d.ShedSamples
	}
	return t
}

// Validate reports whether the thresholds, with defaults filled in, describe a
// usable ladder. The comparisons are written so that NaN fails them.
func (t Thresholds) Validate() error {
	t = t.WithDefaults()
	switch {
	case t.BudgetBytes != 0 && t.BudgetBytes < minBudgetBytes:
		return fmt.Errorf("budget_bytes %d is below the %d minimum; it is a number of bytes", t.BudgetBytes, minBudgetBytes)
	case !(t.Full > 0 && t.Full < t.Refuse && t.Refuse < t.Shed && t.Shed <= 1):
		return fmt.Errorf("thresholds must satisfy 0 < full (%v) < refuse (%v) < shed (%v) <= 1", t.Full, t.Refuse, t.Shed)
	case !(t.ExitMargin > 0 && t.ExitMargin < t.Full):
		return fmt.Errorf("exit_margin %v must be above 0 and below full (%v)", t.ExitMargin, t.Full)
	case !(t.ShedFraction > 0 && t.ShedFraction <= 1):
		return fmt.Errorf("shed_fraction %v must be above 0 and at most 1", t.ShedFraction)
	case t.IntervalMS < minIntervalMS || t.IntervalMS > maxIntervalMS:
		return fmt.Errorf("interval_ms %d is outside %d-%d", t.IntervalMS, minIntervalMS, maxIntervalMS)
	case !(t.HostReserve > 0 && t.HostReserve <= maxHostReserve):
		return fmt.Errorf("host_reserve %v must be above 0 and at most %v", t.HostReserve, maxHostReserve)
	case t.SettleMS < minSettleMS || t.SettleMS > maxSettleMS:
		return fmt.Errorf("settle_ms %d is outside %d-%d", t.SettleMS, minSettleMS, maxSettleMS)
	case t.SettleMaxMS < t.SettleMS || t.SettleMaxMS > maxSettleMS:
		return fmt.Errorf("settle_max_ms %d is outside settle_ms (%d)-%d", t.SettleMaxMS, t.SettleMS, maxSettleMS)
	case !(t.Emergency > t.Shed && t.Emergency <= maxEmergency):
		return fmt.Errorf("emergency %v must be above shed (%v) and at most %v", t.Emergency, t.Shed, maxEmergency)
	case t.ShedSamples < 1 || t.ShedSamples > maxShedSamples:
		return fmt.Errorf("shed_samples %d is outside 1-%d", t.ShedSamples, maxShedSamples)
	}
	return nil
}

// Level is a rung of the ladder.
type Level int

const (
	Normal   Level = iota // under every threshold
	Full                  // reported as full; nothing is refused
	Refusing              // a new flow is admitted only in exchange for another: AdmitByReplacement
	Shedding              // open flows are closed, stalled ones first, as long as that frees memory, and clients with no open flow are refused: AdmitNone
)

func (l Level) String() string {
	switch l {
	case Normal:
		return "normal"
	case Full:
		return "full"
	case Refusing:
		return "refusing"
	case Shedding:
		return "shedding"
	}
	return fmt.Sprintf("level(%d)", int(l))
}

// State is the result of the latest successful sample. It is the zero State
// before the first one, and again once reads have failed for so long that the
// ladder gave its level up.
//
// Level follows pressure alone. It stays Refusing or Shedding when the
// manager has stopped shedding as futile or admits new clients again.
type State struct {
	Level                  Level
	Pressure               float64 // UsedBytes / BudgetBytes
	UsedBytes, BudgetBytes uint64
}

// shedExit is the pressure a stay at Shedding brings the process down to, and
// what its sheds are sized for: the Shed threshold less the margin, but never
// below the Refuse threshold. Under it the level is Refusing, which holds the
// number of flows where the shedding left it.
func shedExit(th Thresholds) float64 {
	return max(th.Shed-th.ExitMargin, th.Refuse)
}

// nextLevel applies one pressure reading to the ladder. A level is entered
// when pressure reaches its threshold and held until pressure falls below its
// exit point, the threshold less the margin; see shedExit for Shedding. A stay
// at Shedding has reached its exit point when pressure is within
// shedExitSlack of it: what remains is too little to aim a shed at. What is
// shed at Shedding, and when, is decided in Manager.shedding; that a single
// sample does not start it, in Manager.confirmShedding.
func nextLevel(cur Level, pressure float64, th Thresholds) Level {
	reached := Normal
	switch {
	case pressure >= th.Shed:
		reached = Shedding
	case pressure >= th.Refuse:
		reached = Refusing
	case pressure >= th.Full:
		reached = Full
	}
	for l := cur; l > reached; l-- {
		var exit float64
		switch l {
		case Shedding:
			exit = shedExit(th) + shedExitSlack
		case Refusing:
			exit = th.Refuse - th.ExitMargin
		default:
			exit = th.Full - th.ExitMargin
		}
		if pressure >= exit {
			return l
		}
	}
	return reached
}

// episode is one shed and the wait for its effect.
type episode struct {
	active   bool
	stay     bool    // a shed was made in this stay at Shedding; kept across its episodes
	pressure float64 // when the flows were shed
	aim      float64 // the fall in pressure the shed was sized for
	low      float64 // lowest pressure sampled since, net of flows that came or went
	closed   int
	left     int // flows open right after the shed

	// releases counts the forced collections made for this shed, of which
	// the last was at releasedAt.
	releases   int
	releasedAt time.Time

	// falling is whether pressure fell by more than shedProgress over the
	// last whole base interval, measured from the sample at refTime.
	falling     bool
	refTime     time.Time
	refPressure float64
}

// threshold is the fall in net pressure from which the shed has shown an
// effect.
func (e *episode) threshold() float64 {
	return max(futileShare*e.aim, shedProgress)
}

type verdict int

const (
	effective verdict = iota
	futile            // no effect to speak of; counts towards a stall
)

func (v verdict) String() string {
	return [...]string{"effective", "futile"}[v]
}

// emergency is a run of sheds made at or above the Emergency threshold.
type emergency struct {
	active   bool
	since    time.Time
	pressure float64 // when it began
	flows    int     // open when it began
	sheds    int
	closed   int

	// The sample the run last decided on, one base interval apart.
	decided     bool
	refTime     time.Time
	refPressure float64
}

// Manager samples the memory budget and drives the ladder.
type Manager struct {
	ctl    Controller
	logger log.ContextLogger
	tel    *telemetry
	src    source

	now      func() time.Time
	newTimer func(time.Duration) (c <-chan time.Time, stop func())
	// freeOSMemory collects and returns free heap to the OS; collect only
	// collects. See free.
	freeOSMemory func()
	collect      func()
	// heapGrowth returns the bytes by which the Go heap has grown since the
	// runtime last collected it.
	heapGrowth func() uint64
	// heapStats returns the bytes of heap the runtime holds without using
	// them, and the bytes it has given to goroutine stacks.
	heapStats func() (idle, stacks uint64)

	// wake makes Run sample at once after SetThresholds.
	wake chan struct{}

	mu sync.Mutex
	th Thresholds
	// changes counts the times th has changed, the first setting included.
	// The sampling goroutine starts over whenever it finds a count it has
	// not applied; see startOver.
	changes   uint64
	state     State
	sampled   bool // state holds a sample
	container bool
	sock      uint64
	anon      uint64

	// The rest is used only by the goroutine in Run.

	// level is the level the ladder acts on. It is Normal again from every
	// change of what the ladder acts on until the next good sample, so no
	// decision rests on a level reached under other settings. reported is
	// the level of the sample last published, kept for what has to read
	// across such a change without deciding anything by it: the log line
	// and the counter of level changes, and the release that follows a
	// descent to Normal.
	level        Level
	reported     Level
	applied      uint64    // the value of changes that the state below belongs to
	lastPressure float64   // of the last good sample
	admitMode    AdmitMode // what the controller was last told
	budget       uint64    // of the last good sample; 0 before the first

	// floor is the pressure of the process with no load to shed: the lowest
	// pressure sampled, rising slowly towards the current one so that a
	// baseline which has drifted up is followed.
	haveFloor bool
	floor     float64
	floorAt   time.Time

	// The current stay at Refusing or above.
	refusingSince time.Time
	refusingFlows int  // open flows when it began
	readmitted    bool // new clients are admitted in spite of the level

	// Shedding.
	haveShed     bool      // shedAt is set
	shedAt       time.Time // the last shed
	shedPressure float64   // pressure at the last shed
	shedRun      int       // samples in a row at or above the Shed threshold, an interval apart
	shedRunAt    time.Time // the last of them
	ep           episode
	em           emergency
	flowCost     float64 // pressure one flow held when this stay at Shedding began; 0 when unknown
	futileRun    int     // futile episodes in a row
	stalled      bool
	stalledSince time.Time
	retryAt      time.Time     // when a stalled ladder sheds once more
	backoff      time.Duration // the wait after the next futile retry

	// FreeOSMemory.
	freePending  bool      // flows were shed since the last call
	freed        bool      // lastFree is set
	lastFree     time.Time // the last call, whatever asked for it
	shedFreed    bool      // lastShedFree is set
	lastShedFree time.Time // the last call that a shed asked for
	flowPeak     int       // most open flows since the last call
	idleBase     uint64    // heap held unused right after the last call
	stackYield   uint64    // bytes by which the last call shrank the stacks
	idleChecked  time.Time // when heapStats was last read to look for idle heap
	releaseAt    time.Time // when the release after a descent to Normal is due; zero when none is

	// Read failures.
	failures  int       // consecutive failed samples
	failSince time.Time // the last good sample before them, or the first failed one
	gaveUp    bool      // the level was given up during this run of failures
	lastGood  time.Time

	// Adaptive sampling.
	havePrev     bool
	prevPressure float64
	prevTime     time.Time
	fast         bool
}

// New returns a Manager acting on ctl. Thresholds that do not validate are
// replaced by DefaultThresholds, which take no action.
func New(ctl Controller, th Thresholds, logger log.ContextLogger) *Manager {
	if err := th.Validate(); err != nil {
		logger.Warn("overload: invalid thresholds, observing only: ", err)
		th = DefaultThresholds()
	}
	return &Manager{
		ctl:     ctl,
		logger:  logger,
		tel:     newTelemetry(otel.GetMeterProvider().Meter(meterName)),
		src:     newSystemSource(),
		th:      th.WithDefaults(),
		changes: 1,
		now:     time.Now,
		newTimer: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTimer(d)
			return t.C, func() { t.Stop() }
		},
		freeOSMemory: debug.FreeOSMemory,
		collect:      runtime.GC,
		heapGrowth:   newHeapGrowthReader(),
		heapStats:    newHeapStatsReader(),
		wake:         make(chan struct{}, 1),
	}
}

// SetThresholds replaces the thresholds; the next sample, taken at once when
// Run is active, uses them. Thresholds that do not validate are ignored and
// the current ones stay.
//
// Any change, of a threshold or of whether the ladder acts, makes the ladder
// start over: the level is derived from the next good sample alone, and
// Shedding has to be confirmed again. That holds for a change that is undone
// before a sample is taken, too.
func (m *Manager) SetThresholds(th Thresholds) {
	if err := th.Validate(); err != nil {
		m.logger.Warn("overload: ignoring invalid thresholds, keeping the current ones: ", err)
		return
	}
	th = th.WithDefaults()
	m.mu.Lock()
	if th != m.th {
		m.th = th
		m.changes++
	}
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// State returns the latest successful sample; see State for when it is zero.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// Run samples until ctx is done, then restores admission of new clients. Where
// the memory budget cannot be measured it only reports the Go runtime gauges.
func (m *Manager) Run(ctx context.Context) {
	unregister, err := m.tel.register(m)
	if err != nil {
		m.logger.Warn("overload: metrics are not reported: ", err)
	}
	defer unregister()
	defer m.src.close()
	defer m.setAdmit(AdmitAll)

	for ctx.Err() == nil {
		interval, supported := m.step(ctx)
		if !supported {
			<-ctx.Done()
			return
		}
		tick, stop := m.newTimer(interval)
		select {
		case <-ctx.Done():
			stop()
			return
		case <-m.wake:
			stop()
		case <-tick:
		}
	}
}

// setAdmit tells the controller only when the mode changes.
func (m *Manager) setAdmit(mode AdmitMode) {
	if m.admitMode == mode {
		return
	}
	m.admitMode = mode
	m.ctl.SetAdmitMode(mode)
}

// step takes one sample and acts on it. It returns the time to wait before
// the next one, and false when the platform cannot be sampled at all.
func (m *Manager) step(ctx context.Context) (next time.Duration, supported bool) {
	m.mu.Lock()
	th, changes := m.th, m.changes
	m.mu.Unlock()
	base := time.Duration(th.IntervalMS) * time.Millisecond
	now := m.now()
	flows := m.ctl.Flows()

	// Before anything looks at the state: what was measured under other
	// settings, or without acting on it, decides nothing under these.
	if changes != m.applied {
		m.applied = changes
		m.startOver(th, now, flows)
	}

	if th.Enabled {
		m.maybeFreeOSMemory(th, now, flows)
	} else {
		// Before the read, so that a failing read cannot keep new clients
		// refused after the ladder is switched off.
		m.setAdmit(AdmitAll)
	}

	smp, budget, pressure, err := m.sample(th)
	if errors.Is(err, errUnsupported) {
		m.logger.Warn("overload: ", err, "; not sampling")
		return 0, false
	}
	// What the sample would make the ladder do may be owed to garbage. If
	// so it is collected first, and the ladder acts on what is left: a
	// second sample. Should that one fail, the step has no reading to act
	// on, since the first is known to be too high.
	if err == nil {
		m.tel.notePressure(pressure)
		m.noteBudget(th, smp, budget, now, flows)
		if th.Enabled && m.collectBeforeActing(th, pressure, budget, now, flows) {
			if smp, budget, pressure, err = m.sample(th); err == nil {
				m.tel.notePressure(pressure)
				m.noteBudget(th, smp, budget, now, flows)
			}
		}
	}
	if err != nil {
		m.tel.readErrors.Add(ctx, 1, m.tel.attrs)
		m.readFailed(ctx, th, now, flows, err)
		// Neither a trend nor a run of samples at the Shed threshold
		// carries over a sample that is missing.
		m.havePrev, m.fast, m.shedRun = false, false, 0
		return base, true
	}
	m.failures, m.gaveUp, m.lastGood, m.lastPressure = 0, false, now, pressure
	m.updateFloor(pressure, now)

	prev := m.level
	m.level = m.confirmShedding(th, nextLevel(prev, pressure, th), pressure, now)

	m.tel.noteLevel(m.level)

	m.mu.Lock()
	m.state = State{Level: m.level, Pressure: pressure, UsedBytes: smp.used, BudgetBytes: budget}
	m.sampled, m.container, m.sock, m.anon = true, smp.container, smp.sock, smp.anon
	m.mu.Unlock()

	if m.level != m.reported {
		m.tel.transitions.Add(ctx, 1, m.tel.entered[m.level])
		line := fmt.Sprintf("overload: level %s -> %s pressure=%.3f used=%d budget=%d flows=%d enabled=%t",
			m.reported, m.level, pressure, smp.used, budget, flows, th.Enabled)
		if m.level > m.reported && m.level >= Refusing {
			m.logger.Warn(line)
		} else {
			m.logger.Info(line)
		}
	}
	if m.reported >= Full && m.level == Normal {
		m.releaseAt = now.Add(descentRelease)
	}
	m.reported = m.level

	// The stay at Refusing or above is timed from when the ladder began to
	// act on it, which is also when it last started over.
	if m.level < Refusing {
		m.readmitted = false
	} else if prev < Refusing {
		m.refusingSince, m.refusingFlows, m.readmitted = now, flows, false
	}

	if th.Enabled && m.level == Shedding {
		m.shedding(ctx, th, pressure, now, flows)
	} else {
		m.leftShedding(th, pressure, now, flows)
	}
	if th.Enabled {
		m.admit(now, flows)
	}

	return m.nextInterval(th, pressure, now), true
}

// maybeFreeOSMemory collects the heap and returns what is free to the OS when
// something that happened since the last step asks for it:
//
//   - the ladder shed flows. Closed flows free Go memory only after a
//     collection, and the kernel sees it only once the runtime returns the
//     pages. So an episode's shed is followed by a collection
//     postShedRelease later, when the closed flows' goroutines have had time
//     to exit, and by another before the step that judges it if the first
//     is more than judgeReleaseGap old by then: a shed is judged on memory
//     that has been given the chance to come back. These two wait for
//     nothing else. Sheds outside an episode (an emergency run, or an
//     episode cut short) get theirs at most once in freeOSMemoryEvery;
//   - the level fell to Normal descentRelease ago;
//   - the open flows fell by more than freeFlowDrop since the last call, the
//     heap held unused grew, or the last call shrank the goroutine stacks;
//     see idleReleaseEvery. Left to itself the runtime holds on to the heap
//     of a burst long after the burst is gone, and a collection only halves
//     the stacks that grew in it.
//
// The descent's waits for freeOSMemoryEvery since any call. The last group
// waits for idleReleaseEvery, except that a fall in flows while Full or above
// waits only for freeOSMemoryEvery. None of them runs while a shed's first
// release is still to come. On a proxy where nothing changes none of them
// runs at all, and the runtime is read once in idleReleaseEvery.
func (m *Manager) maybeFreeOSMemory(th Thresholds, now time.Time, flows int) {
	m.flowPeak = max(m.flowPeak, flows)

	if e := &m.ep; e.active {
		sinceShed := now.Sub(m.shedAt)
		first := e.releases == 0 && sinceShed >= postShedRelease
		beforeJudging := e.releases == 1 && now.Sub(e.releasedAt) > judgeReleaseGap &&
			sinceShed >= time.Duration(th.SettleMS)*time.Millisecond
		if first || beforeJudging {
			e.releases++
			e.releasedAt = now
			m.shedFreed, m.lastShedFree = true, now
			m.free(now, flows, reasonAfterShed)
			return
		}
		if e.releases == 0 {
			return
		}
	} else if m.freePending && (!m.shedFreed || now.Sub(m.lastShedFree) >= freeOSMemoryEvery) {
		m.shedFreed, m.lastShedFree = true, now
		m.free(now, flows, reasonAfterShed)
		return
	}

	if !m.mayFree(now) {
		return
	}
	if !m.releaseAt.IsZero() && !now.Before(m.releaseAt) {
		m.free(now, flows, reasonDescent)
		return
	}
	idleDue := !m.freed || now.Sub(m.lastFree) >= idleReleaseEvery
	dropped := m.flowPeak-flows >= minFlowDrop && float64(flows) < (1-freeFlowDrop)*float64(m.flowPeak)
	if dropped && (idleDue || m.level >= Full) {
		m.free(now, flows, reasonIdleRelease)
		return
	}
	if !idleDue || m.budget == 0 || (!m.idleChecked.IsZero() && now.Sub(m.idleChecked) < idleReleaseEvery) {
		return
	}
	m.idleChecked = now
	budget := float64(m.budget)
	stacksShrinking := float64(m.stackYield) > stackYieldShare*budget
	if !stacksShrinking {
		idle, _ := m.heapStats()
		if idle <= m.idleBase || float64(idle-m.idleBase) <= idleShare*budget {
			return
		}
	}
	m.free(now, flows, reasonIdleRelease)
}

// mayFree reports whether freeOSMemoryEvery has passed since the last forced
// collection.
func (m *Manager) mayFree(now time.Time) bool {
	return !m.freed || now.Sub(m.lastFree) >= freeOSMemoryEvery
}

// free forces a collection that also returns free heap to the OS, and notes
// what the runtime holds afterwards for the idle release to compare with.
//
// A release that follows a drop in what the proxy holds collects twice. The
// buffers of the flows that ended, relay buffers and the Shadowsocks writer's
// chunk buffers among them, went back to sync.Pools, and what is in a pool is
// freed only by the second collection after it got there: the first moves it
// aside, still in the heap. One collection would return a fraction of what the
// flows held and leave the rest counted against the budget until the runtime
// collects on its own, which an idle heap takes a long time to ask for. The
// collections forced before the ladder acts are after garbage, not after
// buffers just given up, and come much more often: they collect once.
//
// Either way it is one release, and counted as one.
func (m *Manager) free(now time.Time, flows int, why reason) {
	m.freePending, m.freed, m.lastFree, m.flowPeak = false, true, now, flows
	if !m.releaseAt.IsZero() && !now.Before(m.releaseAt) {
		m.releaseAt = time.Time{}
	}
	_, stacksBefore := m.heapStats()
	if why.followsDrop() {
		m.collect()
	}
	m.freeOSMemory()
	idle, stacks := m.heapStats()
	m.idleBase, m.stackYield = idle, 0
	if stacks < stacksBefore {
		m.stackYield = stacksBefore - stacks
	}
	m.tel.collected(why)
}

// collectBeforeActing forces a collection when the sample just taken would
// make the ladder refuse new clients or shed flows, and reports whether it
// did, in which case the caller samples again. Between two collections the Go
// heap grows with garbage, by as much as its live size at the default GC
// setting, and none of that is a reason to turn a client away or to close a
// flow.
//
// While the level is Full or above it also collects before the garbage gets
// that far: when the heap has grown, since the runtime last collected, by more
// than garbageShare of the budget or by more than half of what separates
// pressure from the next threshold the ladder acts on. That keeps garbage from
// carrying pressure up to a threshold, and lets a level which only garbage
// holds up come down.
//
// It never collects at or above the Emergency threshold, where shedding must
// not wait, nor within freeOSMemoryEvery of the last forced collection.
func (m *Manager) collectBeforeActing(th Thresholds, pressure float64, budget uint64, now time.Time, flows int) bool {
	if pressure >= th.Emergency || !m.mayFree(now) {
		return false
	}
	level := nextLevel(m.level, pressure, th)
	refuses := level >= Refusing && m.level < Refusing
	// Whether a shed is due is decided later, once the Shed threshold has
	// held for ShedSamples samples and an episode still settling has been
	// judged; this errs on the side of collecting, and so collects on the
	// first of those samples, which leaves the rest to be taken after it.
	sheds := level == Shedding && flows > 0 &&
		(!m.haveShed || now.Sub(m.shedAt) >= time.Duration(th.SettleMS)*time.Millisecond) &&
		!(m.stalled && now.Before(m.retryAt))
	switch {
	case sheds:
		m.free(now, flows, reasonBeforeShed)
	case refuses:
		m.free(now, flows, reasonBeforeRefuse)
	case level >= Full && float64(m.heapGrowth()) > garbageLimit(th, pressure)*float64(budget):
		m.free(now, flows, reasonGarbage)
	default:
		return false
	}
	return true
}

// noteBudget makes the ladder start over when a sample is measured against
// another budget than the one before: a cgroup's limit was changed, or
// another cgroup has become the one that binds.
func (m *Manager) noteBudget(th Thresholds, smp sample, budget uint64, now time.Time, flows int) {
	if budget == m.budget {
		return
	}
	mode := "host RAM less reserve"
	switch {
	case th.BudgetBytes != 0:
		mode = "configured"
	case smp.container:
		mode = "cgroup limit"
	}
	m.logger.Info("overload: memory budget ", budget, " bytes (", mode, ")")
	if m.budget != 0 {
		// The floor is a share of the budget it was measured against.
		m.floor *= float64(m.budget) / float64(budget)
	}
	m.budget = budget
	m.startOver(th, now, flows)
}

// startOver puts the ladder where it is before its first sample. It runs when
// what the ladder acts on has changed: its thresholds or whether it acts,
// from the step that first sees the change, whether or not that step gets a
// sample; and the budget, from the sample that shows another one.
//
// It forgets the level, so that the next good sample derives one from
// pressure alone, with nothing held over; the samples counted towards
// Shedding; the shed that was settling and the verdicts before it; and the
// re-admission of new clients. A level reached under other settings, or while
// the ladder only watched, was never confirmed under these, and nothing is
// refused, collected or shed for it. The admission mode the controller was
// last given stays until that sample, as it does across a failed read.
//
// When the last shed was is not forgotten. Its verdict is, but the flows it
// closed are closed and their memory is still on its way back, whatever the
// settings: the next shed keeps its distance from it as from any other,
// settle_ms for an ordinary one and an interval for one at the emergency
// threshold. A change of settings right after a shed does not make room for
// a second.
func (m *Manager) startOver(th Thresholds, now time.Time, flows int) {
	if m.em.active {
		m.endEmergency(th, m.lastPressure, now, flows)
	}
	m.level, m.shedRun = Normal, 0
	m.ep, m.flowCost, m.futileRun, m.stalled, m.readmitted = episode{}, 0, 0, false, false
}

// confirmShedding keeps the level from rising to Shedding on the strength of
// one sample: something else on the box taking a few megabytes for a second
// is not a reason to close flows. The Shed threshold has to be met by
// ShedSamples samples in a row, each at least a base interval after the one
// before (the faster samples taken while pressure climbs do not count, but
// one of them below the threshold starts the count over). Until then the
// level is Refusing. At or above the Emergency threshold nothing is waited
// for.
func (m *Manager) confirmShedding(th Thresholds, level Level, pressure float64, now time.Time) Level {
	switch {
	case pressure < th.Shed:
		m.shedRun = 0
	case m.shedRun == 0 || now.Sub(m.shedRunAt) >= time.Duration(th.IntervalMS)*time.Millisecond:
		m.shedRun++
		m.shedRunAt = now
	}
	if level == Shedding && m.level < Shedding && pressure < th.Emergency && m.shedRun < th.ShedSamples {
		return Refusing
	}
	return level
}

// garbageLimit is the share of the budget by which the heap may grow before
// it is collected at the given pressure: garbageShare, or half the way to the
// next of the thresholds at which the ladder does something.
func garbageLimit(th Thresholds, pressure float64) float64 {
	for _, t := range [...]float64{th.Refuse, th.Shed, th.Emergency} {
		if t > pressure {
			return min(garbageShare, (t-pressure)/2)
		}
	}
	return garbageShare
}

// newHeapStatsReader returns a function that reads from runtime/metrics the
// heap the runtime holds without using it (free spans not yet returned to the
// OS, and space reserved for objects but empty) and the memory it has given
// to goroutine stacks. It is for use from one goroutine.
func newHeapStatsReader() func() (idle, stacks uint64) {
	samples := []runtimemetrics.Sample{
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/memory/classes/heap/unused:bytes"},
		{Name: "/memory/classes/heap/stacks:bytes"},
	}
	return func() (idle, stacks uint64) {
		runtimemetrics.Read(samples)
		for _, s := range samples {
			if s.Value.Kind() != runtimemetrics.KindUint64 {
				return 0, 0
			}
		}
		return samples[0].Value.Uint64() + samples[1].Value.Uint64(), samples[2].Value.Uint64()
	}
}

// newHeapGrowthReader returns a function that reads, from runtime/metrics, the
// bytes of heap objects now less the bytes that were live at the end of the
// last collection: what has been allocated since and not yet collected,
// garbage or not. It is for use from one goroutine.
func newHeapGrowthReader() func() uint64 {
	samples := []runtimemetrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/heap/live:bytes"},
	}
	return func() uint64 {
		runtimemetrics.Read(samples)
		if samples[0].Value.Kind() != runtimemetrics.KindUint64 || samples[1].Value.Kind() != runtimemetrics.KindUint64 {
			return 0
		}
		objects, live := samples[0].Value.Uint64(), samples[1].Value.Uint64()
		if objects <= live {
			return 0
		}
		return objects - live
	}
}

// updateFloor lowers the floor to a new low at once, and otherwise raises it
// towards the current pressure by floorRisePerMinute of the gap per minute.
func (m *Manager) updateFloor(pressure float64, now time.Time) {
	switch {
	case !m.haveFloor || pressure <= m.floor:
		m.floor = pressure
	default:
		if minutes := now.Sub(m.floorAt).Minutes(); minutes > 0 {
			m.floor += (pressure - m.floor) * (1 - math.Pow(1-floorRisePerMinute, minutes))
		}
	}
	m.haveFloor, m.floorAt = true, now
}

// admit restricts new flows at Refusing and above. At Refusing a flow is
// admitted in exchange for another (AdmitByReplacement): the proxy stops
// growing, and a client with no open flow is still served while there is a
// flow to give up for it: a stalled one, an idle one or one of the client
// holding the most. At Shedding, also when the shedding has stopped as
// futile, clients with no open flow are refused (AdmitNone): flows are being
// closed to free memory, and their place is not to be taken. The registry's
// caps are not the ladder's and act as they do at any level.
//
// That lasts until restricting has stopped serving a purpose: nothing was
// freed by shedding for readmitAfter, or the level has lasted longer than
// that and hardly a flow is left. Memory that neither shedding nor waiting
// brings back is not held by the clients being turned away, and a proxy that
// serves nobody is worse than one that risks running out.
func (m *Manager) admit(now time.Time, flows int) {
	if m.level < Refusing {
		m.setAdmit(AdmitAll)
		return
	}
	if !m.readmitted {
		var why string
		switch {
		case m.stalled && now.Sub(m.stalledSince) >= readmitAfter:
			why = fmt.Sprintf("shedding has released no memory for %s", now.Sub(m.stalledSince).Round(time.Second))
		case now.Sub(m.refusingSince) > readmitAfter &&
			(flows == 0 || float64(flows) < readmitFlowShare*float64(m.refusingFlows)):
			why = fmt.Sprintf("%d of %d flows are left after %s", flows, m.refusingFlows, now.Sub(m.refusingSince).Round(time.Second))
		}
		if why != "" {
			m.readmitted = true
			m.logger.Warn("overload: admitting new clients again at level ", m.level, ": ", why)
		}
	}
	switch {
	case m.readmitted:
		m.setAdmit(AdmitAll)
	case m.level >= Shedding:
		m.setAdmit(AdmitNone)
	default:
		m.setAdmit(AdmitByReplacement)
	}
}

// shedding runs the episodes while the level is Shedding.
//
// An episode closes, once, the share of the open flows that should bring
// pressure to the stay's exit point (see shedExit): the overshoot above it
// divided by what the flows hold in all, which is the pressure above the
// floor. The share is at least minShedFraction and at most ShedFraction, and
// it halves with each futile episode before it (up to maxFutileHalvings
// times), since a shed that showed no effect says the sizing cannot be
// trusted.
//
// Then the episode settles: nothing is shed for SettleMS, and after that for
// as long as pressure keeps falling, up to SettleMaxMS. Pressure back at the
// Shed threshold ends the wait early, because flows that keep arriving will
// not wait. The episode is judged by how far pressure fell below where it was
// shed; see judge and stall for what follows a futile one.
//
// None of the waiting applies at or above the Emergency threshold; see
// emergencyShed.
func (m *Manager) shedding(ctx context.Context, th Thresholds, pressure float64, now time.Time, flows int) {
	if pressure >= th.Emergency {
		m.emergencyShed(ctx, th, pressure, now, flows)
		return
	}
	if m.em.active {
		m.endEmergency(th, pressure, now, flows)
	}

	settle := time.Duration(th.SettleMS) * time.Millisecond
	if e := &m.ep; e.active {
		e.low = min(e.low, m.netPressure(pressure, flows))
		if now.Sub(e.refTime) >= time.Duration(th.IntervalMS)*time.Millisecond {
			e.falling = e.refPressure-pressure > shedProgress
			e.refTime, e.refPressure = now, pressure
		}
		waited := now.Sub(m.shedAt)
		if waited < settle {
			return
		}
		if e.falling && pressure < th.Shed && waited < time.Duration(th.SettleMaxMS)*time.Millisecond {
			return
		}
		if m.judge(pressure, now, flows) == futile {
			m.stall(now)
		} else {
			m.futileRun = 0
			m.stalled = false
		}
	}

	if m.stalled && pressure >= th.Shed && pressure > m.shedPressure+stallRise {
		// Memory is rising for real, whatever the last sheds showed.
		m.logger.Info(fmt.Sprintf("overload: pressure %.3f is back at the shed threshold and %.3f above the last shed: shedding resumes",
			pressure, pressure-m.shedPressure))
		m.stalled, m.futileRun = false, 0
	}

	switch {
	case m.haveShed && now.Sub(m.shedAt) < settle:
		// A shed from an earlier stay at Shedding is still settling.
		return
	case m.stalled && now.Before(m.retryAt):
		return
	case flows == 0:
		return
	}

	// At the Shed threshold itself the exit point may be nearer than what a
	// shed can be judged on, when the margin is that narrow.
	target := shedExit(th)
	overshoot := max(pressure-target, shedExitSlack)
	fraction := th.ShedFraction
	if held := pressure - m.floor; held > 0 {
		fraction = min(max(overshoot/held, minShedFraction), th.ShedFraction)
		if !m.ep.stay {
			// Before the stay's first shed every flow that holds memory
			// is still counted, so this is the fairest the cost gets.
			m.flowCost = held / float64(flows)
		}
	}
	scale := 1 / float64(int(1)<<min(m.futileRun, maxFutileHalvings))
	fraction = max(fraction*scale, min(minShedFraction, th.ShedFraction))
	// The epsilon keeps a product such as 0.1*30, which is a hair above 3
	// in floating point, from rounding up to 4.
	n := max(1, int(math.Ceil(fraction*float64(flows)-1e-9)))
	closed := m.ctl.Shed(n)
	if closed > 0 {
		m.tel.flowsShed.Add(ctx, int64(closed), m.tel.attrs)
		m.freePending = true
	}
	m.logger.Info(fmt.Sprintf("overload: shed %d of %d flows (asked %d) pressure=%.3f floor=%.3f target=%.3f futile_before=%d",
		closed, flows, n, pressure, m.floor, target, m.futileRun))
	m.haveShed, m.shedAt, m.shedPressure = true, now, pressure
	m.ep = episode{
		active:      true,
		stay:        true,
		pressure:    pressure,
		aim:         overshoot * scale,
		low:         pressure,
		closed:      closed,
		left:        flows - closed,
		refTime:     now,
		refPressure: pressure,
	}
}

// emergencyShed closes ShedFraction of the open flows once every base
// interval for as long as pressure is at or above the Emergency threshold.
// There the process is about to be killed with every flow it has, so neither
// a shed that has not settled nor a row of futile ones argues for waiting.
// Only pressure that fell by more than shedProgress over the last interval
// does: the run's earlier sheds are arriving, and the kill is receding.
func (m *Manager) emergencyShed(ctx context.Context, th Thresholds, pressure float64, now time.Time, flows int) {
	base := time.Duration(th.IntervalMS) * time.Millisecond
	if !m.em.active {
		m.em = emergency{active: true, since: now, pressure: pressure, flows: flows}
		m.logger.Warn(fmt.Sprintf("overload: emergency shedding: pressure %.3f is at or above %.3f, closing %.0f%% of the %d open flows every %s that pressure does not fall by more than %.3f, until it is below",
			pressure, th.Emergency, 100*th.ShedFraction, flows, base, shedProgress))
	}
	if flows == 0 || (m.haveShed && now.Sub(m.shedAt) < base) || (m.em.decided && now.Sub(m.em.refTime) < base) {
		return
	}
	falling := m.em.decided && m.em.refPressure-pressure > shedProgress
	m.em.decided, m.em.refTime, m.em.refPressure = true, now, pressure
	if falling {
		return
	}
	if held := pressure - m.floor; held > 0 && !m.ep.stay {
		m.flowCost = held / float64(flows)
	}
	// An episode still settling is judged as part of this run, now that
	// the run sheds. Up to here it stays pending: a run that ends without
	// a shed, pressure having only touched the threshold, leaves it to be
	// judged as it would have been.
	m.ep.active = false
	m.ep.stay = true
	n := max(1, int(math.Ceil(th.ShedFraction*float64(flows)-1e-9)))
	closed := m.ctl.Shed(n)
	if closed > 0 {
		m.tel.flowsShed.Add(ctx, int64(closed), m.tel.attrs)
		m.freePending = true
	}
	m.haveShed, m.shedAt, m.shedPressure = true, now, pressure
	m.em.sheds++
	m.em.closed += closed
}

// endEmergency closes a run of emergency sheds and leaves it behind as one
// episode, settling since the run's last shed, to be judged like any other
// but on what it could free: its aim is what the flows it closed held, and no
// more than the way from where the run began to the exit point.
func (m *Manager) endEmergency(th Thresholds, pressure float64, now time.Time, flows int) {
	e := m.em
	m.em = emergency{}
	m.logger.Info(fmt.Sprintf("overload: emergency shedding over after %s: %d flows closed in %d sheds; pressure %.3f -> %.3f, flows %d -> %d",
		now.Sub(e.since).Round(100*time.Millisecond), e.closed, e.sheds, e.pressure, pressure, e.flows, flows))
	if e.sheds == 0 {
		return
	}
	aim := min(e.pressure-shedExit(th), float64(e.closed)*m.flowCost)
	m.ep = episode{
		active:      true,
		stay:        true,
		pressure:    e.pressure,
		aim:         aim,
		low:         e.pressure,
		closed:      e.closed,
		left:        e.flows - e.closed,
		refTime:     now,
		refPressure: pressure,
	}
}

// netPressure is pressure with the flows that arrived since the episode's shed
// taken out, and those that left on their own put back, at the cost a flow
// had when the stay began. A shed is judged on it, because a burst that goes
// on fills what the shed freed: pressure that holds level while flows pour in
// is the shed working.
func (m *Manager) netPressure(pressure float64, flows int) float64 {
	return pressure - float64(flows-m.ep.left)*m.flowCost
}

// judge ends the episode with a verdict. It was effective if net pressure fell
// by futileShare of what the shed was sized for, and by no less than
// shedProgress, which ordinary jitter can reach. Otherwise it was futile.
func (m *Manager) judge(pressure float64, now time.Time, flows int) verdict {
	e := &m.ep
	e.active = false
	progress := e.pressure - e.low
	v := effective
	if progress < e.threshold() {
		v = futile
	}
	m.logger.Info(fmt.Sprintf("overload: shed of %d flows judged %s after %s: progress %.3f of %.3f aimed at; pressure %.3f -> %.3f, flows %d -> %d",
		e.closed, v, now.Sub(m.shedAt).Round(100*time.Millisecond), progress, e.aim, e.pressure, pressure, e.left, flows))
	return v
}

// stall counts a futile episode. From the futileLimit-th in a row the ladder
// stops shedding: the level stays Shedding and clients with no open flow stay
// refused (AdmitNone), but flows are closed only in single episodes spaced by
// a doubling backoff, each of which may show that shedding works again.
func (m *Manager) stall(now time.Time) {
	m.futileRun++
	if m.futileRun < futileLimit {
		return
	}
	if !m.stalled {
		m.stalled, m.stalledSince, m.backoff = true, now, stallBackoff
		m.logger.Warn("overload: shedding is not releasing memory: ", m.futileRun,
			" sheds in a row moved pressure by less than a quarter of their aim; shedding stops, retrying with backoff")
	}
	m.retryAt = now.Add(m.backoff)
	m.backoff = min(2*m.backoff, stallBackoffMax)
}

// leftShedding closes the shedding state when the level is not Shedding or
// the ladder is not acting.
func (m *Manager) leftShedding(th Thresholds, pressure float64, now time.Time, flows int) {
	if m.em.active {
		m.endEmergency(th, pressure, now, flows)
	}
	if m.ep.active && th.Enabled {
		m.ep.low = min(m.ep.low, m.netPressure(pressure, flows))
		m.judge(pressure, now, flows)
	}
	m.ep = episode{}
	m.flowCost = 0
	m.futileRun = 0
	m.stalled = false
}

// readFailed handles a sample that could not be read. The level is held: a
// reading that is missing is no reason to shed, or to stop refusing. But a
// level that nothing can confirm any more is not held for good: once the
// failures pass their bound, admission is restored and the level dropped.
func (m *Manager) readFailed(ctx context.Context, th Thresholds, now time.Time, flows int, err error) {
	if m.failures == 0 {
		m.failSince = m.lastGood
		if m.failSince.IsZero() {
			m.failSince = now
		}
		m.logger.Warn("overload: reading memory usage, holding level ", m.reported, ": ", err)
	}
	m.failures++
	// One failed sample is not an outage, however long the interval.
	outage := max(maxReadOutage, 3*time.Duration(th.IntervalMS)*time.Millisecond)
	if m.gaveUp || (m.failures < maxReadFailures && now.Sub(m.failSince) < outage) {
		return
	}
	m.gaveUp = true
	old := m.reported
	m.startOver(th, now, flows)
	m.reported = Normal
	m.setAdmit(AdmitAll)

	m.mu.Lock()
	m.state = State{}
	m.sampled = false
	m.mu.Unlock()

	if old != Normal {
		m.tel.transitions.Add(ctx, 1, m.tel.entered[Normal])
	}
	m.logger.Warn(fmt.Sprintf("overload: no memory reading in %d samples over %s, level %s -> %s until one succeeds: %v",
		m.failures, now.Sub(m.failSince).Round(time.Millisecond), old, Normal, err))
}

// sample reads memory usage and the budget it is measured against, and
// rejects a reading the ladder must not act on.
func (m *Manager) sample(th Thresholds) (smp sample, budget uint64, pressure float64, err error) {
	if smp, err = m.src.read(); err != nil {
		return smp, 0, 0, err
	}
	budget = budgetOf(smp, th)
	if budget == 0 {
		return smp, 0, 0, errors.New("memory budget is zero")
	}
	pressure = float64(smp.used) / float64(budget)
	if pressure > maxPlausiblePressure {
		return smp, 0, 0, fmt.Errorf("used memory %d is more than %d times the budget %d: a wrong budget_bytes or a broken reading, not load",
			smp.used, maxPlausiblePressure, budget)
	}
	return smp, budget, pressure, nil
}

// budgetOf returns the budget a sample is measured against.
func budgetOf(smp sample, th Thresholds) uint64 {
	switch {
	case th.BudgetBytes != 0:
		return th.BudgetBytes
	case smp.container:
		return smp.limit
	}
	return uint64(float64(smp.limit) * (1 - th.HostReserve))
}

// nextInterval picks the wait before the next sample: the base interval, or a
// quarter of it (at least 100 ms) once pressure climbs fast enough to reach
// the next threshold within four base intervals, for as long as it keeps
// climbing.
func (m *Manager) nextInterval(th Thresholds, pressure float64, now time.Time) time.Duration {
	base := time.Duration(th.IntervalMS) * time.Millisecond
	fast := false
	if m.havePrev {
		rise := pressure - m.prevPressure
		elapsed := now.Sub(m.prevTime).Seconds()
		if rise > 0 && elapsed > 0 {
			fast = m.fast ||
				pressure+rise/elapsed*fastHorizon*base.Seconds() >= thresholdAbove(pressure, th)
		}
	}
	m.fast = fast
	m.havePrev, m.prevPressure, m.prevTime = true, pressure, now
	if fast {
		return max(base/fastDivisor, minIntervalMS*time.Millisecond)
	}
	return base
}

// thresholdAbove returns the first threshold above pressure. Past Shed that is
// the budget itself, and past the budget any rise counts.
func thresholdAbove(pressure float64, th Thresholds) float64 {
	for _, t := range [...]float64{th.Full, th.Refuse, th.Shed, 1} {
		if t > pressure {
			return t
		}
	}
	return pressure
}
