package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

type intervalReport struct {
	// at is when the line was captured.
	at       time.Time
	Type     string  `json:"type"`
	T        string  `json:"t"`
	ElapsedS float64 `json:"elapsed_s"`
	// Phase is the phaseNames entry of the phase the line's counts are of.
	Phase string `json:"phase"`
	Open  int64  `json:"open"`
	// OpenUDP counts local UDP associations whose first datagram was
	// written. A proxy that drops one silently leaves it counted here.
	OpenUDP           int64 `json:"open_udp"`
	OpenedTotal       int64 `json:"opened_total"`
	FailedTotal       int64 `json:"failed_total"`
	ClosedByPeerTotal int64 `json:"closed_by_peer_total"`
	ClosedEarlyTotal  int64 `json:"closed_early_total"`
	// RefusedTotal counts flows the peer closed within refusedWithin of
	// opening, before any byte came back. It needs the close to be
	// reported, which a refused UDP association's may not be.
	RefusedTotal   int64 `json:"refused_total"`
	BytesUp        int64 `json:"bytes_up"`
	BytesDown      int64 `json:"bytes_down"`
	BytesUpTotal   int64 `json:"bytes_up_total"`
	BytesDownTotal int64 `json:"bytes_down_total"`
	CanaryOK       int64 `json:"canary_ok"`
	CanaryFail     int64 `json:"canary_fail"`
	// The round-trip times are nil when no echo returned in the interval.
	CanaryRTTP50     *float64 `json:"canary_rtt_ms_p50"`
	CanaryRTTMax     *float64 `json:"canary_rtt_ms_max"`
	CanaryReconnects int64    `json:"canary_reconnects"`
	// The late counts are summed over the late devices. The round-trip
	// times are over the echoes of all of them together.
	LateOK         int64    `json:"late_ok"`
	LateFail       int64    `json:"late_fail"`
	LateRTTP50     *float64 `json:"late_rtt_ms_p50"`
	LateRTTMax     *float64 `json:"late_rtt_ms_max"`
	LateReconnects int64    `json:"late_reconnects"`
}

// canaryPhases is the canary's statistics by the phase in which each echo
// returned or failed.
type canaryPhases struct {
	Before  probeStats `json:"before"`
	Ramp    probeStats `json:"ramp"`
	Hold    probeStats `json:"hold"`
	Closing probeStats `json:"closing"`
	After   probeStats `json:"after"`
}

type lateDeviceReport struct {
	ID string `json:"id"`
	// StartedS is on the elapsed_s axis; nil if the run ended before the
	// device was due.
	StartedS *float64 `json:"started_s"`
	// FirstEchoS is the time from the device's start to its first echo; nil
	// if none returned.
	FirstEchoS *float64 `json:"first_echo_s"`
	probeStats
}

