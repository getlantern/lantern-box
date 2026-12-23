package autoselect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func probeResponderConn() net.Conn {
	return slowProbeResponderConn(0)
}

// newConfirmationTestMUR selects a and suppresses ladder probes.
func newConfirmationTestMUR(t *testing.T, tags ...string) (*MutableAutoSelect, map[string]*grouptest.Outbound) {
	t.Helper()
	s, obs := newTestMUR(t, tags...)
	s.defaultURL = "http://probe.test/"
	s.cfg.ladderCooldown = time.Hour
	s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
	for i, tag := range tags {
		recordSuccess(s, tag, uint32(10*(i+1)))
	}
	s.selections[ledger.TCP].tag.Store("a")
	return s, obs
}

func TestDialContext_FailedConfirmationSwitchesToFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		// Slower than a by more than switchTolerance, so only the gate keeps
		// a from winning back on delay.
		recordSuccess(s, "b", 200)
		var aDials atomic.Int32
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			aDials.Add(1)
			return nil, errors.New("dial timeout")
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			return probeResponderConn(), nil
		}

		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		synctest.Wait()

		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "a failed confirmation twice, so b serves subsequent dials")
		assert.EqualValues(t, 3, aDials.Load(), "the failed dial plus two confirmation probes")
		s.access.Lock()
		departed := s.detector.book.Departed(s.memberEvidenceLocked("a"), ledger.TCP)
		s.access.Unlock()
		assert.True(t, departed, "a failed confirmation is a release for failing")

		conn, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		synctest.Wait()
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "gated a must not win back on delay")
		assert.EqualValues(t, 3, aDials.Load(), "the next dial goes straight to b")
	})
}

func TestDialContext_PassingConfirmationKeepsSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aDials atomic.Int32
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			if aDials.Add(1) == 1 {
				return nil, errors.New("transient dial failure")
			}
			return probeResponderConn(), nil
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			return probeResponderConn(), nil
		}

		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		synctest.Wait()

		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
		assert.False(t, s.hasRecoveryGate("a"))
	})
}

func TestDialContext_UDPFailureDoesNotSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			return nil, errors.New("dial refused")
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			return probeResponderConn(), nil
		}

		conn, err := s.DialContext(context.Background(), "udp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		synctest.Wait()

		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
	})
}

func TestTrySwitchAfterConfirmedFailure(t *testing.T) {
	tests := []struct {
		name  string
		setup func(s *MutableAutoSelect)
		want  string
	}{
		{"validated fallback", func(*MutableAutoSelect) {}, "b"},
		// c outranks b, so only the named fallback's answer picks b.
		{"named fallback answered", func(s *MutableAutoSelect) {
			recordSuccess(s, "c", 5)
			s.noteUserResponse(s.originAt("b", s.detector.networkGeneration.Load()), "tcp", "", time.Now(), time.Now())
		}, "b"},
		{"named fallback never answered", func(s *MutableAutoSelect) { recordSuccess(s, "c", 5) }, "c"},
		{"current selection changed", func(s *MutableAutoSelect) { s.selections[ledger.TCP].tag.Store("c") }, ""},
		{"newer probe passed", func(s *MutableAutoSelect) { seedProbe(s, "a", true, 10) }, ""},
		{"fallback failed its last probe", func(s *MutableAutoSelect) {
			seedProbe(s, "b", false, 0)
		}, "c"},
		{"fallback never probed", func(s *MutableAutoSelect) {
			s.access.Lock()
			delete(s.histories, "b")
			s.access.Unlock()
		}, "c"},
		{"no validated member", func(s *MutableAutoSelect) {
			seedProbe(s, "b", false, 0)
			seedProbe(s, "c", false, 0)
		}, ""},
		{"rate limited", func(s *MutableAutoSelect) {
			s.lastConfirmedFailureSwitch.at, s.lastConfirmedFailureSwitch.selectedTag = time.Now(), "c"
		}, ""},
		{"rate limit expired", func(s *MutableAutoSelect) {
			s.lastConfirmedFailureSwitch.at, s.lastConfirmedFailureSwitch.selectedTag = time.Now().Add(-s.cfg.confirmedFailureSwitchCooldown), "c"
		}, "b"},
		{"replacement fails again", func(s *MutableAutoSelect) {
			s.lastConfirmedFailureSwitch.at, s.lastConfirmedFailureSwitch.selectedTag = time.Now(), "a"
		}, "b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := newConfirmationTestMUR(t, "a", "b", "c")
				seedProbe(s, "a", false, 0)
				tt.setup(s)
				before := loadString(&s.selections[ledger.TCP].tag)
				switchAfterConfirmedFailure(s, "a", "b")

				if tt.want != "" {
					assert.Equal(t, tt.want, loadString(&s.selections[ledger.TCP].tag))
					assert.True(t, s.hasRecoveryGate("a"))
					assert.Equal(t, tt.want, s.lastConfirmedFailureSwitch.selectedTag)
				} else {
					assert.Equal(t, before, loadString(&s.selections[ledger.TCP].tag))
					assert.False(t, s.hasRecoveryGate("a"))
				}
			})
		})
	}
}

