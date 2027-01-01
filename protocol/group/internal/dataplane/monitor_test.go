package dataplane

import (
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/quic-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

type dataPlaneHooks = grouptest.MonitorHooks[IOState]

func TestStreamHTTPMethod(t *testing.T) {
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "CONNECT", "OPTIONS", "TRACE", "PATCH"} {
		for split := 1; split <= len(method); split++ {
			var stream Stream
			stream.noteFirstWrite([]byte(method[:split]))
			require.False(t, stream.StartsWithHTTPMethod())
			first := stream.FirstWrite()
			stream.noteFirstWrite([]byte(method[split:] + " / HTTP/1.1\r\n"))
			require.True(t, stream.StartsWithHTTPMethod(), "%s split at %d", method, split)
			require.Equal(t, first, stream.FirstWrite())
		}
	}
	for _, opening := range []string{"GETX ", "POST\x00", "\x16\x03\x01", "xGET ", "POT "} {
		var stream Stream
		for _, b := range []byte(opening + "GET /") {
			stream.noteFirstWrite([]byte{b})
		}
		require.False(t, stream.StartsWithHTTPMethod(), "%q", opening)
	}
}

// partialWriter delivers only the next count in sent from each write and fails
// it; once sent is used up, writes succeed.
type partialWriter struct {
	net.Conn
	sent []int
}

func (c *partialWriter) Write(p []byte) (int, error) {
	if len(c.sent) == 0 {
		return len(p), nil
	}
	n := c.sent[0]
	c.sent = c.sent[1:]
	return n, os.ErrDeadlineExceeded
}

func TestStreamHTTPMethodRetriedWrites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sent    []int
		request string
		chunk   int
		want    bool
	}{
		{"nothing sent", []int{0, 0}, "POST / HTTP/1.1\r\n", 1, true},
		{"part of the method sent", []int{2}, "POST / HTTP/1.1\r\n", 3, true},
		{"past the method", []int{7}, "POST / HTTP/1.1\r\n", 64, true},
		{"not HTTP", []int{0, 2}, "PPOST / HTTP/1.1\r\n", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewStream(&partialWriter{Conn: grouptest.EchoConn{}, sent: tc.sent}, time.Hour, 1, dataPlaneHooks{})
			defer d.Close()
			d.UnansweredAfter = UnansweredAfter
			for rest := []byte(tc.request); len(rest) > 0; {
				n, _ := d.Write(rest[:min(tc.chunk, len(rest))])
				rest = rest[n:]
			}
			require.Equal(t, tc.want, d.StartsWithHTTPMethod())
		})
	}
}

// overtakenWriter holds its first write until released, then fails it with
// nothing sent.
type overtakenWriter struct {
	net.Conn
	writes        atomic.Int32
	held, release chan struct{}
}

func (c *overtakenWriter) Write(p []byte) (int, error) {
	if c.writes.Add(1) > 1 {
		return len(p), nil
	}
	close(c.held)
	<-c.release
	return 0, os.ErrDeadlineExceeded
}

func TestStreamHTTPMethodOverlappingWrites(t *testing.T) {
	conn := &overtakenWriter{Conn: grouptest.EchoConn{}, held: make(chan struct{}), release: make(chan struct{})}
	d := NewStream(conn, time.Hour, 1, dataPlaneHooks{})
	defer d.Close()
	d.UnansweredAfter = UnansweredAfter
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Write([]byte("POST /first HTTP/1.1\r\n"))
	}()
	<-conn.held
	require.True(t, d.StartsWithHTTPMethod(), "a blocked request is recognized")
	_, err := d.Write([]byte("POST /second HTTP/1.1\r\n"))
	require.NoError(t, err)
	close(conn.release)
	<-done
	require.True(t, d.StartsWithHTTPMethod())
}

func refusedErr() error {
	return &net.OpError{Op: "read", Net: "udp", Err: syscall.ECONNREFUSED}
}

