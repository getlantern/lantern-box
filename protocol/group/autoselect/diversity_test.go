package autoselect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func protocolTestGroup(t *testing.T) *MutableAutoSelect {
	t.Helper()
	s, obs := newConfirmationTestMUR(t, "a", "b", "c", "d", "e", "f")
	for _, ob := range obs {
		ob.TypeName = "shadowsocks"
		ob.Dial = answersIn(time.Second)
	}
	obs["e"].TypeName = "hysteria2"
	obs["f"].TypeName = "trojan"
	s.decisions.switchTolerance = defaultSwitchTolerance
	s.decisions.switchTolerancePercent = defaultSwitchTolerancePercent
	for i, tag := range s.tags {
		recordSuccess(s, tag, uint32(80+20*i))
	}
	return s
}

func TestRecoveryProbeDiversity(t *testing.T) {
	for _, tt := range []struct {
		name  string
		slots int
		want  []string
	}{
		{"three slots", 3, []string{"b", "c", "e"}},
		{"two slots", 2, []string{"b", "e"}},
		{"already diverse", 3, []string{"b", "c", "d"}},
		{"failed", 3, []string{"b", "c", "f"}},
		{"gated", 3, []string{"b", "c", "f"}},
		{"last resort", 3, []string{"b", "c", "f"}},
		{"fresh", 3, []string{"b", "c", "f"}},
		{"outage", 3, []string{"b", "c", "d"}},
		{"same protocol", 3, []string{"b", "c", "d"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := protocolTestGroup(t)
				s.cfg.probeConcurrency = tt.slots
				now := time.Now()
				switch tt.name {
				case "already diverse":
					s.members["c"].outbound.(*grouptest.Outbound).TypeName = "trojan"
				case "failed":
					s.historyForLocked("e").recordProbeFailure(now)
				case "gated":
					s.historyForLocked("e").startRecoveryGate(now)
				case "last resort":
					s.members["e"].outbound.(*grouptest.Outbound).TypeName = "unbounded"
				case "fresh":
					s.members["e"].outcome = &probeOutcome{started: now, completed: now, url: s.defaultURL, success: true}
				case "outage":
					s.detector.outageSince = now
				case "same protocol":
					for _, m := range s.members {
						m.outbound.(*grouptest.Outbound).TypeName = "shadowsocks"
					}
				}
				s.access.Lock()
				s.probeTCPReplacementsLocked("a", now)
				var started []string
				for _, a := range s.scheduler.inFlightProbes {
					started = append(started, a.tag)
				}
				s.access.Unlock()
				require.ElementsMatch(t, tt.want, started)
				time.Sleep(3 * time.Second)
				synctest.Wait()
				var probed int
				for tag, m := range s.members {
					if tag != "a" && m.outcome != nil && m.outcome.completed.After(now) {
						probed++
					}
				}
				require.Equal(t, maxReplacementProbes, probed)
			})
		})
	}
}

