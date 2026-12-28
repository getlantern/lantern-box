package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/lantern-box/internal/overload"
	"github.com/getlantern/lantern-box/tracker/admission"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
	"github.com/getlantern/lantern-box/tracker/metrics"
)

// The ladder and the registry each name the admit modes; a mode the ladder
// sets must have its meaning in the registry.
func TestLadderAdmitModesReachTheRegistry(t *testing.T) {
	ctx := context.Background()
	registry := admission.New(ctx, admission.Limits{}, log.NewNOPFactory().Logger())
	defer registry.Close()
	ladder := ladderRegistry{registry}
	// admitted opens a flow from address and reports whether it was admitted.
	admitted := func(address string) bool {
		client, server := net.Pipe()
		t.Cleanup(func() { client.Close() })
		before := registry.Flows()
		conn := registry.RoutedConnection(ctx, server, adapter.InboundContext{
			Source: M.SocksaddrFrom(netip.MustParseAddr(address), 40000),
		}, nil, nil)
		t.Cleanup(func() { conn.Close() })
		return registry.Flows() == before+1
	}
	require.True(t, admitted("198.51.100.1"))

	// Neither restricted mode admits a flow without an idle one to give up,
	// and the one open flow is in use.
	for _, mode := range []overload.AdmitMode{overload.AdmitByReplacement, overload.AdmitNone} {
		ladder.SetAdmitMode(mode)
		assert.False(t, admitted("198.51.100.2"), "mode %d, a source with no flow", mode)
		assert.False(t, admitted("198.51.100.1"), "mode %d, a source with a flow in use", mode)
	}

	ladder.SetAdmitMode(overload.AdmitAll)
	assert.True(t, admitted("198.51.100.2"))

	// What sets the two restricted modes apart shows only after thirty
	// seconds without traffic, so their mapping is checked as such.
	assert.Equal(t, admission.AdmitByReplacement, registryAdmitMode(overload.AdmitByReplacement))
	assert.Equal(t, admission.AdmitNone, registryAdmitMode(overload.AdmitNone))
	assert.Equal(t, admission.AdmitAll, registryAdmitMode(overload.AdmitAll))
}

func TestParseAdmissionSettings(t *testing.T) {
	s, err := parseAdmissionSettings([]byte(`{"limits":{"enforce":true,"max_flows_per_device":512}}`))
	require.NoError(t, err)
	assert.True(t, s.Limits.Enforce)
	assert.Equal(t, 512, s.Limits.MaxFlowsPerDevice)
	assert.False(t, s.Overload.Enabled, "a file without an overload section must not turn the ladder on")

	_, err = parseAdmissionSettings([]byte(`{"limits":{"enforce":true,"max_flow_per_device":512}}`))
	assert.Error(t, err, "a misspelled cap must be rejected, not read as no cap")

	_, err = parseAdmissionSettings([]byte(`{"overload":{"enabled":true,"refuse":0.9,"shed":0.8}}`))
	assert.Error(t, err, "thresholds out of order must be rejected")

	_, err = parseAdmissionSettings([]byte(`{"limits":{"max_flows_per_device":512}}` + "\n" + `{"limits":{"max_flows_per_device":64}}`))
	assert.Error(t, err, "a second value must be rejected, not dropped")
	_, err = parseAdmissionSettings([]byte(`{"limits":{"max_flows_per_device":512}}}`))
	assert.Error(t, err, "trailing data must be rejected")
	s, err = parseAdmissionSettings([]byte(`{"limits":{"max_flows_per_device":512}}` + "\n\n"))
	require.NoError(t, err, "trailing white space is not data")
	assert.Equal(t, 512, s.Limits.MaxFlowsPerDevice)

	s, err = parseAdmissionSettings([]byte(`{"limits":{"enforce":true,"idle_timeout_s":120,"stall_timeout_s":30}}`))
	require.NoError(t, err)
	assert.Equal(t, admission.Limits{Enforce: true, IdleTimeoutSeconds: 120, StallTimeoutSeconds: 30}, s.Limits)
	_, err = parseAdmissionSettings([]byte(`{"limits":{"stall_timeout_s":5}}`))
	assert.Error(t, err, "a stall timeout below its minimum would end transfers that are only slow")

	_, err = parseAdmissionSettings([]byte(`null`))
	assert.Error(t, err, "null is not a file that sets nothing")
	s, err = parseAdmissionSettings([]byte(`{}`))
	require.NoError(t, err)
	assert.Equal(t, admissionSettings{}, s)
}