func TestRecoveryGate_SelectionAndClearing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.access.Lock()
		s.historyForLocked("a").startRecoveryGate(time.Now())
		s.access.Unlock()

		o, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "b", o.Tag(), "a recovery gate overrides stickiness and lower delay")

		s.access.Lock()
		delete(s.histories, "b")
		b := s.members["b"]
		delete(s.members, "b")
		s.access.Unlock()
		s.selections[ledger.TCP].tag.Store("")
		o, _, err = s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", o.Tag(), "a gated member still serves when nothing else is available")

		s.access.Lock()
		s.members["b"] = b
		s.access.Unlock()
		recordSuccess(s, "b", 200)
		o, _, err = s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "b", o.Tag(), "the gated sticky yields when an ungated member returns")

		time.Sleep(recoveryGateMinDuration - time.Second)
		seedProbe(s, "a", true, 10)
		assert.True(t, s.hasRecoveryGate("a"), "a probe success before the minimum duration does not clear the gate")
		time.Sleep(time.Second)
		seedProbe(s, "a", false, 0)
		assert.True(t, s.hasRecoveryGate("a"), "elapsed time and failed probes do not clear the gate")
		seedProbe(s, "a", true, 10)
		assert.False(t, s.hasRecoveryGate("a"), "a probe success after the minimum duration clears the gate")
		o, _, err = s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", o.Tag(), "a recovered member can win on delay again")
	})
}

func TestRecoveryGate_FallbackDemotionDoesNotRestoreFailedMember(t *testing.T) {
	s, _ := newConfirmationTestMUR(t, "a", "b")
	recordSuccess(s, "b", 200)
	s.recordUserFailure(s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureDial, time.Time{}, "tcp", nil)
	seedProbe(s, "a", false, 0)
	switchAfterConfirmedFailure(s, "a", "b")
	require.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))

	s.hist.userFailureDedupeWindow = 0
	for range s.hist.softFailLimit {
		s.recordUserFailure(s.originAt("b", s.detector.networkGeneration.Load()), adapter.UserFailureStall, time.Time{}, "tcp", nil)
	}
	o, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	assert.Equal(t, "b", o.Tag())
}

func TestSplitHealthyFor_RecoveryGate(t *testing.T) {
	tests := []struct {
		name        string
		aDemote     demoteLevel
		bGated      bool
		bDemote     demoteLevel
		bNetwork    string
		want        string
		wantMembers int
	}{
		{"ungated clean", demoteClean, false, demoteClean, "tcp", "b", 1},
		{"ungated soft", demoteClean, false, demoteSoft, "tcp", "b", 1},
		{"ungated hard, gated usable", demoteClean, false, demoteHard, "tcp", "a", 2},
		{"ungated hard, gated hard", demoteHard, false, demoteHard, "tcp", "b", 1},
		{"all gated", demoteClean, true, demoteSoft, "tcp", "a", 2},
		{"ungated other network", demoteClean, false, demoteClean, "udp", "a", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &MutableAutoSelect{}
			s.initState()
			ranked := []rankedCandidate{
				{outbound: &grouptest.Outbound{Networks: []string{"tcp"}}, tag: "a", hasRecoveryGate: true, demote: tt.aDemote},
				{outbound: &grouptest.Outbound{Networks: []string{tt.bNetwork}}, tag: "b", hasRecoveryGate: tt.bGated, demote: tt.bDemote},
			}
			pool, forNetwork := s.splitHealthyForLocked(ranked, "tcp", time.Now())
			require.NotEmpty(t, pool)
			assert.Equal(t, tt.want, pool[0].tag)
			assert.Len(t, forNetwork, tt.wantMembers)
		})
	}
}