type summary struct {
	Type              string   `json:"type"`
	T                 string   `json:"t"`
	ElapsedS          float64  `json:"elapsed_s"`
	Protocol          string   `json:"protocol"`
	DevicePrefix      string   `json:"device_prefix"`
	Devices           int      `json:"devices"`
	FlowsPerDevice    int      `json:"flows_per_device"`
	UDPFlowsPerDevice int      `json:"udp_flows_per_device"`
	Targets           []string `json:"targets"`
	RampOrder         string   `json:"ramp_order"`
	Identified        bool     `json:"identified"`
	// Interrupted is set when the run was stopped before its end.
	Interrupted bool `json:"interrupted"`
	// ShutdownTimedOut is set when goroutines or closes of the generator's
	// own flows or probes had not ended shutdownWait after it closed them.
	ShutdownTimedOut bool `json:"shutdown_timed_out"`
	// LoadStartS is when the ramp began, on the elapsed_s axis; nil if the
	// run was stopped before it.
	LoadStartS        *float64 `json:"load_start_s"`
	PlannedFlows      int      `json:"planned_flows"`
	OpenedTotal       int64    `json:"opened_total"`
	FailedTotal       int64    `json:"failed_total"`
	ClosedByPeerTotal int64    `json:"closed_by_peer_total"`
	ClosedEarlyTotal  int64    `json:"closed_early_total"`
	RefusedTotal      int64    `json:"refused_total"`
	BytesUpTotal      int64    `json:"bytes_up_total"`
	BytesDownTotal    int64    `json:"bytes_down_total"`
	PeakOpen          int64    `json:"peak_open"`
	// TimeToPeakS is the time from the load's start until the open flows
	// first reached PeakOpen.
	TimeToPeakS float64 `json:"time_to_peak_s"`
	// OpenAtEnd is the flows still open when the generator began closing
	// them.
	OpenAtEnd int64 `json:"open_at_end"`
	// The first failure is the first flow that failed to open or was
	// closed by the peer, on the elapsed_s axis; nil if there was none.
	FirstFailureS *float64 `json:"first_failure_s"`
	FirstFailureT *string  `json:"first_failure_t"`
	// The errors are those of the first flow that failed to open and of
	// the first flow the peer closed; nil if there was none.
	FirstOpenError        *string  `json:"first_open_error"`
	FirstCloseError       *string  `json:"first_close_error"`
	CanaryOKTotal         int64    `json:"canary_ok_total"`
	CanaryFailTotal       int64    `json:"canary_fail_total"`
	CanaryReconnectsTotal int64    `json:"canary_reconnects_total"`
	CanaryFirstFailS      *float64 `json:"canary_first_fail_s"`
	CanaryRTTP50          *float64 `json:"canary_rtt_ms_p50"`
	CanaryRTTMax          *float64 `json:"canary_rtt_ms_max"`
	// CanaryPhases is nil without a canary.
	CanaryPhases *canaryPhases `json:"canary_phases"`
	// LateSkipped is set when the load ended before the late devices were
	// due, so that none started.
	LateSkipped bool `json:"late_skipped"`
	// LateConnected counts the late devices that got at least one echo.
	LateConnected       int                `json:"late_connected"`
	LateOKTotal         int64              `json:"late_ok_total"`
	LateFailTotal       int64              `json:"late_fail_total"`
	LateReconnectsTotal int64              `json:"late_reconnects_total"`
	LateDevices         []lateDeviceReport `json:"late_devices"`
}

// reporter writes the generator's interval and summary lines. It is used
// from one goroutine.
type reporter struct {
	g                *generator
	report           *json.Encoder
	status           io.Writer
	lastUp, lastDown int64
	// err is the first error from writing the report. Nothing is written
	// after it.
	err error
	// openErrorShown and closeErrorShown are set once the generator's first
	// errors have been written to status.
	openErrorShown, closeErrorShown bool
	rtts                            []time.Duration
}

func newReporter(g *generator, report io.Writer) reporter {
	r := reporter{g: g, status: g.cfg.status}
	if report != nil {
		r.report = json.NewEncoder(report)
	}
	if r.status == nil {
		r.status = io.Discard
	}
	return r
}

// interval captures a line for phase and emits it.
func (r *reporter) interval(phase int32) {
	r.emit(r.capture(phase))
}

