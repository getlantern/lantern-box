package autoselect

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/quic-go"
	"github.com/sagernet/sing-box/log"
	tun "github.com/sagernet/sing-tun"
	F "github.com/sagernet/sing/common/format"
	"github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	lConst "github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func selectOutboundTag(t *testing.T, s *MutableAutoSelect, network string) string {
	t.Helper()
	out, _, err := s.selectOutbound(network, "")
	require.NoError(t, err)
	return out.Tag()
}

func suspectTestOutage(s *MutableAutoSelect) {
	s.access.Lock()
	s.suspectOutageLocked(time.Now())
	s.access.Unlock()
}

func TestDialContext_ExpiredContextSkipsAlternate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var bDials atomic.Int32
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			bDials.Add(1)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return probeResponderConn(), nil
		}
		// Shorter than dataplane.EarlyConfirmAfter, so the deadline ends the dial
		// before a confirmation could.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.Error(t, err)
		synctest.Wait()

		assert.Zero(t, bDials.Load(), "no alternate is dialed with the caller's spent context")
		failures, _ := userFailures(s, "b")
		assert.Empty(t, failures, "the alternate is not charged for the caller's deadline")
	})
}

// slowProbeResponderConn answers one probe request after delay.
func slowProbeResponderConn(delay time.Duration) net.Conn {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		answerProbe(bufio.NewReader(server), server, delay)
	}()
	return client
}

// answerProbe answers the probe request on r after delay.
func answerProbe(r *bufio.Reader, w io.Writer, delay time.Duration) {
	req, err := http.ReadRequest(r)
	if err != nil {
		return
	}
	io.Copy(io.Discard, req.Body)
	time.Sleep(delay)
	io.WriteString(w, "HTTP/1.1 204 No Content\r\nContent-Length: 0\r\n\r\n")
}

// scriptedConn accepts every write and returns reads queued on reads.
type scriptedConn struct {
	net.Conn
	reads     chan scriptedRead
	closed    chan struct{}
	closeOnce sync.Once
	writeErr  error
}

type scriptedRead struct {
	data []byte
	err  error
}

func newScriptedConn() *scriptedConn {
	return &scriptedConn{reads: make(chan scriptedRead, 4), closed: make(chan struct{})}
}

func (c *scriptedConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(p), nil
}

func (c *scriptedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *scriptedConn) Read(p []byte) (int, error) {
	select {
	case r := <-c.reads:
		return copy(p, r.data), r.err
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func TestDataPlaneStream_Unanswered(t *testing.T) {
	type step func(d *dataplane.Stream, c *scriptedConn)
	write := func(d *dataplane.Stream, _ *scriptedConn) { d.Write([]byte("request")) }
	wait := func(dur time.Duration) step {
		return func(*dataplane.Stream, *scriptedConn) { time.Sleep(dur) }
	}
	reply := func(d *dataplane.Stream, c *scriptedConn) {
		c.reads <- scriptedRead{data: []byte("reply")}
		d.Read(make([]byte, 8))
	}
	eof := func(d *dataplane.Stream, c *scriptedConn) {
		c.reads <- scriptedRead{err: io.EOF}
		d.Read(make([]byte, 8))
	}
	closeConn := func(d *dataplane.Stream, _ *scriptedConn) { d.Close() }
	inOrder := &quic.StreamError{StreamID: 4, ErrorCode: 0, Remote: true}
	closedInOrder := func(d *dataplane.Stream, c *scriptedConn) {
		c.reads <- scriptedRead{err: inOrder}
		d.Read(make([]byte, 8))
	}
	writeClosedInOrder := func(d *dataplane.Stream, c *scriptedConn) {
		c.writeErr = inOrder
		d.Write([]byte("request"))
	}

	tests := []struct {
		name       string
		steps      []step
		unanswered int32
		answered   int32
	}{
		{"closed after waiting", []step{write, wait(3 * time.Second), closeConn}, 1, 0},
		{"closed before unansweredAfter", []step{write, wait(time.Second), closeConn}, 0, 0},
		{"closed right after a reply", []step{write, reply, closeConn}, 0, 1},
		{"closed after a reply and a quiet wait", []step{write, reply, wait(3 * time.Second), closeConn}, 0, 1},
		{"closed after a reply and a wait past the stall boundary", []step{write, reply, wait(time.Hour + time.Second), closeConn}, 0, 1},
		{"closed after a reply and a long wait within the stall boundary", []step{write, reply, wait(90 * time.Second), closeConn}, 0, 1},
		{"closed after a reply, a write and a quiet wait", []step{write, reply, write, wait(3 * time.Second), closeConn}, 1, 1},
		{"closed after a reply and a short wait", []step{write, reply, wait(time.Second), closeConn}, 0, 1},
		{"closed without writing", []step{wait(3 * time.Second), closeConn}, 0, 0},
		{"EOF before a reply", []step{write, eof, closeConn}, 1, 0},
		{"EOF after a reply", []step{write, reply, eof, closeConn}, 0, 1},
		{"EOF after a reply, then a quiet wait", []step{write, reply, eof, wait(3 * time.Second), closeConn}, 0, 1},
		{"closed in order before a reply", []step{write, closedInOrder, closeConn}, 1, 0},
		{"closed in order after a reply, then a quiet wait", []step{write, reply, closedInOrder, wait(3 * time.Second), closeConn}, 0, 1},
		{"closed in order on a write after a reply and a quiet wait", []step{write, reply, wait(3 * time.Second), writeClosedInOrder, closeConn}, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var unanswered, answered, failures atomic.Int32
				c := newScriptedConn()
				d := dataplane.NewStream(c, time.Hour, 1, dataPlaneHooks{
					OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
					OnResponse:   func(time.Time, string) { answered.Add(1) },
					OnFailure:    func(adapter.UserFailureKind, error) { failures.Add(1) },
				})
				d.FirstResponseTimeout = 10 * time.Second
				d.UnansweredAfter = 2 * time.Second
				for _, s := range tt.steps {
					s(d, c)
				}
				synctest.Wait()
				assert.Equal(t, tt.unanswered, unanswered.Load(), "unanswered reports")
				assert.Equal(t, tt.answered, answered.Load(), "responses")
				assert.Zero(t, failures.Load(), "an unanswered conn is not a window failure")
			})
		})
	}
}

func TestRecordUserFailure_FailureStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a")
		origin := s.originAt("a", s.detector.networkGeneration.Load())
		at := time.Now().Add
		count := func() uint32 { return s.streakCountOf("a", ledger.TCP, time.Now()) }
		miss := func(opened time.Time) { s.noteUnanswered(origin, "tcp", "", opened, opened) }

		miss(at(-time.Second))
		require.EqualValues(t, 1, count())
		time.Sleep(2 * time.Second)
		miss(at(-500 * time.Millisecond))
		require.EqualValues(t, 1, count(), "a conn opened before the latest failure is the same event")
		time.Sleep(3 * time.Second)
		miss(at(time.Second))
		require.EqualValues(t, 2, count(), "a conn opened after the latest failure extends the streak")
		failures, _ := userFailures(s, "a")
		require.Empty(t, failures, "unanswered conns never enter the failure window")

		s.noteUserResponse(origin, "tcp", "", at(-2*time.Second), at(-1500*time.Millisecond))
		require.EqualValues(t, 2, count(), "an answer before the conns began waiting leaves the streak")
		time.Sleep(time.Second)
		s.noteUserResponse(origin, "tcp", "", time.Now(), time.Now())
		require.Zero(t, count(), "an answer on a newer conn ends the streak")

		time.Sleep(4 * time.Second)
		require.True(t, s.recordUserFailure(origin, adapter.UserFailureDial, at(7*time.Second), "tcp", nil))
		time.Sleep(5 * time.Second)
		require.False(t, s.recordUserFailure(origin, adapter.UserFailureDial, at(11*time.Second), "tcp", nil))
		require.Len(t, s.history.Load("a").UserFailures, 1, "the window keeps its time dedupe")
		require.EqualValues(t, 2, count(), "a deduped failure still extends the streak")
		time.Sleep(s.hist.userFailureWindow)
		require.Zero(t, count(), "a streak ends once window passes without a failure")
	})
}

func TestSelectOutbound_ReleasesStickyAfterConsecutiveFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()

		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "one unanswered conn keeps the selection")

		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		require.Equal(t, "b", selectOutboundTag(t, s, "tcp"), "a second consecutive one releases it")
	})
}

func TestRecordUserFailure_StockLogger(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	factory := log.NewDefaultFactory(context.Background(), log.Formatter{}, io.Discard, "", nil, false)
	require.NoError(t, factory.Start())
	defer factory.Close()
	s.logger = factory.Logger()
	require.NotPanics(t, func() {
		s.recordUserFailure(s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureDial, time.Time{}, "tcp", nil)
	})
}

func TestListenPacket_ExpiredContextSkipsAlternate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		obs["a"].Listen = func(ctx context.Context) (net.PacketConn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var bListens atomic.Int32
		obs["b"].Listen = func(ctx context.Context) (net.PacketConn, error) {
			bListens.Add(1)
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.ListenPacket(ctx, metadata.Socksaddr{})
		require.Error(t, err)
		synctest.Wait()

		assert.Zero(t, bListens.Load(), "no alternate is tried with the caller's spent context")
		failures, _ := userFailures(s, "b")
		assert.Empty(t, failures)
	})
}

// unansweredExchange waits a client's retry delay, dials through s, writes,
// waits wait and, when reply is set, reads the member's reply first, then
// closes.
func unansweredExchange(t *testing.T, s *MutableAutoSelect, members map[string]*scriptedConn, reply bool, wait time.Duration) {
	t.Helper()
	time.Sleep(250 * time.Millisecond)
	conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
	require.NoError(t, err)
	member := members["a"]
	_, err = conn.Write([]byte("request"))
	require.NoError(t, err)
	if reply {
		member.reads <- scriptedRead{data: []byte("reply")}
		_, err = conn.Read(make([]byte, 8))
		require.NoError(t, err)
	}
	time.Sleep(wait)
	conn.Close()
	synctest.Wait()
}

func newStreakTestMUR(t *testing.T) (*MutableAutoSelect, map[string]*scriptedConn) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.hist.userFailureDedupeWindow = 0
	s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
	members := map[string]*scriptedConn{}
	obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
		// a passes probes while dropping user traffic.
		if adapter.IsProbe(ctx) {
			return probeResponderConn(), nil
		}
		members["a"] = newScriptedConn()
		return members["a"], nil
	}
	obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
	return s, members
}

func TestDialContext_UnansweredConnsReleaseSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		unansweredExchange(t, s, members, false, 3*time.Second)
		require.Equal(t, "a", s.Now(), "one unanswered conn keeps the selection")
		unansweredExchange(t, s, members, false, 3*time.Second)
		require.Equal(t, "b", selectOutboundTag(t, s, "tcp"), "a second consecutive one releases it")
	})
}

func TestDialContext_UnreachableReplacementKeepsSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		time.Sleep(10 * time.Second)
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "nothing is released to a replacement whose probe fails")
		// The first selection probes a before deciding; the next decides.
		synctest.Wait()
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"))
		require.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()), "with nothing reachable, the streak is not a's")
	})
}

func TestDialContext_ReleaseSkipsUnreachableReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		s.hist.userFailureDedupeWindow = 0
		s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
		members := map[string]*scriptedConn{}
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			if adapter.IsProbe(ctx) {
				return probeResponderConn(), nil
			}
			members["a"] = newScriptedConn()
			return members["a"], nil
		}
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		// Answers more slowly than b's recorded delay, so b ranks first and its
		// failed probe must be skipped.
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(100 * time.Millisecond), nil }
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		time.Sleep(10 * time.Second)
		require.Equal(t, "c", selectOutboundTag(t, s, "tcp"), "the release goes to the best member whose probe passed")
	})
}

func TestDialContext_AnswerEndsStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, true, 0)
		unansweredExchange(t, s, members, false, 3*time.Second)
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "an answered conn in between keeps the failures from being consecutive")
	})
}

func TestNoteUnanswered_IgnoresStaleGeneration(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	generation := s.detector.networkGeneration.Load()
	s.InterfaceUpdated(context.Background())
	s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
	s.noteUnanswered(s.originAt("missing", s.detector.networkGeneration.Load()), "tcp", "", time.Now(), time.Now())
	_, ok := s.peekHistoryLocked("missing")
	assert.False(t, ok, "a non-member gets no history")
	assert.Zero(t, s.streakCountOf("a", ledger.TCP, time.Now()), "a report from an earlier network is dropped")
}

// A reply seen before an interface change still corrects the old network's
// evidence, but says nothing about the new network, so it can't end an
// outage suspected there.
func TestNoteAnswer_EarlierNetworkReplyLeavesTheNewNetworksOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		old, opened := s.detector.networkGeneration.Load(), time.Now()
		time.Sleep(time.Second)
		seen := time.Now()
		time.Sleep(time.Second)
		s.InterfaceUpdated(context.Background())
		time.Sleep(time.Second)
		suspectTestOutage(s)
		// Reported 2s after it was seen, well within reportLateness.
		s.noteUserResponse(s.originAt("a", old), "tcp", "", opened, seen)
		s.access.Lock()
		defer s.access.Unlock()
		require.True(t, s.detector.seenOnItsNetworkLocked(old, seen), "the reply still counts for the old network")
		assert.True(t, s.detector.outageSuspectedLocked(), "nothing answered on the new network")
	})
}

// A conn set up before a network change counts only for what it saw before
// the change: its answer after the change voids no later miss, ends no
// departure and withdraws no window failure.
func TestNoteAnswer_EarlierNetworkConnCountsOnlyBeforeTheChange(t *testing.T) {
	// changed returns a group, the network generation before an interface
	// update, and when a conn of that generation opened, a second before it.
	changed := func(t *testing.T) (*MutableAutoSelect, uint64, time.Time) {
		s, _ := newTestMUR(t, "a", "b")
		old, opened := s.detector.networkGeneration.Load(), time.Now()
		time.Sleep(time.Second)
		s.InterfaceUpdated(context.Background())
		time.Sleep(time.Second)
		return s, old, opened
	}
	t.Run("voids no miss", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, old, opened := changed(t)
			waiting := time.Now()
			time.Sleep(time.Second)
			s.noteUserResponse(s.originAt("a", old), "tcp", "", opened, time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt("a", s.detector.networkGeneration.Load()), "tcp", "", waiting, waiting)
			assert.EqualValues(t, 1, s.streakCountOf("a", ledger.TCP, time.Now()))
		})
	})
	t.Run("ends no departure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, old, opened := changed(t)
			s.access.Lock()
			s.selections[ledger.UDP].tag.Store("a")
			s.switchSelectionLocked("udp", "a", "b", switchReason{text: "consecutive failures", released: true})
			s.access.Unlock()
			time.Sleep(time.Second)
			s.noteUserResponse(s.originAt("a", old), "udp", "dns.test:53", opened, time.Now())
			s.access.Lock()
			defer s.access.Unlock()
			assert.True(t, s.detector.book.Departed(s.memberEvidenceLocked("a"), ledger.UDP))
		})
	})
	// known reports whether dns.test:53 is known to have answered through a.
	known := func(s *MutableAutoSelect) bool {
		s.access.Lock()
		defer s.access.Unlock()
		return s.detector.book.Known(s.ownerLocked("a"), ledger.UDP, destID("dns.test:53", 0), time.Now())
	}
	t.Run("counts if seen before the change", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			old, opened := s.detector.networkGeneration.Load(), time.Now()
			time.Sleep(time.Second)
			seen := time.Now()
			time.Sleep(time.Second)
			s.InterfaceUpdated(context.Background())
			time.Sleep(time.Second)
			s.noteUserResponse(s.originAt("a", old), "udp", "dns.test:53", opened, seen)
			assert.True(t, known(s))
		})
	})
	t.Run("counts if seen at the change", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			old, opened := s.detector.networkGeneration.Load(), time.Now()
			time.Sleep(time.Second)
			s.InterfaceUpdated(context.Background())
			s.noteUserResponse(s.originAt("a", old), "udp", "dns.test:53", opened, time.Now())
			time.Sleep(time.Second)
			assert.True(t, known(s))
		})
	})
	t.Run("counts for nothing once its change is forgotten", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			old, opened := s.detector.networkGeneration.Load(), time.Now()
			time.Sleep(time.Second)
			s.InterfaceUpdated(context.Background())
			time.Sleep(5 * time.Second)
			seen := time.Now()
			time.Sleep(6 * time.Second)
			// More than reportLateness after the first, which it forgets.
			s.InterfaceUpdated(context.Background())
			s.noteUserResponse(s.originAt("a", old), "udp", "dns.test:53", opened, seen)
			time.Sleep(time.Second)
			assert.False(t, known(s))
		})
	})
	t.Run("withdraws no window failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, old, opened := changed(t)
			failedOpened := time.Now()
			time.Sleep(time.Second)
			s.recordUserFailureAt(time.Now(), s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureReset, failedOpened, failedOpened, "udp", 0, errors.New("reset"))
			time.Sleep(time.Second)
			s.noteUserResponse(s.originAt("a", old), "udp", "dns.test:53", opened, time.Now())
			uf, _ := userFailures(s, "a")
			assert.Len(t, uf, 1)
		})
	})
}

func TestSelectOutbound_StreakReleaseCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b", "c")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		recordSuccess(s, "c", 120)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		release := func(tag string) string {
			s.noteUnanswered(s.originAt(tag, generation), "tcp", "", time.Now(), time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt(tag, generation), "tcp", "", time.Now(), time.Now())
			out, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			return out.Tag()
		}
		require.Equal(t, "b", release("a"))

		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("b", generation), "tcp", "", time.Now().Add(-time.Hour), time.Now())
		time.Sleep(time.Minute)
		require.Equal(t, "b", release("b"), "a member that answered since the last release keeps the selection within the cooldown")

		time.Sleep(streakSwitchCooldown)
		require.NotEqual(t, "b", release("b"), "the cooldown passes")
	})
}

// debugLog records the group's debug lines, formatted as sing's logger does.
type debugLog struct {
	log.ContextLogger
	mu    sync.Mutex
	lines []string
}

func (l *debugLog) Debug(args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, F.ToString(args...))
}

func (l *debugLog) Info(args ...any) {
	l.Debug(args...)
}

func (l *debugLog) count(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

// A release the cooldown holds is logged once for the run it holds, however
// many dials find it held, and again for the next run.
func TestSelectOutbound_HeldReleaseLoggedOncePerRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b", "c")
		logs := &debugLog{ContextLogger: s.logger}
		s.logger = logs
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		recordSuccess(s, "c", 120)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		fail := func(tag string) {
			s.noteUnanswered(s.originAt(tag, generation), "tcp", "", time.Now(), time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt(tag, generation), "tcp", "", time.Now(), time.Now())
		}
		dial := func() string {
			out, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			return out.Tag()
		}
		answer := func() {
			time.Sleep(time.Second)
			s.noteUserResponse(s.originAt("b", generation), "tcp", "", time.Now().Add(-time.Hour), time.Now())
			time.Sleep(time.Second)
		}
		fail("a")
		require.Equal(t, "b", dial())
		assert.Equal(t, 1, logs.count("tcp switch: a -> b (consecutive failures, no prior release)"))
		answer()
		const held = "tcp release held: tag=b hold=cooldown"
		for run := 1; run <= 2; run++ {
			fail("b")
			for range 5 {
				require.Equal(t, "b", dial(), "the cooldown holds the release")
				time.Sleep(time.Second)
			}
			assert.Equal(t, run, logs.count(held))
			answer()
		}
	})
}

func TestSelectOutbound_StreakReleaseSkipsCooldownForSilentPick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b", "c")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		recordSuccess(s, "c", 120)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		for _, tag := range []string{"a", "b"} {
			s.noteUnanswered(s.originAt(tag, generation), "tcp", "", time.Now(), time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt(tag, generation), "tcp", "", time.Now(), time.Now())
			_, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
		}
		require.Equal(t, "c", s.Now(), "a pick that never answered is released at once")
	})
}

// streakWithinCooldown puts a, network's selection, at its failure streak's
// limit within streakSwitchCooldown of the network's last streak release,
// after a answered following that release. b and c pass their probes; a
// passes its own if aUp.
func streakWithinCooldown(t *testing.T, network string, aUp bool) (*MutableAutoSelect, *atomic.Int32) {
	t.Helper()
	s, obs := newConfirmationTestMUR(t, "a", "b", "c")
	var aProbes atomic.Int32
	obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
		if dest.Fqdn == "probe.test" {
			aProbes.Add(1)
		}
		if aUp {
			return probeResponderConn(), nil
		}
		return nil, errors.New("blocked")
	}
	for _, tag := range []string{"b", "c"} {
		obs[tag].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
	}
	sel := s.selectionFor(network)
	sel.tag.Store("a")
	sel.lastStreakSwitch = time.Now()
	generation := s.detector.networkGeneration.Load()
	const dest = "198.51.100.1:443"
	// On UDP, misses to one destination alone are held for a trial.
	dest2 := dest
	if network == "udp" {
		dest2 = "198.51.100.2:443"
	}
	time.Sleep(time.Second)
	s.noteUserResponse(s.originAt("a", generation), network, dest, time.Now(), time.Now())
	s.noteUserResponse(s.originAt("a", generation), network, dest2, time.Now(), time.Now())
	time.Sleep(time.Minute)
	s.noteUnanswered(s.originAt("a", generation), network, dest, time.Now(), time.Now())
	time.Sleep(time.Second)
	s.noteUnanswered(s.originAt("a", generation), network, dest2, time.Now(), time.Now())
	return s, &aProbes
}

func TestUDPStreak_FailedProbeReleasesWithinTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, aProbes := streakWithinCooldown(t, "udp", false)
		synctest.Wait()
		assert.Equal(t, int32(1), aProbes.Load(), "a is probed at its streak's limit")
		assert.NotEqual(t, "a", loadString(&s.selections[ledger.UDP].tag), "a's failed probe shows it down, not unlucky")
	})
}

func TestUDPStreak_PassingProbeKeepsTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, aProbes := streakWithinCooldown(t, "udp", true)
		synctest.Wait()
		assert.Equal(t, int32(1), aProbes.Load(), "a is probed at its streak's limit")
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "two failures with a passing probe may be chance")
	})
}

func TestDialContext_FailedProbeReleasesAStreakWithinTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, aProbes := streakWithinCooldown(t, "tcp", false)
		synctest.Wait()
		require.Equal(t, int32(1), aProbes.Load(), "a is probed at its streak's limit")
		conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.NoError(t, err)
		conn.Close()
		assert.NotEqual(t, "a", loadString(&s.selections[ledger.TCP].tag), "a's failed probe shows it down, not unlucky")
	})
}

func TestDialContext_PassingProbeKeepsTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, aProbes := streakWithinCooldown(t, "tcp", true)
		synctest.Wait()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.NoError(t, err)
		conn.Close()
		assert.Equal(t, int32(1), aProbes.Load(), "a is probed at its streak's limit")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "two failures with a passing probe may be chance")
	})
}

func TestDialContext_HeldStreakWithNoReplacementHoldsNoDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a")
		obs["a"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return probeResponderConn(), nil
		}
		s.selections[ledger.TCP].lastStreakSwitch = time.Now()
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Minute)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		start := time.Now()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.NoError(t, err)
		conn.Close()
		assert.Zero(t, time.Since(start), "a, the only member, gains nothing from waiting on its probe")
	})
}

func TestDialContext_HeldStreakHoldsNoDialWhilePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, errors.New("blocked")
			}
			return probeResponderConn(), nil
		}
		for _, tag := range []string{"b", "c"} {
			obs[tag].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		}
		s.selections[ledger.TCP].lastStreakSwitch = time.Now()
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Minute)
		// sing-box can leave the network paused after it came back.
		withPauseManager(s).NetworkPause()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		start := time.Now()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.NoError(t, err)
		conn.Close()
		assert.Zero(t, time.Since(start), "a's probe can't run while paused")
	})
}

func TestUDPStreak_ProbeStartedBeforeTheLimitKeepsTheStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			time.Sleep(500 * time.Millisecond)
			return nil, errors.New("blocked")
		}
		for _, tag := range []string{"b", "c"} {
			obs[tag].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		}
		s.selections[ledger.UDP].tag.Store("a")
		s.selections[ledger.UDP].lastStreakSwitch = time.Now()
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		const dest, dest2 = "198.51.100.1:443", "198.51.100.2:443"
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		s.noteUserResponse(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		time.Sleep(time.Minute)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		time.Sleep(900 * time.Millisecond)
		s.access.Lock()
		s.forceProbesLocked("a")
		s.access.Unlock()
		time.Sleep(100 * time.Millisecond)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		time.Sleep(450 * time.Millisecond)
		synctest.Wait()
		s.access.Lock()
		s.startStreakReplacementLocked("udp")
		live := !s.streakSinceLocked("a", "udp").IsZero()
		s.access.Unlock()
		assert.True(t, live, "a's probe from before its streak's limit, failed with every other member's, doesn't end the streak")
		time.Sleep(time.Second)
		synctest.Wait()
	})
}

func TestUDPStreak_ProbeStartedBeforeTheLimitDoesNotDecide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		var aProbes atomic.Int32
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			aProbes.Add(1)
			time.Sleep(500 * time.Millisecond)
			return nil, errors.New("blocked")
		}
		for _, tag := range []string{"b", "c"} {
			obs[tag].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		}
		s.selections[ledger.UDP].tag.Store("a")
		s.selections[ledger.UDP].lastStreakSwitch = time.Now()
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		const dest, dest2 = "198.51.100.1:443", "198.51.100.2:443"
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		s.noteUserResponse(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		time.Sleep(time.Minute)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		time.Sleep(900 * time.Millisecond)
		s.access.Lock()
		s.forceProbesLocked("a")
		s.access.Unlock()
		time.Sleep(100 * time.Millisecond)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		time.Sleep(450 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "a's probe from before its streak's limit doesn't decide the release")
		assert.Equal(t, int32(2), aProbes.Load(), "its completion leaves a probed again")
		time.Sleep(time.Second)
		synctest.Wait()
		assert.NotEqual(t, "a", loadString(&s.selections[ledger.UDP].tag), "a's probe since the limit failed")
		assert.Equal(t, int32(2), aProbes.Load())
	})
}

func TestNoteUnanswered_IgnoredWhenMemberAnsweredMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		for range 2 {
			waiting := time.Now()
			time.Sleep(time.Second)
			// An answer on a conn opened long ago leaves the streak alone.
			s.noteUserResponse(s.originAt("a", generation), "tcp", "", waiting.Add(-time.Hour), time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), waiting)
		}
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "conns that waited while the member answered others are not evidence against it")
	})
}

func TestDataPlaneStream_OwnAnswerPrecedesBlockedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var answeredAt, waitingSince time.Time
		c := newScriptedConn()
		d := dataplane.NewStream(c, time.Hour, 1, dataPlaneHooks{
			OnResponse:   func(at time.Time, _ string) { answeredAt = at },
			OnUnanswered: func(since time.Time, _ string) { waitingSince = since },
		})
		d.FirstResponseTimeout = 10 * time.Second
		d.UnansweredAfter = dataplane.UnansweredAfter
		d.Write([]byte("request"))
		c.reads <- scriptedRead{data: []byte("reply")}
		d.Read(make([]byte, 8))
		time.Sleep(3 * time.Second)
		start := time.Now()
		go d.Read(make([]byte, 8))
		synctest.Wait()
		time.Sleep(5 * time.Second)
		d.Close()
		synctest.Wait()
		require.True(t, answeredAt.Before(start))
		require.Equal(t, start, waitingSince)
	})
}

func TestSelectOutbound_SlowProbesStillRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(time.Second), nil }
		generation := s.detector.networkGeneration.Load()
		for range 4 {
			s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			time.Sleep(250 * time.Millisecond)
			if out, _, err := s.selectOutbound("tcp", ""); err == nil && out.Tag() == "b" {
				return
			}
			time.Sleep(2 * time.Second)
		}
		t.Fatal("failures arriving faster than probes complete must not hold off the release")
	})
}

func TestDialContext_AwaitsPendingReplacementProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		var bDials atomic.Int32
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(context.Context) (net.Conn, error) {
			bDials.Add(1)
			return slowProbeResponderConn(600 * time.Millisecond), nil
		}
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		assert.EqualValues(t, 2, bDials.Load(), "the dial waited for b's probe and then went to b")
	})
}

type scriptedPacketConn struct {
	net.PacketConn
	writeTo   func([]byte, net.Addr) (int, error)
	in        chan []byte
	replies   chan scriptedDatagram
	errs      chan error
	closed    chan struct{}
	closeOnce sync.Once
}

// scriptedDatagram is a datagram from a given source.
type scriptedDatagram struct {
	b    []byte
	from net.Addr
}

func newScriptedPacketConn() *scriptedPacketConn {
	return &scriptedPacketConn{
		in: make(chan []byte, 4), replies: make(chan scriptedDatagram, 4),
		errs: make(chan error, 1), closed: make(chan struct{}),
	}
}

func (c *scriptedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.writeTo != nil {
		return c.writeTo(p, addr)
	}
	return len(p), nil
}

func (c *scriptedPacketConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *scriptedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case d := <-c.in:
		return copy(p, d), &net.UDPAddr{}, nil
	case d := <-c.replies:
		return copy(p, d.b), d.from, nil
	case err := <-c.errs:
		return 0, nil, err
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func TestDataPlanePacket_UnansweredWhileOpen(t *testing.T) {
	tests := []struct {
		name       string
		replyAfter time.Duration // 0: never
		closeAfter time.Duration
		// openReports is the unanswered reports before the close.
		openReports int32
		unanswered  int32
		answered    int32
	}{
		{"no reply while open", 0, 3 * time.Second, 1, 1, 0},
		{"reply in time", 500 * time.Millisecond, 3 * time.Second, 0, 0, 1},
		{"closed before the threshold", 0, time.Second, 0, 0, 0},
		{"late reply is still an answer", 2 * time.Second, 3 * time.Second, 1, 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var unanswered, answered atomic.Int32
				c := newScriptedPacketConn()
				d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
					OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
					OnResponse:   func(time.Time, string) { answered.Add(1) },
				})
				d.UnansweredAfter = defaultUDPUnansweredAfter
				d.UnansweredWhileOpen = true
				d.WriteTo([]byte("query"), &net.UDPAddr{})
				go d.ReadFrom(make([]byte, 64))
				if tt.replyAfter > 0 {
					time.Sleep(tt.replyAfter)
					c.in <- []byte("reply")
					time.Sleep(tt.closeAfter - tt.replyAfter)
				} else {
					time.Sleep(tt.closeAfter)
				}
				synctest.Wait()
				assert.Equal(t, tt.openReports, unanswered.Load(), "unanswered reports while open")
				d.Close()
				synctest.Wait()
				assert.Equal(t, tt.unanswered, unanswered.Load(), "unanswered reports")
				assert.Equal(t, tt.answered, answered.Load(), "answers")
			})
		})
	}
}

func TestNoteUnanswered_UDPNeedsAnAnsweredDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		twice := func(dest string) uint32 {
			s.noteUnanswered(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
			return s.streakCountOf("a", ledger.UDP, time.Now())
		}
		require.Zero(t, twice("silent.test:123"), "a destination that never answered is no evidence")

		s.noteUserResponse(s.originAt("a", generation), "udp", "service.test:443", time.Now(), time.Now())
		time.Sleep(time.Second)
		require.EqualValues(t, 2, twice("service.test:443"), "a destination that answered before is")
	})
}

