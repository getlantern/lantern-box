package autoselect

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
	"github.com/getlantern/lantern-box/tracker/datacap"
)

func TestSilentDestinationRetryWindow(t *testing.T) {
	s, _ := passingProbesGroup(t, "a", "b")
	s.access.Lock()
	defer s.access.Unlock()
	owner := s.ownerLocked("a")
	start := time.Now()
	retry := &tcpRetry{dest: 42, first: start, last: start}
	afterGap := start.Add(dataplane.FreshnessWindow + time.Second)
	for _, reason := range []retryReason{retryFirstResponse, retryFreeze, retryThroughput, retryStalledRead, retryColdTimeout} {
		retry.reason = reason
		require.False(t, s.freshRetryForLocked(owner, retry, afterGap), "reason %d", reason)
	}
	retry.reason = retrySilentDestination
	require.True(t, s.freshRetryForLocked(owner, retry, afterGap))
	require.False(t, s.freshRetryForLocked(owner, retry, start.Add(streakSwitchCooldown+time.Second)))
}

func TestRetryFirstResponse(t *testing.T) {
	for _, mode := range []string{"stalled", "resumed", "no alternate", "new destination", "network change", "not reading", "slow POST", "late method"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, "a", "b")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				if mode == "no alternate" {
					obs["b"].Dial = func(ctx context.Context) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
				}
				dest := metadata.ParseSocksaddr("service.test:443")
				key := destKey(dest)
				o := s.originAt("a", s.detector.networkGeneration.Load())
				o.setupStarted = time.Now()
				if mode != "new destination" {
					s.noteAnswer(o, "tcp", "", key, time.Now(), time.Now())
				}
				time.Sleep(time.Millisecond)
				o.setupStarted = time.Now()
				raw := newScriptedConn()
				conn := s.stream("tcp", dest).wrap(raw, o, nil)
				defer conn.Close()
				writes := []string{"once"}
				if mode == "slow POST" {
					writes = []string{"PO", "ST /submit HTTP/1.1\r\nHost: service.test\r\nContent-Length: 0\r\n\r\n"}
				} else if mode == "late method" {
					writes = []string{"PO"}
				}
				for _, write := range writes {
					_, err := conn.Write([]byte(write))
					require.NoError(t, err)
				}
				if mode != "not reading" {
					go conn.Read(make([]byte, 1))
				}
				synctest.Wait()
				time.Sleep(defaultFirstResponseTimeout + time.Millisecond)
				synctest.Wait()
				require.False(t, channelClosed(raw.closed), "closed before validation window ended")
				switch mode {
				case "late method":
					_, err := conn.Write([]byte("ST /submit HTTP/1.1\r\nHost: service.test\r\n\r\n"))
					require.NoError(t, err)
				case "resumed":
					raw.reads <- scriptedRead{data: []byte("x")}
				case "network change":
					s.access.Lock()
					s.advanceNetworkLocked()
					s.access.Unlock()
				}
				synctest.Wait()
				time.Sleep(streakProbeWait)
				synctest.Wait()
				closed := channelClosed(raw.closed)
				require.Equal(t, mode == "stalled", closed)
				require.Equal(t, "a", s.selected("tcp"))
				_, ok := s.takeTrial("tcp", key+1)
				require.False(t, ok)
				trial, ok := s.takeTrial("tcp", key)
				require.Equal(t, closed, ok)
				if ok {
					require.Equal(t, "b", trial.out.Tag())
					_, ok = s.takeTrial("tcp", key)
					require.False(t, ok)
					s.noteTrialAnswer(trial, "tcp", "", key, time.Now(), time.Now())
					require.Equal(t, "b", s.selected("tcp"))
				}
			})
		})
	}
}

func TestSlowReplyPreservesStalledReadRecovery(t *testing.T) {
	for _, tc := range []struct{ name, host, request string }{
		{"HTTP", "service.test:443", "GET / HTTP/1.1\r\nHost: service.test\r\n\r\n"},
		{"unseen destination", "unseen.test:443", "opaque"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				dest := metadata.ParseSocksaddr("service.test:443")
				key := destKey(dest)
				o := s.originAt("a", s.detector.networkGeneration.Load())
				s.noteAnswer(o, "tcp", "", key, time.Now(), time.Now())
				open := func(host, request string) (*scriptedConn, net.Conn) {
					o.setupStarted = time.Now()
					raw := newScriptedConn()
					conn := s.stream("tcp", metadata.ParseSocksaddr(host)).wrap(raw, o, nil)
					_, err := conn.Write([]byte(request))
					require.NoError(t, err)
					go conn.Read(make([]byte, 1))
					synctest.Wait()
					return raw, conn
				}

				time.Sleep(time.Second)
				slowStart := time.Now()
				raw, conn := open(tc.host, tc.request)
				time.Sleep(14 * time.Second)
				raw.reads <- scriptedRead{data: []byte("x")}
				synctest.Wait()
				conn.Close()
				s.access.Lock()
				probed := s.passedHereSinceLocked("b", slowStart)
				s.access.Unlock()
				require.False(t, probed, "the slow reply triggered a replacement probe")

				time.Sleep(time.Minute)
				stalled, next := open("service.test:443", "opaque")
				defer next.Close()
				time.Sleep(defaultFirstResponseTimeout + streakProbeWait + time.Millisecond)
				synctest.Wait()
				require.True(t, channelClosed(stalled.closed), "the slow reply suppressed recovery for the next stalled read")
				trial, ok := s.takeTrial("tcp", key)
				require.True(t, ok)
				require.Equal(t, "b", trial.out.Tag())
			})
		})
	}
}