func TestRecoveryGate_HardDemotedFallbackRestoresFailedMember(t *testing.T) {
	s, _ := newConfirmationTestMUR(t, "a", "b")
	recordSuccess(s, "b", 200)
	s.recordUserFailure(s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureDial, time.Time{}, "tcp", nil)
	seedProbe(s, "a", false, 0)
	switchAfterConfirmedFailure(s, "a", "b")
	require.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))

	s.hist.userFailureDedupeWindow = 0
	for range s.hist.consecutiveFailLimit {
		s.recordUserFailure(s.originAt("b", s.detector.networkGeneration.Load()), adapter.UserFailureStall, time.Time{}, "tcp", nil)
	}
	o, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	assert.Equal(t, "a", o.Tag(), "a gated member that is not demoted serves before a hard-demoted fallback")
}

func TestRecoveryGate_FastFailover(t *testing.T) {
	s, _ := newConfirmationTestMUR(t, "a", "b", "c")
	s.historyForLocked("b").startRecoveryGate(time.Now())
	o, _, err := s.selectOutbound("tcp", "a")
	require.NoError(t, err)
	assert.Equal(t, "c", o.Tag())
	assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))

	s.historyForLocked("c").startRecoveryGate(time.Now())
	o, _, err = s.selectOutbound("tcp", "a")
	require.NoError(t, err)
	assert.Equal(t, "b", o.Tag(), "fast failover can use a gated member as a last resort")
}

func TestEarlyConfirmation_ShortLocalClose(t *testing.T) {
	for _, tt := range []struct {
		name          string
		read, probeOK bool
		wantProbes    int32
		wantSelection string
	}{
		{"blackhole", true, false, 2, "b"},
		{"healthy member", true, true, 1, "a"},
		{"write only", false, false, 0, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				var probes atomic.Int32
				obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
					if !adapter.IsProbe(ctx) {
						return blackholeConn(), nil
					}
					probes.Add(1)
					if tt.probeOK {
						return probeResponderConn(), nil
					}
					return nil, errors.New("unreachable")
				}
				obs["b"].Dial = answersIn(0)
				for range 2 {
					conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
					require.NoError(t, err)
					_, err = conn.Write([]byte("request"))
					require.NoError(t, err)
					if tt.read {
						go conn.Read(make([]byte, 1))
					}
					time.Sleep(500 * time.Millisecond)
					require.NoError(t, conn.Close())
					require.NoError(t, conn.Close())
					synctest.Wait()
					if s.Now() != "a" {
						break
					}
				}
				assert.Equal(t, tt.wantProbes, probes.Load())
				assert.Equal(t, tt.wantSelection, s.Now())
				failures, _ := userFailures(s, "a")
				assert.Empty(t, failures)
				assert.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()))
			})
		})
	}
}

func TestDataPlaneFailure_ConfirmsSelection(t *testing.T) {
	tests := []struct {
		name    string
		firstA  func() net.Conn
		probeOK bool
		drive   func(conn net.Conn)
		// wantKind is the charged failure, or "" for none.
		wantKind adapter.UserFailureKind
		switched bool
	}{
		{
			// The early confirmation moves the selection off a before its
			// no-response timer fires, so that is not charged to it.
			name:   "no response, probe fails",
			firstA: blackholeConn,
			drive: func(conn net.Conn) {
				conn.Write([]byte("hello"))
				go io.ReadFull(conn, make([]byte, 1))
				time.Sleep(defaultFirstResponseTimeout)
			},
			switched: true,
		},
		{
			name:     "reset, probe fails",
			firstA:   func() net.Conn { return &grouptest.FailingConn{Err: grouptest.ConnResetErr()} },
			drive:    func(conn net.Conn) { conn.Read(make([]byte, 1)) },
			wantKind: adapter.UserFailureReset,
			switched: true,
		},
		{
			name:     "reset, probe passes",
			firstA:   func() net.Conn { return &grouptest.FailingConn{Err: grouptest.ConnResetErr()} },
			probeOK:  true,
			drive:    func(conn net.Conn) { conn.Read(make([]byte, 1)) },
			wantKind: adapter.UserFailureReset,
			switched: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				var aDials atomic.Int32
				obs["a"].Dial = func(context.Context) (net.Conn, error) {
					if aDials.Add(1) == 1 {
						return tt.firstA(), nil
					}
					if tt.probeOK {
						return probeResponderConn(), nil
					}
					return nil, errors.New("dial timeout")
				}

				conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				defer conn.Close()
				tt.drive(conn)
				synctest.Wait()

				uf, _ := userFailures(s, "a")
				if tt.wantKind == "" {
					require.Empty(t, uf)
				} else {
					require.Len(t, uf, 1)
					assert.Equal(t, tt.wantKind, uf[0].Kind)
				}
				wantDials := 2
				if tt.switched {
					wantDials = 3
				}
				assert.EqualValues(t, wantDials, aDials.Load(), "one user dial plus a confirmation probe, and another after a failure")

				if tt.switched {
					assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))
					assert.True(t, s.hasRecoveryGate("a"))
				} else {
					assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
					assert.False(t, s.hasRecoveryGate("a"))
				}
			})
		})
	}
}

