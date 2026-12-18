package adapter

import (
	"context"
	"errors"
)

// ErrProbeSkipped means an idle or retiring outbound yielded no reachability result.
var ErrProbeSkipped = errors.New("probe skipped")

type probeKey struct{}
type probeKind uint8

const (
	backgroundProbe probeKind = iota
	evaluationProbe
)

// ContextWithProbe marks a routine reachability check that can skip idle outbounds.
func ContextWithProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, probeKey{}, backgroundProbe)
}

// ContextWithEvaluationProbe marks an explicit measurement that needs the target even when idle.
func ContextWithEvaluationProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, probeKey{}, evaluationProbe)
}

// IsProbe reports whether the dial measures a route instead of carrying user traffic.
func IsProbe(ctx context.Context) bool {
	_, ok := ctx.Value(probeKey{}).(probeKind)
	return ok
}

// IsBackgroundProbe reports whether the probe may skip an idle outbound.
func IsBackgroundProbe(ctx context.Context) bool {
	return ctx.Value(probeKey{}) == backgroundProbe
}

type untimedDialKey struct{}

// ContextWithUntimedDial marks dials made with ctx as probes whose timing
// leaves the dial out, so an outbound may finish work in the dial that would
// otherwise fall in the timed request.
func ContextWithUntimedDial(ctx context.Context) context.Context {
	return context.WithValue(ContextWithProbe(ctx), untimedDialKey{}, true)
}

// IsUntimedDial reports whether ctx was marked by [ContextWithUntimedDial].
func IsUntimedDial(ctx context.Context) bool {
	untimed, _ := ctx.Value(untimedDialKey{}).(bool)
	return untimed
}
