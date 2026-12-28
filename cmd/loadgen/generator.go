package main

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

const (
	keepaliveInterval = 10 * time.Second
	datagramInterval  = 5 * time.Second
	datagramSize      = 64
	// paceTick is how often a device's pacer sends the keepalives and
	// datagrams that have come due.
	paceTick     = 100 * time.Millisecond
	writeTimeout = 5 * time.Second
	slowReadRate = 1 << 10
	// maxReadSize is what a flow's read buffer grows to while its reads keep
	// filling it; an idle flow keeps idleReadSize.
	maxReadSize = 16 << 10
	// earlyClose is the age below which a flow the peer closed counts as
	// closed early.
	earlyClose = 2 * time.Second
	// shutdownWait is how long a run gives its load, and then its probes,
	// to end once it closes them.
	shutdownWait = 10 * time.Second
	// closeWorkers is how many connections closeLoad closes at a time.
	closeWorkers = 512
)

const (
	rampByFlows   = "flows"
	rampByDevices = "devices"
)

// The phases of a run, in order: the canary alone, the load opening, the
// load held, the load closing, the canary and late devices without the
// load, and everything closed.
const (
	phaseBefore int32 = iota
	phaseRamp
	phaseHold
	phaseClosing
	phaseAfter
	phaseClose
	phaseCount
)

var phaseNames = [phaseCount]string{"before", "ramp", "hold", "closing", "after", "close"}

type runConfig struct {
	outbound []byte

	// targets are what the TCP flows connect to, spread round-robin.
	targets []M.Socksaddr
	// canaryTarget is the echo sink of the canary and the late devices.
	udpTarget, canaryTarget M.Socksaddr

	devices, flowsPerDevice, udpFlowsPerDevice int

	ramp, hold, interval, dialTimeout time.Duration
	rampOrder                         string

	uploadBytesPerSec int64
	slowRead          bool
	// refusedWithin is the age below which a flow the peer closed before
	// any byte came back counts as refused.
	refusedWithin time.Duration

	identified                               bool
	platform, version, country, devicePrefix string

	canary, canaryIdentified  bool
	canaryBefore, canaryAfter time.Duration

	lateDevices int
	lateAt      time.Duration

	logLevel string

	// status receives the one-line summaries. It may be nil.
	status io.Writer
}

func (c *runConfig) validate() error {
	switch {
	case c.devices < 0 || c.flowsPerDevice < 0 || c.udpFlowsPerDevice < 0:
		return errors.New("--devices, --flows-per-device and --udp-flows-per-device must not be negative")
	case c.devices == 0 && !c.canary && c.lateDevices == 0:
		return errors.New("nothing to run: --devices and --late-devices are 0 and --canary is off")
	case c.devices > 0 && c.flowsPerDevice > 0 && len(c.targets) == 0:
		return errors.New("--target is required")
	case c.devices > 0 && c.udpFlowsPerDevice > 0 && !c.udpTarget.IsValid():
		return errors.New("--udp-target is required")
	case (c.canary || c.lateDevices > 0) && !c.canaryTarget.IsValid():
		return errors.New("--canary-target is required")
	case c.ramp < 0 || c.hold < 0:
		return errors.New("--ramp and --hold must not be negative")
	case c.rampOrder != rampByFlows && c.rampOrder != rampByDevices:
		return fmt.Errorf("--ramp-order must be %s or %s", rampByFlows, rampByDevices)
	case c.interval <= 0 || c.dialTimeout <= 0:
		return errors.New("--interval and --dial-timeout must be positive")
	case c.uploadBytesPerSec < 0:
		return errors.New("--upload-bytes-per-sec must not be negative")
	case c.uploadBytesPerSec > 0 && c.uploadBytesPerSec < int64(c.flowsPerDevice):
		return errors.New("--upload-bytes-per-sec must be at least --flows-per-device: a flow sends whole bytes per second")
	case c.refusedWithin < 0:
		return errors.New("--refused-within must not be negative")
	case c.devicePrefix == "":
		return errors.New("--device-prefix must not be empty")
	case c.canaryBefore < 0 || c.canaryAfter < 0 || c.lateAt < 0 || c.lateDevices < 0:
		return errors.New("--canary-before, --canary-after, --late-at and --late-devices must not be negative")
	case c.canaryBefore > 0 && !c.canary:
		return errors.New("--canary-before needs --canary")
	case c.canaryAfter > 0 && !c.canary && c.lateDevices == 0:
		return errors.New("--canary-after needs --canary or --late-devices")
	case c.lateDevices > 0 && c.lateAt >= c.ramp+c.hold:
		return errors.New("--late-at must be before the load ends, at --ramp plus --hold: late devices start only while the load is up")
	}
	return nil
}

