package autoselect

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func TestLocalHistory_RankDelayIsTheLowerQuartile(t *testing.T) {
	now := time.Now()
	h := newLocalHistory()
	h.recordProbeSuccess(90, now)
	assert.EqualValues(t, 90, h.rankDelay, "a single sample is the delay")
	h.recordProbeSuccess(20, now)
	assert.EqualValues(t, 20, h.rankDelay, "of two samples, the slower is taken as noise")
	h.recordProbeSuccess(22, now)
	h.recordProbeSuccess(300, now)
	h.recordProbeSuccess(21, now)
	assert.EqualValues(t, 21, h.rankDelay)
	for range delaySamples {
		h.recordProbeSuccess(100, now)
	}
	assert.EqualValues(t, 100, h.rankDelay, "only the latest samples count")

	earlier := newLocalHistory()
	earlier.recordEarlierNetworkSuccess(10, now)
	assert.EqualValues(t, 10, earlier.rankDelay, "a delay from an earlier network ranks a member with none")
	earlier.recordProbeSuccess(200, now)
	assert.EqualValues(t, 200, earlier.rankDelay, "the first delay on this network replaces it")
	earlier.recordEarlierNetworkSuccess(10, now)
	assert.EqualValues(t, 200, earlier.rankDelay, "nor does it join this network's delays")

	seeded := hydrateLocalHistory(&adapter.TagHistory{LastSuccessDelayMs: 40}, now, time.Minute)
	assert.EqualValues(t, 40, seeded.rankDelay, "a persisted delay seeds the samples")
	seeded.recordProbeSuccess(200, now)
	assert.EqualValues(t, 200, seeded.rankDelay, "the first live delay replaces the persisted one")
	assert.EqualValues(t, 200, seeded.toTagHistory(now, defaultHistoryParams()).LastSuccessDelayMs, "the latest delay is persisted")
}

func TestRank_DemotionUsesLatestDelays(t *testing.T) {
	for _, tt := range []struct {
		name string
		a, b []uint32
		want demoteLevel
	}{
		{"incumbent slowed", []uint32{10, 10, 10, 90, 90}, []uint32{80}, demoteHard},
		{"alternative slowed", []uint32{10}, []uint32{20, 20, 20, 80, 80}, demoteClean},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			now := time.Now()
			for tag, delays := range map[string][]uint32{"a": tt.a, "b": tt.b} {
				for _, ms := range delays {
					s.historyForLocked(tag).recordProbeSuccess(ms, now)
				}
			}
			for range s.hist.consecutiveFailLimit {
				s.historyForLocked("a").recordProbeFailure(now)
			}
			for _, c := range s.rankLocked(now) {
				if c.tag == "a" {
					require.Equal(t, tt.want, c.demote)
					return
				}
			}
			t.Fatal("missing incumbent")
		})
	}
}

func TestApplyStickiness_OneSlowProbeDoesNotSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "b", 100)
		h := s.historyForLocked("a")
		for range 3 {
			h.recordProbeSuccess(20, time.Now())
		}
		s.selections[ledger.TCP].tag.Store("a")
		h.recordProbeSuccess(300, time.Now())
		out, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", out.Tag(), "one slow probe of a member that is usually fast changes no exit")
	})
}

func TestAdvanceNetwork_FirstDelayReplacesTheOldNetworks(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	h := s.historyForLocked("a")
	for range 3 {
		h.recordProbeSuccess(20, time.Now())
	}
	s.access.Lock()
	s.advanceNetworkLocked()
	s.access.Unlock()
	assert.EqualValues(t, 20, h.rankDelay, "the old network's delay ranks a until it is probed")
	h.recordProbeSuccess(200, time.Now())
	assert.EqualValues(t, 200, h.rankDelay, "the first delay on the new network replaces the old network's")
}

