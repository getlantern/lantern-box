package admission

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// meterName is the meter the proxy's other trackers record under.
const meterName = "lantern-box"

// The attributes of the eviction and refusal counters. Both are low
// cardinality: no metric here carries a device ID or an address.
const (
	// reasonKey is why a flow was closed or refused.
	reasonKey attribute.Key = "proxy.admission.reason"
	// enforcedKey is false when the limit was not enforced, so the flow was
	// only counted as one that would have been closed or refused.
	enforcedKey attribute.Key = "proxy.admission.enforced"
)

type reason uint8

const (
	reasonDeviceCap reason = iota
	reasonSourceCap
	reasonAddressCap
	reasonUnidentifiedCap
	reasonAdmissionClosed
	reasonShed
	reasonIdle
	reasonStalled
	reasonReplaced
	reasonReplacedHeaviest
	reasonCount
)

var reasonNames = [reasonCount]string{
	reasonDeviceCap:        "device_cap",
	reasonSourceCap:        "source_cap",
	reasonAddressCap:       "address_cap",
	reasonUnidentifiedCap:  "unidentified_cap",
	reasonAdmissionClosed:  "admission_closed",
	reasonShed:             "shed",
	reasonIdle:             "idle",
	reasonStalled:          "stalled",
	reasonReplaced:         "replaced",
	reasonReplacedHeaviest: "replaced_heaviest",
}

// track is the proxy's experiment track, set by SetTrack.
var track string

// SetTrack makes the metrics of registries created afterwards carry the
// proxy's track as the point attribute "track", the key the proxy's other
// metrics carry it under: the metrics pipeline does not expose the
// "proxy.track" resource attribute as a queryable label.
func SetTrack(name string) {
	track = name
}

func trackAttrs() []attribute.KeyValue {
	if track == "" {
		return nil
	}
	return []attribute.KeyValue{attribute.String("track", track)}
}

// counters holds the eviction and refusal counters with their attribute sets
// built once, so counting builds none.
type counters struct {
	evictions metric.Int64Counter
	refusals  metric.Int64Counter
	options   [reasonCount][2]metric.AddOption // by reason, then enforced
}

func newCounters(meter metric.Meter) counters {
	c := counters{evictions: noop.Int64Counter{}, refusals: noop.Int64Counter{}}
	if m, err := meter.Int64Counter("proxy.admission.evictions",
		metric.WithUnit("{flow}"),
		metric.WithDescription("Open flows closed to hold a per-key cap or to shed load; with proxy.admission.enforced=false, flows that would have been closed")); err == nil {
		c.evictions = m
	}
	if m, err := meter.Int64Counter("proxy.admission.refusals",
		metric.WithUnit("{flow}"),
		metric.WithDescription("New flows refused; with proxy.admission.enforced=false, flows that would have been refused")); err == nil {
		c.refusals = m
	}
	for r := range reasonCount {
		for i, enforced := range [2]bool{false, true} {
			attrs := append(trackAttrs(), reasonKey.String(reasonNames[r]), enforcedKey.Bool(enforced))
			c.options[r][i] = metric.WithAttributeSet(attribute.NewSet(attrs...))
		}
	}
	return c
}

func (c *counters) option(r reason, enforced bool) metric.AddOption {
	if enforced {
		return c.options[r][1]
	}
	return c.options[r][0]
}

func (c *counters) evicted(r reason, enforced bool, n int) {
	if n > 0 {
		c.evictions.Add(context.Background(), int64(n), c.option(r, enforced))
	}
}

func (c *counters) refused(r reason, enforced bool) {
	c.refusals.Add(context.Background(), 1, c.option(r, enforced))
}

// registerGauges reports Stats through observable gauges and returns the
// function that stops it.
func (r *Registry) registerGauges(meter metric.Meter) func() error {
	gauges := []struct {
		name, unit, description string
		value                   func(Stats) int
	}{
		{"proxy.admission.flows", "{flow}", "Open flows, stream and packet", func(s Stats) int { return s.Flows }},
		{"proxy.admission.flows.peak", "{flow}", "Most open flows, stream and packet, since the last collection", func(s Stats) int {
			return int(max(r.peakFlows.Swap(int64(s.Flows)), int64(s.Flows)))
		}},
		{"proxy.admission.key_flows.peak", "{flow}", "Most open flows held by one device, or by one source address in flows that name no device, since the last collection", func(s Stats) int {
			return int(max(r.peakKeyFlows.Swap(int64(s.MaxFlowsOneKey)), int64(s.MaxFlowsOneKey)))
		}},
		{"proxy.admission.packet_flows", "{flow}", "Open packet flows", func(s Stats) int { return s.PacketFlows }},
		{"proxy.admission.devices", "{device}", "Devices with an open flow", func(s Stats) int { return s.Devices }},
		{"proxy.admission.unidentified_flows", "{flow}", "Open flows whose client info names no device, stream and packet", func(s Stats) int { return s.UnidentifiedFlows }},
		{"proxy.admission.sources", "{source}", "Source addresses with an open flow that names no device", func(s Stats) int { return s.Sources }},
		{"proxy.admission.addresses", "{address}", "Source addresses (IPv4 address or IPv6 /64) with an open flow, of a device or not", func(s Stats) int { return s.Addresses }},
		{"proxy.admission.key_flows.max", "{flow}", "Open flows held by the device, or by the source address in flows that name no device, that holds the most", func(s Stats) int { return s.MaxFlowsOneKey }},
		{"proxy.admission.address_flows.max", "{flow}", "Open flows from the source address that has the most, of a device or not", func(s Stats) int { return s.MaxFlowsOneAddress }},
		{"proxy.admission.stalled_flows", "{flow}", "Open flows whose data has had nowhere to go for five seconds or more, a destination or a client that does not read, as the sweep last found them, each within the last ten seconds. Of packet flows only those the router relays through the registry's wrapper, which is not all of them", func(s Stats) int { return s.StalledFlows }},
		{"proxy.admission.closes.pending", "{flow}", "Flows the registry ended whose connections are not closed yet: waiting for a closer or being closed. They are out of every other count", func(Stats) int { return r.closers.pending() }},
	}
	instruments := make([]metric.Int64ObservableGauge, 0, len(gauges))
	observables := make([]metric.Observable, 0, len(gauges))
	values := make([]func(Stats) int, 0, len(gauges))
	for _, g := range gauges {
		instrument, err := meter.Int64ObservableGauge(g.name, metric.WithUnit(g.unit), metric.WithDescription(g.description))
		if err != nil {
			r.warn("admission: creating gauge ", g.name, ": ", err)
			continue
		}
		instruments = append(instruments, instrument)
		observables = append(observables, instrument)
		values = append(values, g.value)
	}
	option := metric.WithAttributeSet(attribute.NewSet(trackAttrs()...))
	registration, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stats := r.Stats()
		for i, instrument := range instruments {
			o.ObserveInt64(instrument, int64(values[i](stats)), option)
		}
		return nil
	}, observables...)
	if err != nil {
		r.warn("admission: registering gauges: ", err)
		return nil
	}
	return registration.Unregister
}