func (c *runConfig) lateID(k int) string {
	return fmt.Sprintf("%s-late-%d", c.devicePrefix, k)
}

// deviceSpecs lists the load's devices, then the canary if there is one,
// then the late devices.
func (c *runConfig) deviceSpecs() []deviceSpec {
	specs := make([]deviceSpec, 0, c.devices+1+c.lateDevices)
	info := clientcontext.ClientInfo{Platform: c.platform, Version: c.version, CountryCode: c.country}
	for n := 1; n <= c.devices; n++ {
		info.DeviceID = fmt.Sprintf("%s-%d", c.devicePrefix, n)
		specs = append(specs, deviceSpec{info: info, identified: c.identified})
	}
	if c.canary {
		info.DeviceID = c.devicePrefix + "-canary"
		specs = append(specs, deviceSpec{info: info, identified: c.canaryIdentified})
	}
	for k := 1; k <= c.lateDevices; k++ {
		info.DeviceID = c.lateID(k)
		specs = append(specs, deviceSpec{info: info, identified: true})
	}
	return specs
}

// flowRate is the bytes per second a device's TCP flow number ordinal sends,
// or 0 for a flow that only sends keepalives. The flows share
// uploadBytesPerSec evenly, and the first ones send one byte more so that
// together they send all of it.
func (c *runConfig) flowRate(ordinal int) int64 {
	if c.uploadBytesPerSec == 0 {
		return 0
	}
	flows := int64(c.flowsPerDevice)
	rate := c.uploadBytesPerSec / flows
	if int64(ordinal) < c.uploadBytesPerSec%flows {
		rate++
	}
	return rate
}

// rampFlow is one flow the ramp starts.
type rampFlow struct {
	device int
	udp    bool
	// target indexes the targets and rate is the flow's flowRate. Both are
	// set for TCP flows only.
	target int
	rate   int64
}

// rampFlow returns the n-th flow the ramp starts. By flows, each round
// starts one flow on every device; by devices, each device starts all its
// flows in turn. Either way a device's UDP flows are spread evenly among its
// TCP flows, and its TCP flows round-robin over the targets.
func (c *runConfig) rampFlow(n int) rampFlow {
	udp := c.udpFlowsPerDevice
	perDevice := c.flowsPerDevice + udp
	device, slot := n%c.devices, n/c.devices
	if c.rampOrder == rampByDevices {
		device, slot = n/perDevice, n%perDevice
	}
	udpBefore := slot * udp / perDevice
	if (slot+1)*udp/perDevice > udpBefore {
		return rampFlow{device: device, udp: true}
	}
	ordinal := slot - udpBefore
	return rampFlow{device: device, target: (device + ordinal) % len(c.targets), rate: c.flowRate(ordinal)}
}

// flow is one TCP or UDP flow. It is published by register, which lists it
// for its device's pacer and counts it as open, and unpublished once, by
// whichever of its end and the generator's closing comes first. Its
// connection is closed after that.
type flow struct {
	list   *flowList
	closer io.Closer
	// One of conn and pc is set.
	conn     net.Conn
	pc       net.PacketConn
	openedAt time.Time
	// index is the flow's place in list.items while it is published,
	// guarded by list.mu.
	index int
	// ended is set when the flow is unpublished. It changes under list.mu,
	// so that under it a flow is in list.items exactly while ended is unset.
	ended atomic.Bool
	// received is set once a byte has come back on the flow.
	received atomic.Bool
}

// flowList holds a device's published flows of one kind, in the order its
// pacer visits them.
type flowList struct {
	mu     sync.Mutex
	items  []*flow
	cursor int
	credit float64
}

// due appends to batch the flows to write to in this tick so that each flow
// is written to once per interval, spread evenly over it.
func (l *flowList) due(interval time.Duration, batch []*flow) []*flow {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.items)
	if n == 0 {
		l.credit = 0
		return batch
	}
	l.credit = min(l.credit+float64(n)*float64(paceTick)/float64(interval), float64(n))
	for ; l.credit >= 1; l.credit-- {
		l.cursor %= n
		batch = append(batch, l.items[l.cursor])
		l.cursor++
	}
	return batch
}