func TestScheduler_EarlierNetworksDelayLeavesTheResetPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newLastResortMUR(t)
		s.defaultURL = "http://probe.test/"
		obs["a"].Dial = denyDial
		s.access.Lock()
		recordSuccess(s, "ub", 20)
		s.access.Unlock()
		release := make(chan struct{})
		var dials atomic.Int32
		obs["ub"].Dial = func(context.Context) (net.Conn, error) {
			if dials.Add(1) == 1 {
				<-release
				return slowProbeResponderConn(30 * time.Millisecond), nil
			}
			return slowProbeResponderConn(200 * time.Millisecond), nil
		}
		s.CheckOutbounds()
		synctest.Wait()
		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		close(release)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		forceProbes(s, []string{"ub"})
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 2, dials.Load(), "ub was probed again on the new network")
		s.access.Lock()
		defer s.access.Unlock()
		h, ok := s.peekHistoryLocked("ub")
		require.True(t, ok)
		assert.EqualValues(t, 200, h.rankDelay, "the first delay measured on the new network replaces the old ones")
	})
}

func TestSameProbeEndpoint(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		same bool
	}{
		{"http://probe.test/cb?token=1", "http://probe.test/cb?token=2", true},
		{"http://probe.test/cb", "https://probe.test/cb", false},
		{"http://probe.test/cb", "http://probe.test:8080/cb", false},
		{"http://probe.test/cb", "http://other.test/cb", false},
		{"http://probe.test/a/b", "http://probe.test/a%2Fb", false},
		{"http://probe.test/cb", "http://user:pass@probe.test/cb", false},
	} {
		assert.Equal(t, tt.same, sameProbeEndpoint(tt.a, tt.b), "%s vs %s", tt.a, tt.b)
	}
}

// rankDelayAfterOverride returns b's rank delay once it passes a 100ms probe
// of override, from a seeded 20ms.
func rankDelayAfterOverride(t *testing.T, override string) uint32 {
	t.Helper()
	var delay uint32
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["b"].Dial = answersIn(100 * time.Millisecond)
		s.SetURLOverrides(map[string]string{"b": override})
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		h, ok := s.peekHistoryLocked("b")
		require.True(t, ok)
		delay = h.rankDelay
	})
	return delay
}

func TestSetURLOverrides_NewEndpointsDelaysReplaceTheOldOnes(t *testing.T) {
	assert.EqualValues(t, 100, rankDelayAfterOverride(t, "http://moved.test/"), "b is ranked by its delay to the new server")
	assert.EqualValues(t, 100, rankDelayAfterOverride(t, "http://probe.test/moved"), "b is ranked by its delay to the new path")
}

func TestSetURLOverrides_NewTokenKeepsTheDelays(t *testing.T) {
	assert.EqualValues(t, 20, rankDelayAfterOverride(t, "http://probe.test/?token=2"), "one sample doesn't outweigh b's earlier ones")
}

// newSlotTestMUR returns a group of tags with slots probe slots, whose every
// probe takes a second.
func newSlotTestMUR(t *testing.T, slots int, tags ...string) *MutableAutoSelect {
	t.Helper()
	s, obs := newConfirmationTestMUR(t, tags...)
	s.cfg.probeConcurrency = slots
	for _, ob := range obs {
		ob.Dial = answersIn(time.Second)
	}
	return s
}

// answersIn returns a dial whose probe passes after delay.
func answersIn(delay time.Duration) func(context.Context) (net.Conn, error) {
	return func(context.Context) (net.Conn, error) { return slowProbeResponderConn(delay), nil }
}

// pendingSwitch returns the selection a pending confirmed switch moves off,
// or "".
func pendingSwitch(s *MutableAutoSelect) string {
	s.access.Lock()
	defer s.access.Unlock()
	return s.pendingConfirmedFailure.tag
}

// forceProbes requests each of batches in turn.
func forceProbes(s *MutableAutoSelect, batches ...[]string) {
	s.access.Lock()
	defer s.access.Unlock()
	for _, tags := range batches {
		s.forceProbesLocked(tags...)
	}
}

// probing returns which of tags have a probe in flight.
func probing(s *MutableAutoSelect, tags ...string) []string {
	s.access.Lock()
	defer s.access.Unlock()
	var running []string
	for _, tag := range tags {
		if state := s.members[tag]; state != nil && s.scheduler.inFlightProbes[state.outbound] != nil {
			running = append(running, tag)
		}
	}
	return running
}