// The ladder derives the default of a threshold left out from the ones the
// file sets. The file must reach it with nothing filled in beforehand.
func TestParseAdmissionSettingsLeavesOmittedThresholdsToTheLadder(t *testing.T) {
	// The longest wait on a shed defaults to 30 s, or to settle_ms if that
	// is longer.
	s, err := parseAdmissionSettings([]byte(`{"overload":{"enabled":true,"settle_ms":60000}}`))
	require.NoError(t, err)
	assert.Equal(t, overload.Thresholds{Enabled: true, SettleMS: 60_000}, s.Overload)

	_, err = parseAdmissionSettings([]byte(`{"overload":{"enabled":true,"settle_ms":60000,"settle_max_ms":30000}}`))
	assert.Error(t, err, "set in the file, the same value is out of order")
}

// The log of applied settings gives the thresholds the ladder acts on, not
// the zeros of the ones the file leaves out.
func TestAppliedSettingsGiveTheThresholdsInForce(t *testing.T) {
	s, err := parseAdmissionSettings([]byte(`{"limits":{"enforce":true,"max_flows_per_device":64,"idle_timeout_s":600},"overload":{"enabled":true,"settle_ms":60000}}`))
	require.NoError(t, err)

	logged := appliedSettings(s)
	assert.Contains(t, logged, `"settle_max_ms":60000`, "the longest wait follows settle_ms where that is longer than its default")
	var applied admissionSettings
	require.NoError(t, json.Unmarshal([]byte(logged), &applied))
	assert.Equal(t, admission.Limits{Enforce: true, MaxFlowsPerDevice: 64, IdleTimeoutSeconds: 600}, applied.Limits)

	want := overload.DefaultThresholds()
	require.NotZero(t, want.Shed)
	want.Enabled, want.SettleMS, want.SettleMaxMS = true, 60_000, 60_000
	assert.Equal(t, want, applied.Overload)
}

// recordedLadder stands in for the overload ladder: it holds the controller
// and the thresholds the ladder was given, and measures nothing. If it has
// an atStop, it calls that with the controller when it is told to stop, as
// a ladder does that is in the middle of acting when the proxy shuts down.
type recordedLadder struct {
	ctl    overload.Controller
	atStop func(overload.Controller)
	mu     sync.Mutex
	set    []overload.Thresholds
}

func (l *recordedLadder) SetThresholds(thresholds overload.Thresholds) {
	l.mu.Lock()
	l.set = append(l.set, thresholds)
	l.mu.Unlock()
}

func (l *recordedLadder) Run(ctx context.Context) {
	<-ctx.Done()
	if l.atStop != nil {
		l.atStop(l.ctl)
	}
}

// last returns the thresholds the ladder was given last, or the zero ones it
// starts with if it was given none.
func (l *recordedLadder) last() overload.Thresholds {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.set) == 0 {
		return overload.Thresholds{}
	}
	return l.set[len(l.set)-1]
}

// recordLadder has the admission controls started during the test build a
// recordedLadder, the latest of which it returns.
func recordLadder(t *testing.T, atStop ...func(overload.Controller)) func() *recordedLadder {
	var latest *recordedLadder
	previous := newLadder
	newLadder = func(ctl overload.Controller, _ overload.Thresholds, _ log.ContextLogger) admissionLadder {
		latest = &recordedLadder{ctl: ctl}
		if len(atStop) > 0 {
			latest.atStop = atStop[0]
		}
		return latest
	}
	t.Cleanup(func() { newLadder = previous })
	return func() *recordedLadder { return latest }
}