func TestFailureStreak_PerNetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		s.selections[ledger.TCP].tag.Store("a")
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		dests := []string{"dns:53", "ntp:123"}
		for _, d := range dests {
			s.noteUserResponse(s.originAt("a", generation), "udp", d, time.Now(), time.Now())
		}
		time.Sleep(time.Second)
		for _, d := range dests {
			s.noteUnanswered(s.originAt("a", generation), "udp", d, time.Now(), time.Now())
			time.Sleep(time.Second)
			// A TCP answer on a newer conn doesn't end the UDP streak.
			s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			time.Sleep(time.Second)
		}
		udp, _, err := s.selectOutbound("udp", "")
		require.NoError(t, err)
		tcp, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "b", udp.Tag(), "UDP failing twice in a row releases the UDP selection")
		assert.Equal(t, "a", tcp.Tag(), "and leaves the TCP selection alone")
	})
}

func TestNoteUserResponse_AnyUDPAnswerEndsStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a")
		generation := s.detector.networkGeneration.Load()
		old := time.Now()
		s.noteUserResponse(s.originAt("a", generation), "udp", "dns:53", old, old)
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", "dns:53", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "udp", "dns:53", old, time.Now())
		assert.Zero(t, s.streakCountOf("a", ledger.UDP, time.Now()),
			"a late reply on a handle opened before the failure still shows UDP working")
	})
}

func TestListenPacket_UnansweredHandlesReleaseSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		obs["a"].Listen = func(context.Context) (net.PacketConn, error) { return newScriptedPacketConn(), nil }
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		// Two destinations: misses to one alone are held for a trial.
		dns, ntp := metadata.ParseSocksaddrHostPort("dns.test", 53), metadata.ParseSocksaddrHostPort("ntp.test", 123)
		exchange := func(dest metadata.Socksaddr, reply bool) {
			time.Sleep(250 * time.Millisecond)
			pc, err := s.ListenPacket(context.Background(), dest)
			require.NoError(t, err)
			pc.WriteTo([]byte("query"), &net.UDPAddr{})
			if reply {
				inner := pc.(*adapter.TaggedPacketConn).PacketConn.(*dataplane.Packet).PacketConn.(*scriptedPacketConn)
				inner.in <- []byte("reply")
				pc.ReadFrom(make([]byte, 64))
			}
			time.Sleep(2 * time.Second)
			pc.Close()
			synctest.Wait()
		}
		exchange(dns, true)
		exchange(ntp, true)
		exchange(dns, false)
		require.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "one unanswered handle keeps the selection")
		exchange(ntp, false)
		require.Equal(t, "b", selectOutboundTag(t, s, "udp"), "a second consecutive one releases it")
	})
}

func TestNoteUserResponse_KeepsStoredHistory(t *testing.T) {
	for _, note := range []string{"response", "unanswered"} {
		t.Run(note, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			s.history.Store("a", &adapter.TagHistory{LastSuccessDelayMs: 100, UpdatedAt: time.Now()})
			recordSuccess(s, "b", 105)
			s.selections[ledger.TCP].tag.Store("a")
			require.Equal(t, "a", selectOutboundTag(t, s, "tcp"))
			generation := s.detector.networkGeneration.Load()
			if note == "response" {
				s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			} else {
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			}
			require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "noting a stored member's traffic keeps its stored delay")
		})
	}
}

func TestNoteUnanswered_UDPDestinationOutlivesFailureWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a")
		generation := s.detector.networkGeneration.Load()
		s.noteUserResponse(s.originAt("a", generation), "udp", "dns:53", time.Now(), time.Now())
		time.Sleep(s.hist.userFailureWindow + time.Minute)
		for range 2 {
			s.noteUnanswered(s.originAt("a", generation), "udp", "dns:53", time.Now(), time.Now())
			time.Sleep(time.Second)
		}
		require.EqualValues(t, 2, s.streakCountOf("a", ledger.UDP, time.Now()),
			"a relay that dies after a quiet spell is still detectable")
	})
}

func TestDataPlanePacket_OpenReportKeepsResetDetection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var unanswered, failures atomic.Int32
		c := newScriptedPacketConn()
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
			OnFailure:    func(adapter.UserFailureKind, error) { failures.Add(1) },
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		d.WriteTo([]byte("query"), &net.UDPAddr{})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, unanswered.Load())
		c.errs <- grouptest.ConnResetErr()
		d.ReadFrom(make([]byte, 64))
		synctest.Wait()
		require.EqualValues(t, 1, failures.Load(), "a reset after an unanswered report is still charged")
		d.Close()
	})
}

func TestDataPlanePacket_EachExchangeWatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type report struct {
			since time.Time
			dest  string
		}
		var mu sync.Mutex
		var reports []report
		var answers []string
		c := newScriptedPacketConn()
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnUnanswered: func(since time.Time, dest string) {
				mu.Lock()
				reports = append(reports, report{since, dest})
				mu.Unlock()
			},
			OnResponse: func(_ time.Time, dest string) {
				mu.Lock()
				answers = append(answers, dest)
				mu.Unlock()
			},
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		go func() {
			for {
				if _, _, err := d.ReadFrom(make([]byte, 64)); err != nil {
					return
				}
			}
		}()
		first := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
		second := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 53}

		d.WriteTo([]byte("q1"), first)
		c.in <- []byte("a1")
		time.Sleep(100 * time.Millisecond)
		c.in <- []byte("a1 again")
		time.Sleep(2 * time.Second)

		sent := time.Now()
		d.WriteTo([]byte("q2"), second)
		time.Sleep(2 * time.Second)
		d.WriteTo([]byte("q2 retry"), second)
		// A repeat waits out udpRepeatSilence from the first send unanswered.
		time.Sleep(dataplane.UDPRepeatSilence - 2*time.Second + time.Second)
		c.in <- []byte("late a2")
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, reports, 2, "an answered handle's later exchanges are each watched")
		assert.Equal(t, sent, reports[0].since)
		assert.Equal(t, second.String(), reports[0].dest, "a report names the datagram's own destination")
		assert.True(t, reports[1].since.After(reports[0].since), "a send after a report starts a new wait")
		assert.Equal(t, []string{first.String(), second.String()}, answers,
			"replies are passed on at most once a second, and at once after a report")
	})
}

// listenScripted makes members' ListenPacket return scripted handles, keeping
// each in handles.
func listenScripted(obs map[string]*grouptest.Outbound, handles map[string][]*scriptedPacketConn, tags ...string) {
	for _, tag := range tags {
		obs[tag].Listen = func(context.Context) (net.PacketConn, error) {
			c := newScriptedPacketConn()
			handles[tag] = append(handles[tag], c)
			return c, nil
		}
	}
}

func isClosed(c *scriptedPacketConn) bool { return channelClosed(c.closed) }

func channelClosed(closed <-chan struct{}) bool {
	select {
	case <-closed:
		return true
	default:
		return false
	}
}

func TestCloseStuckUDP_ClosesOnlyUnansweredHandles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		dest := metadata.ParseSocksaddrHostPort("dns.test", 53)
		answering, err := s.ListenPacket(context.Background(), dest)
		require.NoError(t, err)
		stuck, err := s.ListenPacket(context.Background(), dest)
		require.NoError(t, err)
		go answering.ReadFrom(make([]byte, 64))
		answering.WriteTo([]byte("q"), &net.UDPAddr{})
		handles["a"][0].in <- []byte("a")
		stuck.WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(2 * time.Second)

		s.access.Lock()
		s.closeStuckUDPLocked("a", "", 0, true)
		s.access.Unlock()
		synctest.Wait()
		assert.False(t, isClosed(handles["a"][0]), "a handle still getting replies keeps its session")
		assert.True(t, isClosed(handles["a"][1]), "a handle whose exchange went unanswered is closed")
		answering.Close()
	})
}

func TestSelectOutbound_DelayReleaseClosesNoSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("dns.test", 53))
		require.NoError(t, err)
		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(2 * time.Second)
		recordSuccess(s, "a", 500)
		recordSuccess(s, "b", 100)
		require.Equal(t, "b", selectOutboundTag(t, s, "udp"), "b wins on delay")
		synctest.Wait()
		assert.False(t, isClosed(handles["a"][0]), "a switch between working members moves no session")
		pc.Close()
	})
}

func TestListenPacket_SessionMovedOffFailingMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("dns.test", 53))
		require.NoError(t, err)
		drain(pc)
		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		handles["a"][0].in <- []byte("a")
		// A second destination: misses to one alone are held for a trial.
		ntp, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("ntp.test", 123))
		require.NoError(t, err)
		defer ntp.Close()
		drain(ntp)
		ntp.WriteTo([]byte("q"), &net.UDPAddr{})
		handles["a"][1].in <- []byte("a")
		time.Sleep(time.Second)
		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(2250 * time.Millisecond)
		// The handle's second report waits out udpRepeatSilence.
		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		ntp.WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(dataplane.UDPRepeatSilence)
		synctest.Wait()
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "the UDP selection moves without another ListenPacket")
		assert.True(t, isClosed(handles["a"][0]), "and the stuck session is closed so it is rebuilt through b")
	})
}

func TestFailureStreak_UDPRetryWindow(t *testing.T) {
	const window = 5 * time.Minute
	owner := ledger.Owner{Tag: "a"}
	t0 := time.Now()
	streak := func(period time.Duration) int {
		book := ledger.NewBook(ledgerRules(window))
		answered := t0.Add(-time.Hour)
		recordAt(book, ledger.Event{Member: owner, Net: ledger.UDP, Outcome: ledger.Answered, Dest: 1, Started: answered, At: answered})
		for _, opened := range []time.Time{t0, t0.Add(period)} {
			recordAt(book, ledger.Event{Member: owner, Net: ledger.UDP, Outcome: ledger.Unanswered, Dest: 1, Started: opened, At: opened.Add(defaultUDPUnansweredAfter)})
		}
		return book.StreakOf(book.Member(owner), ledger.UDP, t0.Add(period+defaultUDPUnansweredAfter)).Count
	}
	require.Equal(t, 1, streak(25*time.Second), "one-way keepalives don't add up")
	require.Equal(t, 1, streak(10*time.Second), "even at a 10s period")
	require.Equal(t, 2, streak(5*time.Second), "a resolver's 5s retry does")
	require.Equal(t, 2, streak(2250*time.Millisecond), "and a prompt retry")
	book := ledger.NewBook(ledgerRules(window))
	recordAt(book, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Unanswered, Started: t0, At: t0})
	recordAt(book, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Unanswered, Started: t0.Add(59 * time.Second), At: t0.Add(time.Minute)})
	require.Equal(t, 2, book.StreakOf(book.Member(owner), ledger.TCP, t0.Add(time.Minute)).Count, "TCP has no retry window")
}

func TestDataPlanePacket_CreditsReplySource(t *testing.T) {
	var got atomic.Value
	c := newScriptedPacketConn()
	d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
		OnResponse: func(_ time.Time, dest string) { got.Store(dest) },
	})
	d.UnansweredAfter = defaultUDPUnansweredAfter
	d.UnansweredWhileOpen = true
	defer d.Close()
	d.WriteTo([]byte("q"), &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 6881})
	c.replies <- scriptedDatagram{b: []byte("r"), from: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 6881}}
	d.ReadFrom(make([]byte, 64))
	assert.Equal(t, "192.0.2.9:6881", got.Load(), "a reply is credited to its own source, not the peer waited on")
}

func TestListenPacket_OneWayKeepaliveKeepsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 51820}
		pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("wg.test", 51820))
		require.NoError(t, err)
		drain(pc)
		pc.WriteTo([]byte("handshake"), peer)
		handles["a"][0].replies <- scriptedDatagram{b: []byte("response"), from: peer}
		for range 8 {
			time.Sleep(25 * time.Second)
			pc.WriteTo([]byte("keepalive"), peer)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "unanswered keepalives don't release a working member")
		assert.False(t, isClosed(handles["a"][0]), "or close its session")
		pc.Close()
	})
}

// hangUntilDone is a dial that never connects before its context ends.
func hangUntilDone(ctx context.Context) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// failingProbes makes tag's probes fail and counts them in n, leaving other
// dials to user.
func failingProbes(ob *grouptest.Outbound, n *atomic.Int32, user func(context.Context) (net.Conn, error)) {
	ob.Dial = func(ctx context.Context) (net.Conn, error) {
		if adapter.IsProbe(ctx) {
			n.Add(1)
			return nil, errors.New("probe failed")
		}
		return user(ctx)
	}
}

func TestDialContext_RescuesHangingDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		start := time.Now()
		conn, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		assert.Less(t, time.Since(start), 5*time.Second, "the dial is rescued long before the caller's deadline")
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))
		assert.EqualValues(t, 2, aProbes.Load(), "two failed confirmations")
		synctest.Wait()
	})
}

func TestConfirmation_OneFailureDoesNotSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var probes atomic.Int32
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			if probes.Add(1) == 1 {
				return nil, errors.New("chance failure")
			}
			return probeResponderConn(), nil
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		assert.EqualValues(t, 2, probes.Load(), "a failed confirmation is confirmed once more")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "one failed probe doesn't move the selection")
	})
}

func TestEarlyConfirmation_Cooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var probes atomic.Int32
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			probes.Add(1)
			return probeResponderConn(), nil
		}
		generation := s.detector.networkGeneration.Load()
		s.requestEarlyConfirmation(s.originAt("a", generation))
		synctest.Wait()
		time.Sleep(10 * time.Second)
		s.requestEarlyConfirmation(s.originAt("a", generation))
		synctest.Wait()
		require.EqualValues(t, 1, probes.Load(), "no second early confirmation within the cooldown")
		time.Sleep(earlyConfirmCooldown)
		s.requestEarlyConfirmation(s.originAt("a", generation))
		synctest.Wait()
		require.EqualValues(t, 2, probes.Load(), "another once it passes")
	})
}

func TestConfirmation_OutageHoldsOffConfirmations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes, bProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		failingProbes(obs["b"], &bProbes, hangUntilDone)
		generation := s.detector.networkGeneration.Load()
		s.requestFailureConfirmation(s.originAt("a", generation), "")
		synctest.Wait()
		require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "nothing to move to")
		probed := aProbes.Load()
		s.requestFailureConfirmation(s.originAt("a", generation), "")
		synctest.Wait()
		assert.Equal(t, probed, aProbes.Load(), "with nothing reachable, confirmations are held off")

		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		requestTestProbes(s, []string{"b"}, probeForced)
		synctest.Wait()
		s.requestFailureConfirmation(s.originAt("a", generation), "")
		synctest.Wait()
		assert.Greater(t, aProbes.Load(), probed, "a passing probe ends the hold-off")
	})
}

func TestConfirmation_SwitchWaitsForReplacementProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			time.Sleep(time.Second)
			return probeResponderConn(), nil
		}
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag),
			"a's second failure before b's probe completes still switches once it passes")
	})
}

func TestConfirmation_ClosesDoomedConns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		write    bool
		explicit bool
	}{
		{"timed confirmation after write", true, false},
		{"explicit confirmation after write", true, true},
		{"explicit confirmation before write", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
				var aProbes atomic.Int32
				failingProbes(obs["a"], &aProbes, func(context.Context) (net.Conn, error) { return newScriptedConn(), nil })
				obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				if tc.write {
					conn.Write([]byte("request"))
				}
				closed := make(chan struct{})
				go func() {
					conn.Read(make([]byte, 8))
					close(closed)
				}()
				if tc.explicit {
					s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
				} else {
					time.Sleep(3 * time.Second)
				}
				synctest.Wait()
				require.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))
				select {
				case <-closed:
				default:
					t.Fatal("read on the failed member is still blocked")
				}
			})
		})
	}
}

func TestEarlyConfirmation_SkippedRearmLeavesNoStrike(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		release := make(chan struct{})
		var probes atomic.Int32
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			if probes.Add(1) == 1 {
				<-release
				return nil, errors.New("probe failed")
			}
			return probeResponderConn(), nil
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		s.requestEarlyConfirmation(s.originAt("a", generation))
		synctest.Wait()
		s.selections[ledger.TCP].tag.Store("b")
		close(release)
		synctest.Wait()
		s.selections[ledger.TCP].tag.Store("a")
		time.Sleep(2 * time.Minute)
		s.requestEarlyConfirmation(s.originAt("a", generation))
		synctest.Wait()
		assert.EqualValues(t, 2, probes.Load(), "a first strike whose second confirmation never ran doesn't hold off early confirmation")
	})
}

func TestProbeTCPReplacements_NoneToProbeRequestsNothing(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	s.access.Lock()
	defer s.access.Unlock()
	require.False(t, s.probeTCPReplacementsLocked("a", time.Now()))
	assert.Equal(t, probeNotNeeded, s.members["a"].need, "with no replacement to probe, the selection isn't probed either")
}

func TestRank_LatestProbeFailedRanksLower(t *testing.T) {
	s, _ := newTestMUR(t, "fast-failing", "slow-passing")
	recordSuccess(s, "fast-failing", 20)
	recordSuccess(s, "slow-passing", 80)
	s.historyForLocked("fast-failing").recordProbeFailure(time.Now())
	assert.Equal(t, "slow-passing", selectOutboundTag(t, s, "tcp"), "a member whose latest probe failed ranks after one whose latest passed")
}

func TestConfirmation_ProbesPastFailedReplacements(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tags := []string{"a", "b", "c", "d", "e"}
		s, obs := newConfirmationTestMUR(t, tags...)
		var probes atomic.Int32
		for _, tag := range tags[:4] {
			failingProbes(obs[tag], &probes, hangUntilDone)
		}
		obs["e"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		assert.Equal(t, "e", loadString(&s.selections[ledger.TCP].tag),
			"when the first replacements probed fail too, the next are probed before giving up")
	})
}

func TestRank_UnmeasuredStaysBehindFailedProbe(t *testing.T) {
	s, _ := newTestMUR(t, "a", "c")
	recordSuccess(s, "a", 100)
	s.historyForLocked("a").recordProbeFailure(time.Now())
	s.selections[ledger.TCP].tag.Store("a")
	assert.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "one failed probe doesn't hand the selection to an unmeasured member")
}

// networkDownUntil is a dial over a network that silently drops everything
// until up, then works, like a brief outage of the device's own network.
func networkDownUntil(up time.Time) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		if wait := time.Until(up); wait > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		return probeResponderConn(), nil
	}
}

func TestConfirmation_RecheckAfterMixedPicture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tags := []string{"a", "b", "c", "d", "e"}
		s, obs := newConfirmationTestMUR(t, tags...)
		// a's two confirmations and b-d's probes fail; e, probed next,
		// passes once the network is back.
		up := time.Now().Add(6500 * time.Millisecond)
		for _, tag := range tags {
			obs[tag].Dial = networkDownUntil(up)
		}
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(time.Minute)
		synctest.Wait()
		s.access.Lock()
		e, a := s.members["e"].outcome, s.members["a"].outcome
		s.access.Unlock()
		require.NotNil(t, e)
		require.NotNil(t, a)
		require.True(t, e.success, "e, probed after b-d failed, passes")
		require.True(t, a.success, "a is rechecked once e passes")
		require.False(t, a.completed.Before(e.completed), "a's recheck follows e's pass")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag),
			"when replacements failed too and a's recheck passes, the failures were the network's")
	})
}

func TestOutage_SuspicionLastsUntilAnAnswer(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "x")
	recordSuccess(s, "a", 100)
	recordSuccess(s, "x", 40)
	s.access.Lock()
	s.historyForLocked("x").recordProbeFailure(time.Now().Add(-time.Hour))
	evidence := time.Now()
	s.historyForLocked("a").recordProbeFailure(evidence)
	s.suspectOutageLocked(evidence)
	h, _ := s.peekHistoryLocked("a")
	_, consec, _, _ := h.snapshot(time.Now(), time.Hour)
	assert.Zero(t, consec, "probe failures that led to the verdict are forgiven")
	x, _ := s.peekHistoryLocked("x")
	_, consec, _, _ = x.snapshot(time.Now(), time.Hour)
	assert.EqualValues(t, 1, consec, "a member failing before the verdict stays failed")
	s.detector.outageSince = s.detector.outageSince.Add(-time.Hour)
	assert.True(t, s.detector.outageSuspectedLocked(), "the suspicion has no time limit")
	assert.True(t, s.detector.outageEvidenceLocked(time.Now()), "failures during it build no streak")
	s.access.Unlock()

	opened := time.Now().Add(-time.Second)
	s.noteUserResponse(s.originAt("b", s.detector.networkGeneration.Load()), "tcp", "", time.Now(), time.Now())
	s.access.Lock()
	defer s.access.Unlock()
	assert.False(t, s.detector.outageSuspectedLocked(), "an answer ends it")
	assert.True(t, s.detector.outageEvidenceLocked(opened), "a conn opened during it still says nothing about its member")
	assert.False(t, s.detector.outageEvidenceLocked(time.Now().Add(time.Second)), "one opened after it does")
}

func TestStreak_TCPSelectionFailingProbesLeftToConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.access.Lock()
		s.recordProbeOutcomeLocked("a", &probeOutcome{success: false, generation: generation, url: s.probeURLForLocked("a")})
		s.members["a"].firstConfirmFailedAt = time.Now()
		s.access.Unlock()
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		assert.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "a selection whose own probe failed during the streak is the confirmations' to judge")
	})
}

func TestOutage_ForgivesOnlyFailuresSinceEvidence(t *testing.T) {
	h := newLocalHistory()
	t0 := time.Now()
	h.recordProbeSuccess(100, t0)
	h.recordProbeFailure(t0.Add(time.Minute))
	evidence := t0.Add(3 * time.Minute)
	h.recordProbeFailure(evidence)
	h.recordProbeFailure(evidence.Add(3 * time.Second))
	h.forgiveProbeFailures(evidence)
	_, consec, _, _ := h.snapshot(evidence.Add(time.Minute), time.Hour)
	assert.EqualValues(t, 1, consec, "an earlier chance failure stays counted, the outage's don't")
}

func TestDataPlanePacket_CreditsEachNewSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []string
		c := newScriptedPacketConn()
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnResponse: func(_ time.Time, dest string) { got = append(got, dest) },
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		a := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 53}
		b := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 53}
		d.WriteTo([]byte("q"), a)
		d.WriteTo([]byte("q"), b)
		for _, from := range []net.Addr{a, b, a} {
			c.replies <- scriptedDatagram{b: []byte("r"), from: from}
			d.ReadFrom(make([]byte, 64))
		}
		assert.Equal(t, []string{"192.0.2.1:53", "192.0.2.2:53"}, got,
			"each source's first reply is passed on, a repeat within a second isn't")
	})
}

func TestDataPlanePacket_WaitStartsBeforeTheSend(t *testing.T) {
	tests := []struct {
		name  string
		reply bool
		err   error
	}{
		{"a reply read before the send returns ends the wait", true, nil},
		{"a failed send leaves no wait", false, errors.New("send failed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var unanswered atomic.Int32
				c := newScriptedPacketConn()
				d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
					OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
				})
				d.UnansweredAfter = defaultUDPUnansweredAfter
				d.UnansweredWhileOpen = true
				defer d.Close()
				c.writeTo = func(p []byte, _ net.Addr) (int, error) {
					if tt.reply {
						c.in <- []byte("reply")
						d.ReadFrom(make([]byte, 64))
					}
					if tt.err != nil {
						return 0, tt.err
					}
					return len(p), nil
				}
				d.WriteTo([]byte("query"), &net.UDPAddr{})
				time.Sleep(2 * defaultUDPUnansweredAfter)
				synctest.Wait()
				assert.Zero(t, unanswered.Load(), "no unanswered report")
				_, awaiting := d.AwaitingReply(time.Now(), "", false)
				assert.False(t, awaiting, "nothing awaits a reply")
			})
		})
	}
}

func TestDataPlanePacket_StallKeepsExchangesWatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var unanswered, stalls atomic.Int32
		c := newScriptedPacketConn()
		d := dataplane.NewPacket(c, time.Second, 1, dataPlaneHooks{
			OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
			OnFailure:    func(adapter.UserFailureKind, error) { stalls.Add(1) },
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		d.WriteTo([]byte("q"), &net.UDPAddr{})
		c.in <- []byte("r")
		d.ReadFrom(make([]byte, 64))
		d.WriteTo(make([]byte, dataplane.MinUnanswered), &net.UDPAddr{})
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, stalls.Load(), "the handle stalled")
		assert.EqualValues(t, 1, unanswered.Load(), "its unanswered exchange is still reported")
	})
}

func TestDataPlaneStream_AnsweredBeforeHooksFinishIsNotDoomed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		c := newScriptedConn()
		d := dataplane.NewStream(c, time.Hour, 1<<20, dataPlaneHooks{
			OnResponse: func(time.Time, string) { <-release },
		})
		d.FirstResponseTimeout = defaultFirstResponseTimeout
		d.UnansweredAfter = dataplane.UnansweredAfter
		defer d.Close()
		d.Write([]byte("request"))
		time.Sleep(time.Second)
		c.reads <- scriptedRead{data: []byte("reply")}
		go d.Read(make([]byte, 8))
		synctest.Wait()
		assert.False(t, d.AwaitingFirstResponse(time.Now(), 0), "data that arrived counts while its read's hooks run")
		close(release)
	})
}

// blockingWriteConn's Write blocks until release is closed, as a write
// carrying a deferred handshake to an unresponsive server does.
type blockingWriteConn struct {
	*scriptedConn
	release chan struct{}
}

func (c *blockingWriteConn) Write(p []byte) (int, error) {
	<-c.release
	return len(p), nil
}

func TestDataPlaneStream_BlockedFirstWriteAwaitsResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var slow atomic.Int32
		c := &blockingWriteConn{scriptedConn: newScriptedConn(), release: make(chan struct{})}
		d := dataplane.NewStream(c, time.Hour, 1<<20, dataPlaneHooks{
			OnSlowResponse: func() { slow.Add(1) },
		})
		d.FirstResponseTimeout = defaultFirstResponseTimeout
		d.UnansweredAfter = dataplane.UnansweredAfter
		d.SlowResponseAfter = dataplane.EarlyConfirmAfter
		go d.Write([]byte("request"))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.True(t, d.AwaitingFirstResponse(time.Now(), dataplane.EarlyConfirmAfter), "a conn blocked in its first write is waiting")
		assert.EqualValues(t, 1, slow.Load(), "and asks for an early confirmation")
		close(c.release)
		d.Close()
	})
}

func TestDialContext_DeadlineDuringReplacementWaitDialsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(5 * time.Second), nil }
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		last := members["a"]
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Same(t, last, members["a"], "no member is dialed with the caller's spent context")
		time.Sleep(10 * time.Second)
		synctest.Wait()
	})
}

func TestDialContext_AlternateCutOffByDeadlineIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("refused") }
		obs["b"].Dial = hangUntilDone
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.Error(t, err)
		synctest.Wait()
		failures, _ := userFailures(s, "b")
		assert.Empty(t, failures, "the alternate is not charged for the caller's deadline")
	})
}

func TestConfirmation_ProbesSoftDemotedReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.access.Lock()
		h := s.historyForLocked("b")
		for i := range s.hist.softFailLimit {
			h.addUserFailure(adapter.UserFailure{At: time.Now().Add(time.Duration(i) * time.Second), Kind: adapter.UserFailureDial}, ledger.TCP, s.hist.userFailureWindow, 0)
		}
		s.access.Unlock()
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "a soft-demoted member is probed and taken when the selection fails")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "with a replacement passing, there's no outage")
	})
}

func TestConfirmation_CooldownVetoIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.access.Lock()
		s.lastConfirmedFailureSwitch.at, s.lastConfirmedFailureSwitch.selectedTag = time.Now(), "x"
		s.access.Unlock()
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		require.EqualValues(t, 2, aProbes.Load(), "both confirmations failed")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "the switch cooldown holds the selection")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "a cooldown veto with a replacement passing is no outage")
	})
}

func TestConfirmation_LongProbeTimeoutStillConcludes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].TypeName = lConst.TypeUnbounded
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			aProbes.Add(1)
			return hangUntilDone(ctx)
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag),
			"confirmations that each take longer than the strike window still switch")
	})
}

func TestAdvanceNetwork_ClearsConfirmationStrikes(t *testing.T) {
	s, _ := newConfirmationTestMUR(t, "a", "b")
	s.access.Lock()
	defer s.access.Unlock()
	s.members["a"].firstConfirmFailedAt = time.Now()
	s.members["a"].confirmedAt = time.Now()
	s.pendingConfirmedFailure.tag, s.pendingConfirmedFailure.at = "a", time.Now()
	s.advanceNetworkLocked()
	assert.True(t, s.members["a"].firstConfirmFailedAt.IsZero(), "an old network's strike is dropped")
	assert.True(t, s.members["a"].confirmedAt.IsZero(), "as is its early-confirmation cooldown")
	assert.Empty(t, s.pendingConfirmedFailure.tag, "and its pending switch")
}

func TestStreak_FailedProbeWithoutConfirmationReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.access.Lock()
		s.recordProbeOutcomeLocked("a", &probeOutcome{success: false, generation: generation, url: s.probeURLForLocked("a")})
		s.access.Unlock()
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		synctest.Wait()
		assert.Equal(t, "b", selectOutboundTag(t, s, "tcp"), "with no confirmation under way, a failed probe doesn't hold off the streak's release")
	})
}

func TestStreak_PassingSelectionIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("probe failed") }
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		requestTestProbes(s, []string{"a"}, probeForced)
		synctest.Wait()
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "with no replacement reachable, the selection stays")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "its own passing probe shows the device's network works")
	})
}

func TestSelectOutbound_StreakReleaseToUnmeasuredWaitsForProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "c")
		s.defaultURL = "http://probe.test/"
		recordSuccess(s, "a", 100)
		obs["c"].Dial = hangUntilDone
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		assert.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "a streak-demoted selection waits for an unmeasured member's probe to pass")
	})
}

func TestOutage_ForgivenessIsPersisted(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	t0 := time.Now()
	s.access.Lock()
	defer s.access.Unlock()
	s.mutateHistoryLocked("b", func(h *localHistory, now time.Time) bool {
		h.recordProbeFailure(now)
		h.recordProbeFailure(now)
		return true
	})
	require.EqualValues(t, 2, s.history.Load("b").ConsecutiveFailures)
	s.suspectOutageLocked(t0)
	assert.Zero(t, s.history.Load("b").ConsecutiveFailures, "the stored history drops the forgiven failures")
}

func TestOutage_SuspicionDropsFailureStreaks(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 100)
	s.selections[ledger.TCP].tag.Store("a")
	generation := s.detector.networkGeneration.Load()
	// Each miss's conn opens after the last was seen, as in a streak.
	for _, at := range []time.Time{time.Now(), time.Now().Add(time.Second)} {
		s.noteUnansweredAt(s.originAt("a", generation), "tcp", "", 0, at, at, at)
	}
	s.access.Lock()
	defer s.access.Unlock()
	require.EqualValues(t, 2, streakCountLocked(s, "a", ledger.TCP, time.Now().Add(time.Second)))
	s.suspectOutageLocked(time.Now())
	assert.Zero(t, streakCountLocked(s, "a", ledger.TCP, time.Now().Add(time.Second)),
		"failures that led to a suspected outage don't release the selection once it ends")
}

func TestDialContext_AbandonedDialIsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		var abandoned atomic.Bool
		failingProbes(obs["a"], &aProbes, func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			abandoned.Store(true)
			return nil, ctx.Err()
		})
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		conn, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer conn.Close()
		synctest.Wait()
		assert.True(t, abandoned.Load(), "the abandoned dial ends with the failover, not at the caller's deadline")
	})
}

