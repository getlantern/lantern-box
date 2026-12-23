package autoselect

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/stretchr/testify/require"

	lConst "github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

// hintedOutbound is an outbound that sets its own probe timeout, as twiddle2
// does in schedule mode.
type hintedOutbound struct {
	*grouptest.Outbound
	hint time.Duration
}

func (h hintedOutbound) ProbeTimeoutHint() time.Duration { return h.hint }

// upstreamOutbound wraps an outbound the way clientcontext's injector does.
type upstreamOutbound struct {
	*grouptest.Outbound
	inner any
}

func (u upstreamOutbound) Upstream() any { return u.inner }

func TestProbeTimeoutHint(t *testing.T) {
	newGroup := func(overrides map[string]uint32) *MutableAutoSelect {
		out, err := New(context.Background(), nil, log.NewNOPFactory().Logger(), "g",
			option.MutableAutoSelectOutboundOptions{ProbeTimeoutsMs: overrides})
		require.NoError(t, err)
		return out.(*MutableAutoSelect)
	}
	schedule := hintedOutbound{&grouptest.Outbound{TypeName: lConst.TypeTwiddle2}, 5 * time.Second}
	sizes := hintedOutbound{&grouptest.Outbound{TypeName: lConst.TypeTwiddle2}, 0}

	s := newGroup(nil)
	require.Equal(t, 5*time.Second, s.behaviorOf(schedule).probeTimeout, "a hint replaces the type's default")
	require.Equal(t, defaultProbeTimeout, s.behaviorOf(sizes).probeTimeout, "no hint keeps the type's default")
	require.Equal(t, defaultProbeTimeout, s.behaviorOf(&grouptest.Outbound{TypeName: lConst.TypeTwiddle}).probeTimeout)

	wrapped := upstreamOutbound{&grouptest.Outbound{TypeName: lConst.TypeTwiddle2}, schedule}
	require.Equal(t, 5*time.Second, s.behaviorOf(wrapped).probeTimeout, "a wrapper must not hide the hint")

	s = newGroup(map[string]uint32{lConst.TypeTwiddle2: 4000})
	require.Equal(t, 4*time.Second, s.behaviorOf(schedule).probeTimeout, "the group's override wins over a hint")
}

// TestSchedulerUsesTheProbeTimeoutHint launches real probes through the
// scheduler: the hinted member's dial and watchdog get the hint, the other the
// type's default, and a group override replaces both.
func TestSchedulerUsesTheProbeTimeoutHint(t *testing.T) {
	for _, tc := range []struct {
		name               string
		overrides          map[string]uint32
		wantHinted, wantNo time.Duration
	}{
		{"hint", nil, 5 * time.Second, defaultProbeTimeout},
		{"override", map[string]uint32{lConst.TypeTwiddle2: 4000}, 4 * time.Second, 4 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newSchedulerTest(t, "hinted", "plain")
				s.SetProbeTimeouts(tc.overrides)
				dialDeadline := map[string]time.Duration{}
				var mu sync.Mutex
				for tag, ob := range obs {
					ob.TypeName = lConst.TypeTwiddle2
					ob.Dial = func(ctx context.Context) (net.Conn, error) {
						d, _ := ctx.Deadline()
						mu.Lock()
						dialDeadline[tag] = time.Until(d)
						mu.Unlock()
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				hinted := hintedOutbound{obs["hinted"], 5 * time.Second}
				s.members["hinted"].outbound = hinted
				start := time.Now()
				requestTestProbes(s, []string{"hinted", "plain"}, probeForced)
				synctest.Wait()

				s.access.Lock()
				hintedAttempt, plainAttempt := s.scheduler.inFlightProbes[hinted], s.scheduler.inFlightProbes[obs["plain"]]
				s.access.Unlock()
				require.NotNil(t, hintedAttempt)
				require.NotNil(t, plainAttempt)
				require.Equal(t, probeBound(protocolBehavior{probeTimeout: tc.wantHinted}), hintedAttempt.deadline.Sub(start))
				require.Equal(t, probeBound(protocolBehavior{probeTimeout: tc.wantNo}), plainAttempt.deadline.Sub(start))
				mu.Lock()
				defer mu.Unlock()
				require.Equal(t, tc.wantHinted, dialDeadline["hinted"])
				require.Equal(t, tc.wantNo, dialDeadline["plain"])
			})
		})
	}
}
