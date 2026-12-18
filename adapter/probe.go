package adapter

import "context"

type probeKey struct{}

// ContextWithProbe marks dials made with ctx as probes: connections that test
// an outbound rather than carry user traffic.
func ContextWithProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, probeKey{}, true)
}

// IsProbe reports whether ctx was marked by [ContextWithProbe].
func IsProbe(ctx context.Context) bool {
	probe, _ := ctx.Value(probeKey{}).(bool)
	return probe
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