func TestDispatch_ForcedProbesTakeSlotsInRequestOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotTestMUR(t, 2, "a", "b", "c", "d")
		forceProbes(s, []string{"d", "c", "b"})
		assert.Equal(t, []string{"c", "d"}, probing(s, "a", "b", "c", "d"), "the first two requested run first, whatever the member order")
	})
}

func TestDispatch_ForcedProbesKeepTheirOrderPastOneQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotTestMUR(t, 1, "a", "b", "c", "d")
		forceProbes(s, []string{"a"}, []string{"c"}, []string{"d", "c"})
		time.Sleep(time.Second + 10*time.Millisecond)
		assert.Equal(t, []string{"d"}, probing(s, "c", "d"), "d, requested ahead of c, takes the next slot though c was queued first")
		time.Sleep(3 * time.Second)
		synctest.Wait()
	})
}

func TestDispatch_OverlappingForcedProbesKeepTheOrderTheyShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotTestMUR(t, 1, "a", "c", "b", "d")
		forceProbes(s, []string{"a"}, []string{"b", "c"}, []string{"c", "d"})
		var started []string
		for range 3 {
			time.Sleep(time.Second + 10*time.Millisecond)
			started = append(started, probing(s, "b", "c", "d")...)
		}
		assert.Equal(t, []string{"b", "c", "d"}, started, "both requests put b before c before d")
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

func TestDispatch_ALaterRequestReordersQueuedProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotTestMUR(t, 1, "a", "b", "c")
		forceProbes(s, []string{"a"}, []string{"c", "b"}, []string{"b", "c"})
		time.Sleep(time.Second + 10*time.Millisecond)
		assert.Equal(t, []string{"b"}, probing(s, "b", "c"), "the latest request puts b ahead of c")
		time.Sleep(3 * time.Second)
		synctest.Wait()
	})
}

func dialAsync(ctx context.Context, s *MutableAutoSelect) <-chan error {
	dialed := make(chan error, 1)
	go func() {
		conn, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		if err == nil {
			conn.Close()
		}
		dialed <- err
	}()
	return dialed
}

// streakOnA gives a, network's selection, a failure streak at its limit and
// returns when it was reached. The probes it starts are left running.
func streakOnA(t *testing.T, s *MutableAutoSelect, network string) time.Time {
	t.Helper()
	generation := s.detector.networkGeneration.Load()
	s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), network, nil)
	time.Sleep(time.Second)
	since := time.Now()
	s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), network, nil)
	return since
}

func TestDialContext_ConfirmedSwitchInCooldownHoldsNoDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
		obs["b"].Dial = answersIn(500 * time.Millisecond)
		obs["c"].Dial = answersIn(100 * time.Millisecond)
		s.access.Lock()
		s.lastConfirmedFailureSwitch.at, s.lastConfirmedFailureSwitch.selectedTag = time.Now(), "c"
		s.access.Unlock()
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, "a", pendingSwitch(s), "the switch off a is pending")
		start := time.Now()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		if err == nil {
			conn.Close()
		}
		assert.Zero(t, time.Since(start), "no probe can let the switch through during the cooldown")
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

// confirmedSwitchCooledOffA makes the switch off a to b pending, held back
// by a cooldown that ends after coolFor.
func confirmedSwitchCooledOffA(t *testing.T, s *MutableAutoSelect, obs map[string]*grouptest.Outbound, coolFor time.Duration) {
	t.Helper()
	obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
	obs["b"].Dial = answersIn(100 * time.Millisecond)
	obs["c"].Dial = answersIn(100 * time.Millisecond)
	s.access.Lock()
	s.lastConfirmedFailureSwitch.at = time.Now().Add(coolFor - s.cfg.confirmedFailureSwitchCooldown)
	s.lastConfirmedFailureSwitch.selectedTag = "c"
	s.access.Unlock()
	s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
	time.Sleep(110 * time.Millisecond)
	synctest.Wait()
	require.Equal(t, "a", pendingSwitch(s), "the cooldown holds back the switch off a")
}

func TestAwaitReplacement_CooledSwitchLandsOnTheFirstDialAfterTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		confirmedSwitchCooledOffA(t, s, obs, confirmStrikeWindow-5*time.Second)
		time.Sleep(confirmStrikeWindow - 4*time.Second)
		require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "nothing but a dial retries the switch")
		require.NoError(t, s.awaitReplacement(context.Background(), "tcp"))
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "the dial lands the switch the cooldown held back")
	})
}

