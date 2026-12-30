package group

import (
	"context"
	"net"
	"testing"
	"testing/synctest"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/stretchr/testify/require"
)

func TestSchedulerSkippedCycleDoesNotSignalExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nested, obs := newRetryRig(retryModes[0], t.Context(), map[string]uint16{"ub": 100}, "ub")
		s, _ := newSchedulerTest(t, nested.Tag())
		s.members[nested.Tag()].outbound = nested
		obs["ub"].dial = func(context.Context) (net.Conn, error) { return nil, adapter.ErrProbeSkipped }

		s.runProbeCycle()
		require.False(t, exhausted(s))
		s.runLadder(nested.Tag(), s.networkGeneration.Load())
		require.False(t, exhausted(s))
		require.Zero(t, s.lastLadderAt.Load())

		obs["ub"].dial = denyDial
		s.runLadder(nested.Tag(), s.networkGeneration.Load())
		require.True(t, exhausted(s))
	})
}

func TestSchedulerSkipDoesNotHideFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newSchedulerTest(t, "idle", "failed")
		obs["idle"].dial = func(context.Context) (net.Conn, error) { return nil, adapter.ErrProbeSkipped }
		obs["failed"].dial = denyDial

		s.runProbeCycle()
		require.True(t, exhausted(s))
		s.runProbeCycle()
		require.True(t, exhausted(s), "the first failure is still fresh")
	})
}