func TestDataPlane_QuietReadPolicy(t *testing.T) {
	tests := []struct {
		name    string
		last    string
		quiet   time.Duration
		isRead  bool
		n       int
		proven  bool
		excused bool
	}{
		{"past threshold", "read", 10 * time.Second, true, 0, false, true},
		{"at threshold", "read", ResetQuiet, true, 0, false, true},
		{"under threshold", "read", ResetQuiet - time.Nanosecond, true, 0, false, false},
		{"proven quiet read", "read", 10 * time.Second, true, 0, true, true},
		{"failed write", "read", 10 * time.Second, false, 0, false, false},
		{"bytes with error", "read", 10 * time.Second, true, 8, false, false},
		{"no prior IO", "none", 10 * time.Second, true, 0, false, false},
		{"unanswered write", "write", 10 * time.Second, true, 0, false, false},
		{"recent read", "read", time.Second, true, 0, false, false},
	}
	errs := map[string]error{
		"reset":   fmt.Errorf("vless: %w", grouptest.ConnResetErr()),
		"refused": fmt.Errorf("shadowsocks: %w", refusedErr()),
		"closed":  fmt.Errorf("mux: %w", net.ErrClosed),
	}
	for errName, readErr := range errs {
		for _, tt := range tests {
			t.Run(errName+"/"+tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var w watchdog
					var failures []adapter.UserFailureKind
					var observed IOState
					var activity, observations int
					w.init(time.Hour, DefaultProvedReadBytes, dataPlaneHooks{
						OnFailure:  func(kind adapter.UserFailureKind, _ error) { failures = append(failures, kind) },
						OnActivity: func(time.Time) { activity++ },
						OnError: func(err error, state IOState, excused bool) {
							assert.Same(t, readErr, err)
							assert.Equal(t, tt.excused, excused)
							assert.Equal(t, state, w.snapshotIO(), "diagnostics must run outside the IO lock")
							observed = state
							observations++
						},
					})
					defer w.closeWatchdog()
					if tt.last != "none" {
						n := 48
						if tt.proven {
							n = DefaultProvedReadBytes
						}
						w.noteIO(n, nil, tt.last == "read")
					}
					time.Sleep(tt.quiet)
					before, activityBefore := w.snapshotIO(), activity
					w.noteIO(tt.n, readErr, tt.isRead)
					synctest.Wait()

					assert.Equal(t, 1, observations)
					assert.Equal(t, before, observed, "diagnostics must describe the IO before the error")
					assert.Equal(t, tt.quiet, observed.Quiet)
					assert.Equal(t, tt.proven, observed.Proven)
					assert.Equal(t, before, w.snapshotIO(), "errors must not update IO state")
					assert.Equal(t, activityBefore, activity, "errors must not count as activity")
					assert.Equal(t, !tt.excused, w.fired.Load())
					assert.Equal(t, !tt.excused, w.stalled.Load())
					if tt.excused {
						assert.Empty(t, failures)
					} else {
						assert.Equal(t, []adapter.UserFailureKind{adapter.UserFailureReset}, failures)
					}
				})
			})
		}
	}
}

func TestDataPlane_ExcusedFailureThenLiveResetChargedOnce(t *testing.T) {
	for _, isRead := range []bool{true, false} {
		t.Run(fmt.Sprintf("next-read=%t", isRead), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var failures []adapter.UserFailureKind
				var decisions []bool
				var w watchdog
				w.init(time.Hour, DefaultProvedReadBytes, dataPlaneHooks{
					OnFailure: func(kind adapter.UserFailureKind, _ error) { failures = append(failures, kind) },
					OnError:   func(_ error, _ IOState, excused bool) { decisions = append(decisions, excused) },
				})
				defer w.closeWatchdog()
				w.noteIO(48, nil, true)
				time.Sleep(ResetQuiet)
				w.noteIO(0, grouptest.ConnResetErr(), true)
				require.False(t, w.fired.Load())

				w.noteIO(8, nil, isRead)
				w.noteIO(0, grouptest.ConnResetErr(), true)
				w.noteIO(0, grouptest.ConnResetErr(), true)
				synctest.Wait()
				assert.Equal(t, []adapter.UserFailureKind{adapter.UserFailureReset}, failures)
				assert.Equal(t, []bool{true, false}, decisions)
			})
		})
	}
}