type device struct {
	out      adapter.Outbound
	tcp, udp flowList
}

type generator struct {
	cfg      runConfig
	protocol string
	start    time.Time
	udpAddr  net.Addr

	// ctx ends when the load's flows are to close.
	ctx    context.Context
	cancel context.CancelFunc
	// closing is set before the generator closes its own flows, so their
	// ends are not counted as the peer's.
	closing atomic.Bool
	// closingSince is when cancelLoad, which runs once, set closing, and
	// openAtCancel what open was then.
	closingSince time.Time
	openAtCancel int64
	cancelOnce   sync.Once
	// loadMu orders the start of the load and its shutdown. rampStopped is
	// closed when the ramp of a load that has started has ended.
	loadMu      sync.Mutex
	rampStopped <-chan struct{}
	// loadClosed and probesClosed are what shutLoad and shutProbes, which
	// each run once, return.
	loadShut, probesShut     sync.Once
	loadClosed, probesClosed chan bool
	// interrupted is set when the context of the run ends.
	interrupted atomic.Bool
	// wg holds the load's goroutines, and closes the closes of its flows'
	// connections, which only those goroutines and closeLoad start.
	wg, closes sync.WaitGroup
	// shutdownWait is how long the load, and then the probes, have to end
	// once the generator closes them.
	shutdownWait time.Duration

	// The probes are the canary and the late devices. They have their own
	// context, closing flag and wait group because they outlive the load.
	probeCtx    context.Context
	probeCancel context.CancelFunc
	// probesClosing is set under probeMu, which startProbe holds.
	probeMu       sync.Mutex
	probesClosing atomic.Bool
	probeWG       sync.WaitGroup

	devices []*device
	canary  *probe
	// late holds the late devices once they have started, and lateOuts the
	// outbound of every late device. Both belong to runLoad's goroutine.
	late      []*probe
	lateOuts  []adapter.Outbound
	lateStart <-chan time.Time
	// lateSkipped is set if the load ended before the late devices were due.
	lateSkipped bool

	ticker *time.Ticker
	// loadStart is the time since start at which the ramp began, or 0 if
	// it has not.
	loadStart time.Duration

	open, openUDP, opened, failed, peerClosed, earlyClosed, refused atomic.Int64
	bytesUp, bytesDown                                              atomic.Int64
	// firstFailure is the time since start of the first flow that failed or
	// was closed by the peer, or 0.
	firstFailure atomic.Int64
	// openError is from the first flow that failed to open, closeError from
	// the first one the peer closed.
	openError, closeError firstError

	peakMu sync.Mutex
	peak   int64
	peakAt time.Duration

	phase atomic.Int32

	reporter reporter
}

// preparedLoad is a run whose configuration is valid and whose outbounds
// are built and started.
type preparedLoad struct {
	cfg       runConfig
	protocol  string
	instance  *sbox.Box
	outbounds []adapter.Outbound
	// shutdownWait is the run's generator's.
	shutdownWait time.Duration
}

// prepareLoad validates cfg and starts its outbounds. The result must be
// run or closed.
func prepareLoad(cfg runConfig) (*preparedLoad, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	var outboundType struct {
		Type string `json:"type"`
	}
	if err := stdjson.Unmarshal(cfg.outbound, &outboundType); err != nil {
		return nil, fmt.Errorf("parsing outbound: %w", err)
	}
	instance, outbounds, err := startOutbounds(cfg.outbound, cfg.deviceSpecs(), cfg.logLevel)
	if err != nil {
		return nil, err
	}
	return &preparedLoad{
		cfg:          cfg,
		protocol:     outboundType.Type,
		instance:     instance,
		outbounds:    outbounds,
		shutdownWait: shutdownWait,
	}, nil
}

func (l *preparedLoad) Close() error { return l.instance.Close() }

// runLoad runs the load described by cfg to its end, or until ctx ends, and
// returns the summary it also wrote to report, which may be nil.
func runLoad(ctx context.Context, cfg runConfig, report io.Writer) (summary, error) {
	l, err := prepareLoad(cfg)
	if err != nil {
		return summary{}, err
	}
	return l.run(ctx, report)
}