func TestDataPlanePacket_FailedSendWithJoinedWrite(t *testing.T) {
	for _, tc := range []struct {
		name               string
		outerErr, innerErr error
		wantUnanswered     int32
	}{
		{"joined send succeeds", errors.New("send failed"), nil, 1},
		{"both sends time out", os.ErrDeadlineExceeded, os.ErrDeadlineExceeded, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var unanswered atomic.Int32
				c := newScriptedPacketConn()
				d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
					OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
				})
				d.UnansweredAfter = defaultUDPUnansweredAfter
				d.UnansweredWhileOpen = true
				defer d.Close()
				sends := 0
				c.writeTo = func(p []byte, addr net.Addr) (int, error) {
					sends++
					if sends == 1 {
						d.WriteTo(p, addr)
						return 0, tc.outerErr
					}
					if tc.innerErr != nil {
						return 0, tc.innerErr
					}
					return len(p), nil
				}
				d.WriteTo([]byte("query"), &net.UDPAddr{})
				_, waiting := d.AwaitingReply(time.Now().Add(defaultUDPUnansweredAfter), "", false)
				assert.Equal(t, tc.innerErr == nil, waiting)
				time.Sleep(2 * defaultUDPUnansweredAfter)
				synctest.Wait()
				assert.Equal(t, tc.wantUnanswered, unanswered.Load())
			})
		})
	}
}

func TestDialContext_DialContextLivesUntilClose(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	var dialCtx context.Context
	obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
		dialCtx = ctx
		return newScriptedConn(), nil
	}
	conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
	require.NoError(t, err)
	require.NoError(t, dialCtx.Err(), "a conn tied to its dial context stays usable while open")
	conn.Close()
	assert.ErrorIs(t, dialCtx.Err(), context.Canceled, "and the context is released once it closes")
}

func TestStreak_StaleSelectionProbeIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("probe failed") }
		requestTestProbes(s, []string{"a"}, probeForced)
		synctest.Wait()
		s.access.Lock()
		stale := s.members["a"].outcome.sequence
		s.access.Unlock()
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		// The first selection probes a, whose earlier pass is stale; the
		// next decides on that fresh pass.
		synctest.Wait()
		require.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "with no replacement reachable, the selection stays")
		s.access.Lock()
		defer s.access.Unlock()
		require.Greater(t, s.members["a"].outcome.sequence, stale, "a was probed afresh")
		require.True(t, s.members["a"].outcome.success)
		assert.False(t, s.detector.outageSuspectedLocked(), "its fresh pass shows the device's network works")
	})
}

func TestDataPlanePacket_CreditsNewSourcePastTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []string
		c := newScriptedPacketConn()
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnResponse: func(_ time.Time, dest string) { got = append(got, dest) },
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		reply := func(i int) {
			c.replies <- scriptedDatagram{b: []byte("r"), from: &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(i)), Port: 53}}
			d.ReadFrom(make([]byte, 64))
		}
		for i := range dataplane.MaxNotifiedSources {
			reply(i + 1)
		}
		require.Len(t, got, dataplane.MaxNotifiedSources, "each of the first sources is passed on at once")
		reply(65)
		require.Len(t, got, dataplane.MaxNotifiedSources, "past the limit, a new source waits for the once-a-second pass")
		time.Sleep(time.Second)
		reply(65)
		reply(66)
		assert.Equal(t, []string{"192.0.2.65:53"}, got[dataplane.MaxNotifiedSources:], "then it is passed on, one source a second")
	})
}

// expiredUnseenCtx reports its deadline through Err from at on, before its
// Done channel would close, as a context whose deadline passed at the same
// instant as another timer may.
type expiredUnseenCtx struct {
	context.Context
	at time.Time
}

func (c expiredUnseenCtx) Done() <-chan struct{} { return nil }

func (c expiredUnseenCtx) Err() error {
	if !time.Now().Before(c.at) {
		return context.DeadlineExceeded
	}
	return nil
}

func TestDialContext_DeadlineAsWaitEndsDialsNothing(t *testing.T) {
	for _, closeGroup := range []bool{false, true} {
		t.Run(map[bool]string{false: "wait times out", true: "group closes"}[closeGroup], func(t *testing.T) {
			deadlineAsWaitEnds(t, closeGroup)
		})
	}
}

func deadlineAsWaitEnds(t *testing.T, closeGroup bool) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(5 * time.Second), nil }
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		last := members["a"]
		ctx := expiredUnseenCtx{Context: context.Background(), at: time.Now().Add(time.Second)}
		if closeGroup {
			go func() {
				time.Sleep(1500 * time.Millisecond)
				s.Close()
			}()
		}
		_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Same(t, last, members["a"], "no member is dialed with a context that ended during the wait")
		time.Sleep(10 * time.Second)
		synctest.Wait()
	})
}

func TestStreak_UDPOutageIsSuspected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		for _, tag := range []string{"a", "b"} {
			obs[tag].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("network down") }
		}
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		dests := []string{"dns:53", "ntp:123"}
		for _, d := range dests {
			s.noteUserResponse(s.originAt("a", generation), "udp", d, time.Now(), time.Now())
		}
		time.Sleep(time.Second)
		for _, d := range dests {
			s.noteUnanswered(s.originAt("a", generation), "udp", d, time.Now(), time.Now())
			time.Sleep(2 * time.Second)
		}
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		assert.True(t, s.detector.outageSuspectedLocked(), "with the selection's own probe failing too, nothing is reachable")
	})
}

func TestListenPacket_SessionLeftOnReleasedMemberMovesOnceStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		// Once released, a is selected for neither network.
		s.selections[ledger.TCP].tag.Store("b")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		dest := metadata.ParseSocksaddrHostPort("dns.test", 53)
		var pcs []net.PacketConn
		for range 2 {
			pc, tag := query(t, s, handles, dest, &net.UDPAddr{}, true)
			require.Equal(t, "a", tag)
			pcs = append(pcs, pc)
		}
		// A second destination: misses to one alone are held for a trial.
		ntp, tag := query(t, s, handles, metadata.ParseSocksaddrHostPort("ntp.test", 123), &net.UDPAddr{}, true)
		require.Equal(t, "a", tag)
		defer ntp.Close()
		time.Sleep(time.Second)
		pcs[0].WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(2250 * time.Millisecond)
		// The handle's second report waits out udpRepeatSilence.
		pcs[0].WriteTo([]byte("q"), &net.UDPAddr{})
		ntp.WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(dataplane.UDPRepeatSilence)
		synctest.Wait()
		require.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag))
		require.True(t, isClosed(handles["a"][0]))
		require.False(t, isClosed(handles["a"][1]), "a session idle at the release is left")

		pcs[1].WriteTo([]byte("q"), &net.UDPAddr{})
		sent := time.Now()
		time.Sleep(2250 * time.Millisecond)
		synctest.Wait()
		assert.False(t, isClosed(handles["a"][1]), "a session that has had replies keeps its grace on a released member")
		time.Sleep(time.Until(sent.Add(dataplane.UDPRepeatSilence)))
		synctest.Wait()
		assert.True(t, isClosed(handles["a"][1]), "once its grace is over it is moved off the released member too, without sending again")
		for _, pc := range pcs {
			pc.Close()
		}
	})
}

func TestListenPacket_SessionLeftByAnyReleaseMovesOnceStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		s.selections[ledger.TCP].tag.Store("b")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		dest := metadata.ParseSocksaddrHostPort("dns.test", 53)
		pc, tag := query(t, s, handles, dest, &net.UDPAddr{}, true)
		require.Equal(t, "a", tag)
		defer pc.Close()
		time.Sleep(time.Second)
		// A trial's answer releases a, which has no failure streak.
		s.access.Lock()
		s.switchSelectionLocked("udp", "a", "b", switchReason{text: "trial answered", released: true})
		s.access.Unlock()
		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		sent := time.Now()
		time.Sleep(2250 * time.Millisecond)
		synctest.Wait()
		assert.False(t, isClosed(handles["a"][0]), "within its grace the session stays")
		time.Sleep(time.Until(sent.Add(dataplane.UDPRepeatSilence)))
		synctest.Wait()
		assert.True(t, isClosed(handles["a"][0]), "a release for any reason moves the sessions left stuck on the member")
	})
}

func TestRecordUserFailure_LateReportIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		origin := s.originAt("a", s.detector.networkGeneration.Load())
		time.Sleep(time.Minute)
		seen := time.Now().Add(-reportLateness - time.Second)
		assert.False(t, s.recordUserFailureAt(seen, origin, adapter.UserFailureReset, seen.Add(-time.Second), seen.Add(-time.Second), "tcp", 0, errors.New("reset")),
			"a report later than reportLateness is charged nowhere")
		s.access.Lock()
		defer s.access.Unlock()
		if h, ok := s.peekHistoryLocked("a"); ok {
			assert.Zero(t, h.userFailureCount(time.Now(), s.hist.userFailureWindow))
		}
		assert.Zero(t, streakCountLocked(s, "a", ledger.TCP, time.Now()))
	})
}

func TestTrial_AnswerMakingAMissObsoleteAppliesThePendingMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, nil, "a", "b", "c")
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		s.access.Lock()
		s.missLocked("tcp", 2)
		s.access.Unlock()
		// b's trial goes unanswered, so c's answer only makes c pending.
		waiting := time.Now()
		time.Sleep(time.Second)
		s.noteTrialOutcomeTo(s.trialOriginAt("b", generation, "a"), "tcp", "", 0, ledger.Unanswered, waiting, waiting, time.Now())
		time.Sleep(100 * time.Millisecond)
		s.noteTrialAnswered(s.trialOriginAt("c", generation, "a"), "tcp")
		s.access.Lock()
		pending := s.trialEvidenceLocked("tcp", time.Now()).Pending
		s.access.Unlock()
		require.Equal(t, "c", pending)
		require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
		// b answering since its trial began waiting makes that miss obsolete.
		s.noteUserResponse(s.originAt("b", generation), "tcp", "", time.Now(), time.Now())
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "the move the evidence now names is made")
	})
}

func TestDialContext_CanceledContextDialsNothing(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	var dials atomic.Int32
	for _, tag := range []string{"a", "b"} {
		obs[tag].Dial = func(ctx context.Context) (net.Conn, error) {
			dials.Add(1)
			return nil, ctx.Err()
		}
		obs[tag].Listen = func(ctx context.Context) (net.PacketConn, error) {
			dials.Add(1)
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.ListenPacket(ctx, metadata.Socksaddr{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, dials.Load(), "a caller already gone dials no member")
	failures, _ := userFailures(s, "a")
	assert.Empty(t, failures, "and charges none")
}

func TestDialContext_GroupClosingDuringWaitDialsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		ob := s.members["b"].outbound
		ob.(*grouptest.Outbound).Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(5 * time.Second), nil }
		unansweredExchange(t, s, members, false, 3*time.Second)
		unansweredExchange(t, s, members, false, 3*time.Second)
		last := members["a"]
		go func() {
			time.Sleep(time.Second)
			s.Close()
		}()
		_, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.ErrorIs(t, err, net.ErrClosed)
		assert.Same(t, last, members["a"], "no member is dialed once the group has closed")
		time.Sleep(10 * time.Second)
		synctest.Wait()
	})
}

func TestConfirmation_SlowReplacementProbeStillSwitches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.probeTimeouts.Store(&map[string]time.Duration{"slow": time.Minute})
		obs["b"].TypeName = "slow"
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(40 * time.Second), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(time.Minute)
		synctest.Wait()
		require.EqualValues(t, 2, aProbes.Load(), "both confirmations failed")
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag),
			"a replacement probe still running when the strike window ends can conclude the switch")
	})
}

func TestConfirmation_GatedPassingReplacementIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.access.Lock()
		s.historyForLocked("b").startRecoveryGate(time.Now())
		s.access.Unlock()
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		require.EqualValues(t, 2, aProbes.Load(), "both confirmations failed")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a replacement in its recovery gate can't take the selection")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "but its passing probe shows the network is up")
	})
}

func TestDataPlaneStream_ReplyDisarmsTimersBeforeHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var failures, slow atomic.Int32
		c := newScriptedConn()
		d := dataplane.NewStream(c, time.Hour, 1<<20, dataPlaneHooks{
			OnResponse:     func(time.Time, string) { <-release },
			OnFailure:      func(adapter.UserFailureKind, error) { failures.Add(1) },
			OnSlowResponse: func() { slow.Add(1) },
		})
		d.FirstResponseTimeout = defaultFirstResponseTimeout
		d.SlowResponseAfter = dataplane.EarlyConfirmAfter
		defer d.Close()
		d.Write([]byte("request"))
		c.reads <- scriptedRead{data: []byte("reply")}
		go d.Read(make([]byte, 8))
		time.Sleep(defaultFirstResponseTimeout + time.Second)
		synctest.Wait()
		assert.Zero(t, slow.Load(), "a reply whose hooks are still running is no slow response")
		assert.Zero(t, failures.Load(), "nor a missing one")
		close(release)
	})
}

func TestAdvanceNetwork_ClearsFailureStreaks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.access.Lock()
		defer s.access.Unlock()
		require.EqualValues(t, 2, streakCountLocked(s, "a", ledger.TCP, time.Now()))
		s.selections[ledger.TCP].lastStreakSwitch = time.Now()
		s.advanceNetworkLocked()
		assert.Zero(t, streakCountLocked(s, "a", ledger.TCP, time.Now()),
			"an old network's failure streak says nothing about the new one")
		assert.True(t, s.selections[ledger.TCP].lastStreakSwitch.IsZero(), "nor does its release cooldown")
	})
}

func TestConfirmation_PauseDropsPendingSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.probeTimeouts.Store(&map[string]time.Duration{"slow": time.Minute})
		obs["b"].TypeName = "slow"
		var aProbes atomic.Int32
		failingProbes(obs["a"], &aProbes, hangUntilDone)
		var woke atomic.Bool
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			if woke.Load() {
				return probeResponderConn(), nil
			}
			return slowProbeResponderConn(40 * time.Second), nil
		}
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(10 * time.Second)
		require.EqualValues(t, 2, aProbes.Load(), "both confirmations failed")
		s.onProbePause(pause.EventNetworkPause)
		time.Sleep(time.Hour)
		woke.Store(true)
		s.onProbePause(pause.EventNetworkWake)
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a switch decided before a pause doesn't act on probes after it")
	})
}

func TestConfirmation_GatedPassAmongFailedReplacementsIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		var aProbes, cProbes atomic.Int32
		// a's probes time out, leaving time for b's to pass between them.
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			aProbes.Add(1)
			return hangUntilDone(ctx)
		}
		failingProbes(obs["c"], &cProbes, hangUntilDone)
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.access.Lock()
		s.historyForLocked("b").startRecoveryGate(time.Now())
		s.access.Unlock()
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(defaultProbeTimeout + time.Second)
		s.access.Lock()
		s.requestProbesLocked([]string{"b"}, probeForced, false)
		s.dispatchProbesLocked()
		s.access.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		require.EqualValues(t, 2, aProbes.Load(), "both confirmations failed")
		require.NotZero(t, cProbes.Load(), "the usable replacement failed its probe")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "a member in its recovery gate passing shows the network is up")
	})
}

func TestConfirmation_RecheckStartsAfterReplacementPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		// a's first two probes time out; later ones pass. Each later one
		// notes, as it starts, whether c's passing outcome was recorded.
		var aProbes atomic.Int32
		var cPassedFirst []bool
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			if aProbes.Add(1) <= 2 {
				return hangUntilDone(ctx)
			}
			s.access.Lock()
			state := s.members["c"]
			cPassedFirst = append(cPassedFirst, state.outcome != nil && state.outcome.success)
			s.access.Unlock()
			return probeResponderConn(), nil
		}
		var bProbes atomic.Int32
		failingProbes(obs["b"], &bProbes, hangUntilDone)
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(time.Second), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(time.Minute)
		synctest.Wait()
		require.GreaterOrEqual(t, aProbes.Load(), int32(3), "a is rechecked")
		s.access.Lock()
		defer s.access.Unlock()
		require.NotEmpty(t, cPassedFirst)
		assert.True(t, cPassedFirst[0], "the recheck starts once c's pass is recorded")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag),
			"a probe of a started before c passed is no recheck after it; the recheck that follows passes")
	})
}

func TestConfirmation_NoRecheckBeforeReplacementPasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		// a's first probe times out and its second fails at once, so the
		// switch is pending while c's probe still runs; later ones pass.
		var aProbes atomic.Int32
		var cPassedFirst []bool
		var cPendingAtSecondStrike bool
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			switch aProbes.Add(1) {
			case 1:
				return hangUntilDone(ctx)
			case 2:
				s.access.Lock()
				cPendingAtSecondStrike = s.members["c"].outcome == nil
				s.access.Unlock()
				return nil, errors.New("probe failed")
			}
			s.access.Lock()
			state := s.members["c"]
			cPassedFirst = append(cPassedFirst, state.outcome != nil && state.outcome.success)
			s.access.Unlock()
			return probeResponderConn(), nil
		}
		var bProbes atomic.Int32
		failingProbes(obs["b"], &bProbes, hangUntilDone)
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(time.Second), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(time.Minute)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		require.True(t, cPendingAtSecondStrike, "the switch is pending while c's probe still runs")
		require.NotEmpty(t, cPassedFirst, "a is rechecked")
		assert.True(t, cPassedFirst[0], "b failing alone doesn't start the recheck; c passing does")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "and a, passing it, keeps the selection")
	})
}

func TestDialContext_CallerCancelIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.scheduler.lastLadderAt.Store(0)
		obs["a"].Dial = hangUntilDone
		var bProbes atomic.Int32
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			bProbes.Add(1)
			return probeResponderConn(), nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(500 * time.Millisecond)
			cancel()
		}()
		_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.Error(t, err)
		synctest.Wait()
		failures, _ := userFailures(s, "a")
		assert.Empty(t, failures, "a caller giving up says nothing about the member")
		assert.Zero(t, bProbes.Load(), "so it starts no ladder")
	})
}

func TestConfirmation_PauseDropsFirstStrike(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aProbes atomic.Int32
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			aProbes.Add(1)
			return hangUntilDone(ctx)
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		time.Sleep(defaultProbeTimeout + time.Second)
		s.onProbePause(pause.EventNetworkPause)
		time.Sleep(time.Second)
		s.onProbePause(pause.EventNetworkWake)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.GreaterOrEqual(t, aProbes.Load(), int32(3), "a is probed again after the wake")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag),
			"a failure before a pause doesn't pair with one after it")
	})
}

func TestSplitHealthy_StreakBumpKeepsTierOrder(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "c")
	recordSuccess(s, "a", 30)
	recordSuccess(s, "b", 500)
	recordSuccess(s, "c", 20)
	s.selections[ledger.TCP].tag.Store("a")
	addUserFailureN(s, "b", int(s.hist.softFailLimit))
	addUserFailureN(s, "c", int(s.hist.softFailLimit))
	generation := s.detector.networkGeneration.Load()
	// Each miss's conn opens after the last was seen, as in a streak.
	for _, at := range []time.Time{time.Now(), time.Now().Add(time.Second)} {
		s.noteUnansweredAt(s.originAt("a", generation), "tcp", "", 0, at, at, at)
	}
	s.access.Lock()
	defer s.access.Unlock()
	now := time.Now().Add(time.Second)
	pool, _ := s.splitHealthyForLocked(s.rankLocked(now), "tcp", now)
	require.Len(t, pool, 3)
	assert.Equal(t, []string{"c", "a", "b"}, []string{pool[0].tag, pool[1].tag, pool[2].tag},
		"a member bumped by its streak ranks within its new tier as any other")
}

func TestAdvanceNetwork_ClearsOutageSuspicion(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	s.access.Lock()
	defer s.access.Unlock()
	s.suspectOutageLocked(time.Now())
	s.advanceNetworkLocked()
	assert.False(t, s.detector.outageSuspectedLocked(), "an outage of the old network says nothing about the new one")
}

func TestStreak_TCPOnlyPassIsNoUDPOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		s.selections[ledger.UDP].tag.Store("a")
		// a's and b's probes time out, so c's pass comes before they fail.
		for _, tag := range []string{"a", "b"} {
			obs[tag].Dial = hangUntilDone
		}
		obs["c"].Networks = []string{"tcp"}
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		s.noteUserResponse(s.originAt("a", generation), "udp", "dns:53", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", "dns:53", time.Now(), time.Now())
		time.Sleep(2 * time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", "dns:53", time.Now(), time.Now())
		s.access.Lock()
		s.requestProbesLocked([]string{"c"}, probeForced, false)
		s.dispatchProbesLocked()
		s.access.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		require.True(t, s.members["c"].outcome.success, "c passed")
		assert.False(t, s.detector.outageSuspectedLocked(), "a TCP-only member passing shows the network is up")
	})
}

func TestDialContext_ClosedGroupDialsNothing(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	var dials atomic.Int32
	for _, tag := range []string{"a", "b"} {
		obs[tag].Dial = func(context.Context) (net.Conn, error) {
			dials.Add(1)
			return newScriptedConn(), nil
		}
	}
	s.Close()
	_, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
	require.ErrorIs(t, err, net.ErrClosed)
	assert.Zero(t, dials.Load(), "a closed group dials no member")
}

func TestDataPlanePacket_WaitFollowsTheSendThatSucceeded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reportedSince time.Time
		var reportedDest string
		c := newScriptedPacketConn()
		joinedDest := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 53}
		var joinedAt time.Time
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnUnanswered: func(since time.Time, dest string) { reportedSince, reportedDest = since, dest },
		})
		c.writeTo = func(p []byte, addr net.Addr) (int, error) {
			if addr == joinedDest {
				return len(p), nil
			}
			time.Sleep(time.Second)
			joinedAt = time.Now()
			d.WriteTo(p, joinedDest)
			return 0, errors.New("send failed")
		}
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		d.WriteTo([]byte("query"), &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 53})
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		assert.Equal(t, "10.0.0.2:53", reportedDest, "the wait is for the datagram that was sent")
		assert.Equal(t, joinedAt, reportedSince, "from when it was sent")
	})
}

func TestDialContext_ConnMissingTheSwitchSweepIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
		primary := newScriptedConn()
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			// By now dialPrimary waits in its select, having checked for a
			// switch. The selection moves off a without waking it, as when
			// the switch lands after the dial result is taken but before
			// the conn is registered, so the switch's sweep misses it.
			time.Sleep(100 * time.Millisecond)
			s.access.Lock()
			s.recordProbeOutcomeLocked("a", &probeOutcome{generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("a")})
			s.selections[ledger.TCP].tag.Store("b")
			s.access.Unlock()
			return primary, nil
		}
		var bDials atomic.Int32
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			bDials.Add(1)
			return newScriptedConn(), nil
		}
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer conn.Close()
		assert.EqualValues(t, 1, bDials.Load(), "the caller gets a conn through the new selection")
		select {
		case <-primary.closed:
		default:
			t.Fatal("the conn on the failed member is closed")
		}
	})
}

func TestDataPlanePacket_SendStillUnderWayIsNotUnanswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var unanswered atomic.Int32
		c := newScriptedPacketConn()
		c.writeTo = func([]byte, net.Addr) (int, error) {
			time.Sleep(2 * defaultUDPUnansweredAfter)
			return 0, os.ErrDeadlineExceeded
		}
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnUnanswered: func(time.Time, string) { unanswered.Add(1) },
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			d.WriteTo([]byte("query"), &net.UDPAddr{})
		}()
		time.Sleep(defaultUDPUnansweredAfter + time.Second)
		_, awaiting := d.AwaitingReply(time.Now(), "", true)
		assert.False(t, awaiting, "a release sweep leaves a handle whose send hasn't gone out")
		<-sent
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		assert.Zero(t, unanswered.Load(), "a datagram that was never sent went unanswered by no one")
	})
}

func TestListenPacket_SessionLeftOnConfirmedFailedMemberMovesOnceStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		recordSuccess(s, "b", 200)
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a", "b")
		dest := metadata.ParseSocksaddrHostPort("dns.test", 53)
		pc, tag := query(t, s, handles, dest, &net.UDPAddr{}, true)
		require.Equal(t, "a", tag)
		time.Sleep(time.Second)
		synctest.Wait()

		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		synctest.Wait()
		require.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "a failed confirmation twice")
		pc2, err := s.ListenPacket(context.Background(), dest)
		require.NoError(t, err)
		require.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "a new flow moves UDP off gated a")
		require.False(t, isClosed(handles["a"][0]), "a session idle at the release is left")

		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		time.Sleep(2250 * time.Millisecond)
		synctest.Wait()
		require.False(t, isClosed(handles["a"][0]), "one unanswered exchange isn't enough")
		pc.WriteTo([]byte("q"), &net.UDPAddr{})
		// The handle's second report waits out udpRepeatSilence.
		time.Sleep(dataplane.UDPRepeatSilence)
		synctest.Wait()
		assert.True(t, isClosed(handles["a"][0]),
			"once a retry goes unanswered too it is moved off a, though a was released for its TCP failures")
		pc.Close()
		pc2.Close()
	})
}

// A session left on a member that is no longer the UDP selection moves once
// a retried exchange to a destination that answered there goes unanswered
// too, whatever moved the selection: a member left only for being slower is
// as dead to the session as one that failed. One-way keepalives too far apart
// to be retries don't close it.
func TestListenPacket_SessionLeftOffTheSelectionMovesOnceStuck(t *testing.T) {
	for _, tc := range []struct {
		name string
		// gap separates the session's two unanswered exchanges.
		gap    time.Duration
		closed bool
	}{
		// A resolver's 5s retry, whose report waits out udpRepeatSilence.
		{"retried", 5 * time.Second, true},
		{"one-way keepalives", 25 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.UDP].tag.Store("a")
				s.selections[ledger.TCP].tag.Store("b")
				handles := map[string][]*scriptedPacketConn{}
				listenScripted(obs, handles, "a")
				dest := metadata.ParseSocksaddrHostPort("dns.test", 53)
				pc, tag := query(t, s, handles, dest, &net.UDPAddr{}, true)
				require.Equal(t, "a", tag)
				time.Sleep(time.Second)
				synctest.Wait()
				// Moved off for being slower: nothing failed.
				s.access.Lock()
				s.selections[ledger.UDP].tag.Store("b")
				s.access.Unlock()

				for range 2 {
					pc.WriteTo([]byte("q"), &net.UDPAddr{})
					time.Sleep(tc.gap)
					synctest.Wait()
				}
				assert.Equal(t, tc.closed, isClosed(handles["a"][0]),
					"a retried exchange going unanswered moves a session off a member that isn't the selection")
				pc.Close()
			})
		})
	}
}

func TestConfirmation_FallbackDialAloneDoesNotSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
		// b accepts connections but blackholes them, so its probe hangs.
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return blackholeConn(), nil }

		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "b's dial succeeding and an old passing probe don't show b delivers")

		time.Sleep(15 * time.Second)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "nor does the switch follow once b's own probe fails")
		conn.Close()
	})
}

func TestConfirmation_FallbackThatAnsweredSwitches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		release, second := make(chan struct{}), make(chan struct{})
		var aDials atomic.Int32
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			switch aDials.Add(1) {
			case 1:
				return nil, errors.New("dial timeout")
			case 2:
				<-release
			default:
				<-second
			}
			return nil, errors.New("dial timeout")
		}
		// b's probes hang, so only its traffic can show it delivers.
		var bDials atomic.Int32
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			if bDials.Add(1) == 1 {
				return probeResponderConn(), nil
			}
			return blackholeConn(), nil
		}

		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		close(release)
		synctest.Wait()
		time.Sleep(time.Second)
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: probe.test\r\n\r\n"))
		require.NoError(t, err)
		_, err = conn.Read(make([]byte, 64))
		require.NoError(t, err)
		close(second)
		synctest.Wait()
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "b answered the fallback conn between the strikes")
		conn.Close()
	})
}

func TestConfirmation_AnsweredFallbackStillRechecksMixedResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		release, second := make(chan struct{}), make(chan struct{})
		var aDials atomic.Int32
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			switch aDials.Add(1) {
			case 1:
				return nil, errors.New("dial timeout")
			case 2:
				<-release
				return nil, errors.New("dial timeout")
			case 3:
				<-second
				return nil, errors.New("dial timeout")
			}
			return probeResponderConn(), nil
		}
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			if adapter.IsProbe(ctx) {
				return slowProbeResponderConn(2 * time.Second), nil
			}
			return probeResponderConn(), nil
		}
		var cProbes atomic.Int32
		failingProbes(obs["c"], &cProbes, hangUntilDone)

		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		close(release)
		synctest.Wait()
		time.Sleep(time.Second)
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: probe.test\r\n\r\n"))
		require.NoError(t, err)
		_, err = conn.Read(make([]byte, 64))
		require.NoError(t, err)
		close(second)
		synctest.Wait()
		require.Positive(t, cProbes.Load(), "c's replacement probe failed since the first strike")
		require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "with c failing too, b answering is no reason to skip the recheck")

		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.GreaterOrEqual(t, aDials.Load(), int32(4), "a is rechecked once b passes")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "and passing it, keeps the selection")
		conn.Close()
	})
}

func TestConfirmation_SelectionPassingDuringPendingSwitchIsNoOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
		// b's replacement probe hangs until it times out.
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) { return hangUntilDone(ctx) }
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		s.access.Lock()
		pending := s.pendingConfirmedFailure.tag
		s.access.Unlock()
		require.Equal(t, "a", pending, "a failed twice; the switch waits on b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		s.access.Lock()
		s.requestProbesLocked([]string{"a"}, probeForced, false)
		s.dispatchProbesLocked()
		s.access.Unlock()
		synctest.Wait()

		time.Sleep(time.Minute)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		require.True(t, s.members["a"].outcome.success, "a passed")
		assert.False(t, s.detector.outageSuspectedLocked(), "b failing while a answers is no outage")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
	})
}

func TestListenPacket_SessionMissingTheReleaseIsReplaced(t *testing.T) {
	for _, tc := range []struct {
		name string
		// before is how many of a's exchanges went unanswered before the
		// listen began, the rest during it.
		before int
	}{
		{"streak reaches the limit during setup", 0},
		{"streak already at the limit", consecutiveUserFailureLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.UDP].tag.Store("a")
				// b's probe hangs, so a release waiting on it gives up and
				// keeps a until the listen moves the selection.
				obs["b"].Dial = hangUntilDone
				unanswered := func() {
					s.access.Lock()
					s.missLocked("udp", 1)
					s.access.Unlock()
					time.Sleep(time.Second)
				}
				for range tc.before {
					unanswered()
				}
				primary := newScriptedPacketConn()
				obs["a"].Listen = func(context.Context) (net.PacketConn, error) {
					// Another session's unanswered exchanges, or the end
					// of a cooldown, release a while this one is set up.
					for range consecutiveUserFailureLimit - tc.before {
						unanswered()
					}
					s.access.Lock()
					s.selections[ledger.UDP].tag.Store("b")
					s.access.Unlock()
					return primary, nil
				}
				var bListens atomic.Int32
				obs["b"].Listen = func(context.Context) (net.PacketConn, error) {
					bListens.Add(1)
					return newScriptedPacketConn(), nil
				}
				pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("dns.test", 53))
				require.NoError(t, err)
				defer pc.Close()
				assert.EqualValues(t, 1, bListens.Load(), "the caller gets a session through the new selection")
				assert.True(t, isClosed(primary), "the session on the released member is closed")
			})
		})
	}
}

func TestDial_ConnMissingTheStreakReleaseIsReplaced(t *testing.T) {
	for _, tc := range []struct {
		name string
		// before is how many of a's requests went unanswered before the
		// dial began, the rest during it.
		before int
	}{
		{"streak reaches the limit during setup", 0},
		{"streak already at the limit", consecutiveUserFailureLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.TCP].tag.Store("a")
				unanswered := func() {
					s.access.Lock()
					s.missLocked("tcp", 1)
					s.access.Unlock()
					time.Sleep(time.Second)
				}
				for range tc.before {
					unanswered()
				}
				primary := newScriptedConn()
				obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return probeResponderConn(), nil
					}
					// Other conns' unanswered requests release a while this
					// one is set up.
					for range consecutiveUserFailureLimit - tc.before {
						unanswered()
					}
					s.access.Lock()
					s.selections[ledger.TCP].tag.Store("b")
					s.access.Unlock()
					return primary, nil
				}
				// b's probe hangs, so a release waiting on it keeps a until
				// the dial moves the selection.
				var bDials atomic.Int32
				obs["b"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return hangUntilDone(ctx)
					}
					bDials.Add(1)
					return newScriptedConn(), nil
				}
				conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
				require.NoError(t, err)
				defer conn.Close()
				assert.EqualValues(t, 1, bDials.Load(), "the caller gets a conn through the new selection")
				select {
				case <-primary.closed:
				default:
					t.Error("the conn on the released member is closed")
				}
			})
		})
	}
}

