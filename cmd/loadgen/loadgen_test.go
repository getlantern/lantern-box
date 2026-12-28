package main

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

const (
	testMethod   = "2022-blake3-aes-128-gcm"
	testPassword = "MDEyMzQ1Njc4OWFiY2RlZg=="
)

// flowRecorder records, per device ID, the flows a server routed. Flows that
// carried no client info are recorded under the empty ID.
type flowRecorder struct {
	mu               sync.Mutex
	streams, packets map[string]int
	// streamOrder is the device ID of every stream in the order routed.
	streamOrder []string
}

func (r *flowRecorder) RoutedConnection(_ context.Context, conn net.Conn, _ adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) net.Conn {
	info, _ := clientcontext.InfoFromConn(conn)
	r.mu.Lock()
	r.streams[info.DeviceID]++
	r.streamOrder = append(r.streamOrder, info.DeviceID)
	r.mu.Unlock()
	return conn
}

func (r *flowRecorder) RoutedPacketConnection(_ context.Context, conn N.PacketConn, _ adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) N.PacketConn {
	info, _ := clientcontext.InfoFromConn(conn)
	r.mu.Lock()
	r.packets[info.DeviceID]++
	r.mu.Unlock()
	return conn
}

func (r *flowRecorder) RoutedFlow(context.Context, adapter.InboundContext, adapter.Rule, adapter.Outbound) tun.FlowTracker {
	return nil
}

func (r *flowRecorder) snapshot() (streams, packets map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	streams, packets = map[string]int{}, map[string]int{}
	for id, n := range r.streams {
		streams[id] = n
	}
	for id, n := range r.packets {
		packets[id] = n
	}
	return streams, packets
}

func (r *flowRecorder) order() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.streamOrder)
}