// capture returns a line for phase: the generator's counts as they are, and
// what the probes counted in phase since its last line. It writes nothing
// and does not block.
func (r *reporter) capture(phase int32) intervalReport {
	g := r.g
	now := time.Now()
	up, down := g.bytesUp.Load(), g.bytesDown.Load()
	line := intervalReport{
		at:                now,
		Type:              "interval",
		T:                 timestamp(now),
		ElapsedS:          seconds(now.Sub(g.start)),
		Phase:             phaseNames[phase],
		Open:              g.open.Load(),
		OpenUDP:           g.openUDP.Load(),
		OpenedTotal:       g.opened.Load(),
		FailedTotal:       g.failed.Load(),
		ClosedByPeerTotal: g.peerClosed.Load(),
		ClosedEarlyTotal:  g.earlyClosed.Load(),
		RefusedTotal:      g.refused.Load(),
		BytesUp:           up - r.lastUp,
		BytesDown:         down - r.lastDown,
		BytesUpTotal:      up,
		BytesDownTotal:    down,
	}
	r.lastUp, r.lastDown = up, down
	if g.canary != nil {
		var counts probeCounts
		counts, r.rtts = g.canary.takeInterval(phase, r.rtts[:0])
		stats := newProbeStats(counts, r.rtts)
		line.CanaryOK, line.CanaryFail, line.CanaryReconnects = stats.OK, stats.Fail, stats.Reconnects
		line.CanaryRTTP50, line.CanaryRTTMax = stats.RTTP50, stats.RTTMax
	}
	if len(g.late) > 0 {
		var counts probeCounts
		r.rtts = r.rtts[:0]
		for _, p := range g.late {
			var c probeCounts
			c, r.rtts = p.takeInterval(phase, r.rtts)
			counts.add(c)
		}
		stats := newProbeStats(counts, r.rtts)
		line.LateOK, line.LateFail, line.LateReconnects = stats.OK, stats.Fail, stats.Reconnects
		line.LateRTTP50, line.LateRTTMax = stats.RTTP50, stats.RTTMax
	}
	return line
}

// emit writes line to the report and its one-line form to status. Either
// write may block for as long as its destination does.
func (r *reporter) emit(line intervalReport) {
	g := r.g
	r.write(line)

	var status strings.Builder
	fmt.Fprintf(&status, "%s %-7s open=%d/%d opened=%d failed=%d peer_closed=%d (early %d, refused %d) up=%d down=%d",
		line.at.Format("15:04:05"), line.Phase, line.Open, r.planned(), line.OpenedTotal, line.FailedTotal,
		line.ClosedByPeerTotal, line.ClosedEarlyTotal, line.RefusedTotal, line.BytesUp, line.BytesDown)
	if g.canary != nil {
		fmt.Fprintf(&status, " canary ok=%d fail=%d p50=%s max=%s reconnects=%d",
			line.CanaryOK, line.CanaryFail, formatMS(line.CanaryRTTP50), formatMS(line.CanaryRTTMax), line.CanaryReconnects)
	}
	if len(g.late) > 0 {
		fmt.Fprintf(&status, " late ok=%d fail=%d p50=%s max=%s reconnects=%d",
			line.LateOK, line.LateFail, formatMS(line.LateRTTP50), formatMS(line.LateRTTMax), line.LateReconnects)
	}
	fmt.Fprintln(r.status, status.String())
	r.showFirst("first flow that failed to open", &g.openError, &r.openErrorShown)
	r.showFirst("first flow closed by the peer", &g.closeError, &r.closeErrorShown)
}

func (r *reporter) showFirst(what string, first *firstError, shown *bool) {
	if text := first.text.Load(); text != nil && !*shown {
		*shown = true
		fmt.Fprintf(r.status, "%s: %s\n", what, *text)
	}
}

func (r *reporter) planned() int {
	return r.g.cfg.devices * (r.g.cfg.flowsPerDevice + r.g.cfg.udpFlowsPerDevice)
}