// pollOnDemand puts the admission controls started during the test on a
// tick of the test's own. The poll it returns has the running control check
// the file once and returns when that check is done; stopped reports whether
// the control has let go of its ticks.
func pollOnDemand(t *testing.T) (poll func(), stopped func() bool) {
	ticks := make(chan time.Time)
	var stops atomic.Int32
	previous := admissionTicks
	admissionTicks = func() (<-chan time.Time, func()) {
		return ticks, func() { stops.Add(1) }
	}
	t.Cleanup(func() { admissionTicks = previous })
	poll = func() {
		// The loop takes the second tick once it is back from the check
		// the first one started.
		ticks <- time.Time{}
		ticks <- time.Time{}
	}
	return poll, func() bool { return stops.Load() > 0 }
}

func TestAdmissionFilePathIsTheFlagOrBesideTheConfig(t *testing.T) {
	assert.Equal(t, filepath.Join("/etc/lantern", "admission.json"), admissionFilePath("", filepath.Join("/etc/lantern", "config.json")))
	assert.Equal(t, "admission.json", admissionFilePath("", "config.json"), "the default config is in the working directory")
	assert.Equal(t, "/run/limits.json", admissionFilePath("/run/limits.json", filepath.Join("/etc/lantern", "config.json")))

	flag := runCmd.Flags().Lookup("admission-file")
	require.NotNil(t, flag)
	assert.Empty(t, flag.DefValue, "unset, so that the default follows the config's path")
}

// The file is followed by the control's own loop: each tick of it reads the
// file and applies what has changed.
func TestAdmissionControlFollowsFile(t *testing.T) {
	ladder := recordLadder(t)
	poll, stopped := pollOnDemand(t)
	path := filepath.Join(t.TempDir(), "admission.json")
	ctx, cancel := context.WithCancel(context.Background())
	a := startAdmission(ctx, newAdmissionSource(path))
	closed := false
	defer func() {
		if !closed {
			cancel()
			a.Close()
		}
	}()

	limits := func() int { return a.registry.Limits().MaxFlowsPerDevice }
	assert.Zero(t, limits(), "no file: no cap")

	require.NoError(t, os.WriteFile(path, []byte(`{"limits":{"enforce":true,"max_flows_per_device":64},"overload":{"enabled":true,"shed":0.9}}`), 0o644))
	assert.Zero(t, limits(), "not before the next tick")
	poll()
	assert.Equal(t, 64, limits())
	assert.Equal(t, overload.Thresholds{Enabled: true, Shed: 0.9}, ladder().last())

	for _, invalid := range []string{
		`{"limits":{"max_flows_per_device":-1}}`,
		`{"limits":{"max_flows_per_device":8}}{"limits":{"max_flows_per_device":16}}`,
		`null`,
		``,
	} {
		require.NoError(t, os.WriteFile(path, []byte(invalid), 0o644))
		poll()
		assert.Equal(t, 64, limits(), "%q keeps the limits in force", invalid)
		assert.True(t, ladder().last().Enabled, "%q keeps the thresholds in force", invalid)
	}

	require.NoError(t, os.Remove(path))
	poll()
	assert.Zero(t, limits(), "removing the file restores the defaults")
	assert.Equal(t, overload.Thresholds{}, ladder().last())

	closed = true
	cancel()
	a.Close()
	assert.True(t, stopped(), "the loop ends with the box and lets go of its ticks")
}