func total(counts map[string]int) int {
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

// startProxy starts a lantern-box shadowsocks server with production's
// client-info Manager and, after it, a flowRecorder. It returns the outbound
// that reaches it.
func startProxy(t *testing.T) (outbound []byte, recorder *flowRecorder) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	ctx := box.BaseContext()
	opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(fmt.Sprintf(`{
	  "log": {"disabled": true},
	  "inbounds": [{"type": "shadowsocks", "tag": "ss", "listen": "127.0.0.1", "listen_port": %d, "method": %q, "password": %q}],
	  "outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port, testMethod, testPassword)))
	require.NoError(t, err)
	server, err := sbox.New(sbox.Options{Context: ctx, Options: opts})
	require.NoError(t, err)
	recorder = &flowRecorder{streams: map[string]int{}, packets: map[string]int{}}
	server.Router().AppendTracker(clientcontext.NewManager(
		clientcontext.MatchBounds{Inbound: []string{""}, Outbound: []string{""}}, log.NewNOPFactory().NewLogger("")))
	server.Router().AppendTracker(recorder)
	require.NoError(t, server.Start())
	t.Cleanup(func() { server.Close() })

	outbound = []byte(fmt.Sprintf(`{"type": "shadowsocks", "server": "127.0.0.1", "server_port": %d, "method": %q, "password": %q}`,
		port, testMethod, testPassword))
	return outbound, recorder
}

// startTestSink starts a sink with one TCP listener per mode, and one UDP
// listener in the first mode.
func startTestSink(t *testing.T, cfg sinkConfig, modes ...sinkMode) (s *sink, tcp []M.Socksaddr, udp M.Socksaddr) {
	t.Helper()
	for _, mode := range modes {
		cfg.tcp = append(cfg.tcp, listenSpec{addr: "127.0.0.1:0", mode: mode})
	}
	cfg.udp = cfg.tcp[:1]
	s, err := startSink(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	for _, listener := range s.tcp {
		tcp = append(tcp, M.SocksaddrFromNet(listener.listener.Addr()))
	}
	return s, tcp, M.SocksaddrFromNet(s.udp[0].conn.LocalAddr())
}

// testConfig returns a run of devices x flows that holds until stopped.
func testConfig(outbound []byte, devices, flows int) runConfig {
	return runConfig{
		outbound:         outbound,
		devices:          devices,
		flowsPerDevice:   flows,
		rampOrder:        rampByFlows,
		hold:             time.Hour,
		interval:         100 * time.Millisecond,
		dialTimeout:      10 * time.Second,
		refusedWithin:    200 * time.Millisecond,
		identified:       true,
		canaryIdentified: true,
		platform:         "android",
		version:          "11.0.1",
		country:          "AE",
		devicePrefix:     "lg",
		logLevel:         "off",
	}
}

// intervals collects the interval lines written to it as a report.
type intervals chan intervalReport

func (c intervals) Write(line []byte) (int, error) {
	var report intervalReport
	if err := stdjson.Unmarshal(line, &report); err == nil && report.Type == "interval" {
		c <- report
	}
	return len(line), nil
}

// await returns the first interval for which match reports true.
func (c intervals) await(t *testing.T, what string, match func(intervalReport) bool) intervalReport {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		select {
		case report := <-c:
			if match(report) {
				return report
			}
		case <-deadline:
			require.FailNow(t, "no interval with "+what)
		}
	}
}

// drain returns the intervals not yet taken.
func (c intervals) drain() []intervalReport {
	var reports []intervalReport
	for {
		select {
		case report := <-c:
			reports = append(reports, report)
		default:
			return reports
		}
	}
}

type loadResult struct {
	summary summary
	err     error
}

type load struct {
	t         *testing.T
	intervals intervals
	cancel    context.CancelFunc
	done      chan loadResult
	once      sync.Once
	result    loadResult
}

// startLoad runs cfg in the background, collecting its interval lines.
func startLoad(t *testing.T, cfg runConfig) *load {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l := &load{t: t, intervals: make(intervals, 8192), cancel: cancel, done: make(chan loadResult, 1)}
	go func() {
		s, err := runLoad(ctx, cfg, l.intervals)
		l.done <- loadResult{s, err}
	}()
	t.Cleanup(func() {
		cancel()
		l.once.Do(func() { l.result = <-l.done })
	})
	return l
}

// stop interrupts the run and returns its summary.
func (l *load) stop() summary {
	l.cancel()
	return l.wait()
}

// wait returns the run's summary once it has ended.
func (l *load) wait() summary {
	l.t.Helper()
	l.once.Do(func() {
		select {
		case l.result = <-l.done:
		case <-time.After(time.Minute):
			l.result.err = errors.New("the run did not end")
		}
	})
	require.NoError(l.t, l.result.err)
	return l.result.summary
}

func TestRunSendsEachDevicesIdentity(t *testing.T) {
	const devices, flows, udpFlows = 3, 20, 2
	for _, identified := range []bool{true, false} {
		t.Run(fmt.Sprintf("identified=%t", identified), func(t *testing.T) {
			outbound, recorder := startProxy(t)
			_, targets, udpTarget := startTestSink(t, sinkConfig{}, modeHold)
			cfg := testConfig(outbound, devices, flows)
			cfg.targets = targets
			cfg.udpTarget = udpTarget
			cfg.udpFlowsPerDevice = udpFlows
			cfg.ramp = 200 * time.Millisecond
			cfg.identified = identified
			run := startLoad(t, cfg)
			require.Eventually(t, func() bool {
				streams, packets := recorder.snapshot()
				return total(streams) == devices*flows && total(packets) == devices*udpFlows
			}, 30*time.Second, 20*time.Millisecond)
			streams, packets := recorder.snapshot()
			if identified {
				assert.Equal(t, map[string]int{"lg-1": flows, "lg-2": flows, "lg-3": flows}, streams)
				assert.Equal(t, map[string]int{"lg-1": udpFlows, "lg-2": udpFlows, "lg-3": udpFlows}, packets)
			} else {
				assert.Equal(t, map[string]int{"": devices * flows}, streams)
				assert.Equal(t, map[string]int{"": devices * udpFlows}, packets)
			}

			sum := run.stop()
			assert.EqualValues(t, devices*(flows+udpFlows), sum.OpenedTotal)
			assert.EqualValues(t, devices*(flows+udpFlows), sum.PeakOpen)
			assert.EqualValues(t, devices*(flows+udpFlows), sum.OpenAtEnd)
			assert.Zero(t, sum.FailedTotal)
			assert.Zero(t, sum.ClosedByPeerTotal)
			assert.Nil(t, sum.FirstFailureS)
		})
	}
}

func TestCanaryReportsFailuresWhenSinkGoesAway(t *testing.T) {
	outbound, _ := startProxy(t)
	echo, targets, _ := startTestSink(t, sinkConfig{}, modeEcho)
	cfg := testConfig(outbound, 0, 0)
	cfg.canary = true
	cfg.canaryTarget = targets[0]
	cfg.interval = 300 * time.Millisecond
	run := startLoad(t, cfg)
	healthy := run.intervals.await(t, "every canary message echoed", func(r intervalReport) bool {
		return r.CanaryOK >= probeFlows && r.CanaryFail == 0
	})
	require.NotNil(t, healthy.CanaryRTTP50)
	require.NotNil(t, healthy.CanaryRTTMax)
	assert.GreaterOrEqual(t, *healthy.CanaryRTTMax, *healthy.CanaryRTTP50)

	require.NoError(t, echo.Close())
	down := run.intervals.await(t, "only canary failures", func(r intervalReport) bool {
		return r.CanaryFail >= probeFlows && r.CanaryOK == 0
	})
	assert.Nil(t, down.CanaryRTTP50)
	run.intervals.await(t, "a canary reconnect", func(r intervalReport) bool { return r.CanaryReconnects > 0 })

	sum := run.stop()
	assert.Positive(t, sum.CanaryOKTotal)
	assert.Positive(t, sum.CanaryFailTotal)
	assert.Positive(t, sum.CanaryReconnectsTotal)
	require.NotNil(t, sum.CanaryFirstFailS)
	assert.Zero(t, sum.OpenedTotal)
}

// A sink that sends data of its own must not pass for an echo.
func TestCanaryCountsOnlyItsOwnEchoes(t *testing.T) {
	outbound, _ := startProxy(t)
	_, targets, _ := startTestSink(t, sinkConfig{rateBytesPerSec: 64 << 10}, modeSource)
	cfg := testConfig(outbound, 0, 0)
	cfg.canary = true
	cfg.canaryTarget = targets[0]
	run := startLoad(t, cfg)
	var failed int64
	run.intervals.await(t, "failures on every canary flow and a reconnect", func(r intervalReport) bool {
		failed += r.CanaryFail
		return failed >= probeFlows && r.CanaryReconnects > 0
	})
	sum := run.stop()
	assert.Zero(t, sum.CanaryOKTotal)
	assert.Positive(t, sum.CanaryFailTotal)
	assert.Nil(t, sum.CanaryRTTP50)
}

func TestSinkRejectsRatesThatAreNotWholeBytes(t *testing.T) {
	for _, args := range [][]string{
		{"--listen", "127.0.0.1:0=source", "--rate-bps", "7"},
		{"--listen", "127.0.0.1:0=source", "--rate-bps", "15"},
		{"--listen", "127.0.0.1:0=slow", "--read-bps", "7"},
		{"--listen", "127.0.0.1:0=slow", "--read-bps", "15"},
	} {
		cmd := newSinkCmd()
		cmd.SetArgs(args)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		assert.ErrorContains(t, cmd.Execute(), "multiple of 8", "%v", args)
	}
}

func TestRunRejectsUploadBelowOneBytePerFlow(t *testing.T) {
	_, targets, _ := startTestSink(t, sinkConfig{}, modeHold)
	cfg := testConfig([]byte(`{"type": "direct"}`), 1, 6)
	cfg.targets = targets
	cfg.uploadBytesPerSec = 5
	// A run that was not rejected ends at the deadline, without an error.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := runLoad(ctx, cfg, nil)
	require.ErrorContains(t, err, "--upload-bytes-per-sec")
}

// Whatever the mix of TCP and UDP flows and the ramp order, each device's
// TCP flows are spread evenly over the targets and together send all of the
// device's upload.
func TestRampSpreadsEachDevicesTCPFlows(t *testing.T) {
	for _, order := range []string{rampByFlows, rampByDevices} {
		for _, mix := range []struct{ devices, tcp, udp, targets, upload int }{
			{devices: 1, tcp: 2, udp: 2, targets: 2, upload: 10},
			{devices: 3, tcp: 5, udp: 3, targets: 2, upload: 13},
			{devices: 2, tcp: 6, udp: 0, targets: 4, upload: 10},
			{devices: 2, tcp: 3, udp: 7, targets: 3, upload: 3},
		} {
			t.Run(fmt.Sprintf("%s/%+v", order, mix), func(t *testing.T) {
				cfg := runConfig{
					devices:           mix.devices,
					flowsPerDevice:    mix.tcp,
					udpFlowsPerDevice: mix.udp,
					targets:           make([]M.Socksaddr, mix.targets),
					uploadBytesPerSec: int64(mix.upload),
					rampOrder:         order,
				}
				type tally struct {
					udp, rate int
					perTarget []int
				}
				devices := make([]tally, mix.devices)
				for n := range mix.devices * (mix.tcp + mix.udp) {
					f := cfg.rampFlow(n)
					d := &devices[f.device]
					if d.perTarget == nil {
						d.perTarget = make([]int, mix.targets)
					}
					if f.udp {
						d.udp++
						continue
					}
					require.Positive(t, f.rate, "a flow with no rate would send without limit")
					d.rate += int(f.rate)
					d.perTarget[f.target]++
				}
				for i, d := range devices {
					assert.Equal(t, mix.udp, d.udp, "device %d UDP flows", i)
					assert.Equal(t, mix.upload, d.rate, "device %d upload", i)
					assert.LessOrEqual(t, slices.Max(d.perTarget)-slices.Min(d.perTarget), 1,
						"device %d TCP flows per target: %v", i, d.perTarget)
					sum := 0
					for _, n := range d.perTarget {
						sum += n
					}
					assert.Equal(t, mix.tcp, sum, "device %d TCP flows", i)
				}
			})
		}
	}
}

// dialer is an outbound whose dial is dial.
type dialer struct {
	adapter.Outbound
	dial   func(ctx context.Context) (net.Conn, error)
	listen func(ctx context.Context) (net.PacketConn, error)
}

func (d dialer) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	return d.dial(ctx)
}

func (d dialer) ListenPacket(ctx context.Context, _ M.Socksaddr) (net.PacketConn, error) {
	return d.listen(ctx)
}

// writeSignal reports each Write on its connection before making it.
type writeSignal struct {
	net.Conn
	writing chan struct{}
}

func (c writeSignal) Write(b []byte) (int, error) {
	c.writing <- struct{}{}
	return c.Conn.Write(b)
}

// newTestGenerator returns a generator with no outbounds, for driving
// single flows.
func newTestGenerator(t *testing.T, cfg runConfig) *generator {
	g := &generator{cfg: cfg, start: time.Now(), shutdownWait: shutdownWait}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	t.Cleanup(g.cancel)
	g.probeCtx, g.probeCancel = context.WithCancel(context.Background())
	t.Cleanup(g.probeCancel)
	g.reporter = newReporter(g, nil)
	return g
}

// unread returns a connection whose writes block, because nothing reads its
// other end.
func unread(t *testing.T) net.Conn {
	conn, peer := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		peer.Close()
	})
	return conn
}

func TestDialTimeoutCoversTheFirstWrite(t *testing.T) {
	const dialTime, dialTimeout = 400 * time.Millisecond, 500 * time.Millisecond
	g := newTestGenerator(t, runConfig{dialTimeout: dialTimeout})
	conn := unread(t)
	d := &device{out: dialer{dial: func(ctx context.Context) (net.Conn, error) {
		select {
		case <-time.After(dialTime):
			return conn, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}}
	start := time.Now()
	g.runTCP(d, M.Socksaddr{}, 0)
	// A write with a timeout of its own would run until dialTime+dialTimeout.
	assert.Less(t, time.Since(start), dialTime+dialTimeout-100*time.Millisecond)
	assert.EqualValues(t, 1, g.failed.Load())
	assert.Zero(t, g.opened.Load())
}

func TestClosingReleasesAFlowBlockedInItsFirstWrite(t *testing.T) {
	g := newTestGenerator(t, runConfig{dialTimeout: time.Hour})
	conn := writeSignal{Conn: unread(t), writing: make(chan struct{}, 1)}
	d := &device{out: dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}}
	returned := make(chan struct{})
	go func() {
		g.runTCP(d, M.Socksaddr{}, 0)
		close(returned)
	}()
	<-conn.writing
	g.closing.Store(true)
	g.cancel()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the flow stayed blocked in its first write")
	}
	assert.Zero(t, g.failed.Load(), "a flow the generator closed is not a failure")
	assert.Zero(t, g.opened.Load())
}

// stuckCloser's Close blocks until release is closed, as a transport that
// flushes or waits for its peer can. It closes closing when Close begins.
type stuckCloser struct {
	closing, release chan struct{}
}

// newStuckCloser returns a stuckCloser that is released when the test ends.
func newStuckCloser(t *testing.T) stuckCloser {
	c := stuckCloser{closing: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(c.release) })
	return c
}

func (c stuckCloser) Close() error {
	close(c.closing)
	<-c.release
	return nil
}

// closed is a closer that records that it was closed.
type closed chan struct{}

func (c closed) Close() error {
	close(c)
	return nil
}

func closedChannel() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// A flow the peer closed is out of the list and the open count, and
// classified by its age, as soon as it ends: none of it waits for its Close.
func TestEndUnpublishesAndClassifiesAFlowBeforeItsCloseReturns(t *testing.T) {
	const refusedWithin = time.Second
	for _, tt := range []struct {
		name           string
		age            time.Duration
		received       bool
		refused, early int64
	}{
		{name: "inside the refusal window", age: 500 * time.Millisecond, refused: 1, early: 1},
		{name: "inside it, after a byte came back", age: 500 * time.Millisecond, received: true, early: 1},
		{name: "past the refusal window", age: 1400 * time.Millisecond, early: 1},
		{name: "past the early window", age: earlyClose + 500*time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGenerator(t, runConfig{refusedWithin: refusedWithin})
			closer := newStuckCloser(t)
			list := new(flowList)
			f := &flow{list: list, closer: closer}
			require.True(t, g.register(f))
			f.openedAt = time.Now().Add(-tt.age)
			f.received.Store(tt.received)
			g.end(f, errors.New("closed by the peer"))
			awaitClosed(t, closer.closing, "the flow")
			// Close has begun and cannot return before the test ends.
			assert.Zero(t, g.open.Load(), "open while its Close blocks")
			assert.Empty(t, list.due(paceTick, nil), "listed for the pacer while its Close blocks")
			assert.EqualValues(t, 1, g.peerClosed.Load())
			assert.Equal(t, tt.refused, g.refused.Load(), "refused")
			assert.Equal(t, tt.early, g.earlyClosed.Load(), "closed early")
			assert.Positive(t, g.firstFailure.Load())
		})
	}
}

// Under the list's lock a flow is listed exactly while it is counted open,
// whatever registers and ends flows meanwhile.
func TestAFlowIsListedExactlyWhileItIsCounted(t *testing.T) {
	g := newTestGenerator(t, runConfig{})
	list := new(flowList)
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for range 5000 {
				f := &flow{list: list, closer: make(closed)}
				g.register(f)
				g.end(f, errors.New("closed by the peer"))
			}
		})
	}
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		list.mu.Lock()
		listed, open := len(list.items), g.open.Load()
		list.mu.Unlock()
		require.EqualValues(t, listed, open)
	}
	assert.EqualValues(t, 20000, g.peerClosed.Load())
	assert.LessOrEqual(t, g.peak, int64(4))
}

// fakeConn is a TCP or UDP flow's connection that leads nowhere and records
// what is done to it.
type fakeConn struct {
	// Only for the methods of net.Conn and net.PacketConn nothing calls.
	net.Conn
	g *generator

	// writing, if set, is closed by the first write, which then blocks
	// until release is closed.
	writing, release chan struct{}
	writeOnce        sync.Once
	writes           atomic.Int64

	// closing is closed when the first Close begins, which fails the reads.
	// That Close then blocks until closeRelease is closed, if it is set;
	// later ones return at once.
	closing, closeRelease chan struct{}

	mu        sync.Mutex
	closed    bool
	deadlines []writeDeadline
}

// writeDeadline is a write deadline set on a fakeConn, and whether the
// generator had a flow published then.
type writeDeadline struct {
	deadline  time.Time
	published bool
}

func newFakeConn(g *generator) *fakeConn {
	return &fakeConn{g: g, closing: make(chan struct{})}
}

func (c *fakeConn) write(n int) (int, error) {
	c.writes.Add(1)
	if c.writing != nil {
		c.writeOnce.Do(func() {
			close(c.writing)
			<-c.release
		})
	}
	return n, nil
}

func (c *fakeConn) Write(b []byte) (int, error)               { return c.write(len(b)) }
func (c *fakeConn) WriteTo(b []byte, _ net.Addr) (int, error) { return c.write(len(b)) }

func (c *fakeConn) Read([]byte) (int, error) {
	<-c.closing
	return 0, net.ErrClosed
}

func (c *fakeConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closing
	return 0, nil, net.ErrClosed
}

func (c *fakeConn) SetWriteDeadline(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadlines = append(c.deadlines, writeDeadline{deadline, c.g != nil && c.g.open.Load() > 0})
	return nil
}

func (c *fakeConn) Close() error {
	c.mu.Lock()
	first := !c.closed
	c.closed = true
	c.mu.Unlock()
	if first {
		close(c.closing)
		if c.closeRelease != nil {
			<-c.closeRelease
		}
	}
	return nil
}

// fakeFlow returns an unregistered flow of g over conn.
func fakeFlow(list *flowList, conn *fakeConn, udp bool) *flow {
	if udp {
		return &flow{list: list, closer: conn, pc: conn}
	}
	return &flow{list: list, closer: conn, conn: conn}
}

// awaitClosed fails the test if c is not closed soon.
func awaitClosed(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		require.FailNow(t, what+" did not happen")
	}
}

// Once a flow is published its write deadline is its pacer's: the flow's
// own goroutine sets the opening deadline, clears it, and only then
// publishes the flow.
func TestOpeningDeadlineIsClearedBeforeTheFlowIsPublished(t *testing.T) {
	for _, udp := range []bool{false, true} {
		t.Run(fmt.Sprintf("udp=%t", udp), func(t *testing.T) {
			g := newTestGenerator(t, runConfig{dialTimeout: 10 * time.Second})
			conn := newFakeConn(g)
			d := &device{out: dialer{
				dial:   func(context.Context) (net.Conn, error) { return conn, nil },
				listen: func(context.Context) (net.PacketConn, error) { return conn, nil },
			}}
			g.devices = append(g.devices, d)
			if udp {
				g.wg.Go(func() { g.runUDP(d) })
			} else {
				g.wg.Go(func() { g.runTCP(d, M.Socksaddr{}, 0) })
			}
			require.Eventually(t, func() bool { return g.open.Load() == 1 }, 10*time.Second, time.Millisecond)
			require.True(t, g.closeLoad(closedChannel()))

			require.Len(t, conn.deadlines, 2, "the opening deadline and its clearing")
			assert.False(t, conn.deadlines[0].deadline.IsZero(), "the first write had no deadline")
			assert.True(t, conn.deadlines[1].deadline.IsZero(), "the opening deadline was left in place")
			assert.False(t, conn.deadlines[1].published, "the deadline was cleared after the flow was published")
		})
	}
}

// A write of a pacing batch can block for as long as its deadline. A flow
// that was unpublished meanwhile must get no write when its turn comes.
func TestPacerSkipsAFlowUnpublishedSinceItsBatchWasDrawnUp(t *testing.T) {
	for _, udp := range []bool{false, true} {
		t.Run(fmt.Sprintf("udp=%t", udp), func(t *testing.T) {
			g := newTestGenerator(t, runConfig{})
			list := new(flowList)
			blocked, later := newFakeConn(g), newFakeConn(g)
			blocked.writing, blocked.release = make(chan struct{}), make(chan struct{})
			batch := []*flow{fakeFlow(list, blocked, udp), fakeFlow(list, later, udp)}
			for _, f := range batch {
				require.True(t, g.register(f))
			}
			written := make(chan struct{})
			go func() {
				g.writeBatch(batch)
				close(written)
			}()
			awaitClosed(t, blocked.writing, "the batch's first write")
			g.end(batch[1], errors.New("closed by the peer"))
			close(blocked.release)
			awaitClosed(t, written, "the end of the batch")
			assert.EqualValues(t, 1, blocked.writes.Load())
			assert.Zero(t, later.writes.Load(), "an unpublished flow was written to")
		})
	}
}

// Closing the load takes its flows out of the counts, closes them side by
// side, and returns only when every Close has.
func TestClosingTheLoadWaitsForItsCloses(t *testing.T) {
	g := newTestGenerator(t, runConfig{})
	stuck := newStuckCloser(t)
	first, last := make(closed), make(closed)
	d := &device{}
	g.devices = []*device{d}
	flows := []*flow{{list: &d.tcp, closer: first}, {list: &d.tcp, closer: stuck}, {list: &d.udp, closer: last}}
	for _, f := range flows {
		require.True(t, g.register(f))
	}
	result := make(chan bool, 1)
	go func() { result <- g.closeLoad(closedChannel()) }()
	awaitClosed(t, stuck.closing, "the Close that blocks")
	awaitClosed(t, first, "the Close before it")
	awaitClosed(t, last, "the Close after it")
	assert.Zero(t, g.open.Load())
	select {
	case <-result:
		require.FailNow(t, "the load was reported closed while a Close was blocked")
	case <-time.After(100 * time.Millisecond):
	}
	stuck.release <- struct{}{}
	assert.True(t, <-result)

	for _, f := range flows {
		g.end(f, errors.New("read after close"))
	}
	assert.Zero(t, g.peerClosed.Load(), "a flow the generator closed is not closed by the peer")
	assert.Zero(t, g.open.Load())
}

// Whether the load closed in time is settled when its deadline passes and
// stays so: a Close that returns later does not make the shutdown clean, and
// time passing after a clean one does not make it late.
func TestShutdownOutcomeIsSettledAtItsDeadline(t *testing.T) {
	const budget = 100 * time.Millisecond
	t.Run("late", func(t *testing.T) {
		g := newTestGenerator(t, runConfig{})
		g.shutdownWait = budget
		stuck := newStuckCloser(t)
		d := &device{}
		g.devices = []*device{d}
		require.True(t, g.register(&flow{list: &d.tcp, closer: stuck}))
		closedInTime := g.closeLoad(closedChannel())
		require.False(t, closedInTime)
		stuck.release <- struct{}{}
		g.closes.Wait()
		sum, err := g.conclude(0, false, closedInTime)
		require.ErrorContains(t, err, "shutdown timed out")
		assert.True(t, sum.ShutdownTimedOut)
	})
	t.Run("in time", func(t *testing.T) {
		g := newTestGenerator(t, runConfig{})
		g.shutdownWait = budget
		d := &device{}
		g.devices = []*device{d}
		require.True(t, g.register(&flow{list: &d.tcp, closer: make(closed)}))
		closedInTime := g.closeLoad(closedChannel())
		require.True(t, closedInTime)
		time.Sleep(2 * budget)
		sum, err := g.conclude(0, false, closedInTime)
		require.NoError(t, err)
		assert.False(t, sum.ShutdownTimedOut)
	})
}

// The budget for closing the load runs from the cancelling of the load, not
// from when closeLoad begins to wait.
func TestCloseBudgetOfTheLoadCountsFromItsCancelling(t *testing.T) {
	const budget = 400 * time.Millisecond
	g := newTestGenerator(t, runConfig{})
	g.shutdownWait = budget
	stuck := newStuckCloser(t)
	d := &device{}
	g.devices = []*device{d}
	require.True(t, g.register(&flow{list: &d.tcp, closer: stuck}))

	g.cancelLoad()
	time.Sleep(budget * 3 / 4)
	// The Close returns after the budget, and well before the end of a
	// budget that began here.
	time.AfterFunc(budget*5/8, func() { stuck.release <- struct{}{} })
	assert.False(t, g.closeLoad(closedChannel()))
	g.closes.Wait()
}

// readings returns a clock that reads each of readings in turn.
func readings(readings ...time.Duration) func() time.Duration {
	var read atomic.Int64
	return func() time.Duration { return readings[read.Add(1)-1] }
}

// endWithin reads its clock when it starts waiting and when the wait ends,
// and goes by the second reading, whatever its timer has done by the time
// it looks.
func TestEndWithinGoesByWhenTheWaitEnded(t *testing.T) {
	const budget = time.Hour
	var ended sync.WaitGroup
	assert.False(t, endWithin(budget, readings(0, budget+1), &ended), "ended late, before the timer fired")
	assert.False(t, endWithin(budget, readings(budget, budget+1), &ended), "ended late, the timer fired too")
	assert.True(t, endWithin(budget, readings(0, budget), &ended), "ended in time")

	var pending sync.WaitGroup
	pending.Add(1)
	defer pending.Done()
	assert.False(t, endWithin(50*time.Millisecond, since(time.Now()), &pending), "not ended")
}

// fakeLoad returns a load of cfg that is ready to run through outbounds,
// which stand for cfg's devices and then its canary.
func fakeLoad(t *testing.T, cfg runConfig, outbounds ...adapter.Outbound) *preparedLoad {
	t.Helper()
	instance, err := sbox.New(sbox.Options{
		Context: box.BaseContext(),
		Options: option.Options{Log: &option.LogOptions{Disabled: true}},
	})
	require.NoError(t, err)
	require.NoError(t, instance.Start())
	return &preparedLoad{cfg: cfg, protocol: "fake", instance: instance, outbounds: outbounds, shutdownWait: shutdownWait}
}

// echoDialer is an outbound whose every connection echoes what is written
// to it. Each connection that is closed is reported on closed, if not nil.
func echoDialer(closed chan<- struct{}) dialer {
	return dialer{dial: func(context.Context) (net.Conn, error) {
		conn, peer := net.Pipe()
		go func() {
			_, _ = io.Copy(peer, peer)
			peer.Close()
			if closed != nil {
				closed <- struct{}{}
			}
		}()
		return conn, nil
	}}
}

// finish runs l to its end, which must come within 30 seconds, and returns
// what the run returns.
func finish(t *testing.T, l *preparedLoad, report io.Writer) (summary, error) {
	t.Helper()
	var sum summary
	var err error
	ended := make(chan struct{})
	go func() {
		sum, err = l.run(context.Background(), report)
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the run went on")
	}
	return sum, err
}

// With no interval due for an hour, a report that cannot be written fails
// at a change of phase, and the run must not go into the phase.
func TestRunStopsWhenTheReportFailsAtAChangeOfPhase(t *testing.T) {
	t.Run("before the load", func(t *testing.T) {
		cfg := testConfig(nil, 1, 1)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.canary = true
		cfg.canaryBefore = 50 * time.Millisecond
		cfg.hold = time.Hour
		cfg.interval = time.Hour
		var dials atomic.Int64
		load := dialer{dial: func(context.Context) (net.Conn, error) {
			dials.Add(1)
			return newFakeConn(nil), nil
		}}
		sum, err := finish(t, fakeLoad(t, cfg, load, echoDialer(nil)), new(failAfter))
		require.ErrorContains(t, err, "no space left on device")
		assert.True(t, sum.Interrupted)
		assert.Zero(t, dials.Load(), "the load must not start")
	})
	t.Run("at the end of the ramp", func(t *testing.T) {
		cfg := testConfig(nil, 1, 1)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.hold = time.Hour
		cfg.interval = time.Hour
		load := dialer{dial: func(context.Context) (net.Conn, error) { return newFakeConn(nil), nil }}
		// A run that holds its flows does so for an hour.
		sum, err := finish(t, fakeLoad(t, cfg, load), new(failAfter))
		require.ErrorContains(t, err, "no space left on device")
		assert.True(t, sum.Interrupted)
	})
}

// failOn fails the write of the first line of phase.
type failOn struct {
	phase  string
	failed chan struct{}
	once   sync.Once
}

func (w *failOn) Write(b []byte) (int, error) {
	var line intervalReport
	if stdjson.Unmarshal(b, &line) == nil && line.Phase == w.phase {
		w.once.Do(func() { close(w.failed) })
		return 0, errors.New("no space left on device")
	}
	return len(b), nil
}

// A report that fails while the load ends must keep the run from the after
// phase, which here lasts an hour, and mark it interrupted with or without
// one.
func TestRunSkipsTheAfterPhaseWhenTheReportFails(t *testing.T) {
	for name, c := range map[string]struct {
		phase     string
		interval  time.Duration
		heldClose bool
		after     time.Duration
	}{
		"on the last line of the hold":                      {"hold", time.Hour, false, time.Hour},
		"on the last line of the hold, with no after phase": {"hold", time.Hour, false, 0},
		"on an interval of the closing":                     {"closing", 20 * time.Millisecond, true, time.Hour},
		"on the last line of the closing":                   {"closing", time.Hour, false, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(nil, 1, 1)
			cfg.targets = make([]M.Socksaddr, 1)
			cfg.canary = true
			cfg.hold = 50 * time.Millisecond
			cfg.canaryAfter = c.after
			cfg.interval = c.interval
			report := &failOn{phase: c.phase, failed: make(chan struct{})}
			conn := newFakeConn(nil)
			if c.heldClose {
				// The load closes once a line written meanwhile has failed.
				conn.closeRelease = make(chan struct{})
				go func() {
					<-report.failed
					close(conn.closeRelease)
				}()
			}
			load := dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}
			sum, err := finish(t, fakeLoad(t, cfg, load, echoDialer(nil)), report)
			require.ErrorContains(t, err, "no space left on device")
			assert.True(t, sum.Interrupted)
			assert.False(t, sum.ShutdownTimedOut)
		})
	}
}

// A run whose context has ended starts nothing more, even if it could not
// see that sooner for a report that did not take a line, and no line is of a
// phase it did not begin.
func TestRunStartsNothingOnceItsContextHasEnded(t *testing.T) {
	cfg := testConfig(nil, 1, 1)
	cfg.targets = make([]M.Socksaddr, 1)
	cfg.canary = true
	cfg.interval = time.Hour
	// counted returns an outbound and the count of the connections it has
	// been asked for.
	counted := func(out dialer) (dialer, *atomic.Int64) {
		dials := new(atomic.Int64)
		return dialer{dial: func(ctx context.Context) (net.Conn, error) {
			dials.Add(1)
			return out.dial(ctx)
		}}, dials
	}
	newLoad := func(t *testing.T, cfg runConfig) (l *preparedLoad, loadDials, canaryDials *atomic.Int64) {
		load, loadDials := counted(dialer{dial: func(context.Context) (net.Conn, error) { return newFakeConn(nil), nil }})
		canary, canaryDials := counted(echoDialer(nil))
		return fakeLoad(t, cfg, load, canary), loadDials, canaryDials
	}

	t.Run("while the last line of the before phase is held", func(t *testing.T) {
		cfg := cfg
		cfg.canaryBefore = 50 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		l, loadDials, _ := newLoad(t, cfg)
		report := holdLineOf("before", 1)
		var sum summary
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			sum, _ = l.run(ctx, report)
		}()
		awaitClosed(t, report.held, "the write of the last line of the before phase")
		cancel()
		close(report.release)
		awaitClosed(t, ended, "the end of the run")
		assert.True(t, sum.Interrupted)
		assert.Nil(t, sum.LoadStartS, "the load must not start")
		assert.Zero(t, loadDials.Load())
		assert.Equal(t, []string{"before", "close"}, phasesOf(report.lines))
	})
	t.Run("while the load closes", func(t *testing.T) {
		cfg := cfg
		cfg.hold = 50 * time.Millisecond
		cfg.canaryAfter = time.Hour
		cfg.interval = 20 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		conn := newFakeConn(nil)
		conn.closeRelease = make(chan struct{})
		load := dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}
		lines, sum, err := runFakeUntil(ctx, fakeLoad(t, cfg, load, echoDialer(nil)))
		all := collect(t, lines, func(collected []intervalReport) bool {
			return len(collected) > 0 && collected[len(collected)-1].Phase == "closing"
		})
		cancel()
		close(conn.closeRelease)
		all = append(all, collect(t, lines, never)...)
		require.NoError(t, *err)
		assert.True(t, sum.Interrupted)
		assert.Equal(t, []string{"ramp", "hold", "closing", "close"}, phasesOf(all))
	})
	t.Run("before the run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		l, loadDials, canaryDials := newLoad(t, cfg)
		lines, sum, err := runFakeUntil(ctx, l)
		all := collect(t, lines, never)
		require.NoError(t, *err)
		assert.True(t, sum.Interrupted)
		assert.Nil(t, sum.LoadStartS, "the load must not start")
		assert.Zero(t, loadDials.Load())
		assert.Zero(t, canaryDials.Load(), "the canary must not start")
		assert.Nil(t, sum.CanaryPhases, "the canary must not start")
		assert.Equal(t, []string{"close"}, phasesOf(all))
	})
}

// endsAfter is a context that ends when it has been asked n times whether
// it has.
type endsAfter struct {
	context.Context
	end context.CancelFunc
	n   int
}

func (c *endsAfter) Err() error {
	if c.n == 0 {
		c.end()
	}
	c.n--
	return c.Context.Err()
}

// No late device starts once the run's context has ended: none if it has as
// they come due, and no more if it does while they start.
func TestLateDevicesDoNotStartOnceTheContextHasEnded(t *testing.T) {
	// lateDue returns a generator whose three late devices are due.
	lateDue := func() *generator {
		g := newTestGenerator(t, runConfig{})
		g.ticker = time.NewTicker(time.Hour)
		t.Cleanup(g.ticker.Stop)
		g.lateOuts = []adapter.Outbound{echoDialer(nil), echoDialer(nil), echoDialer(nil)}
		due := make(chan time.Time, 1)
		due <- time.Now()
		g.lateStart = due
		return g
	}
	t.Run("as they come due", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		for range 100 {
			g := lateDue()
			require.False(t, g.await(ctx, nil))
			require.Empty(t, g.late)
		}
	})
	t.Run("while they start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := lateDue()
		// An await that does not ask again goes on to wait for this.
		defer time.AfterFunc(5*time.Second, cancel).Stop()
		// Asked once before it waits, and once for each device before it
		// starts.
		require.False(t, g.await(&endsAfter{Context: ctx, end: cancel, n: 2}, nil))
		assert.Len(t, g.late, 1)
	})
}

// writeFunc is a report that calls the function for each line.
type writeFunc func(line []byte)

func (w writeFunc) Write(b []byte) (int, error) {
	w(b)
	return len(b), nil
}

// A change of phase captures the line of the phase that ends before it acts
// for the new one, and acts before it writes that line.
func TestTransitionCapturesThenActsThenWrites(t *testing.T) {
	g := newTestGenerator(t, runConfig{})
	var acted bool
	var lines []intervalReport
	g.reporter = newReporter(g, writeFunc(func(b []byte) {
		assert.True(t, acted, "the line was written before the action ran")
		var line intervalReport
		require.NoError(t, stdjson.Unmarshal(b, &line))
		lines = append(lines, line)
	}))
	g.phase.Store(phaseHold)
	g.open.Store(7)
	require.True(t, g.transition(phaseClosing, func() {
		acted = true
		g.open.Store(0)
	}))
	require.Len(t, lines, 1)
	assert.Equal(t, "hold", lines[0].Phase)
	assert.EqualValues(t, 7, lines[0].Open, "the line has the count the action found")
	assert.EqualValues(t, phaseClosing, g.phase.Load())
}

// The probes are shut down once, and their budget runs from then: a run
// that comes to its end later finds how that went, and does not give them
// the budget again.
func TestProbesHaveOneShutdownBudget(t *testing.T) {
	const budget = 50 * time.Millisecond
	g := newTestGenerator(t, runConfig{})
	g.shutdownWait = budget
	g.probeWG.Add(1)
	g.shutProbes()
	time.Sleep(2 * budget)
	g.probeWG.Done()
	sum, err := g.conclude(0, false, true)
	require.ErrorContains(t, err, "shutdown timed out")
	assert.True(t, sum.ShutdownTimedOut)
}

// The budget for closing the probes runs from before they are cancelled: a
// cancelling that takes longer than the budget is a shutdown that timed
// out, with nothing left to wait for.
func TestCloseBudgetOfTheProbesCountsFromItsCancelling(t *testing.T) {
	const budget = 50 * time.Millisecond
	g := newTestGenerator(t, runConfig{})
	g.shutdownWait = budget
	cancel := g.probeCancel
	g.probeCancel = func() {
		time.Sleep(2 * budget)
		cancel()
	}
	sum, err := g.conclude(0, false, true)
	require.ErrorContains(t, err, "shutdown timed out")
	assert.True(t, sum.ShutdownTimedOut)
}

// sourceConn is a fakeConn that always has more to read, until it is closed.
type sourceConn struct{ *fakeConn }

func (c sourceConn) Read(b []byte) (int, error) {
	select {
	case <-c.closing:
		return 0, net.ErrClosed
	default:
		return len(b), nil
	}
}

// The flows of a load that is cancelled may end themselves at once, as slow
// readers do. The last line of the hold must have the load as it was held,
// not what the cancelling has left of it.
func TestLastLineOfTheHoldHasTheLoadAsItWasHeld(t *testing.T) {
	const flows = 512
	cfg := testConfig(nil, 1, flows)
	cfg.targets = make([]M.Socksaddr, 1)
	cfg.slowRead = true
	cfg.hold = 300 * time.Millisecond
	cfg.interval = time.Hour
	load := dialer{dial: func(context.Context) (net.Conn, error) { return sourceConn{newFakeConn(nil)}, nil }}

	lines, sum, err := runFake(t, fakeLoad(t, cfg, load))
	all := collect(t, lines, never)
	require.NoError(t, *err)
	assert.EqualValues(t, flows, sum.OpenAtEnd)
	require.Equal(t, []string{"ramp", "hold", "closing", "close"}, phasesOf(all))
	for _, line := range all {
		if line.Phase == "hold" {
			assert.EqualValues(t, flows, line.Open, "the line of the hold")
		}
	}
}

// heldWriter blocks in the write of the first line of phase until it is
// released.
type heldWriter struct {
	// match reports whether to hold the line.
	match         func(intervalReport) bool
	held, release chan struct{}
	once          sync.Once
	// lines are the interval lines written.
	lines []intervalReport
}

// holdLineOf returns a report that holds the n-th line of phase.
func holdLineOf(phase string, n int) *heldWriter {
	return holdLine(func(line intervalReport) bool {
		if line.Phase == phase {
			n--
		}
		return line.Phase == phase && n == 0
	})
}

func holdLine(match func(intervalReport) bool) *heldWriter {
	return &heldWriter{match: match, held: make(chan struct{}), release: make(chan struct{})}
}

func (w *heldWriter) Write(b []byte) (int, error) {
	var line intervalReport
	if stdjson.Unmarshal(b, &line) == nil && line.Type == "interval" {
		if w.match(line) {
			w.once.Do(func() {
				close(w.held)
				<-w.release
			})
		}
		w.lines = append(w.lines, line)
	}
	return len(b), nil
}

// The end of the run's context stops the load and the late devices at once,
// though the run itself is held in a write of its report.
func TestEndOfTheContextStopsTheRunWhileItsReportIsHeld(t *testing.T) {
	// start runs l until ctx ends and returns a function that releases
	// the report and returns the summary of the interrupted run.
	start := func(t *testing.T, ctx context.Context, l *preparedLoad, report *heldWriter) (wait func() summary) {
		var sum summary
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			sum, _ = l.run(ctx, report)
		}()
		return func() summary {
			close(report.release)
			awaitClosed(t, ended, "the end of the run")
			assert.True(t, sum.Interrupted)
			return sum
		}
	}

	t.Run("the open connections", func(t *testing.T) {
		cfg := testConfig(nil, 1, 1)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.udpFlowsPerDevice = 1
		cfg.interval = 20 * time.Millisecond
		tcp, udp := newFakeConn(nil), newFakeConn(nil)
		load := dialer{
			dial:   func(context.Context) (net.Conn, error) { return tcp, nil },
			listen: func(context.Context) (net.PacketConn, error) { return udp, nil },
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		report := holdLine(func(line intervalReport) bool { return line.Open == 2 })
		wait := start(t, ctx, fakeLoad(t, cfg, load), report)
		awaitClosed(t, report.held, "the write of a line with both flows open")
		cancel()
		awaitClosed(t, tcp.closing, "the close of the TCP connection")
		awaitClosed(t, udp.closing, "the close of the UDP association")
		wait()
	})
	// A slow reader ends its flow itself when the load is cancelled.
	t.Run("the slow readers", func(t *testing.T) {
		const flows = 8
		cfg := testConfig(nil, 1, flows)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.slowRead = true
		cfg.interval = 20 * time.Millisecond
		conns := make(chan *fakeConn, flows)
		load := dialer{dial: func(context.Context) (net.Conn, error) {
			conn := newFakeConn(nil)
			conns <- conn
			return sourceConn{conn}, nil
		}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		report := holdLine(func(line intervalReport) bool { return line.Open == flows })
		wait := start(t, ctx, fakeLoad(t, cfg, load), report)
		awaitClosed(t, report.held, "the write of a line with every flow open")
		cancel()
		for range flows {
			awaitClosed(t, (<-conns).closing, "the close of a connection")
		}
		sum := wait()
		assert.EqualValues(t, flows, sum.OpenAtEnd, "what was open when the run was interrupted")
		assert.Zero(t, sum.ClosedByPeerTotal)
		assert.Zero(t, sum.FailedTotal)
	})
	// The hold ends while the run, interrupted, is held in a write: it
	// then finds both the end of the hold and the interruption.
	t.Run("a phase that ends meanwhile", func(t *testing.T) {
		const hold = 100 * time.Millisecond
		cfg := testConfig(nil, 1, 1)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.hold = hold
		cfg.interval = 20 * time.Millisecond
		load := dialer{dial: func(context.Context) (net.Conn, error) { return newFakeConn(nil), nil }}
		for range 10 {
			ctx, cancel := context.WithCancel(context.Background())
			report := holdLineOf("hold", 2)
			wait := start(t, ctx, fakeLoad(t, cfg, load), report)
			awaitClosed(t, report.held, "the write of a line of the hold")
			cancel()
			time.Sleep(hold)
			wait()
		}
	})

	// The ramp starts before the second of the two lines that end the
	// before phase is written.
	t.Run("the ramp", func(t *testing.T) {
		const flows = 1000
		cfg := testConfig(nil, 1, flows)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.canary = true
		cfg.canaryBefore = 50 * time.Millisecond
		cfg.ramp = 10 * time.Second
		cfg.interval = time.Hour
		var dials atomic.Int64
		load := dialer{dial: func(context.Context) (net.Conn, error) {
			dials.Add(1)
			return newFakeConn(nil), nil
		}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		report := holdLineOf("before", 2)
		wait := start(t, ctx, fakeLoad(t, cfg, load, echoDialer(nil)), report)
		awaitClosed(t, report.held, "the write of the second line of the before phase")
		require.Eventually(t, func() bool { return dials.Load() > 0 }, 10*time.Second, time.Millisecond, "the ramp did not start")
		cancel()
		// A ramp that goes on starts a flow every 10ms.
		time.Sleep(100 * time.Millisecond)
		stopped := dials.Load()
		time.Sleep(300 * time.Millisecond)
		assert.Equal(t, stopped, dials.Load(), "the ramp went on")
		assert.Less(t, stopped, int64(flows))
		wait()
	})
	t.Run("the late devices", func(t *testing.T) {
		const late = 3
		cfg := testConfig(nil, 1, 1)
		cfg.targets = make([]M.Socksaddr, 1)
		cfg.lateDevices = late
		cfg.lateAt = 20 * time.Millisecond
		cfg.interval = 20 * time.Millisecond
		var dials atomic.Int64
		closed := make(chan struct{}, 64)
		echo := echoDialer(closed)
		outbounds := []adapter.Outbound{dialer{dial: func(context.Context) (net.Conn, error) { return newFakeConn(nil), nil }}}
		for range late {
			outbounds = append(outbounds, dialer{dial: func(ctx context.Context) (net.Conn, error) {
				dials.Add(1)
				return echo.dial(ctx)
			}})
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var connected atomic.Bool
		report := holdLine(func(intervalReport) bool { return connected.Load() })
		wait := start(t, ctx, fakeLoad(t, cfg, outbounds...), report)
		require.Eventually(t, func() bool { return dials.Load() == late*probeFlows }, 10*time.Second, time.Millisecond,
			"the late devices did not connect")
		connected.Store(true)
		awaitClosed(t, report.held, "the write of a line")
		cancel()
		for range late * probeFlows {
			select {
			case <-closed:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "the late devices' connections were not closed")
			}
		}
		wait()
	})
}

// A report whose destination does not take the last line of a phase must
// not keep the run from stopping what the next phase stops: the load at the
// end of the hold, and the probes at the end of the run.
func TestRunStopsWhatAPhaseEndsBeforeItWritesTheReport(t *testing.T) {
	cfg := testConfig(nil, 1, 1)
	cfg.targets = make([]M.Socksaddr, 1)
	cfg.canary = true
	cfg.hold = 50 * time.Millisecond
	cfg.interval = time.Hour
	newLoad := func() (*preparedLoad, *fakeConn, chan struct{}) {
		conn := newFakeConn(nil)
		probesClosed := make(chan struct{}, 64)
		load := dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}
		return fakeLoad(t, cfg, load, echoDialer(probesClosed)), conn, probesClosed
	}
	run := func(l *preparedLoad, report *heldWriter) <-chan struct{} {
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, err := l.run(context.Background(), report)
			assert.NoError(t, err)
		}()
		return ended
	}

	t.Run("the load", func(t *testing.T) {
		l, conn, _ := newLoad()
		report := holdLineOf("hold", 1)
		ended := run(l, report)
		awaitClosed(t, report.held, "the write of the last line of the hold")
		awaitClosed(t, conn.closing, "the close of the load's connection")
		close(report.release)
		awaitClosed(t, ended, "the end of the run")
	})
	t.Run("the probes", func(t *testing.T) {
		l, _, probesClosed := newLoad()
		report := holdLineOf("closing", 1)
		ended := run(l, report)
		awaitClosed(t, report.held, "the write of the last line of the closing")
		for range probeFlows {
			select {
			case <-probesClosed:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "the canary's connections were not closed")
			}
		}
		close(report.release)
		awaitClosed(t, ended, "the end of the run")
	})
}

// runFake runs l in the background. Its interval lines arrive on the
// channel it returns, which is closed, after the summary and the error have
// been stored, when the run ends.
func runFake(t *testing.T, l *preparedLoad) (lines <-chan intervalReport, sum *summary, err *error) {
	return runFakeUntil(context.Background(), l)
}

// runFakeUntil is runFake for a run that ends with ctx.
func runFakeUntil(ctx context.Context, l *preparedLoad) (lines <-chan intervalReport, sum *summary, err *error) {
	reports := make(intervals, 8192)
	sum, err = new(summary), new(error)
	go func() {
		*sum, *err = l.run(ctx, reports)
		close(reports)
	}()
	return reports, sum, err
}

// phasesOf returns the phases of lines in order, each once.
func phasesOf(lines []intervalReport) []string {
	var phases []string
	for _, line := range lines {
		if len(phases) == 0 || phases[len(phases)-1] != line.Phase {
			phases = append(phases, line.Phase)
		}
	}
	return phases
}

// collect returns the lines that arrive until done reports true or the run
// ends.
func collect(t *testing.T, lines <-chan intervalReport, done func([]intervalReport) bool) []intervalReport {
	t.Helper()
	var collected []intervalReport
	deadline := time.After(30 * time.Second)
	for !done(collected) {
		select {
		case line, running := <-lines:
			if !running {
				return collected
			}
			collected = append(collected, line)
		case <-deadline:
			require.FailNow(t, "the run did not get there", "phases so far: %v", phasesOf(collected))
		}
	}
	return collected
}

func never([]intervalReport) bool { return false }

// A load whose connections did not close is still there: the run must not
// measure an after phase, and must not wait one out before it fails.
func TestRunSkipsTheAfterPhaseWhenTheLoadDidNotClose(t *testing.T) {
	cfg := testConfig(nil, 1, 1)
	cfg.targets = make([]M.Socksaddr, 1)
	cfg.hold = 50 * time.Millisecond
	cfg.canaryAfter = time.Hour
	cfg.interval = 20 * time.Millisecond
	conn := newFakeConn(nil)
	conn.closeRelease = make(chan struct{})
	t.Cleanup(func() { close(conn.closeRelease) })
	l := fakeLoad(t, cfg, dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }})
	l.shutdownWait = 100 * time.Millisecond

	lines, sum, err := runFake(t, l)
	phases := phasesOf(collect(t, lines, never))
	require.ErrorContains(t, *err, "shutdown timed out")
	assert.True(t, sum.ShutdownTimedOut)
	assert.Equal(t, []string{"ramp", "hold", "closing", "close"}, phases)
}

// While the load closes, the run goes on reporting, in lines of the closing
// phase, and the after phase begins only when the last Close has returned.
// What the canary counts while the load closes is in those lines and in
// none of the after phase.
func TestRunReportsTheClosingOfTheLoadApartFromTheAfterPhase(t *testing.T) {
	cfg := testConfig(nil, 1, 1)
	cfg.targets = make([]M.Socksaddr, 1)
	cfg.hold = 300 * time.Millisecond
	cfg.canary = true
	cfg.canaryAfter = 600 * time.Millisecond
	cfg.interval = 50 * time.Millisecond
	conn := newFakeConn(nil)
	conn.closeRelease = make(chan struct{})
	l := fakeLoad(t, cfg, dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}, echoDialer(nil))

	lines, sum, err := runFake(t, l)
	// The Close of the load's connection blocks for longer than the canary
	// needs for several rounds of messages.
	whileClosing := collect(t, lines, func(collected []intervalReport) bool {
		var closing int
		for _, line := range collected {
			if line.Phase == "closing" {
				closing++
			}
		}
		return closing >= 8
	})
	assert.Equal(t, []string{"ramp", "hold", "closing"}, phasesOf(whileClosing), "before the load had closed")
	close(conn.closeRelease)
	all := append(whileClosing, collect(t, lines, never)...)
	require.NoError(t, *err)
	assert.False(t, sum.ShutdownTimedOut)
	assert.Equal(t, []string{"ramp", "hold", "closing", "after", "close"}, phasesOf(all))

	ok := map[string]int64{}
	for _, line := range all {
		ok[line.Phase] += line.CanaryOK
		if line.Phase == "closing" || line.Phase == "after" {
			assert.Zero(t, line.Open, "the load's flows are out of the counts once it closes")
		}
	}
	require.NotNil(t, sum.CanaryPhases)
	assert.Positive(t, sum.CanaryPhases.Closing.OK)
	assert.Positive(t, sum.CanaryPhases.After.OK)
	assert.Equal(t, sum.CanaryPhases.Hold.OK, ok["hold"])
	assert.Equal(t, sum.CanaryPhases.Closing.OK, ok["closing"])
	assert.Equal(t, sum.CanaryPhases.After.OK, ok["after"])
	// The run has no before phase: nothing is counted in one, where no line
	// would report it.
	assert.Zero(t, sum.CanaryPhases.Before.OK)
	var inLines int64
	for _, counted := range ok {
		inLines += counted
	}
	assert.Equal(t, sum.CanaryOKTotal, inLines, "every echo is in a line")
}

// pausedDeadline holds the first write deadline in the future that is set
// on its connection, before it takes effect, until resume is closed.
type pausedDeadline struct {
	net.Conn
	pausing, resume chan struct{}
	once            sync.Once
}

func (c *pausedDeadline) SetWriteDeadline(deadline time.Time) error {
	if deadline.After(time.Now()) {
		c.once.Do(func() {
			close(c.pausing)
			<-c.resume
		})
	}
	return c.Conn.SetWriteDeadline(deadline)
}

// The probes are closed while a session is setting the deadline of its
// first write. The deadline must not take effect after the interrupt, which
// would leave the write blocked until the deadline: here for an hour.
func TestOpeningDeadlineOfASessionDoesNotOverwriteItsInterrupt(t *testing.T) {
	g := newTestGenerator(t, runConfig{dialTimeout: time.Hour})
	conn := &pausedDeadline{Conn: unread(t), pausing: make(chan struct{}), resume: make(chan struct{})}
	p := &probe{g: g, out: dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}}
	returned := make(chan struct{})
	go func() {
		p.session(new(probeFlow))
		close(returned)
	}()
	<-conn.pausing
	g.probesClosing.Store(true)
	g.probeCancel()
	// Time for an interrupt that is registered already to reach the
	// connection.
	time.Sleep(100 * time.Millisecond)
	close(conn.resume)
	awaitClosed(t, returned, "the end of the session")
}

// writeDeadlines records the write deadlines set on its connection.
type writeDeadlines struct {
	net.Conn
	mu  sync.Mutex
	set []time.Time
}

func (c *writeDeadlines) SetWriteDeadline(deadline time.Time) error {
	c.mu.Lock()
	c.set = append(c.set, deadline)
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(deadline)
}

// Closing the probes interrupts a session blocked in its first write, and
// nothing puts the opening deadline back after that.
func TestClosingTheProbesReleasesASessionBlockedInItsFirstWrite(t *testing.T) {
	g := newTestGenerator(t, runConfig{dialTimeout: time.Hour})
	deadlines := &writeDeadlines{Conn: unread(t)}
	conn := writeSignal{Conn: deadlines, writing: make(chan struct{}, 1)}
	p := &probe{g: g, out: dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}}
	returned := make(chan struct{})
	go func() {
		p.session(new(probeFlow))
		close(returned)
	}()
	<-conn.writing
	g.probesClosing.Store(true)
	g.probeCancel()
	awaitClosed(t, returned, "the end of the session")

	deadlines.mu.Lock()
	defer deadlines.mu.Unlock()
	require.Len(t, deadlines.set, 2, "the opening deadline and the interrupt")
	assert.True(t, deadlines.set[0].After(time.Now()), "the first write had no deadline of its own")
	assert.True(t, deadlines.set[1].Before(time.Now()), "the interrupt was overwritten")
}

// The probes' wait group is what a run waits for before it tears down their
// outbounds, so a session must not return while its connection is closing.
func TestProbeSessionOutlastsTheCloseOfItsConnection(t *testing.T) {
	g := newTestGenerator(t, runConfig{dialTimeout: 10 * time.Second})
	conn := newFakeConn(g)
	conn.closeRelease = make(chan struct{})
	p := &probe{g: g, out: dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}}
	f := new(probeFlow)
	returned := make(chan struct{})
	go func() {
		p.session(f)
		close(returned)
	}()
	require.Eventually(t, func() bool { return f.conn.Load() != nil }, 10*time.Second, time.Millisecond)
	g.probesClosing.Store(true)
	g.probeCancel()
	// The Close has released the session's read and is still running.
	awaitClosed(t, conn.closing, "the close of the connection")
	select {
	case <-returned:
		require.FailNow(t, "the session returned while its connection was closing")
	case <-time.After(200 * time.Millisecond):
	}
	close(conn.closeRelease)
	awaitClosed(t, returned, "the end of the session")
}

// A probe that starts long after the generator keeps a connection that
// echoes slowly but steadily, however far behind it falls, and closes it
// probeEchoTimeout after its last echo.
func TestProbeKeepsASlowEchoAndClosesASilentOne(t *testing.T) {
	g := newTestGenerator(t, runConfig{dialTimeout: 10 * time.Second})
	g.start = time.Now().Add(-time.Minute)
	conn, peer := net.Pipe()
	defer peer.Close()
	p := &probe{g: g, out: dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}}
	f := new(probeFlow)
	ended := make(chan struct{})
	g.probeWG.Go(func() { p.send(f) })
	g.probeWG.Go(func() {
		p.session(f)
		close(ended)
	})
	t.Cleanup(func() {
		g.probeCancel()
		g.probeWG.Wait()
	})

	messages := make(chan [probeMessageSize]byte, 1024)
	go func() {
		for {
			var message [probeMessageSize]byte
			if _, err := io.ReadFull(peer, message[:]); err != nil {
				return
			}
			messages <- message
		}
	}()
	// Half the probe's messages are echoed, for longer than the timeout.
	slow := time.NewTicker(2 * probeInterval)
	defer slow.Stop()
	for begin := time.Now(); time.Since(begin) < probeEchoTimeout+time.Second; {
		<-slow.C
		var message [probeMessageSize]byte
		select {
		case message = <-messages:
		case <-ended:
			require.FailNow(t, "the probe closed a connection that was still echoing")
		}
		_, err := peer.Write(message[:])
		require.NoError(t, err, "the probe closed a connection that was still echoing")
	}
	silentSince := time.Now()
	select {
	case <-ended:
		require.FailNow(t, "the probe closed a connection that was still echoing")
	default:
	}
	echoing := p.stats(phaseBefore, phaseClose)
	assert.Zero(t, echoing.Fail)
	assert.Positive(t, echoing.OK)

	awaitClosed(t, ended, "the close of the silent connection")
	assert.GreaterOrEqual(t, time.Since(silentSince), probeEchoTimeout-probeInterval, "closed before the timeout")
	assert.Positive(t, p.stats(phaseBefore, phaseClose).Fail, "the unanswered messages are failures")
}

// Every interval a probe reports holds one round trip for each echo it
// counts, while echoes keep arriving.
func TestProbeIntervalsPairEchoesWithRoundTrips(t *testing.T) {
	const writers, echoes = 4, 5000
	p := &probe{g: &generator{}}
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for i := range echoes {
				p.echoed(time.Duration(i+1), time.Millisecond)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	var ok int64
	var rtts []time.Duration
	take := func() {
		var counts probeCounts
		counts, rtts = p.takeInterval(phaseBefore, rtts[:0])
		require.EqualValues(t, counts.ok, len(rtts), "echoes and round trips in one interval")
		ok += counts.ok
	}
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
			take()
		}
	}
	take()
	assert.EqualValues(t, writers*echoes, ok)
}

// failAfter fails every write after its first n.
type failAfter struct{ n int }

func (w *failAfter) Write(b []byte) (int, error) {
	if w.n == 0 {
		return 0, errors.New("no space left on device")
	}
	w.n--
	return len(b), nil
}

func TestRunStopsAndFailsWhenTheReportCannotBeWritten(t *testing.T) {
	_, targets, _ := startTestSink(t, sinkConfig{}, modeHold)
	cfg := testConfig([]byte(`{"type": "direct"}`), 1, 1)
	cfg.targets = targets
	cfg.interval = 20 * time.Millisecond
	// A run that goes on ends at the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sum, err := runLoad(ctx, cfg, &failAfter{n: 1})
	require.ErrorContains(t, err, "no space left on device")
	require.NoError(t, ctx.Err(), "the run must stop when its report fails")
	assert.True(t, sum.Interrupted)
}

// A run that cannot start must not leave a report file behind: the next run
// would refuse the name.
func TestRunThatCannotStartCreatesNoReport(t *testing.T) {
	dir := t.TempDir()
	goodOutbound := filepath.Join(dir, "direct.json")
	require.NoError(t, os.WriteFile(goodOutbound, []byte(`{"type": "direct"}`), 0o600))
	badOutbound := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(badOutbound, []byte(`{"type": "no-such-protocol"}`), 0o600))
	// A box builds with this outbound, disabled: its shaping spec is one a
	// hysteria2x outbound cannot run.
	spec, err := glamour.BuiltinJSON("initial-decoy")
	require.NoError(t, err)
	specJSON, err := stdjson.Marshal(string(spec))
	require.NoError(t, err)
	disabledOutbound := filepath.Join(dir, "disabled.json")
	require.NoError(t, os.WriteFile(disabledOutbound, []byte(fmt.Sprintf(`{"type": "hysteria2x", "server": "127.0.0.1",
		"server_port": 9, "password": "pw", "shaping": %s, "shaping_key": "a2V5",
		"tls": {"enabled": true, "server_name": "example.com", "insecure": true}}`, specJSON)), 0o600))
	report := filepath.Join(dir, "report.jsonl")

	for name, args := range map[string][]string{
		"invalid flags":      {"--outbound", goodOutbound, "--target", "127.0.0.1:9", "--canary-before", "1s"},
		"malformed outbound": {"--outbound", badOutbound, "--target", "127.0.0.1:9"},
		// Ends at once if it starts, so that a run that was not refused
		// fails the test instead of holding it.
		"disabled outbound": {"--outbound", disabledOutbound, "--target", "127.0.0.1:9", "--ramp", "0s", "--hold", "0s"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := newRunCmd()
			cmd.SetArgs(append(args, "--report", report, "--log-level", "off"))
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			err := cmd.Execute()
			require.Error(t, err)
			if name == "disabled outbound" {
				// A build without QUIC does not know the type at all.
				assert.Regexp(t, "the outbound cannot run|unknown outbound type", err.Error())
			}
			assert.NoFileExists(t, report)
		})
	}
}

// reportRun returns a run command that ends at once, nothing listening on
// its target, and writes its report to report.
func reportRun(t *testing.T, report string) *cobra.Command {
	outbound := filepath.Join(t.TempDir(), "outbound.json")
	require.NoError(t, os.WriteFile(outbound, []byte(`{"type": "direct"}`), 0o600))
	cmd := newRunCmd()
	cmd.SetArgs([]string{"--outbound", outbound, "--report", report, "--target", "127.0.0.1:9",
		"--ramp", "0s", "--hold", "0s", "--log-level", "off"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	return cmd
}

func TestReportFileThatExistsIsRefused(t *testing.T) {
	const earlier = "the report of an earlier run\n"
	dir := t.TempDir()
	existing := filepath.Join(dir, "report.jsonl")
	require.NoError(t, os.WriteFile(existing, []byte(earlier), 0o600))
	symlink := filepath.Join(dir, "symlink.jsonl")
	require.NoError(t, os.Symlink(existing, symlink))

	for name, report := range map[string]string{"the file": existing, "a symlink to it": symlink} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, reportRun(t, report).Execute(), "report file exists")
			kept, err := os.ReadFile(existing)
			require.NoError(t, err)
			assert.Equal(t, earlier, string(kept))
		})
	}
}

func TestRunCreatesItsReport(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.jsonl")
	require.NoError(t, reportRun(t, report).Execute())
	written, err := os.ReadFile(report)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(written)), "\n")
	var last summary
	require.NoError(t, stdjson.Unmarshal([]byte(lines[len(lines)-1]), &last))
	assert.Equal(t, "summary", last.Type)
}

func TestPortsOutOfRangeAreRejected(t *testing.T) {
	outbound := filepath.Join(t.TempDir(), "direct.json")
	require.NoError(t, os.WriteFile(outbound, []byte(`{"type": "direct"}`), 0o600))
	// A run that was not rejected ends at once.
	run := []string{"--outbound", outbound, "--ramp", "0s", "--hold", "0s", "--log-level", "off",
		"--report", filepath.Join(t.TempDir(), "report.jsonl")}
	for _, port := range []string{"-1", "0", "65536", "65537", "http"} {
		for flag, args := range map[string][]string{
			"--target":        {"--target", "127.0.0.1:" + port},
			"--udp-target":    {"--target", "127.0.0.1:9", "--udp-flows-per-device", "1", "--udp-target", "127.0.0.1:" + port},
			"--canary-target": {"--target", "127.0.0.1:9", "--canary", "--canary-target", "127.0.0.1:" + port},
		} {
			cmd := newRunCmd()
			cmd.SetArgs(append(args, run...))
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			err := cmd.Execute()
			require.ErrorContains(t, err, flag, "port %s", port)
			assert.ErrorContains(t, err, "port must be a number from 1 to 65535", "%s port %s", flag, port)
		}
	}
	for _, port := range []string{"-1", "65536", "65537"} {
		for _, flag := range []string{"--listen", "--udp-listen"} {
			cmd := newSinkCmd()
			cmd.SetArgs([]string{flag, "127.0.0.1:" + port})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			assert.ErrorContains(t, cmd.Execute(), "invalid port", "%s port %s", flag, port)
		}
	}
}

func TestRampStopsStartingFlowsOnceClosing(t *testing.T) {
	const flows = 5_000_000
	g := newTestGenerator(t, runConfig{
		devices:        1,
		flowsPerDevice: flows,
		targets:        make([]M.Socksaddr, 1),
		rampOrder:      rampByFlows,
		dialTimeout:    time.Second,
	})
	var dials atomic.Int64
	g.devices = []*device{{out: dialer{dial: func(context.Context) (net.Conn, error) {
		if dials.Add(1) == 1 {
			g.closing.Store(true)
			g.cancel()
		}
		return nil, context.Canceled
	}}}}
	assert.False(t, g.rampUp(), "a ramp cut short must not report that it started every flow")
	g.wg.Wait()
	assert.Less(t, dials.Load(), int64(flows))
}

// pipeFlow runs one TCP flow of g, uploading at rate, over a pipe and
// returns the pipe's far end.
func pipeFlow(t *testing.T, g *generator, rate int64) net.Conn {
	conn, peer := net.Pipe()
	d := &device{out: dialer{dial: func(context.Context) (net.Conn, error) { return conn, nil }}}
	g.devices = append(g.devices, d)
	g.wg.Go(func() { g.runTCP(d, M.Socksaddr{}, rate) })
	t.Cleanup(func() {
		g.closeLoad(closedChannel())
		peer.Close()
	})
	return peer
}

func TestFlowUploadsAtItsRate(t *testing.T) {
	const rate = 20_000
	// The opening deadline passes while the flow uploads, which must not
	// end it.
	g := newTestGenerator(t, runConfig{dialTimeout: 300 * time.Millisecond})
	start := time.Now()
	peer := pipeFlow(t, g, rate)
	var received atomic.Int64
	go func() {
		buffer := make([]byte, 32<<10)
		for {
			n, err := peer.Read(buffer)
			received.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return received.Load() >= rate }, 30*time.Second, 5*time.Millisecond,
		"the flow must keep uploading")
	got := received.Load()
	// The byte the flow opens with, and no more than its rate since.
	limit := int64(rate*time.Since(start).Seconds()) + 1
	assert.LessOrEqual(t, got, limit, "the flow must not upload faster than its rate")
}

func TestSlowReadReadsAtOneKiBPerSecond(t *testing.T) {
	g := newTestGenerator(t, runConfig{dialTimeout: 10 * time.Second, slowRead: true})
	start := time.Now()
	peer := pipeFlow(t, g, 0)
	go func() {
		// The byte the flow opens with, then as much as the flow takes.
		if _, err := peer.Read(make([]byte, 1)); err != nil {
			return
		}
		chunk := make([]byte, 64<<10)
		for {
			if _, err := peer.Write(chunk); err != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return g.bytesDown.Load() >= 2*slowReadRate }, 30*time.Second, 5*time.Millisecond,
		"the flow must keep reading")
	read := g.bytesDown.Load()
	// One read at once, and one more for each second since.
	limit := int64(slowReadRate * (time.Since(start).Seconds() + 1))
	assert.LessOrEqual(t, read, limit, "the flow must not read faster than 1 KiB/s")
}

// The pacer writes a keepalive to every flow once per interval, however the
// flows divide into its ticks.
func TestKeepalivesComeDueOncePerIntervalForEachFlow(t *testing.T) {
	const flows, ticksPerInterval, intervals = 7, 10, 20
	list := new(flowList)
	for i := range flows {
		list.items = append(list.items, &flow{list: list, index: i})
	}
	due := map[*flow]int{}
	var batch []*flow
	for range ticksPerInterval * intervals {
		batch = list.due(ticksPerInterval*paceTick, batch[:0])
		for _, f := range batch {
			due[f]++
		}
	}
	for _, f := range list.items {
		// The last one may still be owed to rounding.
		assert.InDelta(t, intervals, due[f], 1, "flow %d", f.index)
	}
}

// With --ramp-order devices a device's flows all start before the next
// device's first, and each device's flows alternate over the targets.
func TestRampByDevicesConnectsOneDeviceAfterAnother(t *testing.T) {
	const devices, flows = 3, 4
	outbound, recorder := startProxy(t)
	s, targets, _ := startTestSink(t, sinkConfig{}, modeHold, modeHold)
	cfg := testConfig(outbound, devices, flows)
	cfg.targets = targets
	cfg.rampOrder = rampByDevices
	cfg.ramp = 1500 * time.Millisecond
	run := startLoad(t, cfg)
	require.Eventually(t, func() bool { return len(recorder.order()) == devices*flows },
		30*time.Second, 20*time.Millisecond)
	assert.Equal(t, []string{
		"lg-1", "lg-1", "lg-1", "lg-1",
		"lg-2", "lg-2", "lg-2", "lg-2",
		"lg-3", "lg-3", "lg-3", "lg-3",
	}, recorder.order())
	require.Eventually(t, func() bool {
		return s.tcp[0].counters.open.Load()+s.tcp[1].counters.open.Load() == devices*flows
	}, 10*time.Second, 20*time.Millisecond)
	assert.EqualValues(t, devices*flows/2, s.tcp[0].counters.open.Load())
	assert.EqualValues(t, devices*flows/2, s.tcp[1].counters.open.Load())

	sum := run.stop()
	assert.EqualValues(t, devices*flows, sum.OpenedTotal)
	// The last device starts at 2/3 of the ramp.
	assert.GreaterOrEqual(t, sum.TimeToPeakS, 1.0)
}

func TestCanaryRunsBeforeAndAfterTheLoad(t *testing.T) {
	outbound, _ := startProxy(t)
	_, targets, _ := startTestSink(t, sinkConfig{}, modeHold, modeEcho)
	cfg := testConfig(outbound, 1, 2)
	cfg.targets = targets[:1]
	cfg.canary = true
	cfg.canaryTarget = targets[1]
	cfg.canaryBefore = 600 * time.Millisecond
	cfg.ramp = 300 * time.Millisecond
	cfg.hold = 300 * time.Millisecond
	cfg.canaryAfter = 600 * time.Millisecond
	cfg.interval = 50 * time.Millisecond
	run := startLoad(t, cfg)
	sum := run.wait()

	var phases []string
	ok := map[string]int64{}
	for _, r := range run.intervals.drain() {
		if len(phases) == 0 || phases[len(phases)-1] != r.Phase {
			phases = append(phases, r.Phase)
		}
		ok[r.Phase] += r.CanaryOK
		switch r.Phase {
		case "before":
			assert.Zero(t, r.OpenedTotal, "the load must not start in the before phase")
		case "after":
			assert.Zero(t, r.Open, "the load's flows must be closed in the after phase")
			assert.EqualValues(t, 2, r.OpenedTotal)
		}
	}
	assert.Equal(t, []string{"before", "ramp", "hold", "closing", "after", "close"}, phases)
	assert.Positive(t, ok["before"])
	assert.Positive(t, ok["after"])
	// Each line holds what the canary counted in the line's own phase.
	require.NotNil(t, sum.CanaryPhases)
	assert.Equal(t, map[string]int64{
		"before":  sum.CanaryPhases.Before.OK,
		"ramp":    sum.CanaryPhases.Ramp.OK,
		"hold":    sum.CanaryPhases.Hold.OK,
		"closing": sum.CanaryPhases.Closing.OK,
		"after":   sum.CanaryPhases.After.OK,
		"close":   sum.CanaryOKTotal - sum.CanaryPhases.Before.OK - sum.CanaryPhases.Ramp.OK - sum.CanaryPhases.Hold.OK - sum.CanaryPhases.Closing.OK - sum.CanaryPhases.After.OK,
	}, ok)

	assert.False(t, sum.Interrupted)
	require.NotNil(t, sum.LoadStartS)
	assert.GreaterOrEqual(t, *sum.LoadStartS, 0.6)
	// The ramp ends when its last flow starts, halfway through for two flows.
	assert.GreaterOrEqual(t, sum.ElapsedS, 1.65)
	assert.EqualValues(t, 2, sum.OpenAtEnd)
	assert.Zero(t, sum.CanaryFailTotal, "closing the load must not disturb the canary")
	require.NotNil(t, sum.CanaryPhases)
	assert.Positive(t, sum.CanaryPhases.Before.OK)
	assert.NotNil(t, sum.CanaryPhases.Before.RTTP50)
	assert.Positive(t, sum.CanaryPhases.After.OK)
	assert.NotNil(t, sum.CanaryPhases.After.RTTMax)
}

func TestLateDevicesStartDuringTheLoad(t *testing.T) {
	const lateAt = 400 * time.Millisecond
	outbound, recorder := startProxy(t)
	_, targets, _ := startTestSink(t, sinkConfig{}, modeHold, modeEcho)
	cfg := testConfig(outbound, 1, 2)
	cfg.targets = targets[:1]
	cfg.canaryTarget = targets[1]
	cfg.lateDevices = 2
	cfg.lateAt = lateAt
	run := startLoad(t, cfg)
	run.intervals.await(t, "echoes to both late devices", func(r intervalReport) bool {
		if r.ElapsedS < lateAt.Seconds() {
			assert.Zero(t, r.LateOK+r.LateFail+r.LateReconnects, "late devices must not run before --late-at")
		}
		streams, _ := recorder.snapshot()
		return r.LateOK > 0 && streams["lg-late-1"] == probeFlows && streams["lg-late-2"] == probeFlows
	})
	streams, _ := recorder.snapshot()
	assert.Equal(t, map[string]int{"lg-1": 2, "lg-late-1": probeFlows, "lg-late-2": probeFlows}, streams)

	sum := run.stop()
	assert.EqualValues(t, 2, sum.OpenedTotal, "late devices are not part of the load's flows")
	assert.Equal(t, 2, sum.LateConnected)
	assert.Positive(t, sum.LateOKTotal)
	require.Len(t, sum.LateDevices, 2)
	for i, device := range sum.LateDevices {
		assert.Equal(t, fmt.Sprintf("lg-late-%d", i+1), device.ID)
		require.NotNil(t, device.StartedS)
		assert.GreaterOrEqual(t, *device.StartedS, lateAt.Seconds())
		require.NotNil(t, device.FirstEchoS)
		assert.GreaterOrEqual(t, *device.FirstEchoS, 0.0)
		assert.Positive(t, device.OK)
		assert.Zero(t, device.Fail)
	}
}

// Late devices are newcomers to a loaded proxy: when the load ends before
// they are due they do not start in the after phase.
func TestLateDevicesAreSkippedOnceTheLoadHasEnded(t *testing.T) {
	outbound, recorder := startProxy(t)
	_, targets, _ := startTestSink(t, sinkConfig{}, modeHold, modeEcho)
	cfg := testConfig(outbound, 1, 2)
	cfg.targets = targets[:1]
	cfg.canaryTarget = targets[1]
	// The ramp is over when its second flow starts, half way through, so
	// the load ends at 0.8s: before --late-at, which the flags allow
	// because it is before --ramp plus --hold.
	cfg.ramp = time.Second
	cfg.hold = 300 * time.Millisecond
	cfg.lateDevices = 2
	cfg.lateAt = 1100 * time.Millisecond
	cfg.canaryAfter = time.Second
	sum := startLoad(t, cfg).wait()

	assert.True(t, sum.LateSkipped)
	assert.Zero(t, sum.LateConnected)
	assert.Zero(t, sum.LateOKTotal)
	require.Len(t, sum.LateDevices, 2)
	for _, device := range sum.LateDevices {
		assert.Nil(t, device.StartedS, device.ID)
	}
	streams, _ := recorder.snapshot()
	assert.Equal(t, map[string]int{"lg-1": 2}, streams)
	assert.GreaterOrEqual(t, sum.ElapsedS, 1.8, "the after phase ran past --late-at")
}

func TestLateAtMustFallWithinTheLoad(t *testing.T) {
	cfg := testConfig([]byte(`{"type": "direct"}`), 1, 1)
	cfg.targets = []M.Socksaddr{M.ParseSocksaddrHostPort("127.0.0.1", 9)}
	cfg.canaryTarget = cfg.targets[0]
	cfg.ramp = time.Second
	cfg.hold = time.Second
	cfg.lateDevices = 1
	cfg.lateAt = 2 * time.Second
	cfg.canaryAfter = time.Minute
	_, err := prepareLoad(cfg)
	require.ErrorContains(t, err, "--late-at")
}

// fill writes to conn until a write blocks for half a second, and returns
// what it wrote.
func fill(t *testing.T, conn net.Conn) int {
	t.Helper()
	chunk := make([]byte, 64<<10)
	written := 0
	for written < 1<<30 {
		require.NoError(t, conn.SetWriteDeadline(time.Now().Add(500*time.Millisecond)))
		n, err := conn.Write(chunk)
		written += n
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return written
		}
		require.NoError(t, err)
	}
	require.FailNow(t, "the sink took 1 GiB without blocking the writer")
	return written
}

func TestStallSinkNeverReads(t *testing.T) {
	if !canSeePeerClose {
		_, err := startSink(sinkConfig{tcp: []listenSpec{{addr: "127.0.0.1:0", mode: modeStall}}})
		require.ErrorContains(t, err, "stall mode is not supported")
		return
	}
	s, targets, _ := startTestSink(t, sinkConfig{}, modeStall)
	conn, err := net.Dial("tcp", targets[0].String())
	require.NoError(t, err)
	defer conn.Close()
	fill(t, conn)
	listener := s.tcp[0]
	assert.EqualValues(t, 1, listener.counters.open.Load())
	assert.Zero(t, listener.counters.in.Load())

	// A reset is the one close a peer with unsent data can deliver.
	require.NoError(t, conn.(*net.TCPConn).SetLinger(0))
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return listener.counters.open.Load() == 0 },
		15*time.Second, 50*time.Millisecond, "the sink must drop a connection its peer reset")
	assert.Zero(t, listener.counters.in.Load())
}

func TestSlowSinkReadsAtItsRate(t *testing.T) {
	const rate = 10_000
	s, targets, _ := startTestSink(t, sinkConfig{readBytesPerSec: rate}, modeSlow)
	listener := s.tcp[0]
	start := time.Now()
	conn, err := net.Dial("tcp", targets[0].String())
	require.NoError(t, err)
	defer conn.Close()
	written := fill(t, conn)
	require.Eventually(t, func() bool { return listener.counters.in.Load() >= rate/2 },
		15*time.Second, 20*time.Millisecond, "the sink must keep reading")
	read := listener.counters.in.Load()
	limit := int64(float64(rate)*time.Since(start).Seconds()) + 2*idleReadSize
	assert.LessOrEqual(t, read, limit, "the sink must not read faster than its rate")
	assert.Less(t, read, int64(written), "the sink must leave the rest unread")
}