// run runs the load to its end, or until ctx ends or the report cannot be
// written, and closes l. It returns the summary it also wrote to report,
// which may be nil, and the error that kept the report from being written.
func (l *preparedLoad) run(ctx context.Context, report io.Writer) (summary, error) {
	defer l.Close()
	cfg, outbounds := l.cfg, l.outbounds

	g := &generator{cfg: cfg, protocol: l.protocol, start: time.Now(), shutdownWait: l.shutdownWait}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	defer g.cancel()
	g.probeCtx, g.probeCancel = context.WithCancel(context.Background())
	defer g.probeCancel()
	// The end of ctx shuts down the load and the probes at once, wherever
	// the run is then, and as the run itself does: it only waits for them
	// if they are shut down already.
	defer context.AfterFunc(ctx, func() {
		g.interrupted.Store(true)
		g.shutLoad()
		g.shutProbes()
	})()
	g.reporter = newReporter(g, report)
	g.ticker = time.NewTicker(cfg.interval)
	defer g.ticker.Stop()
	g.udpAddr = cfg.udpTarget
	if cfg.udpTarget.IsIP() {
		g.udpAddr = cfg.udpTarget.UDPAddr()
	}
	// A run whose ctx has ended already starts nothing, and one without a
	// before phase starts in its ramp. The phase is set before any probe
	// runs: its events are counted in the current phase.
	running := ctx.Err() == nil
	switch {
	case !running:
		g.phase.Store(phaseClose)
	case cfg.canaryBefore == 0:
		g.phase.Store(phaseRamp)
	}
	g.lateOuts = outbounds[cfg.devices:]
	if cfg.canary {
		if running {
			g.canary = startProbe(g, cfg.devicePrefix+"-canary", g.lateOuts[0])
		}
		g.lateOuts = g.lateOuts[1:]
	}

	// Each step runs only if the one before it ran to its end, the report
	// can still be written and ctx has not ended. The load, once started, is
	// closed whatever happens.
	//
	// begin moves the run into phase and calls start, if any. It does
	// neither if ctx has ended or the report cannot be written, which it
	// finds out by writing a line of the current phase first: a phase that
	// the run does not begin is in no line. A run that is in phase already
	// has begun it.
	begin := func(phase int32, start func()) bool {
		if current := g.phase.Load(); current != phase {
			g.reporter.interval(current)
			if g.reporter.err != nil || ctx.Err() != nil {
				return false
			}
		}
		g.transition(phase, start)
		return true
	}
	var openAtEnd int64
	loadClosed := true
	var rampDone <-chan struct{}
	startLoad := func() { rampDone = g.startLoad(outbounds[:cfg.devices]) }
	running = running && (cfg.canaryBefore == 0 || g.await(ctx, elapsed(cfg.canaryBefore)))
	if running = running && begin(phaseRamp, startLoad); running {
		running = g.await(ctx, rampDone) && begin(phaseHold, nil) && g.await(ctx, elapsed(cfg.hold))
		// Late devices are newcomers to a loaded proxy: with the load gone
		// they have nothing to measure.
		if g.lateStart != nil {
			g.lateStart, g.lateSkipped = nil, true
		}
		g.transition(phaseClosing, func() { g.shutLoad() })
		openAtEnd = g.openAtCancel
		loadClosed = g.awaitLoadClosed(g.shutLoad())
		// The after phase measures the proxy without the load, which a load
		// that did not close has not left.
		running = running && g.reporter.err == nil
		if running && loadClosed && cfg.canaryAfter > 0 {
			running = begin(phaseAfter, nil) && g.await(ctx, elapsed(cfg.canaryAfter))
		}
	}
	return g.conclude(openAtEnd, !running, loadClosed)
}

// transition moves the run into phase. It is the only way the phase changes,
// and always in this order: the phase changes; the interval that ends the
// phase before is captured, with the counts as that phase left them; act, if
// any, starts what the new phase begins with or stops what it must not find
// running, without waiting for it or for anything else; the captured
// interval is written, which can block for as long as the report's
// destination does. It reports whether the report can still be written: if
// not, the run must go on only to close what it has started.
func (g *generator) transition(phase int32, act func()) bool {
	before := g.phase.Swap(phase)
	var line intervalReport
	if before != phase {
		line = g.reporter.capture(before)
	}
	if act != nil {
		act()
	}
	if before != phase {
		g.reporter.emit(line)
	}
	return g.reporter.err == nil
}

