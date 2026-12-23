package autoselect

import (
	"context"
	"io"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func TestDialContext_UDPConnectQuietReadExcused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a")
		recordSuccess(s, "a", 10)
		s.cfg.ladderCooldown = time.Hour
		s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
		readErr := &net.OpError{Op: "read", Net: "udp", Err: syscall.ECONNREFUSED}
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			return &grouptest.FailingConn{FirstN: 48, Err: readErr}, nil
		}
		quiet, err := s.DialContext(context.Background(), "udp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer quiet.Close()
		_, err = quiet.Read(make([]byte, 64))
		require.NoError(t, err)
		time.Sleep(dataplane.ResetQuiet)
		_, err = quiet.Read(make([]byte, 64))
		require.Same(t, readErr, err)
		synctest.Wait()
		uf, _ := userFailures(s, "a")
		require.Empty(t, uf)

		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			return &grouptest.FailingConn{Err: readErr}, nil
		}
		live, err := s.DialContext(context.Background(), "udp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer live.Close()
		_, err = live.Read(make([]byte, 8))
		require.Same(t, readErr, err)
		synctest.Wait()
		uf, _ = userFailures(s, "a")
		require.Len(t, uf, 1)
		assert.Equal(t, adapter.UserFailureReset, uf[0].Kind)
	})
}

func TestListenPacket_QuietReadExcused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a")
		recordSuccess(s, "a", 10)
		readErr := grouptest.ConnResetErr()
		raw := newScriptedPacketConn()
		obs["a"].On("ListenPacket").Return(raw, nil)
		pc, err := s.ListenPacket(context.Background(), metadata.Socksaddr{})
		require.NoError(t, err)
		defer pc.Close()
		raw.in <- make([]byte, 48)
		_, _, err = pc.ReadFrom(make([]byte, 48))
		require.NoError(t, err)
		raw.errs <- readErr
		time.Sleep(dataplane.ResetQuiet)
		_, _, err = pc.ReadFrom(make([]byte, 8))
		require.Same(t, readErr, err)

		synctest.Wait()
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf)
	})
}

func TestFirstResponseAfterTimeout(t *testing.T) {
	for _, reply := range []bool{true, false} {
		name := "closed unanswered"
		if reply {
			name = "late reply"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				raw := newScriptedConn()
				o := s.originAt("a", s.detector.networkGeneration.Load())
				conn := s.stream("tcp", metadata.ParseSocksaddr("service.test:443")).wrap(raw, o, nil)
				_, err := conn.Write([]byte("request"))
				require.NoError(t, err)
				time.Sleep(defaultFirstResponseTimeout)
				synctest.Wait()
				require.Len(t, s.history.Load("a").UserFailures, 1)
				require.EqualValues(t, 1, s.streakCountOf("a", ledger.TCP, time.Now()))
				time.Sleep(windowSettle + time.Second)
				failures, _ := userFailures(s, "a")
				require.Len(t, failures, 1)
				want := 1
				if reply {
					raw.reads <- scriptedRead{data: []byte("reply")}
					_, err = conn.Read(make([]byte, 5))
					require.NoError(t, err)
					want = 0
				}
				require.NoError(t, conn.Close())
				synctest.Wait()
				failures, _ = userFailures(s, "a")
				require.Len(t, failures, want)
				require.Len(t, s.history.Load("a").UserFailures, want)
				require.EqualValues(t, want, s.streakCountOf("a", ledger.TCP, time.Now()))
			})
		})
	}
}

func TestFirstResponseWithdrawalIsStreamSpecific(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a")
		o := s.originAt("a", s.detector.networkGeneration.Load())
		first, second := s.makeHooks(o, "tcp"), s.makeHooks(o, "tcp")
		first.destKey, second.destKey = 42, 42
		time.Sleep(defaultFirstResponseTimeout)
		first.Failure(adapter.UserFailureNoResponse, nil, time.Now())
		second.Failure(adapter.UserFailureNoResponse, nil, time.Now())
		synctest.Wait()
		failures, _ := userFailures(s, "a")
		require.Len(t, failures, 2)
		time.Sleep(time.Second)
		first.Response(time.Now(), "")
		failures, _ = userFailures(s, "a")
		require.Len(t, failures, 1)
		require.EqualValues(t, 1, s.streakCountOf("a", ledger.TCP, time.Now()))
		second.Response(time.Now(), "")
		require.Empty(t, s.history.Load("a").UserFailures)
		require.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()))
	})
}

func TestFirstResponseBeforeTimeoutReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a")
		r := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
		time.Sleep(defaultFirstResponseTimeout)
		timeout := time.Now()
		time.Sleep(time.Millisecond)
		r.Response(time.Now(), "")
		r.Failure(adapter.UserFailureNoResponse, nil, timeout)
		failures, _ := userFailures(s, "a")
		require.Empty(t, failures)
		require.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()))
	})
}

func TestFirstResponsePreservesDeduplicatedReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a")
		o := s.originAt("a", s.detector.networkGeneration.Load())
		r := s.makeHooks(o, "tcp")
		time.Sleep(defaultFirstResponseTimeout)
		r.Failure(adapter.UserFailureNoResponse, nil, time.Now())
		synctest.Wait()
		time.Sleep(time.Second)
		chargeTCPReset(s, "a", time.Now())
		synctest.Wait()
		require.Equal(t, adapter.UserFailureNoResponse, s.history.Load("a").UserFailures[0].Kind)
		time.Sleep(windowSettle + time.Second)
		failures, _ := userFailures(s, "a")
		require.Len(t, failures, 2)
		s.historyForLocked("a").recordProbeFailure(time.Now())
		r.Response(time.Now(), "")
		saved := s.history.Load("a")
		require.Len(t, saved.UserFailures, 1)
		require.Equal(t, adapter.UserFailureReset, saved.UserFailures[0].Kind)
		require.EqualValues(t, 1, saved.ConsecutiveFailures)
		require.EqualValues(t, 1, s.streakCountOf("a", ledger.TCP, time.Now()))
	})
}

func TestDialContext_NoResponseChargedOnTCPOnly(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newTestMUR(t, "a")
				recordSuccess(s, "a", 10)
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				s.cfg.ladderCooldown = time.Hour
				s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
				obs["a"].Dial = func(context.Context) (net.Conn, error) {
					return blackholeConn(), nil
				}
				conn, err := s.DialContext(context.Background(), network, metadata.Socksaddr{})
				require.NoError(t, err)
				defer conn.Close()

				_, err = conn.Write([]byte("CLIENTINFO2 {}"))
				require.NoError(t, err)
				go io.ReadFull(conn, make([]byte, 2))
				time.Sleep(defaultFirstResponseTimeout)
				synctest.Wait()

				uf, _ := userFailures(s, "a")
				if network == "tcp" {
					require.Len(t, uf, 1)
					assert.Equal(t, adapter.UserFailureNoResponse, uf[0].Kind)
				} else {
					assert.Empty(t, uf)
				}
			})
		})
	}
}

func TestDataPlaneStream_CloseWhileAwaitingFirstReply(t *testing.T) {
	for _, tt := range []struct {
		name  string
		wait  time.Duration
		reply scriptedRead
		want  int32
	}{
		{"read timeout", 500 * time.Millisecond, scriptedRead{err: os.ErrDeadlineExceeded}, 1},
		{"answered", 500 * time.Millisecond, scriptedRead{data: []byte("ok")}, 0},
		{"timer and close coincide", dataplane.EarlyConfirmAfter, scriptedRead{err: os.ErrDeadlineExceeded}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var confirmations atomic.Int32
				c := newScriptedConn()
				d := dataplane.NewStream(c, time.Hour, 1, dataPlaneHooks{
					OnSlowResponse: func() { confirmations.Add(1) },
				})
				d.FirstResponseTimeout = defaultFirstResponseTimeout
				d.SlowResponseAfter = dataplane.EarlyConfirmAfter
				d.UnansweredAfter = dataplane.UnansweredAfter
				_, err := d.Write([]byte("request"))
				require.NoError(t, err)
				time.AfterFunc(tt.wait, func() { c.reads <- tt.reply })
				_, err = d.Read(make([]byte, 8))
				require.ErrorIs(t, err, tt.reply.err)
				require.NoError(t, d.Close())
				synctest.Wait()
				assert.Equal(t, tt.want, confirmations.Load())
			})
		})
	}
}

func TestDialContext_QuietWriteExcused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a")
		recordSuccess(s, "a", 10)
		s.cfg.ladderCooldown = time.Hour
		s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
		writeErr := grouptest.ConnResetErr()
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			return &grouptest.FailingConn{FirstN: 48, Err: writeErr, FailWrite: true}, nil
		}
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		_, err = conn.Read(make([]byte, 64))
		require.NoError(t, err)
		// The far end closed the conn while it was idle.
		time.Sleep(dataplane.ResetQuiet)
		_, err = conn.Write([]byte("next request"))
		require.Same(t, writeErr, err)
		conn.Close()
		synctest.Wait()
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf)
		s.access.Lock()
		streak := s.streakLocked("a", "tcp")
		s.access.Unlock()
		assert.Zero(t, streak.Count, "closing the conn the far end ended is no miss")
	})
}

type dataPlaneHooks = grouptest.MonitorHooks[dataplane.IOState]
