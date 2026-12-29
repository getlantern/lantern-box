package autoselect

import (
	"context"
	"encoding/json"
	"net"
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

func TestSlowHTTPPreservesStalledReadRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b")
		s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
		dest := metadata.ParseSocksaddr("service.test:443")
		key := destKey(dest)
		o := s.originAt("a", s.detector.networkGeneration.Load())
		s.noteAnswer(o, "tcp", "", key, time.Now(), time.Now())
		open := func(request string) (*scriptedConn, net.Conn) {
			o.setupStarted = time.Now()
			raw := newScriptedConn()
			conn := s.stream("tcp", dest).wrap(raw, o, nil)
			_, err := conn.Write([]byte(request))
			require.NoError(t, err)
			go conn.Read(make([]byte, 1))
			synctest.Wait()
			return raw, conn
		}

		time.Sleep(time.Second)
		httpStart := time.Now()
		raw, conn := open("GET / HTTP/1.1\r\nHost: service.test\r\n\r\n")
		time.Sleep(14 * time.Second)
		raw.reads <- scriptedRead{data: []byte("x")}
		synctest.Wait()
		conn.Close()
		s.access.Lock()
		probed := s.passedHereSinceLocked("b", httpStart)
		s.access.Unlock()
		require.False(t, probed, "HTTP timeout triggered a replacement probe")

		time.Sleep(time.Minute)
		stalled, next := open("opaque")
		defer next.Close()
		time.Sleep(defaultFirstResponseTimeout + streakProbeWait + time.Millisecond)
		synctest.Wait()
		require.True(t, channelClosed(stalled.closed), "slow HTTP reply suppressed recovery for the next stalled read")
		trial, ok := s.takeTrial("tcp", key)
		require.True(t, ok)
		require.Equal(t, "b", trial.out.Tag())
	})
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