func TestRecoveryProtocolPreference(t *testing.T) {
	for _, tt := range []struct {
		name  string
		delay uint32
		want  string
	}{
		{"first", 101, "b"}, {"first freeze", 150, "b"}, {"correlated", 180, "e"},
		{"mixed failures", 105, "b"}, {"expired", 180, "b"}, {"old network", 180, "b"},
		{"outage", 105, "b"}, {"recovered", 180, "b"}, {"working peer", 105, "b"},
		{"pending", 105, "b"}, {"different tier", 105, "b"}, {"gated", 105, "b"},
		{"failed", 105, "b"}, {"last resort", 105, "b"}, {"too slow", 301, "b"},
		{"two freezes", 220, "e"}, {"tried two protocols", 110, "f"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := protocolTestGroup(t)
				now := time.Now()
				best := rankedCandidate{tag: "b", outbound: s.members["b"].outbound, delayMs: 100}
				alt := rankedCandidate{tag: "e", outbound: s.members["e"].outbound, delayMs: tt.delay}
				rest := []rankedCandidate{alt}
				failed := func(tag string) {
					s.members[tag].outcome = &probeOutcome{started: now, completed: now, url: s.defaultURL}
				}
				if tt.name != "first" && tt.name != "first freeze" && tt.name != "two freezes" && tt.name != "tried two protocols" {
					failed("c")
				}
				switch tt.name {
				case "first freeze":
					s.members["a"].lastFreeze = now
				case "two freezes":
					s.members["a"].lastFreeze = now
					s.members["c"].lastFreeze = now
					time.Sleep(time.Millisecond)
					s.noteAnswer(s.originAt("c", 0), "tcp", "", 42, now, time.Now())
				case "tried two protocols":
					s.members["e"].recoveryFailure[ledger.TCP] = now
					rest = append(rest, rankedCandidate{tag: "f", outbound: s.members["f"].outbound, delayMs: 165})
				case "mixed failures":
					failed("f")
				case "expired":
					time.Sleep(dataplane.FreshnessWindow + time.Second)
				case "old network":
					s.advanceNetworkLocked()
				case "recovered":
					time.Sleep(time.Millisecond)
					s.noteAnswer(s.originAt("c", 0), "tcp", "", 42, now, time.Now())
				case "outage":
					s.detector.outageSince = now
				case "working peer":
					s.noteAnswer(s.originAt("b", 0), "tcp", "", 42, now, now)
				case "pending":
					s.members["e"].need = probeForced
				case "different tier":
					rest[0].demote = demoteSoft
				case "gated":
					rest[0].hasRecoveryGate = true
				case "failed":
					rest[0].probeFailed = true
				case "last resort":
					rest[0].lastResort = true
				}
				s.access.Lock()
				got := s.recoveryChoiceLocked("a", "tcp", time.Now(), best, rest, nil)
				s.access.Unlock()
				require.Equal(t, tt.want, got.tag)
			})
		})
	}
}

func TestProtocolBiasOnlyOnRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := protocolTestGroup(t)
		recordSuccess(s, "e", 105)
		now := time.Now()
		origin, err := s.selectOrigin("tcp", fallbackRoute, "a")
		require.NoError(t, err)
		require.Equal(t, "b", origin.out.Tag())
		s.members["c"].outcome = &probeOutcome{started: now, completed: now, url: s.defaultURL}
		origin, err = s.selectOrigin("tcp", fallbackRoute, "a")
		require.NoError(t, err)
		require.Equal(t, "e", origin.out.Tag())
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"))
		s.access.Lock()
		for _, tag := range []string{"b", "e"} {
			s.members[tag].outcome = &probeOutcome{started: now, completed: now, url: s.defaultURL, success: true}
		}
		winner := s.findProbedReplacementLocked(now, s.replacementPoolLocked(now, "tcp", "a"), now)
		s.access.Unlock()
		require.Equal(t, "e", winner)
	})
}