func (r *reporter) summary(openAtEnd int64, interrupted, shutdownTimedOut bool) summary {
	g := r.g
	now := time.Now()
	g.peakMu.Lock()
	peak, peakAt := g.peak, g.peakAt
	g.peakMu.Unlock()
	s := summary{
		Type:              "summary",
		T:                 timestamp(now),
		ElapsedS:          seconds(now.Sub(g.start)),
		Protocol:          g.protocol,
		DevicePrefix:      g.cfg.devicePrefix,
		Devices:           g.cfg.devices,
		FlowsPerDevice:    g.cfg.flowsPerDevice,
		UDPFlowsPerDevice: g.cfg.udpFlowsPerDevice,
		Targets:           make([]string, len(g.cfg.targets)),
		RampOrder:         g.cfg.rampOrder,
		Identified:        g.cfg.identified,
		Interrupted:       interrupted,
		ShutdownTimedOut:  shutdownTimedOut,
		LateSkipped:       g.lateSkipped,
		PlannedFlows:      r.planned(),
		OpenedTotal:       g.opened.Load(),
		FailedTotal:       g.failed.Load(),
		ClosedByPeerTotal: g.peerClosed.Load(),
		ClosedEarlyTotal:  g.earlyClosed.Load(),
		RefusedTotal:      g.refused.Load(),
		BytesUpTotal:      g.bytesUp.Load(),
		BytesDownTotal:    g.bytesDown.Load(),
		PeakOpen:          peak,
		OpenAtEnd:         openAtEnd,
		FirstOpenError:    g.openError.text.Load(),
		FirstCloseError:   g.closeError.text.Load(),
		LateDevices:       make([]lateDeviceReport, g.cfg.lateDevices),
	}
	for i, target := range g.cfg.targets {
		s.Targets[i] = target.String()
	}
	if g.loadStart > 0 {
		s.LoadStartS = secondsPtr(g.loadStart)
	}
	if peak > 0 {
		s.TimeToPeakS = seconds(peakAt - g.loadStart)
	}
	if first := time.Duration(g.firstFailure.Load()); first > 0 {
		at := timestamp(g.start.Add(first))
		s.FirstFailureS, s.FirstFailureT = secondsPtr(first), &at
	}
	if g.canary != nil {
		all := g.canary.stats(phaseBefore, phaseClose)
		s.CanaryOKTotal, s.CanaryFailTotal, s.CanaryReconnectsTotal = all.OK, all.Fail, all.Reconnects
		s.CanaryRTTP50, s.CanaryRTTMax = all.RTTP50, all.RTTMax
		if first := time.Duration(g.canary.firstFail.Load()); first > 0 {
			s.CanaryFirstFailS = secondsPtr(first)
		}
		s.CanaryPhases = &canaryPhases{
			Before:  g.canary.stats(phaseBefore, phaseBefore),
			Ramp:    g.canary.stats(phaseRamp, phaseRamp),
			Hold:    g.canary.stats(phaseHold, phaseHold),
			Closing: g.canary.stats(phaseClosing, phaseClosing),
			After:   g.canary.stats(phaseAfter, phaseAfter),
		}
	}
	for i := range s.LateDevices {
		device := &s.LateDevices[i]
		device.ID = g.cfg.lateID(i + 1)
		if i >= len(g.late) {
			continue
		}
		p := g.late[i]
		device.StartedS = secondsPtr(p.startedAt)
		device.probeStats = p.stats(phaseBefore, phaseClose)
		if first := time.Duration(p.firstEcho.Load()); first > 0 {
			device.FirstEchoS = secondsPtr(first - p.startedAt)
			s.LateConnected++
		}
		s.LateOKTotal += device.OK
		s.LateFailTotal += device.Fail
		s.LateReconnectsTotal += device.Reconnects
	}
	r.write(s)
	line, _ := json.Marshal(s)
	fmt.Fprintf(r.status, "summary %s\n", line)
	return s
}

// write appends line to the report. The first failure is kept in err and
// reported on the status writer, and later lines are dropped.
func (r *reporter) write(line any) {
	if r.report == nil || r.err != nil {
		return
	}
	if r.err = r.report.Encode(line); r.err != nil {
		fmt.Fprintln(r.status, "writing report:", r.err)
	}
}

func timestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func seconds(d time.Duration) float64 {
	return math.Round(d.Seconds()*1000) / 1000
}

func secondsPtr(d time.Duration) *float64 {
	s := seconds(d)
	return &s
}

func milliseconds(d time.Duration) *float64 {
	ms := math.Round(float64(d)/float64(time.Millisecond)*1000) / 1000
	return &ms
}

func formatMS(ms *float64) string {
	if ms == nil {
		return "-"
	}
	return fmt.Sprintf("%.1fms", *ms)
}