// awaitLoadClosed returns what closed delivers, which is what closeLoad
// reported. It goes on writing the interval reports meanwhile.
func (g *generator) awaitLoadClosed(closed <-chan bool) bool {
	for {
		select {
		case <-g.ticker.C:
			g.reporter.interval(phaseClosing)
		case inTime := <-closed:
			return inTime
		}
	}
}

// conclude closes the probes, waits for them, and writes the last interval
// and the summary. interrupted is whether the run stopped before its end,
// which it also did if its context has ended. loadClosed is what closeLoad
// reported, or true if the load never started. It returns the error that
// kept the report from being written, or else an error if the load or the
// probes did not close in time.
func (g *generator) conclude(openAtEnd int64, interrupted, loadClosed bool) (summary, error) {
	g.transition(phaseClose, func() { g.shutProbes() })
	timedOut := !<-g.shutProbes() || !loadClosed
	g.reporter.interval(phaseClose)
	s := g.reporter.summary(openAtEnd, interrupted || g.interrupted.Load(), timedOut)
	switch {
	case g.reporter.err != nil:
		return s, fmt.Errorf("writing report: %w", g.reporter.err)
	case timedOut:
		return s, fmt.Errorf("shutdown timed out: flows or probes were still closing %s after the generator closed them", g.shutdownWait)
	}
	return s, nil
}

// elapsed returns a channel that is closed after d.
func elapsed(d time.Duration) <-chan struct{} {
	done := make(chan struct{})
	time.AfterFunc(d, func() { close(done) })
	return done
}

// since returns a clock that reads the time passed since start.
func since(start time.Time) func() time.Duration {
	return func() time.Duration { return time.Since(start) }
}

// endWithin waits for each of groups in turn, until elapsed reads d at the
// latest, and reports whether they were all done by then. It goes by what
// elapsed read when the last group was done: the timer only ends the wait
// for groups that are not.
func endWithin(d time.Duration, elapsed func() time.Duration, groups ...*sync.WaitGroup) bool {
	timer := time.NewTimer(d - elapsed())
	defer timer.Stop()
	done := make(chan bool, 1)
	go func() {
		for _, group := range groups {
			group.Wait()
		}
		done <- elapsed() <= d
	}()
	select {
	case inTime := <-done:
		return inTime
	case <-timer.C:
	}
	select {
	case inTime := <-done:
		return inTime
	default:
		return false
	}
}

// await writes the interval reports and starts the late devices when they
// are due, until done is closed. It reports false if ctx ended or the report
// could not be written first, whatever else has happened by the time it
// looks.
func (g *generator) await(ctx context.Context, done <-chan struct{}) bool {
	for {
		if g.reporter.err != nil || ctx.Err() != nil {
			return false
		}
		select {
		case <-g.ticker.C:
			g.reporter.interval(g.phase.Load())
		case <-g.lateStart:
			for k, out := range g.lateOuts {
				if ctx.Err() != nil {
					return false
				}
				p := startProbe(g, g.cfg.lateID(k+1), out)
				if p == nil {
					return false
				}
				// From the first one on they are started, not skipped.
				g.lateStart = nil
				g.late = append(g.late, p)
			}
		case <-done:
			return ctx.Err() == nil
		case <-ctx.Done():
			return false
		}
	}
}