func TestRetryShortDeadlines(t *testing.T) {
	for _, mode := range []string{"known", "unknown", "overlap", "answered", "stale trial"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				o := s.originAt("a", s.detector.networkGeneration.Load())
				start := time.Now()
				o.setupStarted = start
				if mode != "unknown" {
					s.noteAnswer(o, "tcp", "", 42, start, start)
				}
				time.Sleep(time.Millisecond)
				start = time.Now()
				s.requestEarlyConfirmation(o)
				synctest.Wait()
				for i := range 3 {
					since := time.Now()
					if mode == "overlap" {
						since = start
					}
					time.Sleep(500 * time.Millisecond)
					s.noteRetry(o, 42, since, time.Now(), retryFirstResponse, 0)
					if mode == "answered" && i == 1 {
						s.noteAnswer(o, "tcp", "", 42, since, time.Now())
					}
					trial, ok := s.takeTrial("tcp", 42)
					require.Equal(t, i == 2 && (mode == "known" || mode == "stale trial"), ok)
					if ok && mode == "stale trial" {
						s.noteAnswer(o, "tcp", "", 42, start, time.Now())
						s.noteTrialAnswer(trial, "tcp", "", 42, time.Now(), time.Now())
						require.Equal(t, "a", s.selected("tcp"))
					}
				}
			})
		})
	}
}

func scriptedTransfer(t *testing.T, conn net.Conn, raw *scriptedConn) ([]byte, func(time.Duration)) {
	buf := make([]byte, 4096)
	return buf, func(delay time.Duration) {
		t.Helper()
		time.AfterFunc(delay, func() { raw.reads <- scriptedRead{data: buf} })
		_, err := conn.Read(buf)
		require.NoError(t, err)
	}
}