func TestDial_PendingSetupFailsOverOnAStreakRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		obs["a"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return probeResponderConn(), nil
			}
			return hangUntilDone(ctx)
		}
		var bDials atomic.Int32
		obs["b"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn != "probe.test" {
				bDials.Add(1)
			}
			return probeResponderConn(), nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			conn, err := s.DialContext(ctx, "tcp", metadata.ParseSocksaddr("x.test:443"))
			if err == nil {
				conn.Close()
			}
			done <- err
		}()
		// a's early confirmation passes, and every probe is done.
		time.Sleep(dataplane.EarlyConfirmAfter + time.Second)
		synctest.Wait()
		// Other conns' unanswered requests release a.
		for range consecutiveUserFailureLimit {
			s.access.Lock()
			s.missLocked("tcp", 1)
			s.access.Unlock()
			time.Sleep(time.Second)
		}
		s.access.Lock()
		s.switchSelectionLocked("tcp", "a", "b", switchReason{text: "consecutive failures", released: true})
		s.access.Unlock()
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
			assert.EqualValues(t, 1, bDials.Load(), "the pending setup fails over to b")
		default:
			// Ended, so the bubble can exit and report this.
			cancel()
			<-done
			t.Fatal("the setup through a, released, is still pending")
		}
	})
}

func TestDial_PendingSetupFailsOverOnAConfirmedSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		obs["a"].Dial = hangUntilDone
		var bDials atomic.Int32
		obs["b"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn != "probe.test" {
				bDials.Add(1)
			}
			return probeResponderConn(), nil
		}
		// a's confirmation fails before the dial; the switch it calls for
		// comes while the dial is pending.
		seedProbe(s, "a", false, 0)
		time.Sleep(time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			conn, err := s.DialContext(ctx, "tcp", metadata.ParseSocksaddr("x.test:443"))
			if err == nil {
				conn.Close()
			}
			done <- err
		}()
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		s.access.Lock()
		s.switchSelectionLocked("tcp", "a", "b", switchReason{text: "failed confirmation"})
		s.access.Unlock()
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
			assert.EqualValues(t, 1, bDials.Load(), "the pending setup fails over to b")
		default:
			// Ended, so the bubble can exit and report this.
			cancel()
			<-done
			t.Fatal("the setup through a, switched off for its failed probe, is still pending")
		}
	})
}

func TestOutage_TrafficSeenBeforeItsFailuresLeavesItSuspected(t *testing.T) {
	for _, tc := range []struct {
		name string
		// peer is a reset from the far end rather than an answer.
		peer bool
		// before is whether the traffic was seen before the failures began.
		before bool
		want   bool
	}{
		{"answer seen before", false, true, true},
		{"answer seen since", false, false, false},
		{"reset seen before", true, true, true},
		{"reset seen since", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.TCP].tag.Store("a")
				time.Sleep(time.Second)
				evidence := time.Now()
				time.Sleep(time.Second)
				s.access.Lock()
				s.suspectOutageLocked(evidence)
				s.access.Unlock()
				seen := evidence.Add(500 * time.Millisecond)
				if tc.before {
					seen = evidence.Add(-500 * time.Millisecond)
				}
				// Reported after the suspicion began.
				origin := s.originAt("a", s.detector.networkGeneration.Load())
				if tc.peer {
					s.recordUserFailureAt(seen, origin, adapter.UserFailureReset,
						seen.Add(-time.Millisecond), seen.Add(-time.Millisecond), "tcp", 0, peerResetErr())
				} else {
					s.noteAnswer(origin, "tcp", "", 0, seen, seen)
				}
				s.access.Lock()
				suspected := s.detector.outageSuspectedLocked()
				s.access.Unlock()
				assert.Equal(t, tc.want, suspected)
			})
		})
	}
}

func TestConfirmation_TrafficSinceTheFailureShowsTheNetworkUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		// up is what showed the network up after the confirmation failed.
		up         string
		wantOutage bool
	}{
		{"nothing", "", true},
		{"the far end answered a failed conn", "peer", false},
		{"a conn was answered", "answer", false},
		{"a reset seen before the failure, reported after", "late peer", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.TCP].tag.Store("a")
				time.Sleep(time.Second)
				since := time.Now()
				time.Sleep(time.Second)
				switch tc.up {
				case "peer":
					now := time.Now()
					s.recordUserFailureAt(now, s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureReset,
						now.Add(-time.Millisecond), now.Add(-time.Millisecond), "tcp", 0, peerResetErr())
				case "answer":
					now := time.Now()
					s.noteAnswer(s.originAt("a", s.detector.networkGeneration.Load()), "tcp", "", 0, now, now)
				case "late peer":
					seen := since.Add(-500 * time.Millisecond)
					s.recordUserFailureAt(seen, s.originAt("a", s.detector.networkGeneration.Load()), adapter.UserFailureReset,
						seen.Add(-time.Millisecond), seen.Add(-time.Millisecond), "tcp", 0, peerResetErr())
				}
				time.Sleep(time.Second)

				s.access.Lock()
				defer s.access.Unlock()
				for _, tag := range []string{"a", "b"} {
					s.recordProbeOutcomeLocked(tag, &probeOutcome{
						started: since, generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked(tag),
					})
				}
				p := &s.pendingConfirmedFailure
				p.tag, p.since, p.at = "a", since, time.Now()
				s.tryPendingConfirmedSwitchLocked()
				assert.Equal(t, tc.wantOutage, s.detector.outageSuspectedLocked())
			})
		})
	}
}

func TestListenPacket_SessionSetUpAcrossASwitchOnDelayIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		primary := newScriptedPacketConn()
		obs["a"].Listen = func(context.Context) (net.PacketConn, error) {
			time.Sleep(time.Second)
			s.access.Lock()
			s.selections[ledger.UDP].tag.Store("b")
			s.access.Unlock()
			return primary, nil
		}
		var bListens atomic.Int32
		obs["b"].Listen = func(context.Context) (net.PacketConn, error) {
			bListens.Add(1)
			return newScriptedPacketConn(), nil
		}
		pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("dns.test", 53))
		require.NoError(t, err)
		defer pc.Close()
		assert.Zero(t, bListens.Load(), "a member that moved off the selection without failing keeps the session")
		assert.False(t, isClosed(primary))
	})
}

func TestStreak_ReleasedToASoftDemotedMemberWhenEveryCleanOneFails(t *testing.T) {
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
		for range consecutiveUserFailureLimit {
			s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
			time.Sleep(time.Second)
		}
		for range 5 {
			_, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			time.Sleep(time.Second)
			synctest.Wait()
		}
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "c is the only member that passes")
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "c passing shows the device's network is up")
	})
}

func TestStreak_CleanMemberStillProbingIsPreferredToASoftOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(time.Second), nil }
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		for range s.hist.softFailLimit {
			require.True(t, s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
			time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
		}
		s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
		time.Sleep(time.Second)
		since := time.Now()
		s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		s.access.Lock()
		cPassed, bPending := s.passedSinceLocked("c", since), s.probePendingLocked("b")
		s.access.Unlock()
		require.True(t, cPassed, "c has passed")
		require.True(t, bPending, "b's probe is still running")
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "b's probe is still running")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		_, _, err = s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "a passing clean member is preferred to a soft one")
	})
}

func TestStreak_SoftReplacementLasts(t *testing.T) {
	for _, tc := range []struct {
		name string
		// aPasses makes a, released for its streak, a soft member that passes
		// probes too.
		aPasses bool
		// cDelay is how long c's probe takes, so b's older delay can beat it.
		cDelay time.Duration
	}{
		{"despite its own earlier streak", true, 0},
		{"over a faster member whose probe failed", false, 400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b", "c")
				down := func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
				obs["a"].Dial, obs["b"].Dial = down, down
				if tc.aPasses {
					obs["a"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				}
				obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(tc.cDelay), nil }
				generation := s.detector.networkGeneration.Load()
				for range s.hist.softFailLimit {
					require.True(t, s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
					time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
				}
				for range consecutiveUserFailureLimit {
					s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
					time.Sleep(time.Second)
				}
				var picks []string
				for range 8 {
					_, _, err := s.selectOutbound("tcp", "")
					require.NoError(t, err)
					picks = append(picks, loadString(&s.selections[ledger.TCP].tag))
					time.Sleep(time.Second)
					synctest.Wait()
				}
				assert.Equal(t, []string{"c", "c", "c", "c", "c", "c", "c", "c"}, picks)
			})
		})
	}
}

func TestStreak_NeverReleasedBelowTheSoftTier(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(s *MutableAutoSelect, d *grouptest.Outbound)
	}{
		{"hard-demoted", func(s *MutableAutoSelect, _ *grouptest.Outbound) {
			generation := s.detector.networkGeneration.Load()
			for range s.hist.consecutiveFailLimit {
				require.True(t, s.recordUserFailure(s.originAt("d", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
				time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
			}
		}},
		{"last resort", func(_ *MutableAutoSelect, d *grouptest.Outbound) { d.TypeName = lConst.TypeUnbounded }},
		{"soft past retention", func(s *MutableAutoSelect, _ *grouptest.Outbound) {
			// More than switchPenaltyAltFactor times faster than the others, so
			// d stays soft past softFailLimit.
			recordSuccess(s, "d", 2)
			generation := s.detector.networkGeneration.Load()
			for range s.hist.softFailLimit + 1 {
				require.True(t, s.recordUserFailure(s.originAt("d", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
				time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
			}
			s.access.Lock()
			defer s.access.Unlock()
			for _, c := range s.rankLocked(time.Now()) {
				if c.tag == "d" {
					require.Equal(t, demoteSoft, c.demote)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b", "d")
				down := func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
				obs["a"].Dial, obs["b"].Dial = down, down
				obs["d"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				tc.setup(s, obs["d"])
				generation := s.detector.networkGeneration.Load()
				for range consecutiveUserFailureLimit {
					s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
					time.Sleep(time.Second)
				}
				for range 5 {
					_, _, err := s.selectOutbound("tcp", "")
					require.NoError(t, err)
					assert.NotEqual(t, "d", loadString(&s.selections[ledger.TCP].tag))
					time.Sleep(time.Second)
					synctest.Wait()
				}
			})
		})
	}
}

func TestStreak_ReplacementKeepsFailuresAfterItsProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		down := func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["a"].Dial, obs["b"].Dial = down, down
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		// A streak makes c soft; the dedupe keeps its window at one failure,
		// within retention.
		for range consecutiveUserFailureLimit {
			s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil)
			time.Sleep(time.Second)
		}
		for range consecutiveUserFailureLimit {
			s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
			time.Sleep(time.Second)
		}
		synctest.Wait()
		// c's probe passed; this failure comes after it.
		s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureReset, time.Now(), "tcp", nil)
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		require.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag))
		_, ok := s.peekHistoryLocked("c")
		require.True(t, ok)
		assert.False(t, s.limitReachedAtOf("c", ledger.TCP).IsZero(),
			"a failure after the probe that chose c still counts")
	})
}

func TestRank_ForgivenProbeFailureStillRanksAfterAPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(200 * time.Millisecond), nil }
		evidence := time.Now()
		s.access.Lock()
		s.requestProbesLocked([]string{"a", "b"}, probeForced, false)
		s.dispatchProbesLocked()
		s.access.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		s.suspectOutageLocked(evidence)
		s.endOutageLocked()
		_, consec, _, _ := s.histories["a"].snapshot(time.Now(), s.hist.userFailureWindow)
		require.Zero(t, consec, "a's probe failure is forgiven")
		ranked := s.rankLocked(time.Now())
		require.Len(t, ranked, 2)
		assert.Equal(t, "b", ranked[0].tag, "a's latest probe failed, forgiven or not")
	})
}

func TestApplyStickiness_NotBeatenOnDelayByAMemberWhoseProbeFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "x")
		recordSuccess(s, "a", 150)
		recordSuccess(s, "x", 20)
		evidence := time.Now()
		for _, ob := range obs {
			ob.Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("network down") }
		}
		s.access.Lock()
		s.requestProbesLocked([]string{"a", "x"}, probeForced, false)
		s.dispatchProbesLocked()
		s.access.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		s.access.Lock()
		s.suspectOutageLocked(evidence)
		s.endOutageLocked()
		_, consec, _, _ := s.histories["x"].snapshot(time.Now(), s.hist.userFailureWindow)
		s.access.Unlock()
		require.Zero(t, consec, "x's probe failure is forgiven")
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "x's delay predates its failed probe")
	})
}

func TestApplyStickiness_NotReleasedAsUnmeasuredToAMemberWhoseProbeFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "x")
		s.defaultURL = "http://probe.test/"
		s.cfg.ladderCooldown = time.Hour
		s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
		recordSuccess(s, "a", 150)
		s.selections[ledger.TCP].tag.Store("a")
		for _, ob := range obs {
			ob.Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("network down") }
		}
		generation := s.detector.networkGeneration.Load()
		for range s.hist.softFailLimit {
			require.True(t, s.recordUserFailure(s.originAt("a", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
			time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
		}
		probe := func(tags ...string) {
			s.access.Lock()
			s.requestProbesLocked(tags, probeForced, false)
			s.dispatchProbesLocked()
			s.access.Unlock()
			time.Sleep(time.Second)
			synctest.Wait()
		}
		// x has never passed a probe, and this failure of it is counted.
		probe("x")
		evidence := time.Now()
		probe("a", "x")
		s.access.Lock()
		s.suspectOutageLocked(evidence)
		s.endOutageLocked()
		_, consec, _, _ := s.histories["a"].snapshot(time.Now(), s.hist.userFailureWindow)
		s.access.Unlock()
		require.Zero(t, consec, "a's probe failure in the outage is forgiven")
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "x's latest probe failed too")
	})
}

func TestRemove_RemovedMembersConnsStopReporting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		c := newScriptedConn()
		conn := s.stream("tcp", metadata.Socksaddr{}).wrap(c, s.originOf(obs["a"], primaryRoute, generation), nil)
		defer conn.Close()
		conn.Write([]byte("request"))
		_, err := s.Remove("a")
		require.NoError(t, err)
		s.access.Lock()
		s.addMemberLocked("a", &grouptest.Outbound{Name: "a"})
		s.tags = append(s.tags, "a")
		s.suspectOutageLocked(time.Now())
		s.access.Unlock()
		c.reads <- scriptedRead{data: []byte("reply")}
		conn.Read(make([]byte, 8))
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		assert.True(t, s.detector.outageSuspectedLocked(), "an answer on a removed member's conn says nothing about a member added later under its tag")
	})
}

func TestProbe_FailureStartedDuringAnOutageIsForgivenAfterItEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		generation := s.detector.networkGeneration.Load()
		suspectTestOutage(s)
		time.Sleep(time.Second)
		started := time.Now()
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(5 * time.Second)
		s.access.Lock()
		defer s.access.Unlock()
		require.False(t, s.detector.outageSuspectedLocked())
		s.recordProbeOutcomeLocked("b", &probeOutcome{started: started, generation: generation})
		_, consec, _, _ := s.historyForLocked("b").snapshot(time.Now(), s.hist.userFailureWindow)
		assert.Zero(t, consec, "a probe that ran into the outage failed for the network, not the member")
	})
}

func TestStreak_ReleasedWithinTheSoftTier(t *testing.T) {
	for _, tc := range []struct {
		name string
		// bProbe is how long b's probes take to answer; b's delay is what
		// they measure.
		bProbe time.Duration
		bDelay uint32
	}{
		{"failing selection ranks first", 0, 20},
		{"failing selection ranks second", 0, 9},
		{"failing selection is much faster", 300 * time.Millisecond, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				recordSuccess(s, "b", tc.bDelay)
				obs["a"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				obs["b"].Dial = func(context.Context) (net.Conn, error) {
					if tc.bProbe > 0 {
						return slowProbeResponderConn(tc.bProbe), nil
					}
					return probeResponderConn(), nil
				}
				generation := s.detector.networkGeneration.Load()
				for range s.hist.softFailLimit {
					require.True(t, s.recordUserFailure(s.originAt("b", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
					time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
				}
				for range consecutiveUserFailureLimit {
					s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
					time.Sleep(time.Second)
				}
				released := false
				for range 5 {
					_, _, err := s.selectOutbound("tcp", "")
					require.NoError(t, err)
					now := loadString(&s.selections[ledger.TCP].tag)
					require.False(t, released && now != "b", "a's traffic is failing: it doesn't win the selection back")
					released = now == "b"
					time.Sleep(time.Second)
					synctest.Wait()
				}
				assert.True(t, released, "b passes its probe and a's traffic keeps failing")
			})
		})
	}
}

// A destination's reply through the old UDP selection, seen before a switch
// but reported after it, is inherited as one reported before it is: the new
// selection's misses to it count, so a dead one is left as soon.
func TestUDPStreak_ReplyReportedAfterTheSwitchIsInherited(t *testing.T) {
	heldFor := func(lateReply bool) time.Duration {
		var held time.Duration
		synctest.Test(t, func(t *testing.T) {
			s, obs := passingProbesGroup(t, "a", "b")
			s.selections[ledger.UDP].tag.Store("a")
			handles := map[string][]*scriptedPacketConn{}
			listenScripted(obs, handles, "a", "b")
			dest := metadata.ParseSocksaddrHostPort("vpn.test", 51820)
			generation := s.detector.networkGeneration.Load()
			time.Sleep(time.Second)
			replied := time.Now()
			reply := func() {
				s.noteUserResponse(s.originAt("a", generation), "udp", dest.String(), replied.Add(-time.Second), replied)
			}
			if !lateReply {
				reply()
			}
			s.access.Lock()
			s.switchSelectionLocked("udp", "a", "b", switchReason{text: "beaten on delay"})
			s.access.Unlock()
			if lateReply {
				time.Sleep(10 * time.Millisecond)
				reply()
			}
			// b's relay is dead: the app retries on fresh sessions, and a
			// session that lands on a, as a trial, is answered.
			start := time.Now()
			for time.Since(start) < time.Minute && loadString(&s.selections[ledger.UDP].tag) == "b" {
				pc, err := s.ListenPacket(context.Background(), dest)
				require.NoError(t, err)
				drain(pc)
				pc.WriteTo([]byte("q"), &net.UDPAddr{})
				if ha := handles["a"]; len(ha) > 0 && pc.(interface{ Tag() string }).Tag() == "a" {
					ha[len(ha)-1].in <- []byte("r")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				pc.Close()
			}
			held = time.Since(start)
		})
		return held
	}
	inOrder, late := heldFor(false), heldFor(true)
	t.Logf("dead b held: reply before switch %v, reply reported after switch %v", inOrder, late)
	assert.Equal(t, inOrder, late)
	assert.Less(t, late, 15*time.Second)
}

func TestUDPStreak_ReplacementInheritsTheFailedSelectionsDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		for _, ob := range obs {
			ob.Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		}
		// b's probe passes first, so a is released to b.
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(100 * time.Millisecond), nil }
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		dests := []string{"198.51.100.1:443", "198.51.100.2:443"}
		for _, dest := range dests {
			s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		}
		fail := func(tag string) string {
			for i := range consecutiveUserFailureLimit {
				time.Sleep(time.Second)
				s.noteUnanswered(s.originAt(tag, generation), "udp", dests[i%len(dests)], time.Now(), time.Now())
			}
			for range 3 {
				_, _, err := s.selectOutbound("udp", "")
				require.NoError(t, err)
				time.Sleep(time.Second)
				synctest.Wait()
			}
			return loadString(&s.selections[ledger.UDP].tag)
		}
		require.Equal(t, "b", fail("a"))
		assert.Equal(t, "c", fail("b"), "dest answered through a, so b failing it is b's failure")
		assert.Equal(t, "c", fail("c"), "b never delivered dest itself, so c doesn't inherit it")
	})
}

func TestOutage_RecheckedUntilAMemberAnswers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aPasses bool
		// idle leaves background probing stopped; paused has the network
		// paused through the first recheck, then woken.
		idle, paused bool
		want         string
	}{
		{"the selection stays down", false, false, false, "b"},
		{"the device's network came back", true, false, false, "a"},
		{"probing is idle", false, true, false, "a"},
		{"a pause outlasts a recheck", false, false, true, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				ctx := pause.WithDefaultManager(s.ctx)
				pm := &delayedPauseManager{Manager: service.FromContext[pause.Manager](ctx)}
				s.ctx = service.ContextWith[pause.Manager](ctx, pm)
				var up atomic.Bool
				obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
					if tc.aPasses && up.Load() {
						return probeResponderConn(), nil
					}
					// Blackholed: a probe fails only at its timeout.
					<-ctx.Done()
					return nil, ctx.Err()
				}
				obs["b"].Dial = func(context.Context) (net.Conn, error) {
					if up.Load() {
						return slowProbeResponderConn(200 * time.Millisecond), nil
					}
					return nil, errors.New("unreachable")
				}
				s.access.Lock()
				s.scheduler.probing = !tc.idle
				s.suspectOutageLocked(time.Now())
				s.access.Unlock()
				if tc.paused {
					pm.networkPaused.Store(true)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				up.Store(true)
				if tc.paused {
					pm.networkPaused.Store(false)
					s.onProbePause(pause.EventNetworkWake)
				}
				// A recheck, backed off by now, finds b, then a's probe started
				// with b's fails as the outage's, and one started after b
				// passed decides.
				time.Sleep(outageRecheckMax + 2*defaultProbeTimeout + time.Second)
				synctest.Wait()
				s.access.Lock()
				defer s.access.Unlock()
				assert.Equal(t, tc.idle, s.detector.outageSuspectedLocked(), "a recheck finds b answering unless probing is idle")
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func TestOutage_SelectionAnsweringAfterTheOutageKeepsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var up atomic.Bool
		// a's validation stays blackholed though its traffic is served again.
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			if up.Load() {
				return slowProbeResponderConn(200 * time.Millisecond), nil
			}
			return nil, errors.New("unreachable")
		}
		generation := s.detector.networkGeneration.Load()
		s.access.Lock()
		s.scheduler.probing = true
		s.suspectOutageLocked(time.Now())
		s.access.Unlock()
		// Between rechecks, so the next one finds b 4s later.
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		up.Store(true)
		time.Sleep(5 * time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(2*defaultProbeTimeout + time.Second)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		require.False(t, s.detector.outageSuspectedLocked())
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a serves traffic again, whatever its probes say")
	})
}

func TestOutage_UserTrafficTriesAnotherMemberWhenProbesCantDecide(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setupFails makes a's latest setup fail locally, as during an
		// outage of the device's own network.
		setupFails bool
		want       string
	}{
		{"the selection accepts conns but doesn't answer", false, "b"},
		{"the selection's setups fail locally", true, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				probeDown := errors.New("probe endpoint down")
				obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					switch {
					case dest.Fqdn == "probe.test":
						return nil, probeDown
					case tc.setupFails:
						return nil, errors.New("network is unreachable")
					}
					return newScriptedConn(), nil
				}
				// b answers whatever it's sent.
				obs["b"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return nil, probeDown
					}
					return probeResponderConn(), nil
				}
				generation := s.detector.networkGeneration.Load()
				conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				if err == nil {
					conn.Close()
				}
				for range consecutiveUserFailureLimit {
					s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
					time.Sleep(time.Second)
				}
				suspectTestOutage(s)
				time.Sleep(3 * time.Second)
				conn, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				if err == nil {
					// The caller gives up as an app would.
					defer time.AfterFunc(5*time.Second, func() { conn.Close() }).Stop()
					conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
					conn.Read(make([]byte, 64))
					conn.Close()
				}
				synctest.Wait()
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func TestHardDemotion_ReleasedOnlyOnceAReplacementPassesSince(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bUp    bool
		want   string
		reason string
	}{
		{"the device's network is down", false, "a", "b failing too says the network failed a's probe"},
		{"only the selection is down", true, "b", "b passing shows a failed on its own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("unreachable") }
				obs["b"].Dial = func(context.Context) (net.Conn, error) {
					if tc.bUp {
						return probeResponderConn(), nil
					}
					return nil, errors.New("unreachable")
				}
				// a failed two probes while serving, then a third once the
				// network went down: hard-demoted.
				for range s.hist.consecutiveFailLimit {
					seedProbe(s, "a", false, 0)
					time.Sleep(time.Second)
				}
				for range 3 {
					_, _, err := s.selectOutbound("tcp", "")
					require.NoError(t, err)
					time.Sleep(time.Second)
					synctest.Wait()
				}
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag), tc.reason)
			})
		})
	}
}

// newTrialTestMUR is newConfirmationTestMUR, a selected, with every probe
// failing as the probe endpoint being down. Each member's user dials go to
// user[tag], or answer when it has none.
func newTrialTestMUR(t *testing.T, user map[string]func() (net.Conn, error), tags ...string) *MutableAutoSelect {
	s, obs := newConfirmationTestMUR(t, tags...)
	for _, tag := range tags {
		dial := user[tag]
		if dial == nil {
			dial = func() (net.Conn, error) { return probeResponderConn(), nil }
		}
		obs[tag].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, errors.New("probe endpoint down")
			}
			return dial()
		}
	}
	return s
}

// dialAndRead dials through s and waits up to 5s for an answer, as a caller.
func dialAndRead(s *MutableAutoSelect) {
	conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
	if err != nil {
		return
	}
	defer conn.Close()
	defer time.AfterFunc(5*time.Second, func() { conn.Close() }).Stop()
	conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
	conn.Read(make([]byte, 64))
}

func silent() (net.Conn, error) { return newScriptedConn(), nil }

func TestTrial_MadeWhenProbesCantDecide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		dialAndRead(s)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		require.False(t, s.detector.outageSuspectedLocked())
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "a failed its probe and b none since, so user traffic decides")
	})
}

func TestTrial_BacksOffAfterOneFailsAndStillFindsAWorkingMember(t *testing.T) {
	for _, suspected := range []bool{true, false} {
		t.Run(fmt.Sprintf("outage suspected %v", suspected), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// b accepts its trial and never answers it, so no request
				// falls back to a and makes a streak; c serves.
				s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent, "b": silent}, "a", "b", "c")
				generation := s.detector.networkGeneration.Load()
				dialAndRead(s)
				seedProbe(s, "a", false, 0)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
				if suspected {
					suspectTestOutage(s)
				}
				time.Sleep(3 * time.Second)
				dialAndRead(s) // b's trial fails
				for range 3 {
					time.Sleep(3 * time.Second)
					dialAndRead(s)
					synctest.Wait()
				}
				require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "b's trial failing says every member may be down: no trial yet")
				time.Sleep(trialRetryAfter)
				dialAndRead(s) // c's trial answers
				synctest.Wait()
				require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "after a failed trial an answer may only mean the network is back")
				time.Sleep(time.Second)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
				assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "a failing a conn opened after c answered settles it")
			})
		})
	}
}

func TestTrial_ResultForAnEarlierSelectionIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){
			"a": silent,
			"b": func() (net.Conn, error) { return slowProbeResponderConn(2 * time.Second), nil },
		}, "a", "b", "c")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		suspectTestOutage(s)
		time.Sleep(3 * time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			dialAndRead(s) // b's trial, for a, answers 2s later
		}()
		time.Sleep(time.Second)
		// The selection moves to c meanwhile, and c goes unanswered.
		s.selections[ledger.TCP].tag.Store("c")
		s.noteUnanswered(s.originAt("c", generation), "tcp", "", time.Now(), time.Now())
		<-done
		synctest.Wait()
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "b's trial was made for a, not c")
	})
}

func TestTrial_NotArmedByADiscardedReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		waiting := time.Now()
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", waiting.Add(-time.Hour), time.Now())
		time.Sleep(time.Second)
		// a answered another conn meanwhile, so this wait was the conn's own.
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), waiting)
		suspectTestOutage(s)
		time.Sleep(3 * time.Second)
		dialAndRead(s)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
	})
}

func TestTrial_StateIsTheSelections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// a's first conn goes unanswered; later ones, as a trial for c would
		// be, answer.
		var aDials atomic.Int32
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": func() (net.Conn, error) {
			if aDials.Add(1) == 1 {
				return silent()
			}
			return probeResponderConn(), nil
		}}, "a", "b", "c")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		s.selections[ledger.TCP].tag.Store("c")
		suspectTestOutage(s)
		time.Sleep(3 * time.Second)
		dialAndRead(s)
		synctest.Wait()
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "c never went unanswered")
	})
}

func TestHardDemotion_HeldPastStaleOrUnmeasuredReplacements(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(s *MutableAutoSelect, before time.Time)
	}{
		{"b's pass is of a probe started before a's failure", func(s *MutableAutoSelect, before time.Time) {
			s.access.Lock()
			defer s.access.Unlock()
			s.recordProbeOutcomeLocked("b", &probeOutcome{
				success: true, delayMs: 20, started: before, generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("b"),
			})
		}},
		{"b was never measured", func(s *MutableAutoSelect, _ time.Time) {
			s.access.Lock()
			defer s.access.Unlock()
			s.histories["b"] = newLocalHistory()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				down := func(context.Context) (net.Conn, error) { return nil, errors.New("unreachable") }
				obs["a"].Dial, obs["b"].Dial = down, down
				before := time.Now()
				for range s.hist.consecutiveFailLimit {
					time.Sleep(time.Second)
					seedProbe(s, "a", false, 0)
				}
				tc.setup(s, before)
				for range 3 {
					_, _, err := s.selectOutbound("tcp", "")
					require.NoError(t, err)
					time.Sleep(time.Second)
					synctest.Wait()
				}
				assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "nothing since a's failure shows the network up")
			})
		})
	}
}

func TestOutage_RecheckReachesEveryMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c", "d", "e")
		var up atomic.Bool
		down := func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		for _, tag := range []string{"a", "b", "c", "d"} {
			obs[tag].Dial = down
		}
		// Only e, ranked last, comes back.
		obs["e"].Dial = func(ctx context.Context) (net.Conn, error) {
			if up.Load() {
				return probeResponderConn(), nil
			}
			return down(ctx)
		}
		s.access.Lock()
		s.scheduler.probing = true
		s.suspectOutageLocked(time.Now())
		s.access.Unlock()
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		up.Store(true)
		time.Sleep(3*outageRecheckInterval + defaultProbeTimeout)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.detector.outageSuspectedLocked(), "a recheck reaches e")
	})
}

func TestProbe_ForgivenAcrossALaterOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 110)
		generation := s.detector.networkGeneration.Load()
		outage := func() {
			suspectTestOutage(s)
			time.Sleep(2 * time.Second)
			s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			time.Sleep(time.Second)
		}
		suspectTestOutage(s)
		time.Sleep(time.Second)
		started := time.Now()
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		outage()
		s.access.Lock()
		defer s.access.Unlock()
		s.recordProbeOutcomeLocked("b", &probeOutcome{started: started, generation: generation})
		_, consec, _, _ := s.historyForLocked("b").snapshot(time.Now(), s.hist.userFailureWindow)
		assert.Zero(t, consec, "the probe ran into the first outage")
	})
}

func TestRemove_ConnSetUpAcrossARemovalDoesNotReport(t *testing.T) {
	for _, reuseOutbound := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse outbound=%t", reuseOutbound), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newTestMUR(t, "a", "b")
				origin := s.originOf(obs["a"], primaryRoute, s.detector.networkGeneration.Load())
				ob := obs["a"]
				if !reuseOutbound {
					ob = &grouptest.Outbound{Name: "a"}
				}
				readd(t, s, ob)
				suspectTestOutage(s)
				// A dial through the removed membership returns only now.
				c := newScriptedConn()
				conn := s.stream("tcp", metadata.Socksaddr{}).wrap(c, origin, nil)
				defer conn.Close()
				conn.Write([]byte("request"))
				c.reads <- scriptedRead{data: []byte("reply")}
				conn.Read(make([]byte, 8))
				synctest.Wait()
				s.access.Lock()
				defer s.access.Unlock()
				assert.True(t, s.detector.outageSuspectedLocked(), "the reply was on the removed membership")
			})
		})
	}
}