func TestAwaitReplacement_CooledSwitchPastTheStrikeWindowIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		confirmedSwitchCooledOffA(t, s, obs, confirmStrikeWindow+5*time.Second)
		time.Sleep(confirmStrikeWindow + 6*time.Second)
		require.NoError(t, s.awaitReplacement(context.Background(), "tcp"))
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "failures older than confirmStrikeWindow switch nothing")
		assert.Empty(t, pendingSwitch(s), "the switch is dropped")
	})
}

func TestDialContext_WaitingDialGoesAheadOnceAnAnswerEndsTheStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["b"].Dial = answersIn(2 * time.Second)
		obs["c"].Dial = answersIn(2 * time.Second)
		streakOnA(t, s, "tcp")
		obs["a"].Dial = answersIn(0)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		dialed := dialAsync(ctx, s)
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		s.noteAnswer(s.originAt("a", s.detector.networkGeneration.Load()), "tcp", "", 0, time.Now(), time.Now())
		assert.NoError(t, <-dialed, "a, answering again, takes the waiting dial")
		time.Sleep(3 * time.Second)
		synctest.Wait()
	})
}

func TestFirstTCPMissProbesOnlyWithSpareCapacity(t *testing.T) {
	for _, tt := range []struct {
		name  string
		slots int
		busy  bool
		want  []string
	}{
		{"one batch", 2, false, nil},
		{"full", 1, true, []string{"c"}},
		{"spare", 1, false, []string{"b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSlotTestMUR(t, tt.slots, "a", "c", "b")
				recordSuccess(s, "b", 15)
				if tt.busy {
					forceProbes(s, []string{"c"})
				}
				s.recordUserFailure(s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureReset, time.Now(), "tcp", nil)
				assert.Equal(t, tt.want, probing(s, "a", "b", "c"))
				assert.Equal(t, "a", s.Now())
				time.Sleep(2 * time.Second)
				synctest.Wait()
			})
		})
	}
}

func TestFirstTCPMissDoesNotCauseSwitchBackOnOldSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		recordSuccess(s, "b", 100)
		h := s.historyForLocked("a")
		for _, ms := range []uint32{10, 10, 10, 300} {
			h.recordProbeSuccess(ms, time.Now())
		}
		s.recordUserFailure(s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureReset, time.Now(), "tcp", nil)
		for range 4 {
			out, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			require.Equal(t, "b", out.Tag())
		}
	})
}

func TestConfirmedFailure_DialTakesPassedMemberBeforeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = denyDial
		obs["b"].Dial = answersIn(2 * time.Second)
		obs["c"].Dial = answersIn(100 * time.Millisecond)
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		conn, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		if assert.NoError(t, err) {
			conn.Close()
		}
		assert.Equal(t, "c", s.Now())
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

func TestStreak_UsesEarlyPassWithoutAnotherProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "c", "b")
		s.cfg.probeConcurrency = 1
		recordSuccess(s, "b", 15)
		obs["b"].Dial = answersIn(300 * time.Millisecond)
		obs["c"].Dial = answersIn(100 * time.Millisecond)
		streakOnA(t, s, "tcp")
		synctest.Wait()
		assert.Empty(t, probing(s, "b", "c"))
		out, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		require.Equal(t, "b", out.Tag())
	})
}

func TestFirstTCPMiss_PacesSpeculationAcrossSwitches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSlotTestMUR(t, 1, "a", "b", "c")
		miss := func(tag string) {
			s.recordUserFailure(s.originAt(tag, s.detector.networkGeneration.Load()), adapter.UserFailureReset, time.Now(), "tcp", nil)
		}
		miss("a")
		assert.Equal(t, []string{"b"}, probing(s, "b", "c"))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		s.access.Lock()
		s.switchSelectionLocked("tcp", "a", "b", switchReason{})
		s.access.Unlock()
		miss("b")
		assert.Empty(t, probing(s, "a", "c"))
		s.noteAnswer(s.originAt("b", s.detector.networkGeneration.Load()), "tcp", "", 0, time.Now(), time.Now())
		time.Sleep(streakSwitchCooldown)
		miss("b")
		assert.Len(t, probing(s, "a", "c"), 1)
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