func TestMakeHooks_ConfirmsOnlyPrimaryTCPResetOrNoResponse(t *testing.T) {
	tests := []struct {
		name     string
		network  string
		route    routeKind
		kind     adapter.UserFailureKind
		confirms bool
	}{
		{"tcp reset", "tcp", primaryRoute, adapter.UserFailureReset, true},
		{"tcp no response", "tcp", primaryRoute, adapter.UserFailureNoResponse, true},
		{"tcp stall", "tcp", primaryRoute, adapter.UserFailureStall, false},
		{"udp reset", "udp", primaryRoute, adapter.UserFailureReset, false},
		{"fallback reset", "tcp", fallbackRoute, adapter.UserFailureReset, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.UDP].tag.Store("a")
				var aDials atomic.Int32
				obs["a"].Dial = func(context.Context) (net.Conn, error) {
					aDials.Add(1)
					return nil, errors.New("dial timeout")
				}
				obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }

				s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()).on(tt.route), tt.network).Failure(tt.kind, nil, time.Now())
				synctest.Wait()

				uf, _ := userFailures(s, "a")
				require.Len(t, uf, 1, "every case is a recorded failure")
				if tt.confirms {
					assert.EqualValues(t, 2, aDials.Load(), "two failed confirmation probes")
					assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))
				} else {
					assert.Zero(t, aDials.Load(), "no confirmation probe")
					assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
				}
			})
		})
	}
}

func TestTrySwitchAfterConfirmedFailure_ChoosesValidatedAlternate(t *testing.T) {
	tests := []struct {
		name  string
		setup func(s *MutableAutoSelect)
		want  string
	}{
		{"best validated", func(*MutableAutoSelect) {}, "b"},
		{"skips failed probe", func(s *MutableAutoSelect) { seedProbe(s, "b", false, 0) }, "c"},
		{"skips gated", func(s *MutableAutoSelect) {
			s.access.Lock()
			s.historyForLocked("b").startRecoveryGate(time.Now())
			s.access.Unlock()
		}, "c"},
		{"none validated", func(s *MutableAutoSelect) {
			seedProbe(s, "b", false, 0)
			seedProbe(s, "c", false, 0)
		}, "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := newConfirmationTestMUR(t, "a", "b", "c")
				seedProbe(s, "a", false, 0)
				tt.setup(s)
				switchAfterConfirmedFailure(s, "a", "")
				assert.Equal(t, tt.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func (s *MutableAutoSelect) hasRecoveryGate(tag string) bool {
	s.access.Lock()
	defer s.access.Unlock()
	return !s.histories[tag].recoveryGateStartedAt.IsZero()
}

// blackholeConn accepts writes and never replies.
func blackholeConn() net.Conn {
	client, server := net.Pipe()
	go io.Copy(io.Discard, server)
	return client
}

func TestConfirmation_SwitchesToASoftDemotedMemberWhenEveryCleanOneFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		down := func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["a"].Dial, obs["b"].Dial = down, down
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		for range s.hist.softFailLimit {
			require.True(t, s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
			time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
		}
		s.requestFailureConfirmation(s.originAt("a", generation), "")
		time.Sleep(confirmStrikeWindow)
		synctest.Wait()
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "c is the only member that passes")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "c passing shows the device's network is up")
	})
}