func TestTrial_StuckUDPSessionIsClosedForATrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		c := newScriptedPacketConn()
		pc := s.wrapPacket(c, s.originOf(obs["a"], primaryRoute, generation), metadata.SocksaddrFromNet(dest), nil)
		defer pc.Close()
		s.noteSelectionSetup(s.originAt("a", s.detector.networkGeneration.Load()), "udp", true)
		drain(pc)
		pc.WriteTo([]byte("query"), dest)
		c.replies <- scriptedDatagram{[]byte("reply"), dest}
		time.Sleep(time.Second)
		suspectTestOutage(s)
		// dest answered through a before; now it doesn't.
		pc.WriteTo([]byte("query"), dest)
		sent := time.Now()
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		require.False(t, isClosed(c), "a session that has had replies keeps its grace for a trial, as for a release")
		time.Sleep(time.Until(sent.Add(dataplane.UDPRepeatSilence)))
		synctest.Wait()
		require.True(t, isClosed(c), "the stuck session is closed, so the app's next datagram sets up one a trial can take")
	})
}

func TestTrial_SelectionChangingDuringSetupKeepsItsOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){
			"a": silent,
			"b": func() (net.Conn, error) {
				<-release
				return probeResponderConn(), nil
			},
		}, "a", "b", "c")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		suspectTestOutage(s)
		time.Sleep(3 * time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			dialAndRead(s) // b's trial, for a, set up only after the change
		}()
		synctest.Wait()
		s.selections[ledger.TCP].tag.Store("c")
		s.noteUnanswered(s.originAt("c", generation), "tcp", "", time.Now(), time.Now())
		close(release)
		<-done
		synctest.Wait()
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "b's trial was chosen for a")
	})
}

func TestTrial_PendingMoveNeedsAConnOpenedAfterTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		s.failTrial("tcp")
		// b's trial for a answers after a's conn below opened.
		opened := time.Now()
		time.Sleep(time.Second)
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", opened, time.Now())
		require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a's conn opened before b answered may have failed for the outage")
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag))
	})
}

func TestHardDemotion_ReleasedToTheMemberThatPassed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		// b is fastest by its pass from before, and its probe now hangs;
		// only c passes.
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("unreachable") }
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(100 * time.Millisecond), nil }
		before := time.Now()
		for range s.hist.consecutiveFailLimit {
			time.Sleep(time.Second)
			seedProbe(s, "a", false, 0)
		}
		s.access.Lock()
		s.recordProbeOutcomeLocked("b", &probeOutcome{
			success: true, delayMs: 15, started: before, generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("b"),
		})
		s.access.Unlock()
		for range 3 {
			_, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			time.Sleep(time.Second)
			synctest.Wait()
			if loadString(&s.selections[ledger.TCP].tag) != "a" {
				break
			}
		}
		require.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "only c is shown reachable since a failed")
		for range 2 {
			_, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			time.Sleep(500 * time.Millisecond)
		}
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "b's delay from before isn't news while its probe runs")
	})
}

func TestTrial_BackoffStaysBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.access.Lock()
		defer s.access.Unlock()
		s.suspectOutageLocked(time.Now())
		t0 := s.trialsLocked("tcp")
		t0.setupOK = true
		s.missLocked("tcp", 1)
		s.failTrialLocked("tcp", 60)
		t0.lastAt = time.Now().Add(-time.Minute)
		_, due := s.trialDueForLocked("tcp", "a", time.Now())
		assert.False(t, due, "60 failures still space trials")
	})
}

func TestAdvanceNetwork_DropsTheSettlingArmedBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.access.Lock()
		defer s.access.Unlock()
		s.afterOutage.tag, s.afterOutage.passed, s.afterOutage.at = "a", "b", time.Now()
		s.advanceNetworkLocked()
		assert.Empty(t, s.afterOutage.tag)
	})
}

// udpExchange sends a datagram to dest on pc and waits past the unanswered
// timeout, with replies answered if answer is set.
func udpExchange(c *scriptedPacketConn, pc net.PacketConn, dest net.Addr, answer bool) {
	pc.WriteTo([]byte("query"), dest)
	if answer {
		c.replies <- scriptedDatagram{[]byte("reply"), dest}
	}
}

func drain(pc net.PacketConn) {
	go func() {
		for {
			if _, _, err := pc.ReadFrom(make([]byte, 64)); err != nil {
				return
			}
		}
	}()
}

func TestTrial_FailedUDPTrialSessionCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		origin := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
		c := newScriptedPacketConn()
		dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		pc := s.wrapPacket(c, origin, metadata.SocksaddrFromNet(dest), nil)
		defer pc.Close()
		drain(pc)
		udpExchange(c, pc, dest, false)
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		require.True(t, isClosed(c), "an app holding a failed trial's socket sets up again")
	})
}

func TestTrial_PromotedMemberCanBeTrialledAwayFrom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.access.Lock()
		defer s.access.Unlock()
		s.moveToTrialLocked("udp", "a", "b", false, false)
		assert.True(t, s.trialsLocked("udp").setupOK, "b's trial setup succeeded")
	})
}

func TestTrial_UDPSweepNeedsAnAlternateAndClosesOnlyTheDestination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members []string
	}{
		{"no alternate", []string{"a"}},
		{"another destination's session", []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, tc.members...)
				s.selections[ledger.UDP].tag.Store("a")
				generation := s.detector.networkGeneration.Load()
				s.noteSelectionSetup(s.originAt("a", s.detector.networkGeneration.Load()), "udp", true)
				dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
				other := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 51820}
				c := newScriptedPacketConn()
				pc := s.wrapPacket(c, s.originOf(obs["a"], primaryRoute, generation), metadata.SocksaddrFromNet(dest), nil)
				defer pc.Close()
				drain(pc)
				// A one-way session to another destination, waiting.
				oc := newScriptedPacketConn()
				opc := s.wrapPacket(oc, s.originOf(obs["a"], primaryRoute, generation), metadata.SocksaddrFromNet(other), nil)
				defer opc.Close()
				drain(opc)
				udpExchange(c, pc, dest, true)
				time.Sleep(time.Second)
				suspectTestOutage(s)
				opc.WriteTo([]byte("keepalive"), other)
				udpExchange(c, pc, dest, false)
				time.Sleep(2 * defaultUDPUnansweredAfter)
				synctest.Wait()
				require.False(t, isClosed(oc), "the session waiting on another destination stays")
				if len(tc.members) == 1 {
					require.False(t, isClosed(c), "with nothing to try, the session stays")
				}
			})
		})
	}
}

func TestDialContext_SetupOutlastingItsMembershipIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		release := make(chan struct{})
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("refused") }
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			<-release
			return nil, errors.New("refused")
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		}()
		synctest.Wait()
		readd(t, s, obs["a"])
		close(release)
		<-done
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		_, _, fails, _ := s.historyForLocked("a").snapshot(time.Now(), s.hist.userFailureWindow)
		assert.Zero(t, fails, "the failed setup was the removed a's")
	})
}

func TestTrial_PendingMoveKeepsTheFirstAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		s.failTrial("tcp")
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		time.Sleep(time.Second)
		opened := time.Now()
		time.Sleep(time.Second)
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", opened, time.Now())
		assert.Equal(t, "b", loadString(&s.selections[ledger.TCP].tag), "a's conn opened after b first answered")
	})
}

func TestTrial_CallerGivingUpLeavesTheSetupOK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var hang atomic.Bool
		dial := func(ctx context.Context) (net.Conn, error) {
			if hang.Load() {
				return hangUntilDone(ctx)
			}
			return probeResponderConn(), nil
		}
		obs["a"].Dial, obs["b"].Dial = dial, dial
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		hang.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err = s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.Error(t, err)
		s.access.Lock()
		setupOK := s.trialsLocked("tcp").setupOK
		s.access.Unlock()
		assert.True(t, setupOK, "a caller giving up says nothing of the setup")
	})
}

func TestTrial_OldNetworksLocalFailureLeavesTheNewSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		old := s.detector.networkGeneration.Load()
		s.access.Lock()
		s.advanceNetworkLocked()
		s.access.Unlock()
		setUp := s.originAt("a", s.detector.networkGeneration.Load())
		setUp.setupStarted = time.Now()
		s.noteSelectionSetup(setUp, "tcp", true)
		s.noteSelectionSetup(s.originAt("a", old), "tcp", false)
		s.access.Lock()
		defer s.access.Unlock()
		assert.True(t, s.trialsLocked("tcp").setupOK, "a conn from the old network says nothing of this one")
	})
}

func TestTrial_PrePauseLocalFailureLeavesTheNewSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		for _, o := range obs {
			o.Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		}
		generation := s.detector.networkGeneration.Load()
		old := s.originAt("a", generation)
		old.setupStarted = time.Now()
		time.Sleep(time.Second)
		s.onProbePause(pause.EventDevicePaused)
		time.Sleep(time.Second)
		s.onProbePause(pause.EventDeviceWake)
		current := s.originAt("a", generation)
		current.setupStarted = time.Now()
		require.True(t, s.noteSelectionSetup(current, "tcp", true))
		assert.True(t, s.noteSelectionSetup(old, "tcp", false), "its membership still holds")
		s.access.Lock()
		defer s.access.Unlock()
		assert.True(t, s.trialsLocked("tcp").setupOK, "a conn set up before the pause says nothing of the setup since")
	})
}

func TestTrial_AnsweredUDPTrialSessionStaysOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		origin := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
		c := newScriptedPacketConn()
		dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		pc := s.wrapPacket(c, origin, metadata.SocksaddrFromNet(dest), nil)
		defer pc.Close()
		drain(pc)
		udpExchange(c, pc, dest, true)
		time.Sleep(time.Second)
		udpExchange(c, pc, dest, false)
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		require.False(t, isClosed(c), "a trial that answered serves its app")
	})
}

func TestTrial_AnsweredUDPTrialSessionLeftOnAReleasedMemberMovesOnceStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		s.selections[ledger.TCP].tag.Store("a")
		origin := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
		c := newScriptedPacketConn()
		dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		pc := s.wrapPacket(c, origin, metadata.SocksaddrFromNet(dest), nil)
		defer pc.Close()
		drain(pc)
		udpExchange(c, pc, dest, true)
		time.Sleep(time.Second)
		// b's trial answered and it took the selection; it is released later.
		s.access.Lock()
		s.switchSelectionLocked("udp", "a", "b", switchReason{text: "trial answered", released: true})
		s.switchSelectionLocked("udp", "b", "a", switchReason{text: "hard-demoted", released: true})
		s.access.Unlock()
		udpExchange(c, pc, dest, false)
		sent := time.Now()
		time.Sleep(2250 * time.Millisecond)
		synctest.Wait()
		require.False(t, isClosed(c), "within its grace the session stays")
		time.Sleep(time.Until(sent.Add(dataplane.UDPRepeatSilence)))
		synctest.Wait()
		assert.True(t, isClosed(c), "a trial's session that answered moves off a released member like any other")
	})
}

func TestTrial_UDPTrialHandleFromBeforeTheEraCountsNoMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		origin := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
		c := newScriptedPacketConn()
		dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		pc := s.wrapPacket(c, origin, metadata.SocksaddrFromNet(dest), nil)
		defer pc.Close()
		drain(pc)
		time.Sleep(time.Second)
		s.access.Lock()
		s.detector.book.NewEra(time.Now())
		s.access.Unlock()
		udpExchange(c, pc, dest, false)
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		assert.Zero(t, s.trialEvidenceLocked("udp", time.Now()).Failures(),
			"a handle from before the era says nothing of the member, as its replies don't")
	})
}

// A failure and the answer that serves it, either side of a network change,
// leave the window the same whichever is reported first: the answer, seen
// before the change, withdraws the failure even when reported after it.
func TestWindow_AnswerAcrossANetworkChangeWithdrawsWhateverTheOrder(t *testing.T) {
	rank := func(answerFirst bool) demoteLevel {
		var level demoteLevel
		synctest.Test(t, func(t *testing.T) {
			s, _ := passingProbesGroup(t, "a", "b")
			t0 := time.Now()
			for _, d := range []time.Duration{0, 60} {
				time.Sleep(time.Until(t0.Add(d * time.Second)))
				chargeTCPReset(s, "a", time.Now())
			}
			time.Sleep(time.Until(t0.Add(120 * time.Second)))
			generation := s.detector.networkGeneration.Load()
			failed := time.Now()
			time.Sleep(time.Second)
			retried := time.Now()
			time.Sleep(time.Second)
			answer := func() { s.noteUserResponse(s.originAt("a", generation), "tcp", "", retried, time.Now()) }
			fail := func() {
				s.recordUserFailureAt(failed, s.originAt("a", generation), adapter.UserFailureReset, failed.Add(-time.Second), failed.Add(-time.Second), "tcp", 0, errors.New("reset"))
			}
			change := func() {
				s.access.Lock()
				s.advanceNetworkLocked()
				s.access.Unlock()
			}
			if answerFirst {
				answer()
				change()
				fail()
			} else {
				fail()
				change()
				answer()
			}
			level = rankOf(s, "a")
		})
		return level
	}
	assert.Equal(t, rank(true), rank(false))
}

func TestRecordUserFailure_WindowIgnoresAnswerOrder(t *testing.T) {
	// count charges a deferred failure seen at failed on network, and an
	// answer, if any, on a conn opened at failed+opened seen at
	// failed+answered, in the order answerFirst says, and returns the
	// window's count.
	count := func(network string, answer bool, opened, answered time.Duration, answerFirst bool) uint32 {
		var n uint32
		synctest.Test(t, func(t *testing.T) {
			s, _ := newConfirmationTestMUR(t, "a", "b")
			s.selections[streakNetFor(network)].tag.Store("a")
			generation := s.detector.networkGeneration.Load()
			time.Sleep(time.Minute)
			failed := time.Now()
			fail := func() {
				s.recordUserFailureAt(failed, s.originAt("a", generation), adapter.UserFailureReset, failed.Add(-time.Second), failed.Add(-time.Second), network, 0, errors.New("reset"))
			}
			if !answerFirst {
				fail()
			}
			time.Sleep(answered)
			if answer {
				s.noteUserResponse(s.originAt("a", generation), network, "", failed.Add(opened), time.Now())
			}
			if answerFirst {
				// A deferred charge, still within reportLateness.
				time.Sleep(time.Millisecond)
				fail()
			}
			s.access.Lock()
			defer s.access.Unlock()
			if h, ok := s.peekHistoryLocked("a"); ok {
				n = h.userFailureCount(time.Now(), s.hist.userFailureWindow)
			}
		})
		return n
	}
	for _, network := range []string{"tcp", "udp"} {
		for _, answerFirst := range []bool{true, false} {
			if answerFirst {
				// Reported after an answer more than reportLateness on, a
				// failure is late; only the other order is meaningful.
				continue
			}
			assert.EqualValues(t, 1, count(network, false, 0, time.Second, answerFirst), "%s: with no answer the failure counts", network)
			assert.EqualValues(t, 1, count(network, true, time.Second, reportLateness+time.Second, answerFirst),
				"%s: an answer more than reportLateness on withdraws nothing", network)
		}
		for _, answerFirst := range []bool{true, false} {
			assert.Zero(t, count(network, true, time.Second, 2*time.Second, answerFirst),
				"%s, answer first %v: a conn begun since that answered keeps the failure out", network, answerFirst)
		}
	}
	for _, answerFirst := range []bool{true, false} {
		assert.EqualValues(t, 1, count("tcp", true, -time.Second, 2*time.Second, answerFirst),
			"answer first %v: a TCP conn begun before the failure shows only established flows working", answerFirst)
		assert.Zero(t, count("udp", true, -time.Second, 2*time.Second, answerFirst),
			"answer first %v: any UDP reply since the failure shows the member served", answerFirst)
	}
}

func TestRecordUserFailure_AnswerOnTheOtherNetworkWithdrawsNothing(t *testing.T) {
	for _, answerFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			s, _ := newConfirmationTestMUR(t, "a", "b")
			s.selections[ledger.TCP].tag.Store("a")
			generation := s.detector.networkGeneration.Load()
			opened := time.Now()
			time.Sleep(time.Second)
			failed := time.Now()
			time.Sleep(time.Second)
			answer := func() { s.noteUserResponse(s.originAt("a", generation), "udp", "", time.Now(), time.Now()) }
			fail := func() {
				s.recordUserFailureAt(failed, s.originAt("a", generation), adapter.UserFailureReset, opened, opened, "tcp", 0, errors.New("reset"))
			}
			if answerFirst {
				answer()
				fail()
			} else {
				fail()
				answer()
			}
			s.access.Lock()
			defer s.access.Unlock()
			h, ok := s.peekHistoryLocked("a")
			require.True(t, ok)
			assert.EqualValues(t, 1, h.userFailureCount(time.Now(), s.hist.userFailureWindow),
				"a UDP answer says nothing of a TCP failure, whichever is reported first (answer first: %v)", answerFirst)
		})
	}
}

func TestTrial_SetUpAcrossAPauseCountsForNeitherEra(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		origin := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
		origin.setupStarted = time.Now()
		time.Sleep(time.Second)
		s.access.Lock()
		s.detector.book.NewEra(time.Now())
		s.access.Unlock()
		time.Sleep(time.Second)
		s.access.Lock()
		s.missLocked("tcp", 2)
		s.access.Unlock()
		time.Sleep(100 * time.Millisecond)
		// Its setup completes after the pause, and it answers.
		report := s.makeHooks(origin, "tcp")
		report.Response(time.Now(), "")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a trial begun before the pause moves nothing")
	})
}

func TestDial_SetUpAcrossANewEraCountsForNeitherEra(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%v", fallback), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.TCP].tag.Store("a")
				member := "a"
				if fallback {
					member = "b"
				}
				release := make(chan struct{})
				for _, tag := range []string{"a", "b"} {
					obs[tag].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
						switch {
						case dest.Fqdn == "probe.test":
							return probeResponderConn(), nil
						case tag != member:
							return nil, errors.New("refused")
						}
						<-release
						return &grouptest.FailingConn{Conn: newScriptedConn(), Err: peerResetErr(), FirstN: 1}, nil
					}
				}
				dialed := make(chan net.Conn, 1)
				go func() {
					conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
					assert.NoError(t, err)
					dialed <- conn
				}()
				synctest.Wait()
				time.Sleep(time.Second)
				s.access.Lock()
				s.detector.book.NewEra(time.Now())
				s.access.Unlock()
				time.Sleep(time.Second)
				close(release)
				conn := <-dialed
				if !assert.NotNil(t, conn) {
					return
				}
				buf := make([]byte, 16)
				conn.Read(buf)
				conn.Read(buf)
				synctest.Wait()
				s.access.Lock()
				defer s.access.Unlock()
				_, _, fails, _ := s.historyForLocked(member).snapshot(time.Now(), s.hist.userFailureWindow)
				assert.Zero(t, fails, "the conn's setup began before the era")
			})
		})
	}
}

func TestListenPacket_SetUpAcrossANewEraCountsForNeitherEra(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		release := make(chan struct{})
		obs["a"].Listen = func(context.Context) (net.PacketConn, error) {
			<-release
			return &failingPacketConn{err: peerResetErr()}, nil
		}
		listened := make(chan net.PacketConn, 1)
		go func() {
			pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("dns.test", 53))
			assert.NoError(t, err)
			listened <- pc
		}()
		synctest.Wait()
		time.Sleep(time.Second)
		s.access.Lock()
		s.detector.book.NewEra(time.Now())
		s.access.Unlock()
		time.Sleep(time.Second)
		close(release)
		pc := <-listened
		if !assert.NotNil(t, pc) {
			return
		}
		pc.ReadFrom(make([]byte, 16))
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		_, _, fails, _ := s.historyForLocked("a").snapshot(time.Now(), s.hist.userFailureWindow)
		assert.Zero(t, fails, "the handle's setup began before the era")
	})
}

func TestAnswer_AfterCloseLeavesTheStoredHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		origin := s.originAt("a", s.detector.networkGeneration.Load())
		chargeTCPReset(s, "a", time.Now())
		time.Sleep(time.Second)
		s.Close()
		// What a group built after this one stored for a.
		s.history.Store("a", &adapter.TagHistory{LastSuccessDelayMs: 4242})
		now := time.Now()
		s.noteAnswer(origin, "tcp", "", 0, now, now)
		assert.EqualValues(t, 4242, s.history.Load("a").LastSuccessDelayMs, "a closed group's answer writes nothing")
	})
}

func TestDial_CloseEndsAPendingSetupWithoutFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		obs["a"].Dial = hangUntilDone
		var bDials atomic.Int32
		obs["b"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn != "probe.test" {
				bDials.Add(1)
			}
			return probeResponderConn(), nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			conn, err := s.DialContext(ctx, "tcp", metadata.ParseSocksaddr("x.test:443"))
			if conn != nil {
				conn.Close()
			}
			done <- err
		}()
		synctest.Wait()
		s.Close()
		synctest.Wait()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, net.ErrClosed)
		default:
			// Ended, so the bubble can exit and report this.
			cancel()
			<-done
			t.Fatal("the setup is still pending after Close")
		}
		assert.Zero(t, bDials.Load(), "a closed group fails over to no one")
	})
}

func TestTrial_DestinationFailureOnThePickTriesNoAlternate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aDials atomic.Int32
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, errors.New("probe endpoint down")
			}
			aDials.Add(1)
			return probeResponderConn(), nil
		}
		obs["b"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, errors.New("probe endpoint down")
			}
			time.Sleep(time.Second)
			return nil, destinationErr()
		}
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		time.AfterFunc(250*time.Millisecond, func() { seedProbe(s, "a", true, 900) })
		// b passes a fast probe, so the pick moves to it, as its trial fails.
		time.AfterFunc(500*time.Millisecond, func() { seedProbe(s, "b", true, 5) })
		before := aDials.Load()
		_, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		assert.True(t, destinationFailed(err), "got %v", err)
		synctest.Wait()
		assert.Equal(t, before, aDials.Load(), "a destination failure says nothing of b, so no alternate is tried")
	})
}

func TestTrial_TimingOutAfterCloseDialsNoSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var aDials atomic.Int32
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, errors.New("probe endpoint down")
			}
			aDials.Add(1)
			return probeResponderConn(), nil
		}
		obs["b"].Dial = hangUntilDone
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		before := aDials.Load()
		time.AfterFunc(time.Second, func() { s.Close() })
		_, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		assert.ErrorIs(t, err, net.ErrClosed)
		// A dial started on its own goroutine lands only after this one returns.
		synctest.Wait()
		assert.Equal(t, before, aDials.Load(), "the trial through b timed out after Close")
	})
}

func TestTrial_SucceedingAfterCloseReturnsNoConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, errors.New("probe endpoint down")
			}
			return probeResponderConn(), nil
		}
		closed := make(chan struct{})
		late := &grouptest.CloseCountConn{Conn: probeResponderConn()}
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			select {
			case <-closed:
				return late, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		time.AfterFunc(time.Second, func() {
			s.Close()
			close(closed)
		})
		conn, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		assert.ErrorIs(t, err, net.ErrClosed)
		assert.Nil(t, conn)
		assert.EqualValues(t, 1, late.Closes.Load(), "the trial's conn, set up after Close, is closed")
		// closeCountConn only counts; its responder waits on the real close.
		late.Conn.Close()
	})
}

func TestDial_FailoverSucceedingAfterCloseReturnsNoConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			return nil, errors.New("dial timeout")
		}
		closed := make(chan struct{})
		late := &grouptest.CloseCountConn{Conn: probeResponderConn()}
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			select {
			case <-closed:
				return late, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		time.AfterFunc(time.Second, func() {
			s.Close()
			close(closed)
		})
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		assert.ErrorIs(t, err, net.ErrClosed)
		assert.Nil(t, conn)
		assert.EqualValues(t, 1, late.Closes.Load(), "the alternate's conn, set up after Close, is closed")
		// closeCountConn only counts; its responder waits on the real close.
		late.Conn.Close()
	})
}

func TestTrial_TimedOutMemberIsNotDialedAgainAsThePrimary(t *testing.T) {
	for _, tc := range []struct {
		name string
		// streak soft-demotes the selection with resets instead of a probe
		// passing, leaving b the only clean member.
		streak bool
		// pausedFirst starts the era before any of it, so b's skipped setup,
		// begun with its trial, began in it; pausedDuringTrial pauses and
		// wakes while b's trial runs, so the setup began before the era.
		pausedFirst, pausedDuringTrial bool
	}{
		{"same tier", false, false, false},
		{"only clean member", true, false, false},
		{"same tier after a pause", false, true, false},
		{"same tier, paused during the trial", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				if tc.pausedFirst {
					s.onProbePause(pause.EventDevicePaused)
					s.onProbePause(pause.EventDeviceWake)
				}
				var aDials, bDials atomic.Int32
				obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return nil, errors.New("probe endpoint down")
					}
					aDials.Add(1)
					return probeResponderConn(), nil
				}
				obs["b"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return nil, errors.New("probe endpoint down")
					}
					bDials.Add(1)
					return hangUntilDone(ctx)
				}
				generation := s.detector.networkGeneration.Load()
				conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				conn.Close()
				seedProbe(s, "a", false, 0)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
				time.Sleep(3 * time.Second)
				if tc.streak {
					for range consecutiveUserFailureLimit {
						chargeTCPReset(s, "a", time.Now())
						time.Sleep(time.Second)
					}
				} else {
					time.AfterFunc(500*time.Millisecond, func() { seedProbe(s, "a", true, 900) })
				}
				// b passes a fast probe while its trial hangs.
				time.AfterFunc(time.Second, func() { seedProbe(s, "b", true, 5) })
				if tc.pausedDuringTrial {
					time.AfterFunc(1500*time.Millisecond, func() { s.onProbePause(pause.EventDevicePaused) })
					time.AfterFunc(2*time.Second, func() { s.onProbePause(pause.EventDeviceWake) })
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				start := time.Now()
				conn, err = s.DialContext(ctx, "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				conn.Close()
				assert.Equal(t, trialSetupTimeout, time.Since(start), "the request falls through to a once b's trial times out")
				assert.EqualValues(t, 1, bDials.Load(), "b's setup timed out as a trial, so it isn't dialed again")
				synctest.Wait()
				s.access.Lock()
				confirmed := s.members["b"].confirmSequence
				s.access.Unlock()
				if tc.pausedDuringTrial {
					assert.Zero(t, confirmed, "b's setup began with its trial, before the pause")
				} else {
					assert.NotZero(t, confirmed, "b, picked and failed over from, is confirmed")
				}
			})
		})
	}
}

func TestDial_AnswerOnAConnSetUpAcrossAFailureLeavesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		release := make(chan struct{})
		for _, tag := range []string{"a", "b"} {
			obs[tag].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
				if dest.Fqdn == "probe.test" {
					return probeResponderConn(), nil
				}
				<-release
				return &grouptest.FailingConn{Conn: newScriptedConn(), Err: io.EOF, FirstN: 1}, nil
			}
		}
		dialed := make(chan net.Conn, 1)
		go func() {
			conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
			assert.NoError(t, err)
			dialed <- conn
		}()
		synctest.Wait()
		time.Sleep(time.Second)
		chargeTCPReset(s, "a", time.Now())
		time.Sleep(time.Second)
		close(release)
		conn := <-dialed
		if !assert.NotNil(t, conn) {
			return
		}
		conn.Read(make([]byte, 16))
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		_, _, fails, _ := s.historyForLocked("a").snapshot(time.Now(), s.hist.userFailureWindow)
		assert.EqualValues(t, 1, fails, "the conn's setup began before the failure, so its answer doesn't show a served it since")
	})
}

func TestDialContext_FallbackOutlastingItsMembershipIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		release := make(chan struct{})
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("refused") }
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			<-release
			return nil, errors.New("refused")
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		}()
		synctest.Wait()
		readd(t, s, obs["b"])
		close(release)
		<-done
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		_, _, fails, _ := s.historyForLocked("b").snapshot(time.Now(), s.hist.userFailureWindow)
		assert.Zero(t, fails, "the failed setup was the removed b's")
	})
}

func TestDialContext_StaleSetupIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		release := make(chan struct{})
		var dialCtx context.Context
		obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
			dialCtx = ctx
			<-release
			return newScriptedConn(), nil
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("refused") }
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		}()
		synctest.Wait()
		readd(t, s, obs["a"])
		close(release)
		<-done
		assert.Error(t, dialCtx.Err(), "the discarded setup's context is released")
	})
}

func TestHardDemotion_ProbesAFasterStaleMemberWhenReleasing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("unreachable") }
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		before := time.Now()
		for range s.hist.consecutiveFailLimit {
			time.Sleep(time.Second)
			seedProbe(s, "a", false, 0)
		}
		s.access.Lock()
		s.recordProbeOutcomeLocked("b", &probeOutcome{
			success: true, delayMs: 15, started: before, generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("b"),
		})
		s.access.Unlock()
		// c passed after a failed, before the selection is next looked at.
		seedProbe(s, "c", true, 200)
		for range 3 {
			_, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			time.Sleep(500 * time.Millisecond)
		}
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "b's delay from before is checked before it's used")
	})
}

func TestTrial_PendingMoveFreshnessAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failBefore bool
		want       string
	}{
		{"the latest answer is fresh", false, "b"},
		{"the trial failed after answering", true, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
				generation := s.detector.networkGeneration.Load()
				dialAndRead(s)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
				s.failTrial("tcp")
				s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
				time.Sleep(dataplane.FreshnessWindow - time.Second)
				s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
				if tc.failBefore {
					s.noteTrialFailed(s.trialOriginAt("b", generation, "a"), "tcp")
				}
				time.Sleep(2 * time.Second)
				opened := time.Now()
				time.Sleep(time.Second)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", opened, time.Now())
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func TestUDPSweep_SkipsAHandleNowWaitingOnTheDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		x := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		y := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 443}
		c := newScriptedPacketConn()
		pc := s.wrapPacket(c, s.originOf(obs["a"], primaryRoute, s.detector.networkGeneration.Load()), metadata.SocksaddrFromNet(x), nil)
		defer pc.Close()
		drain(pc)
		udpExchange(c, pc, x, false)
		time.Sleep(2 * defaultUDPUnansweredAfter)
		// x timed out; y has only just been sent to.
		pc.WriteTo([]byte("query"), y)
		s.access.Lock()
		s.closeStuckUDPLocked("a", y.String(), 0, false)
		s.access.Unlock()
		synctest.Wait()
		require.False(t, isClosed(c), "the handle's wait on y hasn't timed out")
	})
}

func TestTrial_RepeatedFailureOnAKeptTrialHandleCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		dest := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		// dest answered through a, which now leaves it unanswered.
		s.noteUserResponse(s.originAt("a", generation), "udp", dest.String(), time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest.String(), time.Now(), time.Now())
		s.failTrial("udp")
		origin := s.trialOriginAt("b", generation, "a")
		c := newScriptedPacketConn()
		pc := s.wrapPacket(c, origin, metadata.SocksaddrFromNet(dest), nil)
		defer pc.Close()
		drain(pc)
		pending := func() string {
			s.access.Lock()
			defer s.access.Unlock()
			return s.trialEvidenceLocked("udp", time.Now()).Pending
		}
		for i := range 2 {
			udpExchange(c, pc, dest, true)
			synctest.Wait()
			require.Equal(t, "b", pending(), "b's answer %d makes it the pending move", i+1)
			time.Sleep(time.Second)
			udpExchange(c, pc, dest, false)
			// The handle learns from its late reply how long to wait, up to
			// udpUnansweredMax.
			time.Sleep(dataplane.UDPUnansweredMax + time.Second)
			synctest.Wait()
			require.Empty(t, pending(), "b's failure %d after it answered drops the move", i+1)
		}
	})
}