func TestDataPlane_NoDiagnosticsAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var w watchdog
		w.init(time.Hour, 0, dataPlaneHooks{
			OnFailure: func(adapter.UserFailureKind, error) { t.Error("failure after close") },
			OnError:   func(error, IOState, bool) { t.Error("diagnostic after close") },
		})
		w.closeWatchdog()
		w.noteIO(0, net.ErrClosed, true)
		synctest.Wait()
		assert.False(t, w.fired.Load())
	})
}

func TestDataPlane_ConcurrentIO(t *testing.T) {
	var w watchdog
	w.init(time.Hour, DefaultProvedReadBytes, dataPlaneHooks{})
	defer w.closeWatchdog()
	var wg sync.WaitGroup
	for _, isRead := range []bool{true, false} {
		wg.Go(func() {
			for range 1000 {
				w.noteIO(1, nil, isRead)
			}
		})
	}
	for range 1000 {
		assert.GreaterOrEqual(t, w.snapshotIO().Quiet, time.Duration(0))
	}
	wg.Wait()
	assert.True(t, w.snapshotIO().HasIO)
}

func TestDataPlane_ConcurrentFailureClose(t *testing.T) {
	for _, closeEarly := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%t", closeEarly), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Uint32
				var w watchdog
				w.init(time.Hour, 1, dataPlaneHooks{
					OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) },
				})
				defer w.closeWatchdog()
				w.noteIO(1, nil, true)
				w.noteIO(MinUnanswered, nil, false)
				var wg sync.WaitGroup
				for range 20 {
					wg.Go(func() { w.noteIO(0, grouptest.ConnResetErr(), true) })
					wg.Go(w.fireStall)
					if closeEarly {
						wg.Go(func() { w.closeWatchdog() })
					}
				}
				wg.Wait()
				synctest.Wait()
				if closeEarly {
					assert.LessOrEqual(t, calls.Load(), uint32(1))
				} else {
					assert.Equal(t, uint32(1), calls.Load())
				}
				before := calls.Load()
				w.closeWatchdog()
				w.noteIO(0, net.ErrClosed, true)
				synctest.Wait()
				assert.Equal(t, before, calls.Load())
			})
		})
	}
}

func TestDataPlaneStream_QuietReadErrorReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readErr := grouptest.ConnResetErr()
		d := NewStream(&grouptest.FailingConn{FirstN: 48, Err: readErr}, time.Hour,
			DefaultProvedReadBytes, dataPlaneHooks{})
		defer d.Close()
		_, err := d.Read(make([]byte, 64))
		require.NoError(t, err)
		time.Sleep(ResetQuiet)
		_, err = d.Read(make([]byte, 64))
		require.Same(t, readErr, err)
		assert.False(t, d.fired.Load())
	})
}

