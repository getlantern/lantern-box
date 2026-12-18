package adapter

import (
	"context"
	"errors"
)

// ErrProbeSkipped means an idle outbound declined a probe without testing reachability.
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