func TestHardDemotion_ReleaseNotUndoneByAProbeFromBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("unreachable") }
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(300 * time.Millisecond), nil }
		// b's probe is under way before a fails, and passes only after a's
		// release to c.
		s.access.Lock()
		s.requestProbesLocked([]string{"b"}, probeForced, false)
		s.dispatchProbesLocked()
		s.access.Unlock()
		time.Sleep(100 * time.Millisecond)
		for range s.hist.consecutiveFailLimit {
			seedProbe(s, "a", false, 0)
		}
		seedProbe(s, "c", true, 2000)
		_, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		require.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag))
		time.Sleep(time.Second)
		synctest.Wait()
		_, _, err = s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "c", loadString(&s.selections[ledger.TCP].tag), "b's delay comes from a probe started before a failed")
	})
}

func TestHardDemotion_ReleasedToASoftMemberOnceEveryCleanOneFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		// bRunning keeps b's probe, the clean member's, running.
		bRunning bool
		want     string
	}{
		{"b failed", false, "c"},
		{"b still probing", true, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b", "c")
				obs["a"].Dial = denyDial
				obs["b"].Dial = denyDial
				if tc.bRunning {
					obs["b"].Dial = hangUntilDone
				}
				obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				generation := s.detector.networkGeneration.Load()
				for range s.hist.softFailLimit {
					require.True(t, s.recordUserFailure(s.originAt("c", generation), adapter.UserFailureDial, time.Now(), "tcp", nil))
					time.Sleep(s.hist.userFailureDedupeWindow + time.Second)
				}
				for range s.hist.consecutiveFailLimit {
					seedProbe(s, "a", false, 0)
				}
				// c, soft-demoted, passes after a's failure.
				seedProbe(s, "c", true, 30)
				for range 3 {
					_, _, err := s.selectOutbound("tcp", "")
					require.NoError(t, err)
					time.Sleep(100 * time.Millisecond)
					synctest.Wait()
				}
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func TestRemove_DropsAPendingMoveToTheMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		s.failTrial("tcp")
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		ob := s.members["b"].outbound
		_, err := s.Remove("b")
		require.NoError(t, err)
		s.access.Lock()
		s.addMemberLocked("b", ob)
		s.tags = append(s.tags, "b")
		s.access.Unlock()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "the answer was the removed b's")
	})
}

func TestTrial_DeadlineSpentOnTheTrialLeavesTheSelectionUndialed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var selectionDials, trialDials atomic.Int32
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){
			"a": func() (net.Conn, error) {
				selectionDials.Add(1)
				return newScriptedConn(), nil
			},
			"b": func() (net.Conn, error) {
				trialDials.Add(1)
				time.Sleep(2 * time.Second)
				return nil, errors.New("dial timeout")
			},
		}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		selectionDials.Store(0)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		_, err := s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.Error(t, err)
		assert.Equal(t, time.Second, time.Since(start), "the caller isn't kept past its deadline by a trial slow to end")
		require.Equal(t, int32(1), trialDials.Load(), "b is trialled")
		assert.Zero(t, selectionDials.Load(), "the trial used up the caller's deadline, so a had no time to be tried")
		// b's abandoned dial ends on its own.
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

// pausingLogger blocks its first ErrorContext call, closing reached, until
// release is closed.
type pausingLogger struct {
	log.ContextLogger
	reached, release chan struct{}
	once             sync.Once
}

func (l *pausingLogger) pause() {
	l.once.Do(func() {
		close(l.reached)
		<-l.release
	})
}

func (l *pausingLogger) ErrorContext(context.Context, ...any) {
	l.pause()
}

func TestRemove_ConfirmationAfterItsFailureStaysWithTheRemovedMembership(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	for _, ob := range obs {
		ob.Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
	}
	s.selections[ledger.TCP].tag.Store("a")
	origin := s.originOf(obs["a"], primaryRoute, s.detector.networkGeneration.Load())
	require.True(t, s.recordUserFailure(origin, adapter.UserFailureReset, time.Now(), "tcp", nil))
	// a is removed and re-added between the reset's two reports.
	readdAsSelection(t, s, obs["a"])
	s.requestFailureConfirmation(origin, "")
	s.access.Lock()
	defer s.access.Unlock()
	assert.False(t, s.members["a"].confirmationPending, "the reset was the removed a's conn's")
}

func TestTrial_DeadlineSpentOnAUDPTrialLeavesTheSelectionUnset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var selectionSetups, trialSetups atomic.Int32
		obs["a"].Listen = func(context.Context) (net.PacketConn, error) {
			selectionSetups.Add(1)
			return newScriptedPacketConn(), nil
		}
		obs["b"].Listen = func(context.Context) (net.PacketConn, error) {
			trialSetups.Add(1)
			time.Sleep(2 * time.Second)
			return nil, errors.New("setup timeout")
		}
		s.selections[ledger.UDP].tag.Store("a")
		s.access.Lock()
		s.suspectOutageLocked(time.Now())
		s.trialsLocked("udp").setupOK = true
		s.missLocked("udp", 1)
		s.access.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := s.ListenPacket(ctx, metadata.Socksaddr{})
		require.Error(t, err)
		require.Equal(t, int32(1), trialSetups.Load(), "b is trialled")
		assert.Zero(t, selectionSetups.Load(), "the trial used up the caller's deadline, so a had no time to be tried")
		// b's abandoned setup ends on its own.
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
}

func TestRemove_SetupFailureStaysWithTheRemovedMembership(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
	obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
	logger := &pausingLogger{ContextLogger: s.logger, reached: make(chan struct{}), release: make(chan struct{})}
	s.logger = logger
	dialed := make(chan struct{})
	go func() {
		defer close(dialed)
		if conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{}); err == nil {
			conn.Close()
		}
	}()
	// a's setup failed; its failure is still to be charged.
	<-logger.reached
	readded := make(chan struct{})
	go func() {
		defer close(readded)
		s.Remove("a")
		s.access.Lock()
		s.addMemberLocked("a", obs["a"])
		s.tags = append(s.tags, "a")
		s.access.Unlock()
	}()
	select {
	case <-readded:
	case <-time.After(5 * time.Second):
		close(logger.release)
		t.Fatal("removing a waited on its failed setup")
	}
	close(logger.release)
	<-dialed
	<-readded
	uf, _ := userFailures(s, "a")
	assert.Empty(t, uf, "the failed setup was the removed a's")
}

// readdAsSelection removes ob's tag and adds ob back under it as the TCP
// selection.
func readdAsSelection(t *testing.T, s *MutableAutoSelect, ob *grouptest.Outbound) {
	t.Helper()
	readd(t, s, ob)
	s.selections[ledger.TCP].tag.Store(ob.Name)
}

// readd removes ob's tag and adds ob back under it.
func readd(t *testing.T, s *MutableAutoSelect, ob *grouptest.Outbound) {
	t.Helper()
	_, err := s.Remove(ob.Name)
	require.NoError(t, err)
	s.access.Lock()
	defer s.access.Unlock()
	s.addMemberLocked(ob.Name, ob)
	s.tags = append(s.tags, ob.Name)
}

func TestRemove_FailoverToAReaddedAlternateIsAbandoned(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	generation := s.detector.networkGeneration.Load()
	origin := s.originOf(obs["a"], primaryRoute, generation)
	alt := s.originOf(obs["b"], fallbackRoute, generation)
	readd(t, s, obs["b"])
	assert.False(t, s.noteFailover(origin, alt, "tcp"), "the alternate's setup was the removed b's")
	s.access.Lock()
	defer s.access.Unlock()
	assert.False(t, s.members["a"].confirmationPending, "no failover was served")
}

func TestRemove_TrialAnswerStaysWithTheRemovedMembership(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	trial := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
	s.access.Lock()
	s.missLocked("tcp", consecutiveUserFailureLimit)
	s.access.Unlock()
	readd(t, s, obs["b"])
	s.noteTrialAnswered(trial, "tcp")
	assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "the answer was the removed b's trial's")
}

func TestRemove_TrialForARemovedSelectionDoesNotMoveItsSuccessor(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	trial := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
	readdAsSelection(t, s, obs["a"])
	s.access.Lock()
	s.missLocked("tcp", consecutiveUserFailureLimit)
	s.access.Unlock()
	s.noteTrialAnswered(trial, "tcp")
	assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "the trial was made for the removed a")
}

func TestRemove_ReaddedSelectionStartsItsTrialsAfresh(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	s.access.Lock()
	s.failTrialLocked("tcp", 1)
	s.missLocked("tcp", 1)
	s.access.Unlock()
	readdAsSelection(t, s, obs["a"])
	s.access.Lock()
	defer s.access.Unlock()
	trials := s.trialsLocked("tcp")
	ev := s.trialEvidenceLocked("tcp", time.Now())
	assert.Zero(t, ev.Failures(), "the failed trial was the removed a's")
	assert.False(t, ev.Fresh, "the unanswered traffic was the removed a's")
	assert.Equal(t, s.members["a"].membershipID, trials.owner.Membership)
}

func TestRemove_TrialForARemovedSelectionDoesNotHoldBackItsSuccessor(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	trial := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
	readdAsSelection(t, s, obs["a"])
	s.noteTrialFailed(trial, "tcp")
	s.access.Lock()
	defer s.access.Unlock()
	assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures(), "the trial was made for the removed a")
}

func TestRemove_TrialFailureStaysWithTheRemovedMembership(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	trial := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
	readd(t, s, obs["b"])
	s.noteTrialFailed(trial, "tcp")
	s.access.Lock()
	defer s.access.Unlock()
	assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures(), "the failure was the removed b's trial's")
}

func TestRemove_AlternateDoesNotConfirmAReaddedPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		probesHeld := make(chan struct{})
		defer close(probesHeld)
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				<-probesHeld
			}
			return nil, errors.New("dial timeout")
		}
		reached, release := make(chan struct{}), make(chan struct{})
		obs["b"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn != "probe.test" {
				close(reached)
				<-release
			}
			return probeResponderConn(), nil
		}
		dialed := make(chan struct{})
		go func() {
			defer close(dialed)
			if conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{}); err == nil {
				conn.Close()
			}
		}()
		// a's setup failed and b, the alternate, is being dialed.
		<-reached
		readdAsSelection(t, s, obs["a"])
		close(release)
		<-dialed
		s.access.Lock()
		defer s.access.Unlock()
		assert.False(t, s.members["a"].confirmationPending, "the failed setup was the removed a's")
	})
}

func TestRemove_PendingDialDoesNotConfirmAReaddedSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		release := make(chan struct{})
		obs["a"].DialTo = func(context.Context, metadata.Socksaddr) (net.Conn, error) {
			<-release
			return nil, errors.New("dial timeout")
		}
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		dialed := make(chan struct{})
		go func() {
			defer close(dialed)
			if conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{}); err == nil {
				conn.Close()
			}
		}()
		synctest.Wait()
		readdAsSelection(t, s, obs["a"])
		time.Sleep(dataplane.EarlyConfirmAfter + time.Second)
		synctest.Wait()
		s.access.Lock()
		pending := s.members["a"].confirmationPending
		s.access.Unlock()
		close(release)
		<-dialed
		assert.False(t, pending, "the slow dial was through the removed a")
	})
}

func TestRemove_UDPSetupFailureStaysWithTheRemovedMembership(t *testing.T) {
	s, obs := newConfirmationTestMUR(t, "a", "b")
	s.selections[ledger.UDP].tag.Store("a")
	obs["a"].Listen = func(context.Context) (net.PacketConn, error) { return nil, errors.New("setup timeout") }
	obs["b"].Listen = func(context.Context) (net.PacketConn, error) { return newScriptedPacketConn(), nil }
	logger := &pausingLogger{ContextLogger: s.logger, reached: make(chan struct{}), release: make(chan struct{})}
	s.logger = logger
	set := make(chan struct{})
	go func() {
		defer close(set)
		if pc, err := s.ListenPacket(context.Background(), metadata.Socksaddr{}); err == nil {
			pc.Close()
		}
	}()
	// a's setup failed; its failure is still to be charged.
	<-logger.reached
	readded := make(chan struct{})
	go func() {
		defer close(readded)
		s.Remove("a")
		s.access.Lock()
		s.addMemberLocked("a", obs["a"])
		s.tags = append(s.tags, "a")
		s.access.Unlock()
	}()
	select {
	case <-readded:
	case <-time.After(5 * time.Second):
		close(logger.release)
		t.Fatal("removing a waited on its failed setup")
	}
	close(logger.release)
	<-set
	<-readded
	uf, _ := userFailures(s, "a")
	assert.Empty(t, uf, "the failed setup was the removed a's")
}

func TestRemove_ClearsDecisionsWaitingOnTheRemovedMember(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "c")
	now := time.Now()
	s.access.Lock()
	s.pendingConfirmedFailure.tag, s.pendingConfirmedFailure.since, s.pendingConfirmedFailure.at = "a", now, now
	s.afterOutage.tag, s.afterOutage.passed, s.afterOutage.at = "b", "c", now
	s.access.Unlock()

	_, err := s.Remove("a", "b")
	require.NoError(t, err)
	s.access.Lock()
	defer s.access.Unlock()
	assert.Empty(t, s.pendingConfirmedFailure.tag, "a's pending switch can't carry over to a member re-added as a")
	assert.Empty(t, s.afterOutage.tag, "b's post-outage recheck can't carry over to a member re-added as b")
}

// closeTrackingConn records whether it was closed.
type closeTrackingConn struct {
	grouptest.EchoConn
	closed atomic.Bool
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	return nil
}

func TestDial_CallerCancelDoesNotWaitOnAnOutboundIgnoringIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 50)
		recordSuccess(s, "b", 100)
		unblock := make(chan struct{})
		late := &closeTrackingConn{}
		// a's dial ignores its context.
		obs["a"].Dial = func(context.Context) (net.Conn, error) {
			<-unblock
			return late, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := s.DialContext(ctx, "tcp", metadata.ParseSocksaddr("x.test:443"))
			errc <- err
		}()
		time.Sleep(100 * time.Millisecond)
		cancel()
		synctest.Wait()
		select {
		case err := <-errc:
			assert.ErrorIs(t, err, context.Canceled)
		default:
			t.Fatal("a canceled dial waited on an outbound that ignores its context")
		}
		close(unblock)
		synctest.Wait()
		assert.True(t, late.closed.Load(), "a conn the outbound returns late is closed")
	})
}

func TestHistory_AnswersReportedOutOfOrderKeepTheLatest(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	generation := s.detector.networkGeneration.Load()
	start := time.Now()
	s.noteUserResponse(s.originAt("a", generation), "udp", "", start, start.Add(3*time.Second))
	s.noteUserResponse(s.originAt("a", generation), "udp", "", start, start.Add(time.Second))
	s.access.Lock()
	defer s.access.Unlock()
	assert.True(t, s.answeredSinceOnLocked("a", "udp", start.Add(2*time.Second)), "an answer reported late doesn't hide a later one")
}

func TestConfirmation_PassingProbeEndsAPendingSwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		fail := func(context.Context) (net.Conn, error) { return nil, errors.New("dial timeout") }
		obs["a"].Dial = fail
		// b's replacement probe passes, once released.
		release := make(chan struct{})
		obs["b"].Dial = func(ctx context.Context) (net.Conn, error) {
			select {
			case <-release:
				return probeResponderConn(), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		probeA := func() {
			s.access.Lock()
			s.requestProbesLocked([]string{"a"}, probeForced, false)
			s.dispatchProbesLocked()
			s.access.Unlock()
			synctest.Wait()
		}
		s.requestFailureConfirmation(s.originAt("a", s.detector.networkGeneration.Load()), "")
		synctest.Wait()
		s.access.Lock()
		pending := s.pendingConfirmedFailure.tag
		s.access.Unlock()
		require.Equal(t, "a", pending, "a failed twice; the switch waits on b")

		obs["a"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		probeA()
		obs["a"].Dial = fail
		probeA()
		close(release)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a passed between its failures, so they aren't two in a row")
	})
}

func TestTrial_ObsoleteUnansweredReportDoesNotCount(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.UDP].tag.Store("a")
	s.access.Lock()
	s.missLocked("udp", 1)
	s.failTrialLocked("udp", 1)
	s.access.Unlock()
	report := s.makeHooks(s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a"), "udp")
	waitingSince := time.Now().Add(-time.Second)
	// b answers after its wait began, and then the wait's report, made just
	// before the answer, lands.
	report.Response(time.Now(), "")
	report.Unanswered(waitingSince, "", time.Now())

	s.access.Lock()
	defer s.access.Unlock()
	ev := s.trialEvidenceLocked("udp", time.Now())
	assert.Equal(t, "b", ev.Pending, "b's answer stays the pending move")
	assert.Equal(t, 1, ev.Failures(), "the obsolete report adds no backoff")
}

func TestRank_DelayOfAMemberBeingProbedAgainDoesNotWin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 500)
		recordSuccess(s, "b", 50)
		s.selections[ledger.TCP].tag.Store("a")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(time.Second), nil }
		s.access.Lock()
		s.requestProbesLocked([]string{"b"}, probeForced, false)
		s.access.Unlock()
		out, _, err := s.selectOutbound("tcp", "")
		require.NoError(t, err)
		assert.Equal(t, "a", out.Tag(), "b's 50ms is from before the probe under way")
	})
}

func TestDial_SetupDroppedForAFailingMemberIsNotCharged(t *testing.T) {
	s, obs := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 50)
	recordSuccess(s, "b", 100)
	obs["b"].Dial = func(context.Context) (net.Conn, error) { return grouptest.EchoConn{}, nil }
	// While a's dial runs, the selection leaves a, whose probe then fails.
	obs["a"].Dial = func(context.Context) (net.Conn, error) {
		s.selections[ledger.TCP].tag.Store("b")
		seedProbe(s, "a", false, 0)
		return grouptest.EchoConn{}, nil
	}
	conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
	require.NoError(t, err, "the dial fails over to b")
	conn.Close()
	uf, _ := userFailures(s, "a")
	assert.Empty(t, uf, "a's setup succeeded; only its probe failed")
}

// The setup completes while the dial's wait is held off s.access, so the
// member's release and the conn are both in when the wait next looks.
// Real time: synctest can't advance its clock past a goroutine blocked on a
// mutex.
func TestDial_SetupDoneAsItsMemberFailsIsNotCharged(t *testing.T) {
	s, obs := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 50)
	recordSuccess(s, "b", 100)
	s.selections[ledger.TCP].tag.Store("a")
	obs["b"].Dial = func(context.Context) (net.Conn, error) { return grouptest.EchoConn{}, nil }
	obs["a"].Dial = func(context.Context) (net.Conn, error) {
		s.access.Lock()
		s.selections[ledger.TCP].tag.Store("b")
		s.recordProbeOutcomeLocked("a", &probeOutcome{
			started: time.Now(), generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("a"),
		})
		s.scheduler.notifyProbesLocked()
		// Held until the conn returned below is in the dial's result.
		time.AfterFunc(100*time.Millisecond, s.access.Unlock)
		return grouptest.EchoConn{}, nil
	}
	conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
	require.NoError(t, err, "the dial fails over to b")
	conn.Close()
	uf, _ := userFailures(s, "a")
	assert.Empty(t, uf, "a's setup succeeded; only its probe failed")
}

func TestHardDemotion_ReleaseOfAnUnmeasuredSelectionClosesItsStuckConns(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	// a never passed a probe, then failed enough to be hard-demoted; b passed
	// one started since.
	for range s.hist.consecutiveFailLimit {
		seedProbe(s, "a", false, 0)
	}
	seedProbe(s, "b", true, 50)
	s.selections[ledger.TCP].tag.Store("a")
	s.access.Lock()
	defer s.access.Unlock()
	now := time.Now()
	pool, forNetwork := s.splitHealthyForLocked(s.rankLocked(now), "tcp", now)
	winner, why := s.applyStickiness("tcp", pool, forNetwork)
	require.Equal(t, "b", winner.tag)
	assert.True(t, why.released, "a's release for its hard demotion closes its stuck conns")
}

func TestClose_ConnsTheShutdownKillsAreNotCharged(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	report := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
	// The host cancels the group's context before it tears down the conns,
	// whose errors then say nothing about their member.
	s.cancel()
	report.Failure(adapter.UserFailureReset, errors.New("use of closed network connection"), time.Now())
	report.Unanswered(time.Now().Add(-5*time.Second), "", time.Now())

	uf, _ := userFailures(s, "a")
	assert.Empty(t, uf, "a reset from the shutdown isn't a failure of a")
	assert.Zero(t, streakCountsOf(s, "a")[ledger.TCP], "nor is a conn the shutdown left unanswered")
}

// newDialTestMUR is a group of a and b, measured with a the faster, whose
// ladder doesn't run, for tests of what a dial charges.
func newDialTestMUR(t *testing.T) (*MutableAutoSelect, map[string]*grouptest.Outbound) {
	t.Helper()
	s, obs := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 10)
	recordSuccess(s, "b", 20)
	s.cfg.ladderCooldown = time.Hour
	s.scheduler.lastLadderAt.Store(time.Now().UnixNano())
	return s, obs
}

// streakCountsOf returns tag's live failure streak on each network.
func streakCountsOf(s *MutableAutoSelect, tag string) [2]uint32 {
	return [2]uint32{s.streakCountOf(tag, ledger.TCP, time.Now()), s.streakCountOf(tag, ledger.UDP, time.Now())}
}

// destinationErr is a Hysteria2 client's error for a server that couldn't
// reach the destination.
func destinationErr() error {
	return errors.New("remote error: open connection to x.test:443 using outbound/direct[direct]: lookup x.test: empty result")
}

func TestDial_DestinationTheServerCouldNotReachIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newDialTestMUR(t)
		destErr := destinationErr()
		var bDials atomic.Int32
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			bDials.Add(1)
			return grouptest.EchoConn{}, nil
		}
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return &grouptest.FailingConn{Err: destErr}, nil }
		conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.Read(make([]byte, 8))
		require.Same(t, destErr, err)
		synctest.Wait()

		s.selections[ledger.TCP].tag.Store("a")
		s.access.Lock()
		s.trialsLocked("tcp").setupOK = true
		s.access.Unlock()
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, destErr }
		_, err = s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.ErrorIs(t, err, destErr)
		synctest.Wait()

		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "a's server answered; the destination failed")
		assert.Zero(t, bDials.Load(), "another member would fail the destination too")
		s.access.Lock()
		assert.True(t, s.trialsLocked("tcp").setupOK, "a's setup reached its server")
		s.access.Unlock()
	})
}

func TestDial_AlternateThatCouldNotReachTheDestinationIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newDialTestMUR(t)
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, errors.New("blocked") }
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return nil, destinationErr() }
		_, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.Error(t, err)
		synctest.Wait()
		uf, _ := userFailures(s, "b")
		assert.Empty(t, uf)
	})
}

func TestTrial_DestinationTheServerCouldNotReachIsNoTrialFailure(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")
	report := s.makeHooks(s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a"), "tcp")
	report.Failure(adapter.UserFailureReset, destinationErr(), time.Now())

	s.access.Lock()
	defer s.access.Unlock()
	assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures())
}

func TestUDPStreak_ReleasedToAMemberThatPassedWhileTheSelectionFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		obs["c"].Dial = hangUntilDone
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		const dest, dest2 = "198.51.100.1:443", "198.51.100.2:443"
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		s.noteUserResponse(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		// b passes after a began failing, before a's streak reaches its limit.
		time.Sleep(500 * time.Millisecond)
		s.access.Lock()
		s.forceProbesLocked("b")
		s.access.Unlock()
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())

		_, _, err := s.selectOutbound("udp", "")
		require.NoError(t, err)
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "b's pass is current; it needn't be probed again")
	})
}

func TestDestinationFailure_ProbesTheSelection(t *testing.T) {
	for _, tc := range []struct {
		name string
		// passedJustNow has a's probe pass just before the destination fails.
		passedJustNow bool
		// reachable has a's own probe pass: only the destination is down.
		reachable  bool
		want       string
		wantProbes int32
	}{
		{"a server that can reach nothing is left", false, false, "b", 2},
		{"a server whose probe passes stays", false, true, "a", 1},
		{"a recent pass answers for the server", true, false, "a", 0},
	} {
		// atDial has the server report the destination's failure as the dial's
		// error rather than on the conn.
		for _, atDial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/atDial=%t", tc.name, atDial), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, obs := newConfirmationTestMUR(t, "a", "b")
					var aProbes atomic.Int32
					obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
						if dest.Fqdn == "probe.test" {
							aProbes.Add(1)
							if tc.reachable {
								return probeResponderConn(), nil
							}
							return nil, destinationErr()
						}
						if atDial {
							return nil, destinationErr()
						}
						return &grouptest.FailingConn{Err: destinationErr()}, nil
					}
					obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
					if tc.passedJustNow {
						seedProbe(s, "a", true, 10)
					}
					conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
					if atDial {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
						defer conn.Close()
						_, err = conn.Read(make([]byte, 8))
						require.Error(t, err)
					}
					synctest.Wait()
					assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
					assert.Equal(t, tc.wantProbes, aProbes.Load())
				})
			})
		}
	}
}

func TestTrial_DialThatCouldNotReachTheDestinationIsNoTrialFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){
			"a": silent,
			"b": func() (net.Conn, error) { return nil, destinationErr() },
		}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		dialAndRead(s)
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		dialAndRead(s) // b's trial dial fails on the destination
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		tr := s.trialsLocked("tcp")
		require.False(t, tr.lastAt.IsZero(), "b's trial was made")
		assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures())
	})
}

func TestUDPStreak_MemberThatFailedWhileTheSelectionFailedIsProbedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		var bUp atomic.Bool
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			if bUp.Load() {
				return probeResponderConn(), nil
			}
			return nil, errors.New("blip")
		}
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		// Two destinations: misses to one alone are held for a trial.
		const dest, dest2 = "198.51.100.1:443", "198.51.100.2:443"
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		s.noteUserResponse(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		// b fails a probe after a began failing, in the same trouble, and
		// recovers before a's streak reaches its limit.
		time.Sleep(500 * time.Millisecond)
		s.access.Lock()
		s.forceProbesLocked("b")
		s.access.Unlock()
		synctest.Wait()
		bUp.Store(true)
		time.Sleep(500 * time.Millisecond)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest2, time.Now(), time.Now())
		for range 3 {
			_, _, err := s.selectOutbound("udp", "")
			require.NoError(t, err)
			time.Sleep(time.Second)
			synctest.Wait()
		}
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "b's failure then is probed again, and it passes")
	})
}

// noRouteErr is a member's dial error while sing-box finds no default
// interface, as when the device lost its network.
func noRouteErr() error {
	return fmt.Errorf("getting transport: TCP dial to 192.0.2.1:443: %w", &net.OpError{Op: "dial", Net: "tcp", Err: tun.ErrNoRoute})
}

func TestDial_DeviceWithoutARouteChargesNoMember(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"no default interface", noRouteErr()},
		// As sing-box's network-strategy dialer reports it, on Android.
		{"no interface for the strategy", errors.New("getting transport: no available network interface")},
	} {
		t.Run(tc.name, func(t *testing.T) { testDialDeviceWithoutARoute(t, tc.err) })
	}
}

func testDialDeviceWithoutARoute(t *testing.T, dialErr error) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newDialTestMUR(t)
		var bDials atomic.Int32
		obs["b"].Dial = func(context.Context) (net.Conn, error) {
			bDials.Add(1)
			return grouptest.EchoConn{}, nil
		}
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return nil, dialErr }
		_, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr("x.test:443"))
		require.ErrorIs(t, err, dialErr)
		synctest.Wait()
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "the device, not a, failed the dial")
		assert.Zero(t, bDials.Load(), "every member would fail it alike")
	})
}

func TestPause_ConnsOpenedBeforeThePauseAreNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		tcp := s.makeHooks(s.originAt("a", generation), "tcp")
		udp := s.makeHooks(s.originAt("a", generation), "udp")
		const dest = "198.51.100.1:443"
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		time.Sleep(time.Second)
		withPauseManager(s).NetworkPause()
		time.Sleep(time.Second)

		tcp.Failure(adapter.UserFailureStall, nil, time.Now())
		tcp.Unanswered(time.Now().Add(-500*time.Millisecond), "", time.Now())
		// The handle predates the pause though the exchange doesn't.
		udp.Unanswered(time.Now(), dest, time.Now())
		synctest.Wait()

		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "a conn open before the pause isn't charged during it")
		counts := streakCountsOf(s, "a")
		assert.Zero(t, counts[ledger.TCP], "nor left unanswered")
		assert.Zero(t, counts[ledger.UDP], "nor is an exchange on a UDP handle open before it")
	})
}

func TestPause_ConnOpenedDuringAPauseIsCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		// sing-box can leave the network paused after it came back.
		withPauseManager(s).NetworkPause()
		time.Sleep(time.Second)
		report := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
		report.Failure(adapter.UserFailureStall, nil, time.Now())
		uf, _ := userFailures(s, "a")
		assert.Len(t, uf, 1, "a conn set up during the pause shows the device can dial")
	})
}

func TestSettle_LostTransportIsChargedOnlyIfTheNetworkHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		// during runs within failureSettle of the failure.
		during  func(s *MutableAutoSelect)
		charged bool
	}{
		{"the network held", func(*MutableAutoSelect) {}, true},
		{"the network paused", func(s *MutableAutoSelect) {
			pm := service.FromContext[pause.Manager](s.ctx)
			pm.NetworkPause()
			pm.NetworkWake()
		}, false},
		{"the network changed", func(s *MutableAutoSelect) { s.InterfaceUpdated(context.Background()) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := newTestMUR(t, "a", "b")
				withPauseManager(s)
				s.selections[ledger.TCP].tag.Store("a")
				report := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
				report.Failure(adapter.UserFailureReset, fmt.Errorf("hysteria2: %w", io.ErrClosedPipe), time.Now())
				time.Sleep(time.Second)
				uf, _ := userFailures(s, "a")
				require.Empty(t, uf, "not charged before the network has had time to pause")
				tc.during(s)
				time.Sleep(failureSettle)
				synctest.Wait()
				uf, _ = userFailures(s, "a")
				assert.Equal(t, tc.charged, len(uf) == 1)
			})
		})
	}
}

func TestPause_ALaterPauseCoversConnsOpenedBeforeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		pm := withPauseManager(s)
		pm.DevicePause()
		time.Sleep(time.Second)
		// Opened while only the device was paused; the network loss then
		// kills it.
		report := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
		time.Sleep(time.Second)
		pm.NetworkPause()
		report.Failure(adapter.UserFailureStall, nil, time.Now())
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf)
	})
}

func TestPause_GroupRegisteredWhilePausedChargesNoEarlierConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		report := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
		time.Sleep(time.Second)
		s.ctx = pause.WithDefaultManager(s.ctx)
		service.FromContext[pause.Manager](s.ctx).NetworkPause()
		s.registerProbePauseCallback()
		report.Failure(adapter.UserFailureStall, nil, time.Now())
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf)
	})
}

