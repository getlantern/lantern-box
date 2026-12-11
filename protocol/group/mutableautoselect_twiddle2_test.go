package group

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/stretchr/testify/require"

	lConst "github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
)

// hintedOutbound is an outbound that sets its own probe timeout, as twiddle2
// does in schedule mode.
type hintedOutbound struct {
	*mockOutbound
	hint time.Duration
}

func (h hintedOutbound) ProbeTimeoutHint() time.Duration { return h.hint }

// upstreamOutbound wraps an outbound the way clientcontext's injector does.
type upstreamOutbound struct {
	*mockOutbound
	inner any
}

func (u upstreamOutbound) Upstream() any { return u.inner }

func TestProbeTimeoutHint(t *testing.T) {
	newGroup := func(overrides map[string]uint32) *MutableAutoSelect {
		out, err := NewMutableAutoSelect(context.Background(), nil, log.NewNOPFactory().Logger(), "g",
			option.MutableAutoSelectOutboundOptions{ProbeTimeoutsMs: overrides})
		require.NoError(t, err)
		return out.(*MutableAutoSelect)
	}
	schedule := hintedOutbound{&mockOutbound{typeName: lConst.TypeTwiddle2}, 5 * time.Second}
	sizes := hintedOutbound{&mockOutbound{typeName: lConst.TypeTwiddle2}, 0}

	s := newGroup(nil)
	require.Equal(t, 5*time.Second, s.behaviorOf(schedule).probeTimeout, "a hint replaces the type's default")
	require.Equal(t, defaultProbeTimeout, s.behaviorOf(sizes).probeTimeout, "no hint keeps the type's default")
	require.Equal(t, defaultProbeTimeout, s.behaviorOf(&mockOutbound{typeName: lConst.TypeTwiddle}).probeTimeout)

	wrapped := upstreamOutbound{&mockOutbound{typeName: lConst.TypeTwiddle2}, schedule}
	require.Equal(t, 5*time.Second, s.behaviorOf(wrapped).probeTimeout, "a wrapper must not hide the hint")

	s = newGroup(map[string]uint32{lConst.TypeTwiddle2: 4000})
	require.Equal(t, 4*time.Second, s.behaviorOf(schedule).probeTimeout, "the group's override wins over a hint")
}