func TestDataPlane_NoResponse(t *testing.T) {
	const timeout = 10 * time.Second
	tests := []struct {
		name     string
		disabled bool
		run      func(w *watchdog)
		charged  bool
	}{
		{"unanswered write at timeout", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			time.Sleep(timeout)
		}, true},
		{"unanswered write before timeout", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			time.Sleep(timeout - time.Nanosecond)
		}, false},
		{"reply disarms", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			w.noteIO(2, nil, true)
			time.Sleep(2 * timeout)
		}, false},
		{"EOF counts as a reply", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			w.noteIO(0, io.EOF, true)
			time.Sleep(2 * timeout)
		}, false},
		{"read deadline does not charge early", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			w.noteIO(0, os.ErrDeadlineExceeded, true)
			time.Sleep(timeout - time.Nanosecond)
		}, false},
		{"read deadline is not a reply", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			w.noteIO(0, os.ErrDeadlineExceeded, true)
			time.Sleep(timeout)
		}, true},
		{"read deadline before any write stays armed", false, func(w *watchdog) {
			w.noteIO(0, os.ErrDeadlineExceeded, true)
			w.noteIO(8, nil, false)
			time.Sleep(timeout)
		}, true},
		{"close disarms", false, func(w *watchdog) {
			w.noteIO(8, nil, false)
			w.closeWatchdog()
			time.Sleep(2 * timeout)
		}, false},
		{"disabled", true, func(w *watchdog) {
			w.noteIO(8, nil, false)
			w.noteIO(0, os.ErrDeadlineExceeded, true)
			time.Sleep(2 * timeout)
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var failures []adapter.UserFailureKind
				var w watchdog
				w.init(time.Hour, DefaultProvedReadBytes, dataPlaneHooks{
					OnFailure: func(kind adapter.UserFailureKind, _ error) { failures = append(failures, kind) },
				})
				if !tt.disabled {
					w.FirstResponseTimeout = timeout
				}
				defer w.closeWatchdog()
				tt.run(&w)
				synctest.Wait()
				if tt.charged {
					assert.Equal(t, []adapter.UserFailureKind{adapter.UserFailureNoResponse}, failures)
				} else {
					assert.Empty(t, failures)
				}
			})
		})
	}
}

// instantPacketConn sends and receives each datagram at once.
type instantPacketConn struct{ net.PacketConn }

var instantPeer = &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}

func (instantPacketConn) ReadFrom(p []byte) (int, net.Addr, error) { return len(p), instantPeer, nil }

func (instantPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }

func (instantPacketConn) Close() error { return nil }

func TestDataPlaneStream_StallCountsFromTheLastIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = time.Second
		stalledAt := make(chan time.Time, 1)
		d := NewStream(grouptest.EchoConn{}, idle, 1, dataPlaneHooks{OnFailure: func(kind adapter.UserFailureKind, _ error) {
			if kind == adapter.UserFailureStall {
				stalledAt <- time.Now()
			}
		}})
		defer d.Close()
		p := make([]byte, MinUnanswered)
		d.Read(p)
		d.Write(p)
		time.Sleep(idle / 2)
		d.Write(p)
		lastIO := time.Now()

		time.Sleep(2 * idle)
		select {
		case at := <-stalledAt:
			assert.Equal(t, lastIO.Add(idle), at, "a stall is due idle after the last IO, not the one that armed its timer")
		default:
			t.Fatal("a proven conn whose last IO was a write never stalled")
		}
	})
}

func TestDataPlanePacket_ExchangeAfterAnAnsweredOneReportsOnItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const after = time.Second
		type report struct{ at, since time.Time }
		reports := make(chan report, 2)
		d := NewPacket(instantPacketConn{}, time.Hour, 1<<20, dataPlaneHooks{OnUnanswered: func(since time.Time, _ string) {
			reports <- report{time.Now(), since}
		}})
		defer d.Close()
		d.UnansweredAfter = after
		d.UnansweredWhileOpen = true
		p := make([]byte, 1)
		d.WriteTo(p, instantPeer)
		d.ReadFrom(p)
		time.Sleep(after / 2)
		sent := time.Now()
		d.WriteTo(p, instantPeer)

		time.Sleep(2 * after)
		synctest.Wait()
		select {
		case r := <-reports:
			assert.Equal(t, sent, r.since, "the report is for the unanswered exchange")
			assert.Equal(t, sent.Add(after), r.at, "it is due unansweredAfter after its own send")
		default:
			t.Fatal("an exchange left unanswered was never reported")
		}
		assert.Empty(t, reports, "the answered exchange is not reported")
	})
}