func TestNoResponse_NotChargedForADestinationTheMemberNeverServed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		s.hist.userFailureDedupeWindow = 0
		generation := s.detector.networkGeneration.Load()
		conn := func(dest string) *connReport {
			r := s.makeHooks(s.originAt("a", generation), "tcp")
			r.destKey = destKey(metadata.ParseSocksaddr(dest))
			return r
		}
		const web, peer = "web.test:443", "198.51.100.7:6881"
		// As with a P2P peer that never answers, through a member that
		// answers the conns opened after it.
		silent := conn(peer)
		time.Sleep(time.Second)
		conn(web).Response(time.Now(), "")
		time.Sleep(9 * time.Second)
		silent.Failure(adapter.UserFailureNoResponse, nil, time.Now())
		uf, _ := userFailures(s, "a")
		require.Empty(t, uf, "a member answering later conns isn't charged for a peer that never answered through it")

		// Silent on a destination it served before: the member's failure.
		stale := conn(web)
		time.Sleep(time.Second)
		conn("other.test:443").Response(time.Now(), "")
		time.Sleep(9 * time.Second)
		stale.Failure(adapter.UserFailureNoResponse, nil, time.Now())
		uf, _ = userFailures(s, "a")
		require.Len(t, uf, 1, "web answered through a before")

		// A member answering nothing opened since is charged, as a dead
		// member is.
		time.Sleep(time.Second)
		later := conn(peer)
		time.Sleep(10 * time.Second)
		later.Failure(adapter.UserFailureNoResponse, nil, time.Now())
		uf, _ = userFailures(s, "a")
		require.Len(t, uf, 2, "no conn opened after this one was answered")

		// Only silence is excused.
		silent.Failure(adapter.UserFailureStall, nil, time.Now())
		uf, _ = userFailures(s, "a")
		assert.Len(t, uf, 3)
	})
}

func TestDial_AnswerRecordsItsDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newDialTestMUR(t)
		obs["a"].Dial = func(context.Context) (net.Conn, error) { return &grouptest.FailingConn{FirstN: 48, Err: io.EOF}, nil }
		dest := metadata.ParseSocksaddr("web.test:443")
		conn, err := s.DialContext(context.Background(), "tcp", dest)
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.Read(make([]byte, 64))
		require.NoError(t, err)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		// As of a conn opened just after.
		asOf := time.Now().Add(time.Millisecond)
		assert.True(t, s.detector.book.Known(s.ownerLocked("a"), ledger.TCP, destKey(dest), asOf))
		assert.False(t, s.detector.book.Known(s.ownerLocked("a"), ledger.TCP, destKey(metadata.ParseSocksaddr("other.test:443")), asOf))
	})
}

// tcpExchange dials dest through s and, through a's scripted conn, gets a
// reply if reply is set, or else an EOF before any reply.
func tcpExchange(t *testing.T, s *MutableAutoSelect, members map[string]*scriptedConn, dest string, reply bool) {
	t.Helper()
	time.Sleep(250 * time.Millisecond)
	conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr(dest))
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("request"))
	require.NoError(t, err)
	if reply {
		members["a"].reads <- scriptedRead{data: []byte("reply")}
		_, err = conn.Read(make([]byte, 8))
		require.NoError(t, err)
		time.Sleep(time.Second)
	} else {
		members["a"].reads <- scriptedRead{err: io.EOF}
		conn.Read(make([]byte, 8))
	}
	conn.Close()
	synctest.Wait()
}

func TestStreak_RetriesOfOneSilentDestinationKeepAServingMember(t *testing.T) {
	for _, tc := range []struct {
		name string
		// answeredFirst has a answer another destination a minute before.
		answeredFirst bool
		want          string
	}{
		{"a member that serves other destinations stays", true, "a"},
		{"a member that answered nothing lately is released", false, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, members := newStreakTestMUR(t)
				if tc.answeredFirst {
					tcpExchange(t, s, members, "1.1.1.1:443", true)
				}
				time.Sleep(time.Minute)
				tcpExchange(t, s, members, "[2001:db8::1]:443", false)
				tcpExchange(t, s, members, "[2001:db8::1]:443", false)
				assert.Equal(t, tc.want, selectOutboundTag(t, s, "tcp"))
			})
		})
	}
}

// tcpTimeout dials dest through s and sends a request that gets no response
// before the first-response timeout.
func tcpTimeout(t *testing.T, s *MutableAutoSelect, dest string) {
	t.Helper()
	time.Sleep(250 * time.Millisecond)
	conn, err := s.DialContext(context.Background(), "tcp", metadata.ParseSocksaddr(dest))
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("request"))
	require.NoError(t, err)
	time.Sleep(defaultFirstResponseTimeout + time.Second)
	conn.Close()
	synctest.Wait()
}

func TestStreak_TimeoutsOnOneSilentDestinationKeepAServingMember(t *testing.T) {
	for _, tc := range []struct {
		name          string
		answeredFirst bool
		want          string
	}{
		{"a member that serves other destinations stays", true, "a"},
		{"a member that answered nothing lately is released", false, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, members := newStreakTestMUR(t)
				if tc.answeredFirst {
					tcpExchange(t, s, members, "1.1.1.1:443", true)
				}
				time.Sleep(time.Minute)
				tcpTimeout(t, s, "[2001:db8::1]:443")
				tcpTimeout(t, s, "[2001:db8::1]:443")
				assert.Equal(t, tc.want, selectOutboundTag(t, s, "tcp"))
			})
		})
	}
}

func TestStreak_SilentDestinationsChainAcrossHosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		tcpExchange(t, s, members, "1.1.1.1:443", true)
		time.Sleep(time.Minute)
		tcpExchange(t, s, members, "[2001:db8::1]:443", false)
		tcpExchange(t, s, members, "[2001:db8::2]:443", false)
		assert.Equal(t, "b", selectOutboundTag(t, s, "tcp"), "two hosts that never answered through a fail one after the other")
	})
}

func TestListenPacket_SparseRepliesKeepTheSession(t *testing.T) {
	for _, every := range []time.Duration{5 * time.Second, 7500 * time.Millisecond} {
		t.Run(every.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.UDP].tag.Store("a")
				handles := map[string][]*scriptedPacketConn{}
				listenScripted(obs, handles, "a")
				obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 5004}
				pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("rtp.test", 5004))
				require.NoError(t, err)
				defer pc.Close()
				drain(pc)
				// RTP every 20ms, answered only by RTCP reports, as on a
				// held call.
				pc.WriteTo([]byte("rtp"), peer)
				handles["a"][0].replies <- scriptedDatagram{b: []byte("rtcp"), from: peer}
				start := time.Now()
				next := start.Add(every)
				for time.Since(start) < 30*time.Second {
					time.Sleep(20 * time.Millisecond)
					pc.WriteTo([]byte("rtp"), peer)
					if !time.Now().Before(next) {
						handles["a"][0].replies <- scriptedDatagram{b: []byte("rtcp"), from: peer}
						next = next.Add(every)
					}
				}
				synctest.Wait()
				assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
				assert.False(t, isClosed(handles["a"][0]))
			})
		})
	}
}

func TestListenPacket_SlowRepliesThenSilenceStillRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		// a's UDP relay dies; its probes, over TCP, still pass.
		for _, tag := range []string{"a", "b"} {
			obs[tag].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		}
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 5004}
		listenScripted(obs, handles, "b")
		dest := metadata.ParseSocksaddrHostPort("rtp.test", 5004)
		pc, err := s.ListenPacket(context.Background(), dest)
		require.NoError(t, err)
		defer pc.Close()
		drain(pc)
		pc.WriteTo([]byte("rtp"), peer)
		time.Sleep(4 * time.Second)
		handles["a"][0].replies <- scriptedDatagram{b: []byte("slow rtcp"), from: peer}
		// The relay dies; the app keeps sending every 30ms, which, unlike
		// 20ms, never lands on the instant a 5s wait is reported.
		start := time.Now()
		for time.Since(start) < 30*time.Second && !isClosed(handles["a"][0]) {
			time.Sleep(30 * time.Millisecond)
			pc.WriteTo([]byte("rtp"), peer)
		}
		synctest.Wait()
		// Held for a trial, the stuck session is closed; the app's next
		// datagram sets up the session the trial takes.
		defer rebuildAnswered(t, s, handles, dest, peer).Close()
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "a handle that learned a long wait still builds a streak")
		assert.True(t, isClosed(handles["a"][0]))
	})
}

func TestTrial_OneSilentDestinationDoesNotMoveTheSelection(t *testing.T) {
	silentDest := metadata.ParseSocksaddr("198.51.100.9:443")
	second := metadata.ParseSocksaddr("198.51.100.10:443")
	another := metadata.ParseSocksaddr("198.51.100.11:443")
	for _, tc := range []struct {
		name string
		// known are the destinations that answered through a before going
		// silent, trialTo the one the trial answers.
		known   []metadata.Socksaddr
		trialTo metadata.Socksaddr
		want    string
	}{
		{"a destination that never answered through it", nil, another, "a"},
		{"a trial answering another destination", []metadata.Socksaddr{silentDest}, another, "a"},
		{"a trial answering the silent destination", []metadata.Socksaddr{silentDest}, silentDest, "b"},
		{"two destinations gone silent", []metadata.Socksaddr{silentDest, second}, another, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
				generation := s.detector.networkGeneration.Load()
				conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				conn.Close()
				s.access.Lock()
				answered := time.Now().Add(-time.Millisecond)
				for _, dest := range tc.known {
					recordAt(s.detector.book, ledger.Event{Member: s.ownerLocked("a"), Net: ledger.TCP, Outcome: ledger.Answered,
						Started: answered, At: answered, Dest: destKey(dest)})
				}
				s.access.Unlock()
				seedProbe(s, "a", false, 0)
				s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", destKey(silentDest), time.Now(), time.Now())
				if len(tc.known) > 1 {
					s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", destKey(second), time.Now(), time.Now())
				}
				time.Sleep(3 * time.Second)
				conn, err = s.DialContext(context.Background(), "tcp", tc.trialTo)
				require.NoError(t, err)
				// The caller gives up as an app would.
				defer time.AfterFunc(5*time.Second, func() { conn.Close() }).Stop()
				conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
				conn.Read(make([]byte, 64))
				conn.Close()
				synctest.Wait()
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func TestTrial_DeadTrialMemberLeavesTimeForTheSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		probeDown := errors.New("probe endpoint down")
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, probeDown
			}
			return probeResponderConn(), nil
		}
		obs["b"].Dial = hangUntilDone
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		conn, err = s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err, "the selection is dialed once the trial's setup runs out")
		conn.Close()
		assert.Equal(t, defaultProbeTimeout, time.Since(start))
		synctest.Wait()
	})
}

func TestTrial_FailedTrialMemberIsNotTheFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b", "c")
		probeDown := errors.New("probe endpoint down")
		var aDials atomic.Int32
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, probeDown
			}
			if aDials.Add(1) > 1 {
				return nil, errors.New("blocked")
			}
			return probeResponderConn(), nil
		}
		// bDials counts user dials through b; its probes, which may run
		// meanwhile, are left out.
		var bDials atomic.Int32
		obs["b"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn != "probe.test" {
				bDials.Add(1)
			}
			return hangUntilDone(ctx)
		}
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err = s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err, "c serves once b's trial and a's dial fail")
		conn.Close()
		assert.EqualValues(t, 1, bDials.Load(), "b, whose trial just failed, isn't dialed again")
		synctest.Wait()
	})
}

func TestTrial_SlowProbeProtocolGetsTheDefaultSetupTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		probeDown := errors.New("probe endpoint down")
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, probeDown
			}
			return probeResponderConn(), nil
		}
		obs["b"].TypeName = lConst.TypeOutline
		obs["b"].Dial = hangUntilDone
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		start := time.Now()
		conn, err = s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer conn.Close()
		assert.Equal(t, "a", conn.(interface{ Tag() string }).Tag())
		assert.Equal(t, trialSetupTimeout, time.Since(start), "Outline's 10s probe timeout doesn't lengthen its trial")
		synctest.Wait()
	})
}

func TestOutage_RechecksBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var probes atomic.Int32
		for _, tag := range []string{"a", "b"} {
			obs[tag].Dial = func(context.Context) (net.Conn, error) {
				probes.Add(1)
				return nil, errors.New("unreachable")
			}
		}
		s.access.Lock()
		s.scheduler.probing = true
		s.suspectOutageLocked(time.Now())
		s.access.Unlock()
		time.Sleep(outageRecheckSteady)
		synctest.Wait()
		// Every 5s at first.
		require.EqualValues(t, 2*outageRecheckSteady/outageRecheckInterval, probes.Load())
		probes.Store(0)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		// Then 10s, 20s, 40s, 80s, then every 2 minutes: 8 rounds of two
		// where 120 would be without backoff.
		assert.LessOrEqual(t, probes.Load(), int32(16), "120 rounds without backoff")
		s.access.Lock()
		s.scheduler.probing = false
		s.access.Unlock()
	})
}

func TestOutage_LastResortPassFromAnEarlierNetworkLeavesItSuspected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newLastResortMUR(t)
		s.defaultURL = "http://probe.test/"
		obs["a"].Dial = denyDial
		release := make(chan struct{})
		obs["ub"].Dial = func(context.Context) (net.Conn, error) {
			<-release
			return probeResponderConn(), nil
		}
		s.CheckOutbounds()
		synctest.Wait()
		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		suspectTestOutage(s)
		close(release)
		synctest.Wait()

		s.access.Lock()
		defer s.access.Unlock()
		require.True(t, s.members["ub"].outcome.success, "ub's pass still ranks it")
		assert.True(t, s.detector.outageSuspectedLocked(), "a pass begun on the network before says nothing of this one")
		assert.False(t, s.otherMemberPassedSinceLocked("a", s.detector.outageSince.Add(-time.Minute)), "nor does it show this network up")
	})
}

func TestAfterOutage_PauseNeedsAPassSinceTheWake(t *testing.T) {
	for _, tc := range []struct {
		name string
		// pause pauses the network while a's probe after the outage runs.
		pause bool
		// bAfterWake is how b's probe since the wake ends: it passes, fails,
		// is still running when a's fails, or passes after a's fails.
		bAfterWake string
		want       string
	}{
		{"no pause: b's pass moves the selection", false, "", "b"},
		{"b passes again after the wake", true, "passes", "b"},
		{"b fails after the wake", true, "fails", "a"},
		{"b's pass from before the pause moves nothing", true, "pending", "a"},
		{"b passes after a fails", true, "late", "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				pm := withPauseManager(s)
				hang := func(ctx context.Context) (net.Conn, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				var aDials atomic.Int32
				obs["a"].Dial = func(ctx context.Context) (net.Conn, error) {
					// With b's probe since the wake still running, a's fails at
					// once.
					if aDials.Add(1) > 1 && (tc.bAfterWake == "pending" || tc.bAfterWake == "late") {
						return nil, errors.New("blocked")
					}
					return hang(ctx)
				}
				switch tc.bAfterWake {
				case "passes":
					obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				case "fails":
					obs["b"].Dial = denyDial
				case "late":
					obs["b"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(time.Second), nil }
				default:
					obs["b"].Dial = hang
				}
				suspectTestOutage(s)
				time.Sleep(time.Second)
				s.access.Lock()
				pass := s.recordProbeOutcomeLocked("b", &probeOutcome{
					success: true, delayMs: 20, started: time.Now(),
					generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("b"),
				})
				s.endOutageLocked()
				s.probeSelectionAfterOutageLocked("b", pass.completed)
				s.access.Unlock()
				synctest.Wait()
				if tc.pause {
					pm.NetworkPause()
					synctest.Wait()
					time.Sleep(time.Second)
					pm.NetworkWake()
				}
				// a's probe, run again after the wake, fails.
				time.Sleep(defaultProbeTimeout + time.Second)
				synctest.Wait()
				assert.Equal(t, tc.want, loadString(&s.selections[ledger.TCP].tag))
			})
		})
	}
}

func TestConfirmation_LastResortSelectionsPassFromAnEarlierNetworkShowsNoNetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newLastResortMUR(t)
		s.defaultURL = "http://probe.test/"
		earlier := s.detector.networkGeneration.Load()
		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		s.selections[ledger.TCP].tag.Store("ub")
		time.Sleep(time.Second)
		since := time.Now()
		time.Sleep(time.Second)

		s.access.Lock()
		defer s.access.Unlock()
		// ub's probe, begun on the network before, passes now; a's, on this
		// one, fails.
		s.recordProbeOutcomeLocked("ub", &probeOutcome{
			success: true, delayMs: 20, started: since.Add(-time.Minute),
			generation: earlier, url: s.probeURLForLocked("ub"), lastResort: true,
		})
		s.recordProbeOutcomeLocked("a", &probeOutcome{
			started: since, generation: s.detector.networkGeneration.Load(), url: s.probeURLForLocked("a"),
		})
		p := &s.pendingConfirmedFailure
		p.tag, p.since, p.at = "ub", since, time.Now()
		s.tryPendingConfirmedSwitchLocked()
		assert.True(t, s.detector.outageSuspectedLocked(), "ub's pass began on the network before")
	})
}

func TestPause_FailuresEitherSideDoNotAddUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, members := newStreakTestMUR(t)
		pm := withPauseManager(s)
		unansweredExchange(t, s, members, false, 3*time.Second)
		pm.DevicePause()
		time.Sleep(2 * time.Minute)
		pm.DeviceWake()
		unansweredExchange(t, s, members, false, 3*time.Second)
		assert.Equal(t, "a", selectOutboundTag(t, s, "tcp"), "one unanswered conn before a pause and one after aren't a streak")
	})
}

func TestDataPlanePacket_ExchangeAfterALongSilenceStillWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reports atomic.Int32
		c := newScriptedPacketConn()
		d := dataplane.NewPacket(c, time.Hour, 1<<20, dataPlaneHooks{
			OnUnanswered: func(time.Time, string) { reports.Add(1) },
		})
		d.UnansweredAfter = defaultUDPUnansweredAfter
		d.UnansweredWhileOpen = true
		defer d.Close()
		drain(d)
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 443}
		d.WriteTo([]byte("q"), peer)
		c.replies <- scriptedDatagram{[]byte("r"), peer}
		synctest.Wait()
		d.WriteTo([]byte("q"), peer)
		time.Sleep(dataplane.UDPRepeatSilence + time.Second)
		require.EqualValues(t, 1, reports.Load())
		d.WriteTo([]byte("q"), peer)
		time.Sleep(time.Second)
		c.replies <- scriptedDatagram{[]byte("r"), peer}
		synctest.Wait()
		assert.EqualValues(t, 1, reports.Load(), "a send past udpRepeatSilence still waits its own unansweredAfter")
	})
}

func TestTrial_LastResortTrialGetsItsSetupTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "ub")
		probeDown := errors.New("probe endpoint down")
		obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, probeDown
			}
			return newScriptedConn(), nil
		}
		obs["ub"].TypeName = lConst.TypeUnbounded
		var trialDials atomic.Int32
		obs["ub"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
			if dest.Fqdn == "probe.test" {
				return nil, probeDown
			}
			trialDials.Add(1)
			// Waiting for a peer, as an Unbounded pool dial may.
			time.Sleep(10 * time.Second)
			return probeResponderConn(), nil
		}
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(3 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err = s.DialContext(ctx, "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer conn.Close()
		require.Equal(t, int32(1), trialDials.Load(), "ub is trialled")
		assert.Equal(t, "ub", conn.(interface{ Tag() string }).Tag(), "its setup, within its probe timeout, isn't cut short")
	})
}

func TestTrial_OldMissesDoNotAddUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
		generation := s.detector.networkGeneration.Load()
		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		conn.Close()
		seedProbe(s, "a", false, 0)
		miss := func(host string) {
			key := destKey(metadata.ParseSocksaddr(host))
			s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", key, time.Now(), time.Now())
		}
		miss("198.51.100.1:443")
		time.Sleep(time.Hour)
		seedProbe(s, "a", false, 0)
		miss("198.51.100.2:443")
		time.Sleep(3 * time.Second)
		conn, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		defer time.AfterFunc(5*time.Second, func() { conn.Close() }).Stop()
		conn.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
		conn.Read(make([]byte, 64))
		conn.Close()
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a miss an hour ago and one now aren't two in a row")
	})
}

func TestListenPacket_PeriodicSendsAfterASlowReplyDoNotAddUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		handles := map[string][]*scriptedPacketConn{}
		listenScripted(obs, handles, "a")
		obs["b"].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 51820}
		pc, err := s.ListenPacket(context.Background(), metadata.ParseSocksaddrHostPort("wg.test", 51820))
		require.NoError(t, err)
		defer pc.Close()
		drain(pc)
		pc.WriteTo([]byte("handshake"), peer)
		time.Sleep(4 * time.Second)
		handles["a"][0].replies <- scriptedDatagram{b: []byte("slow response"), from: peer}
		// The peer goes quiet; the app keeps sending every 10s.
		for range 6 {
			time.Sleep(10 * time.Second)
			pc.WriteTo([]byte("keepalive"), peer)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "sends 10s apart don't chain, however late each is reported")
	})
}

func TestTrial_ParallelMissesOnOneSilentDestinationAreOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		key := destKey(metadata.ParseSocksaddr("198.51.100.9:443"))
		suspectTestOutage(s)
		for range 2 {
			s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", key, time.Now(), time.Now())
		}
		s.access.Lock()
		defer s.access.Unlock()
		assert.Equal(t, 1, s.trialEvidenceLocked("tcp", time.Now()).Misses, "two conns to one dead host are one miss")
	})
}

func TestTrial_RepeatMissOnASilentDestinationDoesNotCompleteTheMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		key := destKey(metadata.ParseSocksaddr("198.51.100.9:443"))
		suspectTestOutage(s)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", key, time.Now(), time.Now())
		s.access.Lock()
		s.trialAnswerLocked("tcp", "b")
		s.access.Unlock()
		time.Sleep(time.Second)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", key, time.Now(), time.Now())
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "the dead host's retry adds no evidence against a")
	})
}

func TestListenPacket_RetriesAfterASlowReplyMoveTheSelection(t *testing.T) {
	// A learned wait longer than 3.5s would swallow each 4s retry into the previous wait.
	for _, every := range []time.Duration{3 * time.Second, 4 * time.Second} {
		t.Run(every.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				s.selections[ledger.UDP].tag.Store("a")
				handles := map[string][]*scriptedPacketConn{}
				listenScripted(obs, handles, "a", "b")
				// a's UDP relay dies; its probes, over TCP, still pass.
				for _, tag := range []string{"a", "b"} {
					obs[tag].Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
				}
				peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 443}
				dest := metadata.ParseSocksaddrHostPort("app.test", 443)
				pc, err := s.ListenPacket(context.Background(), dest)
				require.NoError(t, err)
				defer pc.Close()
				drain(pc)
				pc.WriteTo([]byte("q"), peer)
				time.Sleep(3 * time.Second)
				handles["a"][0].replies <- scriptedDatagram{b: []byte("slow"), from: peer}
				// The relay dies; the app keeps retrying.
				time.Sleep(10 * time.Millisecond)
				for range 8 {
					// Once the stuck session is closed for a trial, the app's next
					// datagram sets up the session the trial takes.
					if isClosed(handles["a"][0]) {
						defer rebuildAnswered(t, s, handles, dest, peer).Close()
						break
					}
					pc.WriteTo([]byte("q"), peer)
					time.Sleep(every)
				}
				synctest.Wait()
				assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag))
			})
		})
	}
}

func TestTrial_ProbeTimeoutOverrideLeavesTheTrialBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override uint32
		setup    time.Duration
		want     string
	}{
		{"shorter", 250, time.Second, "b"},
		{"longer", 10000, 5 * time.Second, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newConfirmationTestMUR(t, "a", "b")
				probeDown := errors.New("probe endpoint down")
				obs["a"].DialTo = func(_ context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return nil, probeDown
					}
					return newScriptedConn(), nil
				}
				obs["b"].DialTo = func(ctx context.Context, dest metadata.Socksaddr) (net.Conn, error) {
					if dest.Fqdn == "probe.test" {
						return nil, probeDown
					}
					select {
					case <-time.After(tc.setup):
						return probeResponderConn(), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				s.SetProbeTimeouts(map[string]uint32{"": tc.override})
				generation := s.detector.networkGeneration.Load()
				conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				conn.Close()
				seedProbe(s, "a", false, 0)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
				time.Sleep(3 * time.Second)
				conn, err = s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.NoError(t, err)
				defer conn.Close()
				assert.Equal(t, tc.want, conn.(interface{ Tag() string }).Tag(),
					"b's %v setup is judged against trialSetupTimeout, not the %dms override", tc.setup, tc.override)
			})
		})
	}
}

func TestSettle_DeferredChargesKeepTheirOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		withPauseManager(s)
		s.selections[ledger.TCP].tag.Store("a")
		lost := fmt.Errorf("hysteria2: %w", io.ErrClosedPipe)
		s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp").Failure(adapter.UserFailureReset, lost, time.Now())
		// A retry opened after the first failure, before its charge settles.
		time.Sleep(time.Second)
		s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp").Failure(adapter.UserFailureReset, lost, time.Now())
		time.Sleep(2 * failureSettle)
		synctest.Wait()
		s.access.Lock()
		defer s.access.Unlock()
		assert.EqualValues(t, 2, streakCountLocked(s, "a", ledger.TCP, time.Now()),
			"the retry follows the failure it retried, not its settling")
	})
}

func TestSettle_AnsweredRetryDropsTheDeferredCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		withPauseManager(s)
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		s.makeHooks(s.originAt("a", generation), "tcp").Failure(adapter.UserFailureReset, fmt.Errorf("hysteria2: %w", io.ErrClosedPipe), time.Now())
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(failureSettle)
		synctest.Wait()
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "a retry opened after the failure answered before it settled")
	})
}

// passingProbesGroup is newConfirmationTestMUR with every member passing its
// probes.
func passingProbesGroup(t *testing.T, tags ...string) (*MutableAutoSelect, map[string]*grouptest.Outbound) {
	s, obs := newConfirmationTestMUR(t, tags...)
	for _, ob := range obs {
		ob.Dial = func(context.Context) (net.Conn, error) { return probeResponderConn(), nil }
	}
	return s, obs
}

// chargeTCPReset charges tag a reset of a TCP conn, seen at at.
func chargeTCPReset(s *MutableAutoSelect, tag string, at time.Time) {
	s.recordUserFailureAt(at, s.originAt(tag, s.detector.networkGeneration.Load()), adapter.UserFailureReset, at.Add(-time.Millisecond), at.Add(-time.Millisecond), "tcp", 0, errors.New("reset"))
}

// rankOf returns tag's demotion level as a dial would rank it now.
func rankOf(s *MutableAutoSelect, tag string) demoteLevel {
	s.access.Lock()
	defer s.access.Unlock()
	for _, c := range s.rankLocked(time.Now()) {
		if c.tag == tag {
			return c.demote
		}
	}
	return demoteClean
}

func TestLocalHistory_DeferredFailureGoesInTimeOrder(t *testing.T) {
	h := newLocalHistory()
	t0 := time.Now()
	require.True(t, h.addUserFailure(adapter.UserFailure{At: t0.Add(1500 * time.Millisecond), Kind: adapter.UserFailureDial}, ledger.TCP, time.Minute, time.Second))
	assert.True(t, h.addUserFailure(adapter.UserFailure{At: t0, Kind: adapter.UserFailureReset}, ledger.TCP, time.Minute, time.Second),
		"a deferred failure 1.5s before the latest is no duplicate under a 1s dedupe")
	assert.False(t, h.addUserFailure(adapter.UserFailure{At: t0.Add(time.Second), Kind: adapter.UserFailureReset}, ledger.TCP, time.Minute, time.Second))
	require.EqualValues(t, 2, h.userFailureCount(t0.Add(2*time.Second), time.Minute))
	kept := h.toTagHistory(t0.Add(2*time.Second), historyParams{userFailureWindow: time.Minute}).UserFailures
	require.Len(t, kept, 2)
	assert.True(t, kept[0].At.Before(kept[1].At))
}

func TestFailureStreak_DeferredChargeSettlingLateComesFirst(t *testing.T) {
	owner := ledger.Owner{Tag: "a"}
	t0 := time.Now()
	for _, tc := range []struct {
		retryOpened time.Duration
		want        int
	}{
		{500 * time.Millisecond, 2},
		{-time.Second, 1},
	} {
		book := ledger.NewBook(ledgerRules(5 * time.Minute))
		recordAt(book, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Unanswered, Started: t0.Add(tc.retryOpened), At: t0.Add(time.Second)})
		recordAt(book, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Unanswered, Started: t0.Add(-time.Minute), At: t0})
		assert.Equal(t, tc.want, book.StreakOf(book.Member(owner), ledger.TCP, t0.Add(time.Second)).Count, "retry opened %v after the loss", tc.retryOpened)
	}
}

func TestSettle_UDPReplyDropsTheDeferredCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		withPauseManager(s)
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		const dest = "198.51.100.1:443"
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		time.Sleep(time.Second)
		opened := time.Now().Add(-time.Minute)
		s.makeHooks(s.originAt("a", generation), "udp").Failure(adapter.UserFailureReset, fmt.Errorf("hysteria2: %w", io.ErrClosedPipe), time.Now())
		time.Sleep(time.Second)
		// An exchange from before the failure replies before it settles.
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, opened, time.Now())
		time.Sleep(failureSettle)
		synctest.Wait()
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "a UDP reply since the failure ends what it would have added to")
	})
}

func TestPause_ResetsTrialBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		pm := withPauseManager(s)
		s.access.Lock()
		tr := s.trialsLocked("tcp")
		s.failTrialLocked("tcp", 3)
		tr.lastAt = time.Now()
		s.access.Unlock()
		pm.DevicePause()
		s.access.Lock()
		defer s.access.Unlock()
		assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures(), "trials before a pause don't hold back ones after")
		assert.True(t, tr.lastAt.IsZero())
	})
}

func TestPause_TrialResultFromBeforeItIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		pm := withPauseManager(s)
		trial := s.trialOriginAt("b", s.detector.networkGeneration.Load(), "a")
		made := time.Now()
		time.Sleep(time.Second)
		pm.DevicePause()
		pm.DeviceWake()
		s.noteTrialOutcomeTo(trial, "tcp", "", 0, ledger.Failed, made, time.Time{}, time.Now())
		s.access.Lock()
		defer s.access.Unlock()
		assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures(), "a trial from before the pause says nothing after it")
	})
}

// A reply of the selection's, seen before its miss's wait began but reported
// after the miss and a trial's answer, makes the miss count and so the move
// due; the group makes it then, though the report is the selection's own.
func TestTrial_LateSelectionReplyMakesTheNamedMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		dest := metadata.ParseSocksaddrHostPort("dns.test", 53).String()
		time.Sleep(time.Second)
		replied := time.Now()
		time.Sleep(100 * time.Millisecond)
		waiting := time.Now()
		time.Sleep(1500 * time.Millisecond)
		// The miss is reported first: dest isn't known to a yet.
		s.noteUnansweredAt(s.originAt("a", generation), "udp", dest, 0, waiting, waiting, time.Now())
		time.Sleep(100 * time.Millisecond)
		answered := time.Now()
		s.noteTrialOutcomeTo(s.trialOriginAt("b", generation, "a"), "udp", dest, 0, ledger.Answered, answered, time.Time{}, answered)
		time.Sleep(100 * time.Millisecond)
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, replied.Add(-time.Second), replied)
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag))
	})
}

// Misses an answer already voids don't push a fresh miss out of the bounded
// trial evidence, however many there are: a trial makes the move as soon as
// without them.
func TestTrial_VoidedMissesDontPushOutAFreshOne(t *testing.T) {
	movedAfter := func(burst int) (string, time.Duration) {
		var sel string
		var after time.Duration
		synctest.Test(t, func(t *testing.T) {
			s := newTrialTestMUR(t, map[string]func() (net.Conn, error){"a": silent}, "a", "b")
			generation := s.detector.networkGeneration.Load()
			dialAndRead(s)
			seedProbe(s, "a", false, 0)
			old := time.Now()
			time.Sleep(time.Second)
			// An established conn of a's still answers.
			s.noteUserResponse(s.originAt("a", generation), "tcp", "", old.Add(-time.Second), time.Now())
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			for range burst {
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", old, old)
			}
			time.Sleep(3 * time.Second)
			// The app keeps dialing; each dial of a's goes unanswered.
			start := time.Now()
			for time.Since(start) < time.Minute && loadString(&s.selections[ledger.TCP].tag) == "a" {
				dialAndRead(s)
				synctest.Wait()
				time.Sleep(time.Second)
				s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
			}
			sel, after = loadString(&s.selections[ledger.TCP].tag), time.Since(start)
		})
		return sel, after
	}
	sel, after := movedAfter(0)
	require.Equal(t, "b", sel)
	// As many as the ledger keeps per member and network.
	burstSel, burstAfter := movedAfter(256)
	assert.Equal(t, sel, burstSel)
	assert.Equal(t, after, burstAfter)
}

func TestTrial_StalePendingMoveStartsAfresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		x := destKey(metadata.ParseSocksaddr("198.51.100.8:443"))
		suspectTestOutage(s)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", x, time.Now(), time.Now())
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		time.Sleep(2 * dataplane.FreshnessWindow)
		// A repeat miss on the dead host leaves the stale pending move.
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", x, time.Now(), time.Now())
		// A conn of a's opens before b answers again.
		opened := time.Now()
		time.Sleep(time.Second)
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", 0, opened, opened)
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "a conn from before b's fresh answer shows nothing after it")
	})
}

func TestFailureStreak_ExpiredDeferredChargeIsNotPrepended(t *testing.T) {
	owner := ledger.Owner{Tag: "a"}
	t0 := time.Now()
	book := ledger.NewBook(ledgerRules(time.Second))
	recordAt(book, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Unanswered, Started: t0.Add(2 * time.Second), At: t0.Add(3 * time.Second)})
	recordAt(book, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Unanswered, Started: t0.Add(-time.Second), At: t0})
	assert.Equal(t, 1, book.StreakOf(book.Member(owner), ledger.TCP, t0.Add(3*time.Second)).Count, "a failure a window before the streak began has aged out of it")
}

func TestTrial_StalePendingTrialForgetsItsSilentHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		x := destKey(metadata.ParseSocksaddr("198.51.100.8:443"))
		suspectTestOutage(s)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", x, time.Now(), time.Now())
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		time.Sleep(2 * dataplane.FreshnessWindow)
		// A fresh round of failures starts on the same host.
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", x, time.Now(), time.Now())
		s.access.Lock()
		defer s.access.Unlock()
		assert.Equal(t, 1, s.trialEvidenceLocked("tcp", time.Now()).Misses, "a fresh round's first miss counts")
	})
}

func TestFailureStreak_ExpiredLimitIsForgotten(t *testing.T) {
	const window = time.Minute
	owner := ledger.Owner{Tag: "a"}
	t0 := time.Now()
	book := ledger.NewBook(ledgerRules(window))
	answered := t0.Add(-time.Hour)
	recordAt(book, ledger.Event{Member: owner, Net: ledger.UDP, Outcome: ledger.Answered, Dest: 1, Started: answered, At: answered})
	recordAt(book, ledger.Event{Member: owner, Net: ledger.UDP, Outcome: ledger.Unanswered, Dest: 1, Started: t0, At: t0})
	recordAt(book, ledger.Event{Member: owner, Net: ledger.UDP, Outcome: ledger.Unanswered, Dest: 1, Started: t0.Add(time.Second), At: t0.Add(2 * time.Second)})
	require.True(t, book.StreakOf(book.Member(owner), ledger.UDP, t0.Add(2*time.Second)).FailedSinceAnswer)
	later := t0.Add(window + 10*time.Second)
	recordAt(book, ledger.Event{Member: owner, Net: ledger.UDP, Outcome: ledger.Unanswered, Dest: 1, Started: later, At: later})
	assert.False(t, book.StreakOf(book.Member(owner), ledger.UDP, later).FailedSinceAnswer, "a streak that expired is over")
}

func TestSettle_TransportLostDuringAPauseIsNotCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		pm := withPauseManager(s)
		s.selections[ledger.TCP].tag.Store("a")
		report := s.makeHooks(s.originAt("a", s.detector.networkGeneration.Load()), "tcp")
		time.Sleep(time.Second)
		pm.DevicePause()
		report.Failure(adapter.UserFailureReset, fmt.Errorf("hysteria2: %w", io.ErrClosedPipe), time.Now())
		// The device wakes before the charge would settle.
		time.Sleep(time.Second)
		pm.DeviceWake()
		time.Sleep(failureSettle)
		synctest.Wait()
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "a conn from before the pause, lost during it, says nothing of a")
	})
}

func TestTrial_RepeatMissesDoNotKeepOldEvidenceFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		x := destKey(metadata.ParseSocksaddr("198.51.100.8:443"))
		y := destKey(metadata.ParseSocksaddr("198.51.100.9:443"))
		suspectTestOutage(s)
		miss := func(key uint64) {
			s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", key, time.Now(), time.Now())
		}
		miss(x)
		miss(y)
		// Only y keeps missing, every 10s, for longer than the evidence lasts.
		for range 4 {
			time.Sleep(10 * time.Second)
			miss(y)
		}
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "only one host has missed lately")
	})
}

func TestTrial_AnswerAfterTheEvidenceAgedDoesNotMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		x := destKey(metadata.ParseSocksaddr("198.51.100.8:443"))
		y := destKey(metadata.ParseSocksaddr("198.51.100.9:443"))
		suspectTestOutage(s)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", x, time.Now(), time.Now())
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", y, time.Now(), time.Now())
		time.Sleep(29 * time.Second)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", y, time.Now(), time.Now())
		time.Sleep(2 * time.Second)
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "only y has missed in the last 30s")
	})
}

func TestPause_MissWhoseWaitSpannedItIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		pm := withPauseManager(s)
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		const dest = "198.51.100.1:443"
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		time.Sleep(time.Second)
		waiting := time.Now()
		pm.DevicePause()
		time.Sleep(500 * time.Millisecond)
		pm.DeviceWake()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "udp", dest, waiting, waiting)
		s.access.Lock()
		defer s.access.Unlock()
		assert.Zero(t, streakCountLocked(s, "a", ledger.UDP, time.Now()), "its wait spanned the pause")
	})
}

func TestTrial_EachMissAgesOnItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		suspectTestOutage(s)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", destKey(metadata.ParseSocksaddr("198.51.100.8:443")), time.Now(), time.Now())
		time.Sleep(29 * time.Second)
		s.noteUnansweredTo(s.originAt("a", generation), "tcp", "", destKey(metadata.ParseSocksaddr("198.51.100.9:443")), time.Now(), time.Now())
		time.Sleep(2 * time.Second)
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "the first miss aged out before b answered")
	})
}

func TestUDPSweep_GraceCoversAReportedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		x := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		c := newScriptedPacketConn()
		pc := s.wrapPacket(c, s.originOf(obs["a"], primaryRoute, s.detector.networkGeneration.Load()), metadata.SocksaddrFromNet(x), nil)
		defer pc.Close()
		drain(pc)
		udpExchange(c, pc, x, true)
		synctest.Wait()
		time.Sleep(time.Second)
		// As a call's packet does, whose replies come only every few
		// seconds, one goes unanswered past its report before the next goes.
		udpExchange(c, pc, x, false)
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		s.access.Lock()
		s.closeStuckUDPLocked("a", "", 0, true)
		s.access.Unlock()
		synctest.Wait()
		assert.False(t, isClosed(c), "a handle that has had replies is within its grace")
	})
}

func TestTrial_FailuresOnOneSilentDestinationAreOneMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		generation := s.detector.networkGeneration.Load()
		x := destKey(metadata.ParseSocksaddr("198.51.100.9:443"))
		suspectTestOutage(s)
		for range 2 {
			s.recordUserFailureAt(time.Now(), s.originAt("a", generation), adapter.UserFailureReset, time.Now(), time.Now(), "tcp", x, nil)
			time.Sleep(time.Second)
		}
		s.noteTrialAnswered(s.trialOriginAt("b", generation, "a"), "tcp")
		assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag), "two resets from one host that never answered are one miss")
	})
}

func TestPause_HandleFromBeforeItCountsAfterTheWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		pm := withPauseManager(s)
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		const dest = "198.51.100.1:443"
		report := s.makeHooks(s.originAt("a", generation), "udp")
		s.noteUserResponse(s.originAt("a", generation), "udp", dest, time.Now(), time.Now())
		time.Sleep(time.Second)
		pm.NetworkPause()
		time.Sleep(time.Second)
		pm.NetworkWake()
		time.Sleep(10 * time.Second)
		for range 2 {
			waiting := time.Now()
			time.Sleep(defaultUDPUnansweredAfter)
			report.Unanswered(waiting, dest, time.Now())
			time.Sleep(time.Second)
		}
		assert.EqualValues(t, 2, s.streakCountOf("a", ledger.UDP, time.Now()), "a socket held through a pause is judged by its exchanges since")
	})
}

func TestTrial_NotTakenForACallerThatGaveUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		var trialSetups atomic.Int32
		obs["b"].Listen = func(context.Context) (net.PacketConn, error) {
			trialSetups.Add(1)
			return newScriptedPacketConn(), nil
		}
		s.selections[ledger.UDP].tag.Store("a")
		s.access.Lock()
		s.suspectOutageLocked(time.Now())
		s.trialsLocked("udp").setupOK = true
		s.missLocked("udp", 1)
		s.access.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := s.ListenPacket(ctx, metadata.Socksaddr{})
		require.ErrorIs(t, err, context.Canceled)
		synctest.Wait()
		assert.Zero(t, trialSetups.Load(), "a caller that gave up uses no trial")
	})
}

func TestUDPSweep_ClosesForTheDestinationThatIsStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newConfirmationTestMUR(t, "a", "b")
		s.selections[ledger.UDP].tag.Store("a")
		x := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 1), Port: 443}
		y := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 443}
		c := newScriptedPacketConn()
		pc := s.wrapPacket(c, s.originOf(obs["a"], primaryRoute, s.detector.networkGeneration.Load()), metadata.SocksaddrFromNet(x), nil)
		defer pc.Close()
		drain(pc)
		udpExchange(c, pc, x, true)
		synctest.Wait()
		time.Sleep(time.Second)
		udpExchange(c, pc, x, false)
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		// x went unanswered; y, which never answered, has only just been
		// sent to.
		pc.WriteTo([]byte("query"), y)
		s.access.Lock()
		s.closeStuckUDPLocked("a", "", 0, false)
		s.access.Unlock()
		synctest.Wait()
		assert.True(t, isClosed(c), "the handle is stuck on x, which answered through a")
	})
}

// rebuildAnswered sets up the session the app's next datagram to dest sets
// up once the group closed its handle, as sing-box does, and has b answer
// it if it went to b.
func rebuildAnswered(t *testing.T, s *MutableAutoSelect, handles map[string][]*scriptedPacketConn, dest metadata.Socksaddr, peer net.Addr) net.PacketConn {
	t.Helper()
	pc, tag := query(t, s, handles, dest, peer, false)
	if tag == "b" {
		hs := handles[tag]
		hs[len(hs)-1].replies <- scriptedDatagram{b: []byte("r"), from: peer}
	}
	synctest.Wait()
	return pc
}

// dialSelection dials through s on network and returns its selection then.
func dialSelection(t *testing.T, s *MutableAutoSelect, network string) string {
	t.Helper()
	conn, err := s.DialContext(context.Background(), network, metadata.ParseSocksaddr("x.test:443"))
	require.NoError(t, err)
	conn.Close()
	return loadString(&s.selectionFor(network).tag)
}

// release has tag released as network's selection for failing, to next.
func release(s *MutableAutoSelect, network, tag, next string) {
	s.access.Lock()
	defer s.access.Unlock()
	s.switchSelectionLocked(network, tag, next, switchReason{text: "consecutive failures", released: true})
}

// Within the streak cooldown, a streak of longStreak with nothing answered
// since it began releases a selection whose probe passes: a block that
// passes probes never fails one. A shorter one may be chance.
func TestDialContext_LongStreakReleasesWithinTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := streakWithinCooldown(t, "tcp", true)
		synctest.Wait()
		generation := s.detector.networkGeneration.Load()
		require.Equal(t, "a", dialSelection(t, s, "tcp"), "two failures with a passing probe may be chance")
		for range longStreak - consecutiveUserFailureLimit - 1 {
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		}
		synctest.Wait()
		require.Equal(t, "a", dialSelection(t, s, "tcp"), "nor does one short of longStreak")
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		synctest.Wait()
		assert.NotEqual(t, "a", dialSelection(t, s, "tcp"), "longStreak failures with nothing answered are no chance")
	})
}

// A member released for failing doesn't win back the selection on delay
// within its hold-off, as its probes may pass while its traffic fails; past
// it, it does.
func TestApplyStickiness_NotBeatenOnDelayByAMemberHeldOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b")
		recordSuccess(s, "a", 300)
		recordSuccess(s, "b", 50)
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "a")
		time.Sleep(time.Second)
		seedProbe(s, "a", true, 300)
		seedProbe(s, "b", true, 50)
		assert.Equal(t, "a", dialSelection(t, s, "tcp"), "b is held off")
		time.Sleep(streakSwitchCooldown)
		seedProbe(s, "a", true, 300)
		seedProbe(s, "b", true, 50)
		assert.Equal(t, "b", dialSelection(t, s, "tcp"), "past its hold-off b wins on delay")
	})
}

// A member within the hold-off of its release is the last choice to replace
// a selection released for failing, though it ranks first.
func TestDialContext_StreakReplacementSkipsAMemberHeldOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "c")
		recordSuccess(s, "a", 100)
		recordSuccess(s, "b", 50)
		recordSuccess(s, "c", 120)
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "a")
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		seedProbe(s, "b", true, 50)
		seedProbe(s, "c", true, 120)
		assert.Equal(t, "c", dialSelection(t, s, "tcp"))
	})
}

// A member back as the selection while its release is unanswered is on
// probation: its first counted failure releases it. An answer ends the
// probation.
func TestDialContext_ProbationReleasesOnTheFirstFailure(t *testing.T) {
	for _, answered := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			s, _ := passingProbesGroup(t, "a", "b", "c")
			recordSuccess(s, "b", 50)
			s.selections[ledger.TCP].tag.Store("b")
			release(s, "tcp", "b", "a")
			generation := s.detector.networkGeneration.Load()
			time.Sleep(streakSwitchCooldown + time.Second)
			s.access.Lock()
			s.switchSelectionLocked("tcp", "a", "b", switchReason{text: "beaten on delay"})
			s.access.Unlock()
			time.Sleep(time.Second)
			if answered {
				s.noteUserResponse(s.originAt("b", generation), "tcp", "", time.Now(), time.Now())
				time.Sleep(time.Second)
			}
			s.noteUnanswered(s.originAt("b", generation), "tcp", "", time.Now(), time.Now())
			seedProbe(s, "a", true, 10)
			seedProbe(s, "c", true, 30)
			sel := dialSelection(t, s, "tcp")
			if answered {
				assert.Equal(t, "b", sel, "one failure after an answer may be chance")
			} else {
				assert.NotEqual(t, "b", sel, "b failed again on its first chance")
			}
		})
	}
}

// A failure from before a member came back as the selection, even from
// before its release, doesn't put it on probation: only one since its
// return releases it at once.
func TestDialContext_ProbationIgnoresAFailureFromBeforeTheReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "c")
		recordSuccess(s, "b", 50)
		recordSuccess(s, "a", 100)
		recordSuccess(s, "c", 120)
		s.selections[ledger.TCP].tag.Store("b")
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("b", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		release(s, "tcp", "b", "a")
		time.Sleep(time.Second)
		s.access.Lock()
		s.switchSelectionLocked("tcp", "a", "b", switchReason{text: "hard-demoted"})
		s.access.Unlock()
		seedProbe(s, "a", true, 100)
		seedProbe(s, "b", true, 50)
		seedProbe(s, "c", true, 120)
		assert.Equal(t, "b", dialSelection(t, s, "tcp"), "no failure since b came back")
	})
}

// Two members released in turn, each with a failure from before its
// return, don't take the selection from each other on every dial.
func TestDialContext_DepartedMembersDontFlipOnStaleFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "c")
		recordSuccess(s, "b", 50)
		recordSuccess(s, "a", 100)
		recordSuccess(s, "c", 120)
		s.selections[ledger.TCP].tag.Store("b")
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("b", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		release(s, "tcp", "b", "a")
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		release(s, "tcp", "a", "b")
		time.Sleep(time.Second)
		seedProbe(s, "a", true, 100)
		seedProbe(s, "b", true, 50)
		seedProbe(s, "c", false, 0)
		var seq []string
		for range 6 {
			seq = append(seq, dialSelection(t, s, "tcp"))
			time.Sleep(time.Second)
		}
		assert.Equal(t, []string{"b", "b", "b", "b", "b", "b"}, seq)
	})
}

// udpDemotion returns tag's demotion level among UDP's candidates now.
func udpDemotion(s *MutableAutoSelect, tag string) demoteLevel {
	s.access.Lock()
	defer s.access.Unlock()
	now := time.Now()
	_, forNetwork := s.splitHealthyForLocked(s.rankLocked(now), "udp", now)
	for _, c := range forNetwork {
		if c.tag == tag {
			return c.demote
		}
	}
	return demoteHard
}

// A member that isn't the UDP selection and goes silent to one destination
// is left, so its sessions stuck there move, but isn't ranked down for it,
// as the selection held for a trial isn't: the far end may be what went
// silent. Silence to two destinations ranks it down.
func TestRank_OffSelectionRunToOneDestinationIsLeftNotRankedDown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dests [2]string
		want  demoteLevel
	}{
		{"one destination", [2]string{"192.0.2.1:53", "192.0.2.1:53"}, demoteClean},
		{"two destinations", [2]string{"192.0.2.1:53", "192.0.2.2:53"}, demoteSoft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, "a", "b")
				s.selections[ledger.UDP].tag.Store("b")
				generation := s.detector.networkGeneration.Load()
				time.Sleep(time.Second)
				for _, d := range tc.dests {
					s.noteUserResponse(s.originAt("a", generation), "udp", d, time.Now(), time.Now())
				}
				for i, d := range tc.dests {
					time.Sleep(2 * time.Second)
					o := s.originAt("a", generation)
					o.handle = uint64(i + 1)
					s.noteUnansweredOffSelection(o, d, time.Now().Add(-1500*time.Millisecond), time.Now().Add(-1500*time.Millisecond), time.Now())
				}
				s.access.Lock()
				leaving := s.leavingUDPLocked("a")
				s.access.Unlock()
				assert.True(t, leaving, "a is left")
				assert.Equal(t, tc.want, udpDemotion(s, "a"))
			})
		})
	}
}

// Within the hold-off of a member that would win on delay, the next member
// that would still does.
func TestApplyStickiness_BeatenOnDelayPastAMemberHeldOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "c")
		recordSuccess(s, "a", 300)
		recordSuccess(s, "b", 50)
		recordSuccess(s, "c", 100)
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "a")
		time.Sleep(time.Second)
		seedProbe(s, "a", true, 300)
		seedProbe(s, "b", true, 50)
		seedProbe(s, "c", true, 100)
		assert.Equal(t, "c", dialSelection(t, s, "tcp"), "c beats a, though b is held off")
	})
}

// A member within its hold-off is still the replacement when no other is:
// the last choice, not excluded.
func TestDialContext_StreakReplacementFallsBackToAMemberHeldOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "a")
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		time.Sleep(time.Second)
		s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		seedProbe(s, "b", true, 50)
		assert.Equal(t, "b", dialSelection(t, s, "tcp"))
	})
}

// With the best member held off, a member ranked below the selection doesn't
// win on delay, though it measures faster, as an unmeasured one's 0ms does.
func TestApplyStickiness_NotBeatenOnDelayByAMemberRankedBelow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "u")
		s.access.Lock()
		s.urlOverrides["u"] = "not a url"
		delete(s.histories, "u")
		s.access.Unlock()
		recordSuccess(s, "a", 300)
		recordSuccess(s, "b", 50)
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "a")
		time.Sleep(time.Second)
		seedProbe(s, "a", true, 300)
		seedProbe(s, "b", true, 50)
		assert.Equal(t, "a", dialSelection(t, s, "tcp"))
	})
}

// A member within its hold-off isn't taken for being measured where the
// selection isn't. b, released at 0 and failing whenever chosen, comes back
// only when its 5-minute hold-off ends; probation releases it on its next
// failure, and its doubled hold-off then keeps it out: two switches in ten
// minutes of dials every 30s.
func TestApplyStickiness_UnmeasuredSelectionKeepsAMemberHeldOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "b", "u")
		s.access.Lock()
		s.urlOverrides["u"] = "not a url"
		delete(s.histories, "u")
		s.access.Unlock()
		recordSuccess(s, "b", 50)
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "u")
		start := time.Now()
		time.Sleep(time.Second)
		seedProbe(s, "b", true, 50)
		generation := s.detector.networkGeneration.Load()
		var seq []string
		switches, prev := 0, "u"
		for i := range 20 {
			time.Sleep(time.Until(start.Add(time.Duration(i+1) * 30 * time.Second)))
			s.access.Lock()
			heldOff := s.heldOffLocked("b", "tcp", time.Now())
			s.access.Unlock()
			sel := dialSelection(t, s, "tcp")
			seq = append(seq, sel)
			assert.False(t, heldOff && sel == "b", "b chosen within its hold-off at %v", time.Since(start))
			if sel != prev {
				switches++
				prev = sel
			}
			if sel == "b" {
				s.noteUnanswered(s.originAt("b", generation), "tcp", "", time.Now(), time.Now())
			}
		}
		want := make([]string, 20)
		for i := range want {
			want[i] = "u"
		}
		want[9] = "b"
		assert.Equal(t, want, seq)
		assert.Equal(t, 2, switches)
	})
}

// With the best member held off, an unmeasured selection goes to the best
// measured member that isn't; with none, an unmeasured one stays, as another
// unmeasured member isn't measured where it isn't.
func TestApplyStickiness_UnmeasuredSelectionGoesPastAMemberHeldOff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members []string
		sel     string
		want    string
	}{
		{"to a measured member", []string{"b", "m", "u"}, "u", "m"},
		{"none measured", []string{"b", "u", "v"}, "v", "v"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _ := passingProbesGroup(t, tc.members...)
				s.access.Lock()
				for _, tag := range tc.members[1:] {
					if tag != "m" {
						s.urlOverrides[tag] = "not a url"
						delete(s.histories, tag)
					}
				}
				s.access.Unlock()
				recordSuccess(s, "b", 50)
				if slices.Contains(tc.members, "m") {
					recordSuccess(s, "m", 100)
				}
				s.selections[ledger.TCP].tag.Store("b")
				release(s, "tcp", "b", tc.sel)
				time.Sleep(time.Second)
				seedProbe(s, "b", true, 50)
				if slices.Contains(tc.members, "m") {
					seedProbe(s, "m", true, 100)
				}
				assert.Equal(t, tc.want, dialSelection(t, s, "tcp"))
			})
		})
	}
}

// An unmeasured member's 0ms doesn't win on delay over a measured selection:
// with the measured members ranked above it held off, a selection
// soft-demoted only by its streak, whose release the cooldown holds, isn't
// given up to an unmeasured member at once, as the unmeasured case has it.
func TestApplyStickiness_NotBeatenOnDelayByAnUnmeasuredMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "u")
		s.access.Lock()
		s.urlOverrides["u"] = "not a url"
		delete(s.histories, "u")
		s.access.Unlock()
		recordSuccess(s, "a", 300)
		recordSuccess(s, "b", 50)
		s.selections[ledger.TCP].tag.Store("b")
		release(s, "tcp", "b", "a")
		s.selections[ledger.TCP].lastStreakSwitch = time.Now()
		generation := s.detector.networkGeneration.Load()
		time.Sleep(time.Second)
		s.noteUserResponse(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		for range consecutiveUserFailureLimit {
			time.Sleep(time.Second)
			s.noteUnanswered(s.originAt("a", generation), "tcp", "", time.Now(), time.Now())
		}
		synctest.Wait()
		seedProbe(s, "a", true, 300)
		seedProbe(s, "b", true, 50)
		assert.Equal(t, "a", dialSelection(t, s, "tcp"))
	})
}

// Trials failed before a suspected outage ended hold back no trial after it,
// held or not; one failed after it still does.
func TestOutage_TrialsFailedBeforeItEndedHoldBackNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newConfirmationTestMUR(t, "a", "b")
		s.access.Lock()
		defer s.access.Unlock()
		s.failTrialLocked("tcp", 3)
		s.suspectOutageLocked(time.Now())
		time.Sleep(time.Second)
		s.endOutageLocked()
		time.Sleep(time.Second)
		assert.Zero(t, s.trialEvidenceLocked("tcp", time.Now()).Failures(), "trials during the outage don't hold back ones after")
		s.failTrialLocked("tcp", 1)
		assert.Equal(t, 1, s.trialEvidenceLocked("tcp", time.Now()).Failures(), "one failed since it ended does")
	})
}

// A deferred failure that dedupe keeps in place of a newer one, without
// raising the count, is persisted as it is kept.
func TestLocalHistory_DeferredFailureKeptInPlaceOfANewerIsPersisted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		time.Sleep(time.Minute)
		now := time.Now()
		chargeTCPReset(s, "a", now)
		// Seen before the first, charged after it settled.
		chargeTCPReset(s, "a", now.Add(-2*time.Second))
		s.access.Lock()
		defer s.access.Unlock()
		h, _ := s.peekHistoryLocked("a")
		live := h.toTagHistory(now, s.hist).UserFailures
		require.Len(t, live, 1)
		require.Equal(t, now.Add(-2*time.Second), live[0].At, "dedupe keeps the earlier of the two")
		assert.Equal(t, live, s.history.Load("a").UserFailures)
	})
}

// A conn opened after a silent one and answered before its timeout excuses it
// whichever report lands first.
func TestNoResponse_ExcusedWhateverTheReportOrder(t *testing.T) {
	for _, answerFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			s.selections[ledger.TCP].tag.Store("a")
			generation := s.detector.networkGeneration.Load()
			conn := func(dest string) *connReport {
				r := s.makeHooks(s.originAt("a", generation), "tcp")
				r.destKey = destKey(metadata.ParseSocksaddr(dest))
				return r
			}
			// As with a P2P peer that never answers.
			silent := conn("198.51.100.7:6881")
			time.Sleep(time.Second)
			web := conn("web.test:443")
			time.Sleep(4 * time.Second)
			answeredAt := time.Now()
			time.Sleep(5 * time.Second)
			if answerFirst {
				web.Response(answeredAt, "")
			}
			silent.Failure(adapter.UserFailureNoResponse, nil, time.Now())
			if !answerFirst {
				// Seen at 5s, reported after the 10s timeout.
				time.Sleep(500 * time.Millisecond)
				web.Response(answeredAt, "")
			}
			uf, _ := userFailures(s, "a")
			assert.Empty(t, uf, "answer reported first: %v", answerFirst)
			s.access.Lock()
			defer s.access.Unlock()
			assert.Zero(t, streakCountLocked(s, "a", ledger.TCP, time.Now()), "answer reported first: %v", answerFirst)
		})
	}
}

// A late answer excuses no more than one reported first would: not silence
// on a destination that answered through the member before, nor on one
// whose conn opened after the answered one.
func TestNoResponse_LateAnswerExcusesOnlyAnUnservedDestination(t *testing.T) {
	for _, served := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			s.selections[ledger.TCP].tag.Store("a")
			generation := s.detector.networkGeneration.Load()
			conn := func(dest string) *connReport {
				r := s.makeHooks(s.originAt("a", generation), "tcp")
				r.destKey = destKey(metadata.ParseSocksaddr(dest))
				return r
			}
			const peer, web = "198.51.100.7:6881", "web.test:443"
			var silent, answering *connReport
			if served {
				conn(peer).Response(time.Now(), "")
				time.Sleep(time.Second)
				silent = conn(peer)
				time.Sleep(time.Second)
				answering = conn(web)
			} else {
				answering = conn(web)
				time.Sleep(time.Second)
				silent = conn(peer)
			}
			time.Sleep(3 * time.Second)
			answeredAt := time.Now()
			time.Sleep(7 * time.Second)
			silent.Failure(adapter.UserFailureNoResponse, nil, time.Now())
			time.Sleep(500 * time.Millisecond)
			answering.Response(answeredAt, "")
			uf, _ := userFailures(s, "a")
			assert.Len(t, uf, 1, "served: %v", served)
			s.access.Lock()
			defer s.access.Unlock()
			assert.Equal(t, uint32(1), streakCountLocked(s, "a", ledger.TCP, time.Now()), "served: %v", served)
		})
	}
}

// An answer reported after silentDestination was asked but before the charge
// keeps the timeout out of the window, as it does out of the streak.
func TestNoResponse_AnswerReportedBeforeTheChargeKeepsItOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newTestMUR(t, "a", "b")
		s.selections[ledger.TCP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		conn := func(dest string) *connReport {
			r := s.makeHooks(s.originAt("a", generation), "tcp")
			r.destKey = destKey(metadata.ParseSocksaddr(dest))
			return r
		}
		silent := conn("198.51.100.7:6881")
		time.Sleep(time.Second)
		web := conn("web.test:443")
		time.Sleep(4 * time.Second)
		answeredAt := time.Now()
		time.Sleep(5 * time.Second)
		require.False(t, s.silentDestination(silent.origin, silent.opened, silent.opened, silent.destKey))
		web.Response(answeredAt, "")
		s.chargeFailure(time.Now(), silent.origin, adapter.UserFailureNoResponse, silent.opened, silent.opened, silent.network, silent.destKey, nil)
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf)
		s.access.Lock()
		defer s.access.Unlock()
		assert.Zero(t, streakCountLocked(s, "a", ledger.TCP, time.Now()))
	})
}

// Only an answer on a conn opened after a conn's first request was sent
// excuses that request's timeout, whichever report lands first: one opened
// before it may predate the member's failing.
func TestNoResponse_ExcusedOnlyByAConnOpenedDuringTheWait(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		answerOpens, answered time.Duration
		excused               bool
	}{
		{"answered before the first write", time.Second, 2 * time.Second, false},
		{"opened before the first write", time.Second, 7 * time.Second, false},
		{"opened after the first write", 6 * time.Second, 7 * time.Second, true},
	} {
		for _, answerFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/answer first %v", tc.name, answerFirst), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, obs := newTestMUR(t, "a", "b")
					s.selections[ledger.TCP].tag.Store("a")
					s.cfg.dataPlaneFirstResponseTimeout = defaultFirstResponseTimeout
					generation := s.detector.networkGeneration.Load()
					start := time.Now()
					// As with a P2P peer that never answers, opened 5s before
					// the request is sent.
					c := newScriptedConn()
					silent := s.stream("tcp", metadata.ParseSocksaddr("198.51.100.7:6881")).wrap(c, s.originOf(obs["a"], primaryRoute, generation), nil)
					defer silent.Close()
					var web *connReport
					step := func(at time.Duration) { time.Sleep(time.Until(start.Add(at))) }
					var answeredAt time.Time
					for _, at := range slices.Sorted(slices.Values([]time.Duration{tc.answerOpens, tc.answered, 5 * time.Second})) {
						step(at)
						switch at {
						case tc.answerOpens:
							web = s.makeHooks(s.originAt("a", generation), "tcp")
							web.destKey = destKey(metadata.ParseSocksaddr("web.test:443"))
						case tc.answered:
							answeredAt = time.Now()
							if answerFirst {
								web.Response(answeredAt, "")
							}
						default:
							silent.Write([]byte("request"))
						}
					}
					// The request times out at 15s.
					step(15*time.Second + 500*time.Millisecond)
					synctest.Wait()
					if !answerFirst {
						web.Response(answeredAt, "")
					}
					uf, _ := userFailures(s, "a")
					s.access.Lock()
					defer s.access.Unlock()
					streak := streakCountLocked(s, "a", ledger.TCP, time.Now())
					if tc.excused {
						assert.Empty(t, uf)
						assert.Zero(t, streak)
					} else {
						assert.Len(t, uf, 1)
						assert.Equal(t, uint32(1), streak)
					}
				})
			})
		}
	}
}