// startLoad begins the ramp, unless the load has been shut down already.
// rampDone is closed when every flow has been started.
func (g *generator) startLoad(outbounds []adapter.Outbound) (rampDone <-chan struct{}) {
	g.loadStart = max(time.Since(g.start), 1)
	g.loadMu.Lock()
	defer g.loadMu.Unlock()
	if g.closing.Load() {
		return nil
	}
	if g.cfg.lateDevices > 0 {
		g.lateStart = time.After(g.cfg.lateAt)
	}
	for _, out := range outbounds {
		d := &device{out: out}
		g.devices = append(g.devices, d)
		g.wg.Go(func() { g.pace(d) })
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	g.rampStopped = stopped
	go func() {
		defer close(stopped)
		if g.rampUp() {
			close(done)
		}
	}()
	return done
}

// shutProbes stops the probes and starts their shutdown budget, the first
// time it is called. It does not block. The channel it returns delivers,
// once, whether the probes ended within the budget.
func (g *generator) shutProbes() <-chan bool {
	g.probesShut.Do(func() {
		g.probesClosed = make(chan bool, 1)
		closing := since(time.Now())
		// No probe starts once probesClosing is set: the wait is for all
		// of them.
		g.probeMu.Lock()
		g.probesClosing.Store(true)
		g.probeMu.Unlock()
		g.probeCancel()
		go func() { g.probesClosed <- endWithin(g.shutdownWait, closing, &g.probeWG) }()
	})
	return g.probesClosed
}

// shutLoad cancels the load and begins to close it, the first time it is
// called. It does not block. The channel it returns delivers, once, what
// closeLoad reports.
func (g *generator) shutLoad() <-chan bool {
	g.loadShut.Do(func() {
		g.loadClosed = make(chan bool, 1)
		// No load starts once it is cancelled: what is started is all
		// there is to close.
		g.loadMu.Lock()
		g.cancelLoad()
		rampStopped := g.rampStopped
		g.loadMu.Unlock()
		go func() { g.loadClosed <- g.closeLoad(rampStopped) }()
	})
	return g.loadClosed
}

// cancelLoad stops the load from opening flows and writing to them, and
// starts its shutdown budget. It does not block. Only the first call has an
// effect.
func (g *generator) cancelLoad() {
	g.cancelOnce.Do(func() {
		g.closingSince = time.Now()
		g.openAtCancel = g.open.Load()
		g.closing.Store(true)
		g.cancel()
	})
}

// closeLoad cancels the load, unpublishes every flow of it, closes their
// connections closeWorkers at a time, and waits for the closes and the
// load's goroutines to end. It reports false if they had not within
// shutdownWait of the cancelling. rampStopped is closed when the ramp has
// ended, and nil if there is none.
func (g *generator) closeLoad(rampStopped <-chan struct{}) bool {
	g.cancelLoad()
	if rampStopped != nil {
		<-rampStopped
	}
	var flows []*flow
	for _, d := range g.devices {
		for _, l := range []*flowList{&d.tcp, &d.udp} {
			l.mu.Lock()
			for len(l.items) > 0 {
				f := l.items[len(l.items)-1]
				g.unpublish(f)
				flows = append(flows, f)
			}
			l.mu.Unlock()
		}
	}
	var next atomic.Int64
	for range min(len(flows), closeWorkers) {
		g.closes.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(flows)); i = next.Add(1) - 1 {
				flows[i].closer.Close()
			}
		})
	}
	// In this order: the load's goroutines are what starts other closes.
	return endWithin(g.shutdownWait, since(g.closingSince), &g.wg, &g.closes)
}

// rampUp starts every flow over the ramp, in the order of rampFlow. By
// flows, the flows start linearly. By devices, device k starts all its flows
// at k/N of the ramp. It starts no flow once the generator has begun
// closing, and reports false if that kept it from starting them all.
func (g *generator) rampUp() bool {
	devices := len(g.devices)
	perDevice := g.cfg.flowsPerDevice + g.cfg.udpFlowsPerDevice
	total := perDevice * devices
	byDevices := g.cfg.rampOrder == rampByDevices
	started := 0
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	begin := time.Now()
	for started < total {
		due := total
		if g.cfg.ramp > 0 {
			progress := float64(time.Since(begin)) / float64(g.cfg.ramp)
			if byDevices {
				due = min(int(float64(devices)*progress)+1, devices) * perDevice
			} else {
				due = min(int(float64(total)*progress)+1, total)
			}
		}
		for ; started < due; started++ {
			if g.ctx.Err() != nil {
				return false
			}
			next := g.cfg.rampFlow(started)
			d := g.devices[next.device]
			if next.udp {
				g.wg.Go(func() { g.runUDP(d) })
			} else {
				g.wg.Go(func() { g.runTCP(d, g.cfg.targets[next.target], next.rate) })
			}
		}
		if started == total {
			break
		}
		select {
		case <-g.ctx.Done():
			return false
		case <-ticker.C:
		}
	}
	return g.ctx.Err() == nil
}

// pace sends d's keepalives and datagrams as they come due, until the
// generator closes.
func (g *generator) pace(d *device) {
	ticker := time.NewTicker(paceTick)
	defer ticker.Stop()
	keepalive := g.cfg.uploadBytesPerSec == 0
	var batch []*flow
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-ticker.C:
		}
		if keepalive {
			batch = d.tcp.due(keepaliveInterval, batch[:0])
			g.writeBatch(batch)
		}
		batch = d.udp.due(datagramInterval, batch[:0])
		g.writeBatch(batch)
	}
}