func TestRecoveryFallbackRead(t *testing.T) {
	for _, mode := range []string{"blocked", "answered", "unknown destination", "different destination", "unvalidated", "network change", "other traffic", "late read", "outage", "slow GET"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b", "c")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				dest := metadata.ParseSocksaddr("service.test:443")
				key := destKey(dest)
				prior := s.originAt("a", s.detector.networkGeneration.Load())
				if mode != "unknown destination" {
					s.noteAnswer(prior, "tcp", "", key, time.Now(), time.Now())
				}
				for range 2 {
					time.Sleep(time.Millisecond)
					start := time.Now()
					time.Sleep(5 * time.Second)
					s.access.Lock()
					s.recordLocked(ledger.Event{Member: prior.owner(), Net: ledger.TCP, Outcome: ledger.Unanswered, Dest: key, Started: start, Waiting: start, At: time.Now()})
					s.access.Unlock()
				}
				s.access.Lock()
				for _, tag := range []string{"a", "b", "c"} {
					if mode == "unvalidated" && tag == "c" {
						continue
					}
					s.members[tag].outcome = &probeOutcome{started: time.Now(), completed: time.Now(), success: true, url: s.defaultURL, generation: s.detector.networkGeneration.Load()}
				}
				s.switchSelectionLocked("tcp", "a", "b", switchReason{released: true})
				s.access.Unlock()
				if mode == "different destination" {
					dest = metadata.ParseSocksaddr("other.test:443")
				}
				time.Sleep(time.Millisecond)
				o := s.originAt("b", s.detector.networkGeneration.Load())
				o.setupStarted = time.Now()
				raw := newScriptedConn()
				conn := s.stream("tcp", dest).wrap(raw, o, nil)
				defer conn.Close()
				request := "hello"
				if mode == "slow GET" {
					request = "GET / HTTP/1.1\r\nHost: service.test\r\n\r\n"
				}
				_, err := conn.Write([]byte(request))
				require.NoError(t, err)
				if mode == "late read" {
					time.Sleep(dataplane.EarlyConfirmAfter - time.Millisecond)
				}
				go conn.Read(make([]byte, 1))
				synctest.Wait()
				time.Sleep(time.Until(o.setupStarted.Add(dataplane.EarlyConfirmAfter + time.Millisecond)))
				synctest.Wait()
				require.False(t, channelClosed(raw.closed), "fallback closed before its grace period")
				switch mode {
				case "answered":
					raw.reads <- scriptedRead{data: []byte("x")}
				case "network change":
					s.InterfaceUpdated(t.Context())
				case "other traffic":
					s.noteAnswer(o, "tcp", "", key+1, o.setupStarted, time.Now())
				case "outage":
					s.access.Lock()
					s.detector.outageSince = time.Now()
					s.access.Unlock()
				}
				synctest.Wait()
				time.Sleep(fallbackReadGrace)
				synctest.Wait()
				closed := channelClosed(raw.closed)
				require.Equal(t, mode == "blocked", closed)
				require.Equal(t, "b", s.selected("tcp"))
				if mode == "slow GET" {
					_, ok := s.takeTrial("tcp", key)
					require.False(t, ok)
				}
				if closed {
					trial, ok := s.takeTrial("tcp", key)
					require.True(t, ok)
					require.Equal(t, "c", trial.out.Tag())
					_, ok = s.takeTrial("tcp", key)
					require.False(t, ok)
				}
			})
		})
	}
}

func TestRecoveryFailedMemberScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := protocolTestGroup(t)
		now := time.Now()
		s.access.Lock()
		defer s.access.Unlock()
		s.rememberRecoveryFailureLocked("b", "udp", now, now)
		require.False(t, s.failedRecoveryLocked("b", "tcp", s.detector.recoveryCutoffLocked(now)))
		require.True(t, s.failedRecoveryLocked("b", "udp", s.detector.recoveryCutoffLocked(now)))
		s.members["a"].lastFreeze = now
		s.advanceNetworkLocked()
		require.False(t, s.failedRecoveryLocked("b", "udp", s.detector.recoveryCutoffLocked(now)))
		require.False(t, s.failedRecoveryLocked("a", "tcp", s.detector.recoveryCutoffLocked(now)))
	})
}

func TestRecoveryDelayReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := protocolTestGroup(t)
		s.access.Lock()
		s.switchSelectionLocked("tcp", "a", "b", switchReason{released: true})
		s.members["a"].lastFreeze = time.Now()
		s.switchSelectionLocked("tcp", "b", "e", switchReason{released: true})
		s.access.Unlock()
		time.Sleep(dataplane.FreshnessWindow + time.Second)
		s.access.Lock()
		require.True(t, s.delayReturnLocked("tcp", "c", time.Now()))
		require.False(t, s.delayReturnLocked("tcp", "f", time.Now()))
		s.access.Unlock()
		time.Sleep(streakSwitchCooldown)
		s.access.Lock()
		defer s.access.Unlock()
		require.False(t, s.delayReturnLocked("tcp", "c", time.Now()))
	})
}