// A ladder that is shedding when the proxy shuts down finishes its shed
// after the cancellation. The registry must still be closing flows on its
// own goroutines then: a shed that closed its flows itself would wait on
// each peer, and the shutdown on the ladder.
func TestShutdownKeepsTheRegistryClosingUntilTheLadderHasStopped(t *testing.T) {
	shed := make(chan int, 1)
	recordLadder(t, func(ctl overload.Controller) {
		// Time for whatever stops with the context to have stopped.
		time.Sleep(100 * time.Millisecond)
		shed <- ctl.Shed(1)
	})
	ctx, cancel := context.WithCancel(context.Background())
	a := startAdmission(ctx, newAdmissionSource(filepath.Join(t.TempDir(), "admission.json")))
	stalled := &clientConn{stream: strings.NewReader(""), hold: make(chan struct{})}
	a.registry.RoutedConnection(ctx, stalled, adapter.InboundContext{
		Source: M.SocksaddrFrom(netip.MustParseAddr("203.0.113.1"), 40000),
	}, nil, nil)
	require.Equal(t, 1, a.registry.Flows())

	cancel()
	select {
	case n := <-shed:
		assert.Equal(t, 1, n)
	case <-time.After(5 * time.Second):
		t.Fatal("the shed closed its flow on the ladder's goroutine, and waits on the flow's peer")
	}
	assert.False(t, stalled.closed(), "the close has not returned")

	close(stalled.hold)
	a.Close()
	assert.True(t, stalled.closed(), "closing the control waits for the closes the registry started")
}

// A reload builds a new box, and with it a new registry and ladder. They must
// start with the settings the box before had, not with none, when the file
// cannot be used at that moment.
func TestReloadKeepsTheSettingsInForceWhileTheFileIsInvalid(t *testing.T) {
	ladder := recordLadder(t)
	path := filepath.Join(t.TempDir(), "admission.json")
	source := newAdmissionSource(path)
	// reload runs a box's admission control and returns the limits and the
	// thresholds it started with.
	reload := func() (admission.Limits, overload.Thresholds) {
		ctx, cancel := context.WithCancel(context.Background())
		a := startAdmission(ctx, source)
		defer func() {
			cancel()
			a.Close()
		}()
		return a.registry.Limits(), ladder().last()
	}
	valid := admission.Limits{Enforce: true, MaxFlowsPerDevice: 64}

	require.NoError(t, os.WriteFile(path, []byte(`{"limits":{"enforce":true,"max_flows_per_device":64},"overload":{"enabled":true}}`), 0o644))
	limits, thresholds := reload()
	require.Equal(t, valid, limits)
	require.True(t, thresholds.Enabled)

	// Rewritten badly between two reloads, with no check in between.
	require.NoError(t, os.WriteFile(path, []byte(`{"limits":{"max_flows_per_device":`), 0o644))
	limits, thresholds = reload()
	assert.Equal(t, valid, limits, "a truncated file must not lift the caps")
	assert.True(t, thresholds.Enabled, "nor turn the ladder off")

	// Unreadable: a directory in the file's place.
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o755))
	limits, thresholds = reload()
	assert.Equal(t, valid, limits)
	assert.True(t, thresholds.Enabled)

	// Only taking the file away restores the defaults.
	require.NoError(t, os.Remove(path))
	limits, thresholds = reload()
	assert.Equal(t, admission.Limits{}, limits)
	assert.False(t, thresholds.Enabled)
}

// recordingRouter collects trackers as a box's router does.
type recordingRouter struct {
	trackers []adapter.ConnectionTracker
}

func (r *recordingRouter) AppendTracker(tracker adapter.ConnectionTracker) {
	r.trackers = append(r.trackers, tracker)
}

// route passes conn through the trackers in the order they were appended,
// as the router does with a connection it has matched to an outbound.
func (r *recordingRouter) route(ctx context.Context, conn net.Conn, source string) net.Conn {
	metadata := adapter.InboundContext{
		Inbound: "samizdat-in",
		Source:  M.SocksaddrFrom(netip.MustParseAddr(source), 40000),
	}
	for _, tracker := range r.trackers {
		conn = tracker.RoutedConnection(ctx, conn, metadata, nil, taggedOutbound{})
	}
	return conn
}

// clientConn is a connection from a Lantern client: its stream begins with
// the frame that names the device.
type clientConn struct {
	net.Conn
	stream io.Reader
	hold   chan struct{} // if set, Close returns only once it is closed
	closes atomic.Int32
}

func newClientConn(deviceID string) *clientConn {
	return &clientConn{stream: strings.NewReader(`CLIENTINFO2 {"DeviceID":"` + deviceID + `","Platform":"android"}` + "GET / HTTP/1.1\r\n\r\n")}
}