func TestDataPlaneStream_NoResponseFollowsASlowResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slowAfter, timeout = time.Second, 5 * time.Second
		slowAt := make(chan time.Time, 1)
		failedAt := make(chan time.Time, 1)
		d := NewStream(grouptest.EchoConn{}, time.Hour, 1, dataPlaneHooks{
			OnSlowResponse: func() { slowAt <- time.Now() },
			OnFailure: func(kind adapter.UserFailureKind, _ error) {
				if kind == adapter.UserFailureNoResponse {
					failedAt <- time.Now()
				}
			},
		})
		defer d.Close()
		d.FirstResponseTimeout = timeout
		d.SlowResponseAfter = slowAfter
		wrote := time.Now()
		d.Write([]byte("x"))

		time.Sleep(2 * timeout)
		synctest.Wait()
		select {
		case at := <-slowAt:
			assert.Equal(t, wrote.Add(slowAfter), at)
		default:
			t.Fatal("no slow response was reported")
		}
		select {
		case at := <-failedAt:
			assert.Equal(t, wrote.Add(timeout), at, "the missing response is still charged when its own timeout passes")
		default:
			t.Fatal("no missing response was charged after the slow one")
		}
	})
}

func TestDataPlaneStream_DelayedIODoesNotRewindTheStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = time.Second
		start := time.Now()
		held, release := make(chan struct{}), make(chan struct{})
		stalledAt := make(chan time.Time, 1)
		d := NewStream(grouptest.EchoConn{}, idle, 1, dataPlaneHooks{
			// Holds the write made at idle/4 between taking its time and
			// recording it.
			OnActivity: func(at time.Time) {
				if at.Sub(start) == idle/4 {
					close(held)
					<-release
				}
			},
			OnFailure: func(kind adapter.UserFailureKind, _ error) {
				if kind == adapter.UserFailureStall {
					stalledAt <- time.Now()
				}
			},
		})
		defer d.Close()
		p := make([]byte, MinUnanswered)
		d.Read(p)
		time.Sleep(idle / 4)
		done := make(chan struct{})
		go func() {
			d.Write(p)
			close(done)
		}()
		<-held
		time.Sleep(idle / 2)
		d.Write(p)
		latest := time.Now()
		close(release)
		<-done

		time.Sleep(2 * idle)
		synctest.Wait()
		select {
		case at := <-stalledAt:
			assert.Equal(t, latest.Add(idle), at, "a stall counts from the latest IO, whichever recorded last")
		default:
			t.Fatal("a proven conn whose last IO was a write never stalled")
		}
	})
}

// TestDataPlane_StallNeedsUnansweredBytes checks that going quiet counts as a
// stall only after enough unanswered writes: an idle keep-alive connection
// whose last write was one small frame, such as an HTTP/2 WINDOW_UPDATE once a
// page has loaded, must not be charged.
func TestDataPlane_StallNeedsUnansweredBytes(t *testing.T) {
	const idle = time.Second
	for _, tc := range []struct {
		name   string
		io     func(w *watchdog)
		stalls bool
	}{
		{"small write after a read", func(w *watchdog) {
			w.noteIO(4096, nil, true)
			w.noteIO(38, nil, false)
		}, false},
		{"writes add up past the threshold", func(w *watchdog) {
			w.noteIO(4096, nil, true)
			for range 4 {
				w.noteIO(MinUnanswered/4, nil, false)
			}
		}, true},
		{"a read answers earlier writes", func(w *watchdog) {
			w.noteIO(4096, nil, true)
			w.noteIO(MinUnanswered, nil, false)
			w.noteIO(100, nil, true)
			w.noteIO(38, nil, false)
		}, false},
		{"last IO a read", func(w *watchdog) {
			w.noteIO(MinUnanswered, nil, false)
			w.noteIO(4096, nil, true)
		}, false},
		{"unanswered pings add up across quiet windows", func(w *watchdog) {
			// A dead tunnel the app keeps pinging, with no reply between.
			w.noteIO(4096, nil, true)
			for range 7 {
				time.Sleep(2 * idle) // a quiet window passes
				synctest.Wait()
				w.noteIO(40, nil, false)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failures := make(chan adapter.UserFailureKind, 8)
				var w watchdog
				w.init(idle, DefaultProvedReadBytes, dataPlaneHooks{
					OnFailure: func(k adapter.UserFailureKind, _ error) { failures <- k },
				})
				defer w.closeWatchdog()
				tc.io(&w)
				time.Sleep(2 * idle)
				synctest.Wait()
				close(failures)
				var got []adapter.UserFailureKind
				for k := range failures {
					got = append(got, k)
				}
				if tc.stalls {
					assert.Equal(t, []adapter.UserFailureKind{adapter.UserFailureStall}, got)
				} else {
					assert.Empty(t, got)
				}
			})
		})
	}
}