// writeBatch writes a keepalive byte to each TCP flow of batch and a
// datagram to each UDP flow, in order, skipping the flows that were
// unpublished since the batch was drawn up: an earlier write of the batch
// may have taken that long.
func (g *generator) writeBatch(batch []*flow) {
	for _, f := range batch {
		if f.ended.Load() {
			continue
		}
		deadline := time.Now().Add(writeTimeout)
		var n int
		var err error
		if f.pc != nil {
			_ = f.pc.SetWriteDeadline(deadline)
			n, err = f.pc.WriteTo(payload[:datagramSize], g.udpAddr)
		} else {
			_ = f.conn.SetWriteDeadline(deadline)
			n, err = f.conn.Write(payload[:1])
		}
		g.bytesUp.Add(int64(n))
		if err != nil {
			g.end(f, err)
		}
	}
}

// opening bounds a flow's dial and first write, together, by the dial
// timeout.
type opening struct {
	// ctx ends with its parent, and at deadline unless established is
	// called first. It must outlive the flow: some transports tie a
	// connection to its dial context.
	ctx      context.Context
	deadline time.Time
	timer    *time.Timer
	cancel   context.CancelFunc
}

func (g *generator) startOpening(parent context.Context) *opening {
	ctx, cancel := context.WithCancel(parent)
	return &opening{
		ctx:      ctx,
		deadline: time.Now().Add(g.cfg.dialTimeout),
		timer:    time.AfterFunc(g.cfg.dialTimeout, cancel),
		cancel:   cancel,
	}
}

// established ends the deadline. It reports false if the deadline had
// already passed.
func (o *opening) established() bool { return o.timer.Stop() }

// interruptOnEnd fails c's writes when ctx ends, until release is called. A
// connection that nothing else can close yet needs it: ending the context
// of a dial does not interrupt a write on the connection it returned. It
// sets a deadline instead of closing c because an outbound that postpones
// its handshake to the first write may not be closed during that write.
func (o *opening) interruptOnEnd(c interface{ SetWriteDeadline(time.Time) error }) (release func() bool) {
	return context.AfterFunc(o.ctx, func() { _ = c.SetWriteDeadline(time.Unix(1, 0)) })
}

// done ends ctx and releases the deadline's timer.
func (o *opening) done() {
	o.timer.Stop()
	o.cancel()
}

// finishOpening registers f as an open flow once its first write has
// returned err; release is what interruptOnEnd returned for it. If the write
// failed, the deadline had passed or the generator is closing, it closes f
// instead and reports false.
func (g *generator) finishOpening(o *opening, f *flow, release func() bool, err error) bool {
	if !o.established() {
		err = context.DeadlineExceeded
	}
	release()
	if err != nil {
		f.closer.Close()
		g.openFailed(err)
		return false
	}
	// Cleared while the flow is still this goroutine's alone: once it is
	// published its write deadline is its pacer's.
	if f.pc != nil {
		_ = f.pc.SetWriteDeadline(time.Time{})
	} else {
		_ = f.conn.SetWriteDeadline(time.Time{})
	}
	return g.register(f)
}

func (g *generator) runTCP(d *device, target M.Socksaddr, rate int64) {
	o := g.startOpening(g.ctx)
	defer o.done()
	conn, err := d.out.DialContext(o.ctx, N.NetworkTCP, target)
	if err != nil {
		g.openFailed(err)
		return
	}
	// The first byte completes a handshake the outbound postponed to the
	// first write, and lets the server classify a flow without a client-info
	// frame at once instead of waiting for its first bytes.
	_ = conn.SetWriteDeadline(o.deadline)
	release := o.interruptOnEnd(conn)
	n, err := conn.Write(payload[:1])
	g.bytesUp.Add(int64(n))
	f := &flow{list: &d.tcp, closer: conn, conn: conn}
	if !g.finishOpening(o, f, release, err) {
		return
	}
	if rate > 0 {
		g.wg.Go(func() {
			if err := writeAtRate(conn, rate, o.ctx.Done(), &g.bytesUp); err != nil {
				g.end(f, err)
			}
		})
	}
	g.readStream(o.ctx, f)
}