func TestTCPStreakOnSuccessiveSelections(t *testing.T) {
	const dest = "service.test:443"
	const other = "other.test:443"
	setup := func(t *testing.T) (*MutableAutoSelect, string, *grouptest.Outbound, func(string, string)) {
		t.Helper()
		s, obs := passingProbesGroup(t, "a", "b", "c")
		generation := s.detector.networkGeneration.Load()
		s.noteUserResponse(s.originAt("a", generation), "tcp", dest, time.Now(), time.Now())
		miss := func(tag, host string) {
			time.Sleep(5 * time.Second)
			start := time.Now()
			time.Sleep(5 * time.Second)
			s.noteUnanswered(s.originAt(tag, generation), "tcp", host, start, start)
			synctest.Wait()
		}
		miss("a", dest)
		forceProbes(s, []string{"a"})
		synctest.Wait()
		miss("a", dest)
		next := selectOutboundTag(t, s, "tcp")
		require.NotEqual(t, "a", next)
		return s, next, obs[next], miss
	}
	t.Run("same destination", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, next, _, miss := setup(t)
			miss(next, dest)
			miss(next, dest)
			until := s.selectionFor("tcp").lastStreakSwitch.Add(streakSwitchCooldown)
			for time.Now().Before(until) {
				require.Equal(t, next, selectOutboundTag(t, s, "tcp"))
				miss(next, dest)
			}
			require.NoError(t, s.awaitReplacement(t.Context(), "tcp"))
			require.NotEqual(t, next, selectOutboundTag(t, s, "tcp"))
		})
	})
	for _, tc := range []struct {
		name, first, second string
		failProbe           bool
	}{
		{"different destination", other, other, false},
		{"mixed destinations", dest, other, false},
		{"failed probe", dest, dest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, next, out, miss := setup(t)
				if tc.failProbe {
					out.Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
				}
				miss(next, tc.first)
				miss(next, tc.second)
				require.NotEqual(t, next, selectOutboundTag(t, s, "tcp"))
			})
		})
	}
	for _, tc := range []struct {
		name               string
		delay              time.Duration
		previouslyAnswered bool
		trialAnswers       bool
	}{
		{name: "third path answers", delay: 55 * time.Second, trialAnswers: true},
		{name: "third path silent"},
		{name: "replacement previously answered", previouslyAnswered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, next, _, miss := setup(t)
				o := s.originAt(next, s.detector.networkGeneration.Load())
				if tc.previouslyAnswered {
					time.Sleep(time.Second)
					s.noteUserResponse(o, "tcp", dest, time.Now(), time.Now())
				}
				miss(next, dest)
				miss(next, dest)
				o.setupStarted = time.Now()
				require.True(t, s.noteSelectionSetup(o, "tcp", true))
				time.Sleep(tc.delay)
				key := destID(dest, 0)
				_, ok := s.takeTrial("tcp", key+1)
				require.False(t, ok)
				trial, ok := s.takeTrial("tcp", key)
				require.Equal(t, !tc.previouslyAnswered, ok)
				require.Equal(t, next, s.Now())
				if !ok {
					return
				}
				require.NotEqual(t, "a", trial.out.Tag())
				require.NotEqual(t, next, trial.out.Tag())
				if !tc.trialAnswers {
					miss(trial.out.Tag(), dest)
					s.retireRetry(trial.retry)
					_, ok = s.takeTrial("tcp", key)
					require.False(t, ok)
					require.Equal(t, next, s.Now())
					return
				}
				opened := time.Now()
				time.Sleep(time.Second)
				s.noteTrialAnswer(trial, "tcp", dest, key, opened, time.Now())
				require.Equal(t, trial.out.Tag(), s.Now())
				s.access.Lock()
				held := s.delayReturnLocked("tcp", "a", time.Now())
				s.access.Unlock()
				require.True(t, held)
			})
		})
	}
}