func TestRetryTransfer(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		enabled      bool
	}{
		{"default", "{}", false},
		{"disabled", `{"throughput_recovery":false}`, false},
		{"enabled", `{"throughput_recovery":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts option.MutableAutoSelectOutboundOptions
			require.NoError(t, json.Unmarshal([]byte(tc.config), &opts))
			cfg, _ := resolveMutableAutoSelectOptions(opts)
			require.Equal(t, tc.enabled, cfg.throughputRecovery)
			testRetryTransfer(t, cfg)
		})
	}
}

func testRetryTransfer(t *testing.T, cfg mutableAutoSelectConfig) {
	for _, mode := range []string{"idle", "idle before read", "idle after timeout", "blocked", "read timeout", "overlapping reads", "throttled", "steady", "slow consumer", "recovered"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.cfg.dataPlaneProvedRead = cfg.dataPlaneProvedRead
				s.cfg.throughputRecovery = cfg.throughputRecovery
				dest := metadata.ParseSocksaddr("service.test:443")
				o := s.originAt("a", s.detector.networkGeneration.Load())
				o.setupStarted = time.Now()
				raw := newScriptedConn()
				conn := s.stream("tcp", dest).wrap(raw, o, nil)
				_, err := conn.Write([]byte("request"))
				require.NoError(t, err)
				buf, deliver := scriptedTransfer(t, conn, raw)
				for range 4 {
					deliver(50 * time.Millisecond)
				}
				switch mode {
				case "blocked":
					go conn.Read(buf)
					synctest.Wait()
					time.Sleep(5 * time.Second)
				case "read timeout":
					time.AfterFunc(5*time.Second, func() { raw.reads <- scriptedRead{err: context.DeadlineExceeded} })
					_, _ = conn.Read(buf)
				case "idle":
					time.Sleep(5 * time.Second)
				case "idle before read":
					time.Sleep(5 * time.Second)
					go conn.Read(buf)
					synctest.Wait()
					time.Sleep(time.Millisecond)
				case "idle after timeout":
					time.AfterFunc(time.Millisecond, func() { raw.reads <- scriptedRead{err: context.DeadlineExceeded} })
					_, err := conn.Read(buf)
					require.ErrorIs(t, err, context.DeadlineExceeded)
					time.Sleep(5 * time.Second)
				case "overlapping reads":
					go conn.Read(make([]byte, len(buf)))
					synctest.Wait()
					time.Sleep(4 * time.Second)
					go conn.Read(make([]byte, len(buf)))
					synctest.Wait()
					raw.reads <- scriptedRead{data: buf}
					synctest.Wait()
					time.Sleep(time.Second)
				case "slow consumer":
					for range 6 {
						time.Sleep(time.Second)
						deliver(time.Millisecond)
					}
				case "steady":
					for range 24 {
						deliver(time.Second / 4)
					}
				default:
					for range 6 {
						deliver(time.Second)
					}
					if mode == "recovered" {
						for range 96 {
							deliver(time.Second / 16)
						}
					}
				}
				require.False(t, channelClosed(raw.closed), "transfer interrupted")
				require.NoError(t, conn.Close())
				synctest.Wait()
				if mode != "blocked" && mode != "read timeout" {
					require.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()))
				}
				_, ok := s.takeTrial("tcp", destKey(dest))
				want := mode == "blocked" || mode == "read timeout" || mode == "throttled" && cfg.throughputRecovery
				require.Equal(t, want, ok)
			})
		})
	}
}

func TestNoResponseGrace(t *testing.T) {
	now := time.Now()
	for _, kind := range []adapter.UserFailureKind{adapter.UserFailureReset, adapter.UserFailureNoResponse} {
		h := newLocalHistory()
		h.addUserFailure(adapter.UserFailure{At: now, Kind: kind}, ledger.TCP, defaultUserFailureWindow, defaultUserFailureDedupeWindow)
		retry := now.Add(defaultFirstResponseTimeout)
		require.Equal(t, kind == adapter.UserFailureNoResponse, h.withdrawServed(retry.Add(time.Second), retry, ledger.TCP, nil))
	}
}

func TestRetrySkipsUnansweredAlternate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "c")
		o := s.originAt("a", s.detector.networkGeneration.Load())
		o.setupStarted = time.Now()
		for _, tag := range []string{"b", "c"} {
			start := time.Now()
			time.Sleep(dataplane.UnansweredAfter)
			s.noteRetry(o, 42, start, time.Now(), retryFreeze, 16<<10)
			synctest.Wait()
			trial, ok := s.takeTrial("tcp", 42)
			require.True(t, ok)
			require.Equal(t, tag, trial.out.Tag())
			time.Sleep(trialInterval)
		}
	})
}

func TestRetrySameTickSwitchDuringSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		raw := newScriptedConn()
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			s.access.Lock()
			defer s.access.Unlock()
			now := time.Now()
			s.members["a"].outcome = &probeOutcome{url: s.probeURLForLocked("a"), generation: s.detector.networkGeneration.Load(), started: now, completed: now}
			s.switchSelectionLocked("tcp", "a", "b", switchReason{released: true, probesFailed: true})
			return raw, nil
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return newScriptedConn(), nil }
		conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("service.test:443"))
		require.NoError(t, err)
		defer conn.Close()
		require.True(t, channelClosed(raw.closed), "returned a connection through the failed member")
	})
}

func TestRetrySharedDownloadCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b")
		s.cfg.dataPlaneProvedRead = dataplane.DefaultProvedReadBytes
		dest := metadata.ParseSocksaddr("service.test:443")
		o := s.originAt("a", s.detector.networkGeneration.Load())
		o.setupStarted = time.Now()
		raw := newScriptedConn()
		conn := s.stream("tcp", dest).wrap(raw, o, nil)
		_, err := conn.Write([]byte("request"))
		require.NoError(t, err)
		buf := make([]byte, 16<<10)
		raw.reads <- scriptedRead{data: buf}
		_, err = conn.Read(buf)
		require.NoError(t, err)
		bucket := datacap.NewThrottler(16 << 10)
		for range 3 {
			go bucket.WaitWrite(t.Context(), len(buf))
			synctest.Wait()
		}
		next := make(chan time.Duration, 1)
		go func() {
			start := time.Now()
			if bucket.WaitWrite(t.Context(), len(buf)) == nil {
				next <- time.Since(start)
				raw.reads <- scriptedRead{data: buf}
			}
		}()
		go conn.Read(make([]byte, len(buf)))
		synctest.Wait()
		time.Sleep(2500 * time.Millisecond)
		require.NoError(t, conn.Close())
		synctest.Wait()
		require.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()))
		_, ok := s.takeTrial("tcp", destKey(dest))
		require.False(t, ok)
		require.Equal(t, 3*time.Second, <-next)
	})
}

func TestThroughputTrialPromotion(t *testing.T) {
	for _, mode := range []string{"equal", "slower", "faster", "recovered original", "network change", "idle", "burst only"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.cfg.throughputRecovery = true
				dest := metadata.ParseSocksaddr("service.test:443")
				key := destKey(dest)
				o := s.originAt("a", s.detector.networkGeneration.Load())
				o.setupStarted = time.Now()
				s.noteRetry(o, key, time.Now(), time.Now(), retryThroughput, 0)
				synctest.Wait()
				trial, ok := s.takeTrial("tcp", key)
				require.True(t, ok)
				trial.setupStarted = time.Now()
				s.noteTrialSetup(trial)
				raw := newScriptedConn()
				conn := s.stream("tcp", dest).wrap(raw, trial, nil)
				defer conn.Close()
				_, err := conn.Write([]byte("request"))
				require.NoError(t, err)
				_, deliver := scriptedTransfer(t, conn, raw)
				for range 4 {
					deliver(25 * time.Millisecond)
					require.Equal(t, "a", s.selected("tcp"))
				}
				switch mode {
				case "equal":
					for range 6 {
						deliver(time.Second)
					}
				case "slower":
					for range 3 {
						deliver(2 * time.Second)
					}
				case "idle":
					time.Sleep(6 * time.Second)
					deliver(time.Millisecond)
				case "burst only":
					time.Sleep(6 * time.Second)
				default:
					for range 19 {
						deliver(250 * time.Millisecond)
					}
					require.Equal(t, "a", s.selected("tcp"))
					switch mode {
					case "recovered original":
						s.noteAnswer(o, "tcp", "", key, o.setupStarted, time.Now())
					case "network change":
						s.InterfaceUpdated(t.Context())
					}
					deliver(250 * time.Millisecond)
				}
				want := "a"
				if mode == "faster" {
					want = "b"
				}
				require.Equal(t, want, s.selected("tcp"))
				if mode == "equal" {
					conn.Close()
					s.noteAnswer(o, "tcp", "", key, o.setupStarted, time.Now())
					time.Sleep(trialRetryAfter)
					s.noteRetry(o, key, time.Now(), time.Now(), retryThroughput, 0)
					synctest.Wait()
					_, ok = s.takeTrial("tcp", key)
					require.False(t, ok)
				}
			})
		})
	}
}

// reportSlowTransfer begins a conn through tag, sleeps for attempt, then
// reports that its transfer from dest was slow.
func reportSlowTransfer(s *MutableAutoSelect, tag string, dest uint64, attempt time.Duration) {
	o := s.originAt(tag, s.detector.networkGeneration.Load())
	o.setupStarted = time.Now()
	time.Sleep(attempt)
	s.noteRetry(o, dest, time.Now(), time.Now(), retryThroughput, 0)
}

func TestThroughputRetryAfterProbes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attempt time.Duration
		dead    string
		// firstProbeFails makes every alternate fail one probe, then recover.
		firstProbeFails bool
		want            string
	}{
		{name: "short attempts", attempt: 6 * time.Second, want: "b"},
		{name: "long attempts", attempt: 40 * time.Second, want: "b"},
		{name: "best alternate down", attempt: 6 * time.Second, dead: "b", want: "c"},
		{name: "alternates recover", attempt: 6 * time.Second, firstProbeFails: true, want: "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, "a", "b", "c")
				s.access.Lock()
				for i, tag := range []string{"a", "b", "c"} {
					recordSuccess(s, tag, uint32(20*(i+1)))
				}
				s.access.Unlock()
				for tag, ob := range obs {
					failNext := tc.firstProbeFails
					ob.Dial = func(context.Context) (net.Conn, error) {
						if failNext || tag == tc.dead {
							failNext = false
							return nil, errors.New("unreachable")
						}
						return slowProbeResponderConn(360 * time.Millisecond), nil
					}
				}
				retry := func() (connOrigin, bool) {
					reportSlowTransfer(s, "a", 42, tc.attempt)
					time.Sleep(250 * time.Millisecond)
					return s.takeTrial("tcp", 42)
				}
				_, first := retry()
				if tc.firstProbeFails {
					retry()
				}
				trial, second := retry()
				time.Sleep(time.Second)
				if tc.dead == "" && !tc.firstProbeFails {
					require.False(t, first, "both alternates were still being probed")
				}
				require.True(t, second)
				require.Equal(t, tc.want, trial.out.Tag())
			})
		})
	}
}

func TestFreezeTrialNeedsProgress(t *testing.T) {
	for _, mode := range []string{"confirmed", "below minimum", "large repeat", "short transfer", "delayed retry", "another service", "original recovered", "network changed", "late redial", "small writes", "canceled before trial", "canceled during trial"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.cfg.dataPlaneProvedRead = dataplane.DefaultProvedReadBytes
				dest := metadata.ParseSocksaddr("service.test:443")
				key := destKey(dest)
				o := s.originAt("a", s.detector.networkGeneration.Load())
				o.setupStarted = time.Now()
				raw := newScriptedConn()
				c := s.stream("tcp", dest).wrap(raw, o, nil)
				_, err := c.Write([]byte("request"))
				require.NoError(t, err)
				buf, deliver := scriptedTransfer(t, c, raw)
				chunks := 4
				switch mode {
				case "below minimum":
					chunks = 3
				case "large repeat":
					chunks = 16
				}
				for range chunks {
					deliver(50 * time.Millisecond)
					if mode == "small writes" {
						_, err = c.Write(make([]byte, 13))
						require.NoError(t, err)
					}
				}
				go c.Read(buf)
				synctest.Wait()
				time.Sleep(5 * time.Second)
				if mode == "small writes" {
					_, err = c.Write(make([]byte, 24))
					require.NoError(t, err)
				}
				if mode == "another service" {
					s.noteAnswer(o, "tcp", "", key+1, o.setupStarted, time.Now())
				}
				require.NoError(t, c.Close())
				synctest.Wait()
				cancelOther := func() {
					start := time.Now()
					time.Sleep(50 * time.Millisecond)
					s.noteRetry(o, key+1, start, time.Now(), retryFirstResponse, 0)
				}
				if mode == "canceled before trial" {
					cancelOther()
				}
				if mode == "late redial" {
					time.Sleep(4 * time.Second)
				}
				if mode == "delayed retry" {
					time.Sleep(3 * time.Second)
				}
				trial, ok := s.takeTrial("tcp", key)
				if mode == "late redial" || mode == "below minimum" {
					require.False(t, ok)
					require.Equal(t, "a", s.Now())
					return
				}
				require.True(t, ok)
				trial.setupStarted = time.Now()
				alt := newScriptedConn()
				conn := s.stream("tcp", dest).wrap(alt, trial, nil)
				defer conn.Close()
				_, err = conn.Write([]byte("request"))
				require.NoError(t, err)
				if mode == "canceled during trial" {
					cancelOther()
				}
				_, send := scriptedTransfer(t, conn, alt)
				for range chunks {
					send(50 * time.Millisecond)
				}
				require.Equal(t, "a", s.Now())
				switch mode {
				case "original recovered":
					s.noteAnswer(o, "tcp", "", key, o.setupStarted, time.Now())
				case "another service":
					s.noteAnswer(o, "tcp", "", key+1, o.setupStarted, time.Now())
				case "network changed":
					s.InterfaceUpdated(t.Context())
				}
				remaining := 4
				if mode == "large repeat" {
					remaining = 1
				} else if mode == "short transfer" || mode == "delayed retry" {
					remaining = 2
				}
				for range remaining {
					send(50 * time.Millisecond)
				}
				want := "b"
				if mode == "network changed" || mode == "original recovered" {
					want = "a"
				}
				require.Equal(t, want, s.Now())
			})
		})
	}
}

func TestTransferTrialSurvivesAnotherReport(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reason   retryReason
		answered bool
		after    time.Duration
		want     string
	}{
		{"freeze trial", retryFreeze, true, 3 * time.Second, "b"},
		{"throughput trial", retryThroughput, true, 3 * time.Second, "b"},
		{"no reply", retryFreeze, false, 3 * time.Second, "a"},
		{"expired", retryFreeze, true, dataplane.FreshnessWindow + time.Second, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b", "c")
				s.cfg.throughputRecovery = true
				dest := metadata.ParseSocksaddr("service.test:443")
				key := destKey(dest)
				o := s.originAt("a", s.detector.networkGeneration.Load())
				o.setupStarted = time.Now()
				report := func(reason retryReason) {
					now := time.Now()
					s.noteRetry(o, key, now, now, reason, 0)
					synctest.Wait()
				}
				report(tc.reason)
				trial, ok := s.takeTrial("tcp", key)
				require.True(t, ok)
				require.Equal(t, "b", trial.out.Tag())
				s.noteTrialSetup(trial)
				if tc.answered {
					s.noteTrialAnswer(trial, "tcp", "", key, time.Now(), time.Now())
				}
				time.Sleep(tc.after)
				report(retryFreeze)
				s.access.Lock()
				s.finishRetryLocked(trial, time.Now())
				s.access.Unlock()
				require.Equal(t, tc.want, s.Now())
			})
		})
	}
}

func TestThroughputPromotionKeepsPendingRequests(t *testing.T) {
	for _, reason := range []retryReason{retryThroughput, retryFirstResponse} {
		t.Run(fmt.Sprint(reason), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.cfg.throughputRecovery = true
				dest := metadata.ParseSocksaddr("service.test:443")
				var conns []net.Conn
				var raws []*scriptedConn
				for _, request := range []string{"POST / HTTP/1.1\r\n", "opaque request"} {
					o := s.originAt("a", s.detector.networkGeneration.Load())
					o.setupStarted = time.Now()
					raw := newScriptedConn()
					c := s.stream("tcp", metadata.ParseSocksaddr("other.test:443")).wrap(raw, o, nil)
					defer c.Close()
					_, err := c.Write([]byte(request))
					require.NoError(t, err)
					conns, raws = append(conns, c), append(raws, raw)
				}
				time.Sleep(3 * time.Second)
				reportSlowTransfer(s, "a", destKey(dest), 0)
				synctest.Wait()
				trial, ok := s.takeTrial("tcp", destKey(dest))
				require.True(t, ok)
				trial.retry.reason = reason
				s.access.Lock()
				s.finishRetryLocked(trial, time.Now())
				s.access.Unlock()
				synctest.Wait()
				require.Equal(t, "b", s.Now())
				for i, c := range conns {
					select {
					case <-raws[i].closed:
						require.Equal(t, retryFirstResponse, reason)
						continue
					default:
						require.Equal(t, retryThroughput, reason)
					}
					raws[i].reads <- scriptedRead{data: []byte("reply")}
					n, err := c.Read(make([]byte, 5))
					require.NoError(t, err)
					require.Equal(t, 5, n)
				}
			})
		})
	}
}

func TestFreezeTrialsAreBounded(t *testing.T) {
	for _, reset := range []string{"cooldown", "network change"} {
		t.Run(reset, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b", "c", "d")
				const stall = 5 * time.Second
				try := func(dest uint64) bool {
					o := s.originAt("a", s.detector.networkGeneration.Load())
					start := time.Now()
					o.setupStarted = start
					time.Sleep(stall)
					s.noteRetry(o, dest, start, time.Now(), retryFreeze, 16<<10)
					synctest.Wait()
					trial, ok := s.takeTrial("tcp", dest)
					if ok {
						s.retireRetry(trial.retry)
					}
					return ok
				}
				require.True(t, try(42))
				require.True(t, try(43))
				last := time.Now()
				require.False(t, try(42))
				if reset == "cooldown" {
					time.Sleep(time.Until(last.Add(streakSwitchCooldown)) - stall)
				} else {
					s.InterfaceUpdated(t.Context())
					synctest.Wait()
				}
				require.True(t, try(42))
			})
		})
	}
}

func TestPooledResponsesPreserveFreezeTrials(t *testing.T) {
	for _, mode := range []string{"one host", "alternating hosts", "read deadline", "mixed sizes", "long response"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.cfg.dataPlaneProvedRead = dataplane.DefaultProvedReadBytes
				exchange := func(host string, chunks int, idle time.Duration) {
					handshake := 3000
					if mode == "mixed sizes" {
						handshake += 3072
					}
					dest := metadata.ParseSocksaddr(host)
					o := s.originAt("a", s.detector.networkGeneration.Load())
					o.setupStarted = time.Now()
					raw := newScriptedConn()
					c := s.stream("tcp", dest).wrap(raw, o, nil)
					_, err := c.Write(make([]byte, 500))
					require.NoError(t, err)
					raw.reads <- scriptedRead{data: make([]byte, handshake)}
					_, err = c.Read(make([]byte, handshake))
					require.NoError(t, err)
					_, err = c.Write(make([]byte, 256))
					require.NoError(t, err)
					buf, send := scriptedTransfer(t, c, raw)
					delay := 5 * time.Millisecond
					if chunks == 72 {
						delay = 500 * time.Millisecond
					}
					for range chunks {
						send(delay)
					}
					if idle > 0 {
						if mode == "read deadline" && chunks != 4 {
							time.AfterFunc(idle, func() { raw.reads <- scriptedRead{err: context.DeadlineExceeded} })
							_, err = c.Read(buf)
							require.ErrorIs(t, err, context.DeadlineExceeded)
						} else {
							go c.Read(buf)
							synctest.Wait()
							time.Sleep(idle)
						}
					}
					require.NoError(t, c.Close())
					synctest.Wait()
				}
				for i := range 4 {
					host := "service.test:443"
					if mode == "alternating hosts" && i%2 != 0 {
						host = "other.test:443"
					}
					switch mode {
					case "mixed sizes":
						exchange(host, 16, 0)
						exchange(host, 6, 5*time.Second)
						time.Sleep(4 * time.Second)
					case "long response":
						exchange(host, 72, 10*time.Second)
					case "read deadline":
						exchange(host, 16, 5*time.Second)
						time.Sleep(5 * time.Second)
					default:
						exchange(host, 16, 10*time.Second)
					}
					_, ok := s.takeTrial("tcp", destKey(metadata.ParseSocksaddr(host)))
					require.False(t, ok)
					require.Equal(t, "a", s.Now())
				}
				chunks := 4
				switch mode {
				case "alternating hosts":
					chunks = 5
				case "long response":
					chunks = 8
				}
				exchange("download.test:443", chunks, 5*time.Second)
				time.Sleep(time.Second)
				trial, ok := s.takeTrial("tcp", destKey(metadata.ParseSocksaddr("download.test:443")))
				require.True(t, ok)
				require.Equal(t, "b", trial.out.Tag())
			})
		})
	}
}

func TestThroughputTrialSetupFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := passingProbesGroup(t, "a", "b", "c")
		s.cfg.throughputRecovery = true
		dest := metadata.ParseSocksaddr("service.test:443")
		key := destKey(dest)
		report := func() {
			reportSlowTransfer(s, "a", key, 6*time.Second)
			time.Sleep(250 * time.Millisecond)
		}
		conns := make(map[string]*scriptedConn)
		for tag, ob := range obs {
			ob.Dial = func(context.Context) (net.Conn, error) {
				if tag == "b" {
					return nil, errors.New("unreachable")
				}
				conns[tag] = newScriptedConn()
				return conns[tag], nil
			}
		}
		seedProbe(s, "b", true, 20)
		seedProbe(s, "c", true, 30)
		s.access.Lock()
		s.trialsLocked("tcp").lastThroughputProbe = time.Now()
		s.access.Unlock()

		report()
		conn, err := s.DialContext(t.Context(), "tcp", dest)
		require.NoError(t, err)
		require.NotNil(t, conns["a"], "the dial falls back to the selection")
		require.Nil(t, conns["c"])
		conn.Close()

		report()
		conn, err = s.DialContext(t.Context(), "tcp", dest)
		require.NoError(t, err)
		defer conn.Close()
		require.NotNil(t, conns["c"], "a failed setup doesn't hold back the next trial")
		_, err = conn.Write([]byte("request"))
		require.NoError(t, err)
		_, deliver := scriptedTransfer(t, conn, conns["c"])
		for range 4 {
			deliver(25 * time.Millisecond)
		}
		require.Equal(t, "a", s.Now())
		for range 20 {
			deliver(250 * time.Millisecond)
		}
		require.Equal(t, "c", s.Now())
	})
}

func TestThroughputTrialCooldownStart(t *testing.T) {
	for _, mode := range []string{"dialing", "connected", "failed", "network change"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b", "c")
				take := func() (connOrigin, bool) {
					reportSlowTransfer(s, "a", 42, 0)
					synctest.Wait()
					return s.takeTrial("tcp", 42)
				}
				trial, ok := take()
				require.True(t, ok)
				switch mode {
				case "connected":
					s.noteTrialSetup(trial)
					s.retireRetry(trial.retry)
				case "failed":
					s.retireRetry(trial.retry)
				case "network change":
					s.InterfaceUpdated(t.Context())
					synctest.Wait()
					s.noteTrialSetup(trial)
				}
				time.Sleep(trialInterval)
				_, ok = take()
				require.Equal(t, mode == "failed" || mode == "network change", ok)
			})
		})
	}
}

func TestThroughputCooldownSurvivesPromotion(t *testing.T) {
	for _, tc := range []struct {
		name          string
		after         time.Duration
		networkChange bool
		want          bool
	}{
		{"soon after", 11 * time.Second, false, false},
		{"just before expiry", streakSwitchCooldown - time.Second, false, false},
		{"expired", streakSwitchCooldown, false, true},
		{"network change", 11 * time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b", "c")
				slow := func(tag string) (connOrigin, bool) {
					reportSlowTransfer(s, tag, 42, 0)
					synctest.Wait()
					return s.takeTrial("tcp", 42)
				}
				trial, ok := slow("a")
				require.True(t, ok)
				s.noteTrialSetup(trial)
				start := time.Now()
				s.access.Lock()
				s.finishRetryLocked(trial, time.Now())
				s.access.Unlock()
				require.Equal(t, trial.out.Tag(), s.Now())
				time.Sleep(time.Until(start.Add(tc.after)))
				if tc.networkChange {
					s.InterfaceUpdated(t.Context())
					synctest.Wait()
				}
				_, ok = slow(s.Now())
				require.Equal(t, tc.want, ok)
			})
		})
	}
}

func TestThroughputCooldownAfterMemberRemoval(t *testing.T) {
	for _, tc := range []struct {
		removed string
		retries bool
	}{{"a", false}, {"b", true}} {
		t.Run(tc.removed, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, "a", "b", "c", "d")
				s.cfg.throughputRecovery = true
				dest := metadata.ParseSocksaddr("service.test:443")
				slow := func() {
					reportSlowTransfer(s, s.Now(), destKey(dest), 0)
					synctest.Wait()
				}
				slow()
				synctest.Wait()
				removed := false
				for tag, ob := range obs {
					ob.Dial = func(context.Context) (net.Conn, error) {
						if tag == "b" && !removed {
							removed = true
							time.Sleep(100 * time.Millisecond)
							_, err := s.Remove(tc.removed)
							require.NoError(t, err)
						}
						return serviceConn(answerApp), nil
					}
				}
				conn, err := s.DialContext(t.Context(), "tcp", dest)
				require.NoError(t, err)
				defer conn.Close()
				require.True(t, removed)
				require.NoError(t, requestApp(s, "other.test:443", 5*time.Second))
				require.NotEmpty(t, s.Now())
				time.Sleep(11 * time.Second)
				slow()
				time.Sleep(time.Second)
				_, ok := s.takeTrial("tcp", destKey(dest))
				require.Equal(t, tc.retries, ok)
				time.Sleep(time.Minute)
			})
		})
	}
}

// serviceConn hands a connection that starts with "app" to app, and answers a
// probe after 30 ms.
func serviceConn(app func(net.Conn)) net.Conn {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		if first, err := br.Peek(3); err != nil {
			return
		} else if string(first) == "app" {
			br.Discard(3)
			app(server)
			return
		}
		answerProbe(br, server, 30*time.Millisecond)
	}()
	return client
}

func answerApp(c net.Conn) { c.Write([]byte("ok")) }

func silentApp(c net.Conn) { c.Read(make([]byte, 1)) }

func requestApp(s *MutableAutoSelect, host string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := s.DialContext(ctx, "tcp", metadata.ParseSocksaddr(host))
	if err != nil {
		return err
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	c.SetDeadline(deadline)
	if _, err = c.Write([]byte("app")); err != nil {
		return err
	}
	_, err = c.Read(make([]byte, 2))
	return err
}

func TestQuickDisconnects(t *testing.T) {
	closesAfter := func(delay time.Duration) func(net.Conn) {
		return func(net.Conn) { time.Sleep(delay) }
	}
	for _, tc := range []struct {
		name  string
		delay time.Duration
		// broken paths disconnect after delay; dead ones fail every dial, probes included.
		broken, dead string
		hosts        []string
		recovers     bool
		minSwitches  int
		maxSwitches  int
	}{
		{name: "destination down", delay: 100 * time.Millisecond, broken: "abcdefghijkl", maxSwitches: 1},
		{name: "destination down, slower", delay: 2 * time.Second, broken: "abcdefghijkl", maxSwitches: 1},
		{name: "one path broken", delay: 100 * time.Millisecond, broken: "a", recovers: true, minSwitches: 1, maxSwitches: 1},
		{name: "two paths broken", delay: 100 * time.Millisecond, broken: "ab", recovers: true, minSwitches: 2, maxSwitches: 2},
		{name: "two paths dead", delay: 100 * time.Millisecond, broken: "ab", dead: "ab", recovers: true, minSwitches: 1, maxSwitches: 2},
		{name: "two destinations", delay: 100 * time.Millisecond, broken: "ab", hosts: []string{"one.test:443", "two.test:443"}, recovers: true, minSwitches: 2, maxSwitches: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, strings.Split("abcdefghijkl", "")...)
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				down := false
				for tag, ob := range obs {
					ob.Dial = func(context.Context) (net.Conn, error) {
						if down && strings.Contains(tc.dead, tag) {
							return nil, errors.New("unreachable")
						}
						if down && strings.Contains(tc.broken, tag) {
							return serviceConn(closesAfter(tc.delay)), nil
						}
						return serviceConn(answerApp), nil
					}
				}
				hosts := tc.hosts
				if hosts == nil {
					hosts = []string{"service.test:443"}
				}
				for _, host := range hosts {
					require.NoError(t, requestApp(s, host, 5*time.Second))
					time.Sleep(time.Second)
				}
				down = true
				start, last, switches, recovered := time.Now(), s.Now(), 0, time.Duration(0)
				for i := 0; time.Since(start) < 20*time.Second; i++ {
					if err := requestApp(s, hosts[i%len(hosts)], 5*time.Second); err == nil && recovered == 0 {
						recovered = time.Since(start)
					}
					time.Sleep(250 * time.Millisecond)
					if now := s.Now(); now != last {
						switches, last = switches+1, now
					}
				}
				require.Equal(t, tc.recovers, recovered != 0)
				require.LessOrEqual(t, recovered, 5*time.Second)
				require.GreaterOrEqual(t, switches, tc.minSwitches)
				require.LessOrEqual(t, switches, tc.maxSwitches)
				time.Sleep(time.Minute)
			})
		})
	}
}

func TestFailedDestinationRetries(t *testing.T) {
	for _, tc := range []struct {
		exits, recovers string
		// unreachable members fail setup once the destination recovers.
		unreachable string
		// blocked members never connect to the destination once it goes down.
		blocked string
		within  time.Duration
	}{
		{"ab", "a", "", "", 32 * time.Second},
		{"abc", "a", "", "", 32 * time.Second},
		{"abc", "c", "", "", 62 * time.Second},
		{"abc", "c", "a", "", 62 * time.Second},
		{"abcd", "d", "ac", "", 95 * time.Second},
		{"abc", "a", "", "c", 62 * time.Second},
		{"abcd", "a", "", "cd", 92 * time.Second},
		{"abcd", "", "", "", 0},
	} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, strings.Split(tc.exits, "")...)
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				var start time.Time
				var retried atomic.Int32
				for tag, ob := range obs {
					ob.DialTo = func(_ context.Context, dst metadata.Socksaddr) (net.Conn, error) {
						now := time.Now()
						if start.IsZero() || tag == tc.recovers && now.Sub(start) >= 5*time.Second {
							return serviceConn(answerApp), nil
						}
						if strings.Contains(tc.blocked, tag) && dst.Fqdn == "service.test" {
							return nil, errors.New("blocked")
						}
						if strings.Contains(tc.unreachable, tag) && now.Sub(start) >= 5*time.Second {
							return nil, errors.New("unreachable")
						}
						return serviceConn(func(net.Conn) {
							if tag != s.Now() && now.Sub(start) >= 5*time.Second {
								retried.Add(1)
							}
							time.Sleep(100 * time.Millisecond)
						}), nil
					}
				}
				require.NoError(t, requestApp(s, "service.test:443", 5*time.Second))
				time.Sleep(time.Second)
				start = time.Now()
				switches, last, recovered := 0, s.Now(), time.Duration(0)
				for time.Since(start) < 4*time.Minute {
					if requestApp(s, "service.test:443", 5*time.Second) == nil && recovered == 0 {
						recovered = time.Since(start)
						require.Equal(t, tc.recovers, s.Now())
					}
					time.Sleep(250 * time.Millisecond)
					if now := s.Now(); now != last {
						switches, last = switches+1, now
					}
				}
				if tc.recovers == "" {
					require.Zero(t, recovered)
					require.Equal(t, 1, switches)
					require.Contains(t, []int32{7, 8}, retried.Load(), "one retry every 30 seconds")
				} else {
					require.NotZero(t, recovered)
					require.LessOrEqual(t, recovered, tc.within)
					require.Equal(t, 2, switches)
				}
				time.Sleep(time.Minute)
			})
		})
	}
}

func TestSelectPrimaryAfterCancellation(t *testing.T) {
	for _, mode := range []string{"canceled", "closed"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := passingProbesGroup(t, "a", "b")
			s.access.Lock()
			s.clearSelectionLocked("a")
			s.access.Unlock()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := net.ErrClosed
			if mode == "canceled" {
				cancel()
				want = context.Canceled
			} else {
				require.NoError(t, s.Close())
			}
			_, err := s.selectPrimary(ctx, "tcp")
			require.ErrorIs(t, err, want)
			require.Empty(t, s.Now())
		})
	}
}

func TestShortWaitsConfirmDespiteCooldown(t *testing.T) {
	for _, tc := range []struct{ slowFirst, background, known bool }{{}, {slowFirst: true}, {slowFirst: true, background: true}, {slowFirst: true, background: true, known: true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, "a", "b")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				app := answerApp
				obs["a"].Dial = func(context.Context) (net.Conn, error) { return serviceConn(app), nil }
				obs["b"].Dial = func(context.Context) (net.Conn, error) { return serviceConn(answerApp), nil }
				require.NoError(t, requestApp(s, "service.test:443", 5*time.Second))
				if tc.known {
					require.NoError(t, requestApp(s, "background.test:443", 5*time.Second))
				}
				time.Sleep(time.Second)
				if tc.slowFirst {
					app = func(c net.Conn) { time.Sleep(1600 * time.Millisecond); answerApp(c) }
					require.NoError(t, requestApp(s, "other.test:443", 5*time.Second))
				}
				app = silentApp
				start := time.Now()
				for requestApp(s, "service.test:443", 500*time.Millisecond) != nil {
					require.Less(t, time.Since(start), 15*time.Second)
					time.Sleep(100 * time.Millisecond)
					if tc.background {
						require.Error(t, requestApp(s, "background.test:443", 100*time.Millisecond))
					}
					time.Sleep(50 * time.Millisecond)
				}
				require.Equal(t, "b", s.Now())
				time.Sleep(time.Minute)
			})
		})
	}
}

func TestShortWaitsConfirmationBudget(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int32
	}{
		{"one destination", 1}, {"many destinations", 1}, {"answered", 0},
		{"unknown", 0}, {"overlapping", 0}, {"window passed", 2}, {"network change", 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := passingProbesGroup(t, "a", "b")
				for _, dest := range []uint64{1, 2, 3, 4} {
					if tc.mode != "unknown" {
						s.noteAnswer(s.originAt("a", s.detector.networkGeneration.Load()), "tcp", "", dest, time.Now(), time.Now())
					}
				}
				time.Sleep(time.Millisecond)
				var probes atomic.Int32
				obs["a"].Dial = func(context.Context) (net.Conn, error) { probes.Add(1); return probeResponderConn(), nil }
				wait := func(dest uint64) {
					time.Sleep(time.Millisecond)
					o := s.originAt("a", s.detector.networkGeneration.Load())
					start := time.Now()
					o.setupStarted = start
					for i := range 3 {
						if tc.mode != "overlapping" {
							start = time.Now()
						}
						time.Sleep(500 * time.Millisecond)
						s.noteRetry(o, dest, start, time.Now(), retryFirstResponse, 0)
						if tc.mode == "answered" && i == 1 {
							s.noteAnswer(o, "tcp", "", dest, start, time.Now())
						}
						synctest.Wait()
					}
				}
				wait(1)
				switch tc.mode {
				case "many destinations":
					for _, dest := range []uint64{2, 3, 4} {
						wait(dest)
					}
				case "window passed":
					time.Sleep(earlyConfirmCooldown)
					wait(1)
				case "network change":
					s.InterfaceUpdated(t.Context())
					synctest.Wait()
				}
				require.Equal(t, tc.want, probes.Load())
			})
		})
	}
}