func TestDataPlaneStream_DelayedWriteStillCountsAsUnanswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = time.Second
		start := time.Now()
		held, release := make(chan struct{}), make(chan struct{})
		stalled := make(chan struct{}, 1)
		d := NewStream(grouptest.EchoConn{}, idle, 1, dataPlaneHooks{
			// Holds the write made at idle/4 between taking its time and
			// recording it.
			OnActivity: func(at time.Time) {
				if at.Sub(start) == idle/4 {
					close(held)
					<-release
				}
			},
			OnFailure: func(kind adapter.UserFailureKind, _ error) {
				if kind == adapter.UserFailureStall {
					stalled <- struct{}{}
				}
			},
		})
		defer d.Close()
		d.Read(make([]byte, 1))
		time.Sleep(idle / 4)
		done := make(chan struct{})
		go func() {
			d.Write(make([]byte, MinUnanswered/2+1))
			close(done)
		}()
		<-held
		time.Sleep(idle / 4)
		d.Write(make([]byte, MinUnanswered/2))
		close(release)
		<-done

		time.Sleep(2 * idle)
		synctest.Wait()
		assert.Len(t, stalled, 1, "both writes since the last read went unanswered, the delayed one too")
	})
}

func TestDataPlaneStream_HedgeChargesAQuietWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var failures []adapter.UserFailureKind
		writeErr := grouptest.ConnResetErr()
		d := NewStream(&grouptest.FailingConn{FirstN: 48, Err: writeErr, FailWrite: true}, time.Hour,
			DefaultProvedReadBytes, dataPlaneHooks{
				OnFailure: func(kind adapter.UserFailureKind, _ error) { failures = append(failures, kind) },
			})
		defer d.Close()
		_, err := d.Read(make([]byte, 64))
		require.NoError(t, err)
		time.Sleep(ResetQuiet)
		_, err = d.Write([]byte("next request"))
		require.Same(t, writeErr, err)
		synctest.Wait()
		assert.Equal(t, []adapter.UserFailureKind{adapter.UserFailureReset}, failures, "the hedge counts a reset after a reply as a strike")
	})
}

func TestDataPlane_StreamTheServerClosedInOrderIsNoFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		charged bool
	}{
		{"closed in order", &quic.StreamError{StreamID: 4, ErrorCode: 0, Remote: true}, false},
		{"canceled with an error", &quic.StreamError{StreamID: 4, ErrorCode: 1, Remote: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var failures int
				writeErr := fmt.Errorf("hysteria2: %w", tc.err)
				d := NewStream(&grouptest.FailingConn{Err: writeErr, FailWrite: true}, time.Hour,
					DefaultProvedReadBytes, dataPlaneHooks{
						OnFailure: func(adapter.UserFailureKind, error) { failures++ },
					})
				defer d.Close()
				_, err := d.Write([]byte("request"))
				require.Same(t, writeErr, err)
				synctest.Wait()
				assert.Equal(t, tc.charged, failures == 1)
			})
		})
	}
}