func TestLatencySwitchStreakCooldown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age      time.Duration
		released bool
		limit    int
	}{
		{"expired", 2 * time.Hour, false, 2},
		{"active", time.Minute, false, 4},
		{"failure release", 2 * time.Hour, true, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b", "c")
				s.selectionFor("tcp").lastStreakSwitch = time.Now()
				time.Sleep(tc.age)
				s.access.Lock()
				s.switchSelectionLocked("tcp", "a", "b", switchReason{released: tc.released})
				s.access.Unlock()
				time.Sleep(time.Millisecond)
				s.noteUserResponse(s.originAt("b", s.detector.networkGeneration.Load()), "tcp", "", time.Now(), time.Now())
				for i := 1; i <= tc.limit; i++ {
					time.Sleep(time.Second)
					chargeTCPReset(s, "b", time.Now())
					synctest.Wait()
					if i < 2 {
						continue
					}
					got := selectOutboundTag(t, s, "tcp")
					if i < tc.limit {
						require.Equal(t, "b", got)
					} else {
						require.NotEqual(t, "b", got)
					}
				}
			})
		})
	}
}

func TestRankWaitBound(t *testing.T) {
	for _, tc := range []struct {
		name            string
		deadline, delay time.Duration
		want            string
		wait            time.Duration
	}{
		{"better passes", time.Second, 200 * time.Millisecond, "b", 90 * time.Millisecond},
		{"better hangs", time.Second, 2 * time.Second, "c", replacementGrace},
		{"short caller", 500 * time.Millisecond, 2 * time.Second, "c", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b", "c")
				obs["a"].Dial = denyDial
				obs["b"].Dial = answersIn(tc.delay)
				obs["c"].Dial = answersIn(100 * time.Millisecond)
				for range s.hist.consecutiveFailLimit {
					seedProbe(s, "a", false, 0)
				}
				require.Equal(t, "a", selectOutboundTag(t, s, "tcp"))
				time.Sleep(110 * time.Millisecond)
				synctest.Wait()
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				o, err := s.selectPrimary(ctx, "tcp")
				require.NoError(t, err)
				require.Equal(t, tc.want, o.out.Tag())
				require.Equal(t, tc.wait, time.Since(start))
				time.Sleep(2 * time.Second)
				synctest.Wait()
			})
		})
	}
}

func replacementOffA(s *MutableAutoSelect, since time.Time) string {
	s.access.Lock()
	defer s.access.Unlock()
	now := time.Now()
	tag := s.findProbedReplacementLocked(now, s.replacementPoolLocked(now, "tcp", "a"), since)
	return tag
}

func TestStreak_ReleaseWaitsForAHigherRankedProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["b"].Dial = answersIn(200 * time.Millisecond)
		obs["c"].Dial = answersIn(100 * time.Millisecond)
		since := streakOnA(t, s, "tcp")
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		s.access.Lock()
		passedC, pendingB := s.passedSinceLocked("c", since), s.probePendingLocked("b")
		s.access.Unlock()
		require.True(t, passedC, "c has passed")
		require.True(t, pendingB, "b's probe is still running")
		assert.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "c's pass waits for b, ranked above it")
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, "b", selectOutboundTag(t, s, "tcp"), "the release lands on the best member that passed")
	})
}

func TestConfirmedFailure_ReplacementWaitsForAHigherRankedProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["b"].Dial = answersIn(200 * time.Millisecond)
		obs["c"].Dial = answersIn(100 * time.Millisecond)
		since := time.Now()
		forceProbes(s, []string{"b", "c"})
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		assert.Empty(t, replacementOffA(s, since), "c's pass waits for b, ranked above it")
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, "b", replacementOffA(s, since), "the replacement is the best member that passed")
	})
}

func TestHardDemotion_ReleaseWaitsForAHigherRankedProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("unreachable") }
		obs["b"].Dial = answersIn(200 * time.Millisecond)
		obs["c"].Dial = answersIn(100 * time.Millisecond)
		for range s.hist.consecutiveFailLimit {
			seedProbe(s, "a", false, 0)
		}
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "c's pass waits for b, ranked above it")
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, "b", selectOutboundTag(t, s, "tcp"), "the release lands on the best member that passed")
	})
}