func TestFindProbedReplacement_SoftMemberWaitsForEveryCleanOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		for range s.hist.softFailLimit {
			require.True(t, s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
			time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
		}
		since := time.Now()
		probe := func(tag string) {
			s.access.Lock()
			s.requestProbesLocked([]string{tag}, probeForced, false)
			s.dispatchProbesLocked()
			s.access.Unlock()
			time.Sleep(time.Second)
			synctest.Wait()
		}
		probe("c")
		s.access.Lock()
		now := time.Now()
		assert.Empty(t, s.findProbedReplacementLocked(now, s.replacementPoolLocked(now, "tcp", "a"), since), "b hasn't been probed since")
		s.access.Unlock()
		probe("b")
		s.access.Lock()
		defer s.access.Unlock()
		now = time.Now()
		assert.Equal(t, "c", s.findProbedReplacementLocked(now, s.replacementPoolLocked(now, "tcp", "a"), since), "every clean member failed")
	})
}

func TestConfirmation_NoSwitchToASoftMemberPastRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		// More than switchPenaltyAltFactor times faster than the others, so c
		// stays soft past softFailLimit.
		recordSuccess(s, "c", 2)
		down := func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["a"].Dial, obs["b"].Dial = down, down
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		for range s.hist.softFailLimit + 1 {
			require.True(t, s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
			time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
		}
		s.access.Lock()
		var cDemote demoteLevel
		for _, c := range s.rankLocked(time.Now()) {
			if c.tag == "c" {
				cDemote = c.demote
			}
		}
		s.access.Unlock()
		require.Equal(t, demoteSoft, cDemote)
		s.requestFailureConfirmation(s.originAt("a", generation), "")
		time.Sleep(confirmStrikeWindow)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "applyStickiness would release c past retention at once")
	})
}

// TestConfirmation_SetupBegunBeforeAPauseConfirmsNothing covers each
// confirmation a setup itself requests: one begun before a pause says nothing
// of the selection after the wake, while the same setup with no pause
// confirms it.
func TestConfirmation_SetupBegunBeforeAPauseConfirmsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// answer ends a's setup after setupFor.
		setupFor time.Duration
		answer   func() (net.Conn, error)
	}{
		{"failover", 1200 * time.Millisecond, func() (net.Conn, error) { return nil, errors.New("dial timeout") }},
		{"destination failure", 1200 * time.Millisecond, func() (net.Conn, error) {
			return nil, errors.New("remote error: open connection to example.com:443: refused")
		}},
		{"slow setup", 2 * time.Second, func() (net.Conn, error) { return probeResponderConn(), nil }},
	} {
		for _, paused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paused=%v", tc.name, paused), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, obs := newConfirmationTestMUR(t, "a", "b")
					// Past dataplane.FreshnessWindow, so a's earlier pass doesn't
					// excuse a destination failure.
					time.Sleep(dataplane.FreshnessWindow + time.Second)
					var aProbes atomic.Int32
					obs["a"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
						if dest.Fqdn == "probe.test" {
							aProbes.Add(1)
							return probeResponderConn(), nil
						}
						select {
						case <-time.After(tc.setupFor):
							return tc.answer()
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
					if paused {
						time.AfterFunc(400*time.Millisecond, func() { s.onProbePause(pause.EventDevicePaused) })
						time.AfterFunc(800*time.Millisecond, func() { s.onProbePause(pause.EventDeviceWake) })
					}
					conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{Fqdn: "example.com", Port: 443})
					if err == nil {
						conn.Close()
					}
					synctest.Wait()
					if paused {
						assert.Zero(t, aProbes.Load(), "a setup begun before the pause requests no confirmation")
					} else {
						assert.NotZero(t, aProbes.Load(), "the same setup with no pause confirms a")
					}
				})
			})
		}
	}
}

// TestConfirmation_ChargedFailureBeforeAPauseConfirmsNothing covers a pause and
// wake landing between a charged failure and its confirmation request.
func TestConfirmation_ChargedFailureBeforeAPauseConfirmsNothing(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				for _, o := range obs {
					o.Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				}
				origin := s.originAt("a", s.detector.networkGeneration.Load())
				origin.setupStarted = time.Now()
				time.Sleep(time.Second)
				if paused {
					s.onProbePause(pause.EventDevicePaused)
					time.Sleep(time.Second)
					s.onProbePause(pause.EventDeviceWake)
				}
				s.requestFailureConfirmation(origin, "")
				s.access.Lock()
				confirmed := s.members["a"].confirmSequence
				s.access.Unlock()
				if paused {
					assert.Zero(t, confirmed, "a conn set up before the pause requests no confirmation")
				} else {
					assert.NotZero(t, confirmed, "the same request with no pause confirms a")
				}
			})
		})
	}
}