func (c *clientConn) Read(p []byte) (int, error)      { return c.stream.Read(p) }
func (c *clientConn) Write(p []byte) (int, error)     { return len(p), nil }
func (c *clientConn) SetReadDeadline(time.Time) error { return nil }
func (c *clientConn) closed() bool                    { return c.closes.Load() > 0 }
func (c *clientConn) eventuallyClosed() bool          { return eventually(c.closed) }

func (c *clientConn) Close() error {
	if c.hold != nil {
		<-c.hold
	}
	c.closes.Add(1)
	return nil
}

// eventually waits for what the registry's closers do on their own
// goroutines.
func eventually(condition func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if condition() {
			return true
		}
	}
	return condition()
}

// What the run command wires is the whole of admission control: the trackers
// in an order that lets the registry see who a connection belongs to, the
// file's limits in the registry that the router calls, the file's thresholds
// in the ladder, and the ladder acting on that same registry.
func TestRunWiresTheAdmissionFileTheRegistryAndTheLadderIntoTheRouter(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	admission.SetTrack("track-under-test")
	t.Cleanup(func() { admission.SetTrack("") })
	// Metrics on, as in production: the metrics tracker is part of the chain.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	ladder := recordLadder(t)

	path := filepath.Join(t.TempDir(), "admission.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"limits":{"enforce":true,"max_flows_per_device":1},"overload":{"enabled":true,"settle_ms":60000}}`), 0o644))
	ctx, cancel := context.WithCancel(context.Background())
	router := &recordingRouter{}
	closeTrackers, err := appendTrackers(ctx, router, "", newAdmissionSource(path))
	require.NoError(t, err)
	defer func() {
		cancel()
		closeTrackers()
	}()

	require.Len(t, router.trackers, 3)
	assert.IsType(t, &clientcontext.Manager{}, router.trackers[0], "first: it reads who the client is")
	assert.IsType(t, &metrics.MetricsTracker{}, router.trackers[1])
	registry, ok := router.trackers[2].(*admission.Registry)
	require.True(t, ok, "last: the registry's wrapper is the outermost")

	// The file's cap, applied to the device the first tracker identified:
	// its second flow ends its first. Another device is not concerned.
	first := newClientConn("device-a")
	router.route(ctx, first, "203.0.113.1")
	other := newClientConn("device-b")
	router.route(ctx, other, "203.0.113.1")
	second := newClientConn("device-a")
	router.route(ctx, second, "203.0.113.1")
	assert.True(t, first.eventuallyClosed(), "the device's cap of one flow, from the file")
	assert.False(t, second.closed())
	assert.False(t, other.closed())
	assert.Equal(t, 2, registry.Flows())

	// The file's thresholds, as written: the ladder fills in the rest.
	assert.Equal(t, overload.Thresholds{Enabled: true, SettleMS: 60_000}, ladder().last())

	// The ladder's controller is the registry the router calls.
	assert.Equal(t, 2, ladder().ctl.Flows())
	ladder().ctl.SetAdmitMode(overload.AdmitNone)
	refused := newClientConn("device-c")
	router.route(ctx, refused, "203.0.113.2")
	assert.True(t, refused.eventuallyClosed(), "a new device while the ladder admits none")
	assert.Equal(t, 2, ladder().ctl.Shed(2))
	assert.True(t, second.eventuallyClosed())
	assert.True(t, other.eventuallyClosed())
	assert.Zero(t, registry.Flows())

	// The registry's metrics carry the track set before it was built.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	tracks := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, "proxy.admission.") {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range data.DataPoints {
					track, _ := p.Attributes.Value("track")
					tracks[track.AsString()] = true
				}
			case metricdata.Sum[int64]:
				for _, p := range data.DataPoints {
					track, _ := p.Attributes.Value("track")
					tracks[track.AsString()] = true
				}
			}
		}
	}
	assert.Equal(t, map[string]bool{"track-under-test": true}, tracks)
}