// readStream reads f until it fails, at slowReadRate with --slow-read.
func (g *generator) readStream(ctx context.Context, f *flow) {
	size := idleReadSize
	var pause *time.Timer
	if g.cfg.slowRead {
		size = slowReadRate
		pause = time.NewTimer(0)
		defer pause.Stop()
	}
	buffer := make([]byte, size)
	for {
		n, err := f.conn.Read(buffer)
		g.bytesDown.Add(int64(n))
		if n > 0 && !f.received.Load() {
			f.received.Store(true)
		}
		if err != nil {
			g.end(f, err)
			return
		}
		switch {
		case pause != nil:
			pause.Reset(time.Second * time.Duration(n) / slowReadRate)
			select {
			case <-pause.C:
			case <-ctx.Done():
				g.end(f, ctx.Err())
				return
			}
		case n == len(buffer) && len(buffer) < maxReadSize:
			buffer = make([]byte, min(len(buffer)*4, maxReadSize))
		}
	}
}

func (g *generator) runUDP(d *device) {
	o := g.startOpening(g.ctx)
	defer o.done()
	pc, err := d.out.ListenPacket(o.ctx, g.cfg.udpTarget)
	if err != nil {
		g.openFailed(err)
		return
	}
	_ = pc.SetWriteDeadline(o.deadline)
	release := o.interruptOnEnd(pc)
	n, err := pc.WriteTo(payload[:datagramSize], g.udpAddr)
	g.bytesUp.Add(int64(n))
	f := &flow{list: &d.udp, closer: pc, pc: pc}
	if !g.finishOpening(o, f, release, err) {
		return
	}
	buffer := make([]byte, 2<<10)
	for {
		n, _, err := pc.ReadFrom(buffer)
		g.bytesDown.Add(int64(n))
		if n > 0 && !f.received.Load() {
			f.received.Store(true)
		}
		if err != nil {
			g.end(f, err)
			return
		}
	}
}

// firstError keeps the first error noted.
type firstError struct {
	once sync.Once
	text atomic.Pointer[string]
}

func (e *firstError) note(err error) {
	e.once.Do(func() {
		text := err.Error()
		e.text.Store(&text)
	})
}

func (g *generator) openFailed(err error) {
	if g.closing.Load() {
		return
	}
	g.failed.Add(1)
	g.openError.note(err)
	g.noteFailure()
}

func (g *generator) noteFailure() {
	g.firstFailure.CompareAndSwap(0, max(int64(time.Since(g.start)), 1))
}

// register publishes f: it lists f for its pacer and counts it as open in
// one step, so that whoever finds f in its list finds it counted. If the
// generator is closing it closes f instead and reports false.
func (g *generator) register(f *flow) bool {
	l := f.list
	l.mu.Lock()
	if g.closing.Load() {
		l.mu.Unlock()
		f.closer.Close()
		return false
	}
	f.openedAt = time.Now()
	f.index = len(l.items)
	l.items = append(l.items, f)
	g.opened.Add(1)
	if f.pc != nil {
		g.openUDP.Add(1)
	}
	open := g.open.Add(1)
	g.peakMu.Lock()
	if open > g.peak {
		g.peak = open
		g.peakAt = time.Since(g.start)
	}
	g.peakMu.Unlock()
	l.mu.Unlock()
	return true
}

// unpublish takes f out of its list and the open counts. It reports false
// if f was out already. The caller holds f.list.mu.
func (g *generator) unpublish(f *flow) bool {
	if f.ended.Swap(true) {
		return false
	}
	l := f.list
	last := len(l.items) - 1
	moved := l.items[last]
	l.items[f.index] = moved
	moved.index = f.index
	l.items[last] = nil
	l.items = l.items[:last]
	g.open.Add(-1)
	if f.pc != nil {
		g.openUDP.Add(-1)
	}
	return true
}

// end unpublishes f, whose read or write failed with err, counts it as
// closed by the peer unless the generator is closing its flows itself, and
// has its connection closed without waiting for the Close. Only the first
// call for a flow has an effect, and none has after closeLoad.
func (g *generator) end(f *flow, err error) {
	f.list.mu.Lock()
	ended := g.unpublish(f)
	// Classified by the flow's age and the generator's state now, not when
	// its Close returns.
	if ended && !g.closing.Load() {
		g.peerClosed.Add(1)
		age := time.Since(f.openedAt)
		if age < earlyClose {
			g.earlyClosed.Add(1)
		}
		if age < g.cfg.refusedWithin && !f.received.Load() {
			g.refused.Add(1)
		}
		g.closeError.note(err)
		g.noteFailure()
	}
	f.list.mu.Unlock()
	if ended {
		g.closes.Go(func() { f.closer.Close() })
	}
}
