package group

import (
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

// heldGroup is a group of a, the UDP selection, and the others given, all
// passing probes, with scripted UDP handles.
func heldGroup(t *testing.T, tags ...string) (*MutableAutoSelect, map[string]*mockOutbound, map[string][]*scriptedPacketConn) {
	s, obs := passingProbesGroup(t, tags...)
	s.selections[ledger.UDP].tag.Store("a")
	handles := map[string][]*scriptedPacketConn{}
	listenScripted(obs, handles, tags...)
	return s, obs, handles
}

// query opens a session to dest, as an app's fresh socket, and sends one
// datagram to peer; reply has the member it landed on answer.
func query(t *testing.T, s *MutableAutoSelect, handles map[string][]*scriptedPacketConn, dest metadata.Socksaddr, peer net.Addr, reply bool) (net.PacketConn, string) {
	t.Helper()
	pc, err := s.ListenPacket(context.Background(), dest)
	require.NoError(t, err)
	drain(pc)
	pc.WriteTo([]byte("q"), peer)
	tag := pc.(interface{ Tag() string }).Tag()
	if reply {
		hs := handles[tag]
		hs[len(hs)-1].replies <- scriptedDatagram{b: []byte("r"), from: peer}
	}
	return pc, tag
}

func packetHandle(pc net.PacketConn) uint64 {
	return pc.(*adapter.TaggedPacketConn).PacketConn.(*dataPlanePacket).hooks.(*connReport).origin.handle
}

// Two misses to one destination that answered through a, with probes
// passing, look the same whether the far end or a's relay went silent: a
// stays selected, and the next session to the destination is a trial whose
// answer moves the selection.
func TestUDPStreak_OneDestinationIsHeldForATrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		pc, _ := query(t, s, handles, dest, peer, true)
		time.Sleep(time.Second)
		pc.Close()
		for range 2 {
			pc, tag := query(t, s, handles, dest, peer, false)
			require.Equal(t, "a", tag)
			time.Sleep(2 * time.Second)
			synctest.Wait()
			pc.Close()
		}
		require.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "misses to one destination alone don't release a")
		out, _, err := s.selectOutbound("udp", "")
		require.NoError(t, err)
		require.Equal(t, "a", out.Tag(), "nor rank it below b")

		pc, tag := query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.Equal(t, "b", tag, "the next session is a trial")
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "whose answer moves the selection")
	})
}

// With no other member to try, a held selection is kept, as a release with
// nowhere to go keeps it, and no session is closed for a trial.
func TestUDPStreak_HeldWithNoMemberToTryKeepsTheSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		pc, _ := query(t, s, handles, dest, peer, true)
		time.Sleep(time.Second)
		pc.Close()
		var open []net.PacketConn
		for range 2 {
			pc, _ := query(t, s, handles, dest, peer, false)
			open = append(open, pc)
			time.Sleep(2 * time.Second)
			synctest.Wait()
		}
		time.Sleep(udpRepeatSilence)
		synctest.Wait()
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
		for i, h := range handles["a"][1:] {
			assert.False(t, isClosed(h), "session %d isn't closed for a trial no member can take", i)
		}
		for _, pc := range open {
			pc.Close()
		}
	})
}

// Sessions an app sets up through ListenPacket carry their own handle ids,
// so their misses chain as retries anywhere within the streak window, not
// only within udpRetryWindow as repeats on one handle must.
func TestListenPacket_RetriesOnNewSessionsChainPastTheRetryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		// Two destinations, so the run isn't held for a trial.
		dns := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		ntp := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 123), Port: 123}
		for _, peer := range []*net.UDPAddr{dns, ntp} {
			pc, _ := query(t, s, handles, metadata.SocksaddrFromNet(peer), peer, true)
			time.Sleep(time.Second)
			pc.Close()
		}
		var handleIDs []uint64
		for _, peer := range []*net.UDPAddr{dns, ntp} {
			pc, tag := query(t, s, handles, metadata.SocksaddrFromNet(peer), peer, false)
			require.Equal(t, "a", tag)
			handleIDs = append(handleIDs, packetHandle(pc))
			time.Sleep(2 * time.Second)
			synctest.Wait()
			pc.Close()
			// Spaced past udpRetryWindow.
			time.Sleep(8 * time.Second)
		}
		assert.NotZero(t, handleIDs[0])
		assert.NotEqual(t, handleIDs[0], handleIDs[1], "each session has its own handle")
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "retries 10s apart on new sessions chain")
	})
}

// A probe outcome that makes a trial due closes the selection's stuck
// sessions only once their silence passes the grace a release gives them.
func TestTrial_ProbeOutcomeClosesStuckSessionsAfterTheirGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs, handles := heldGroup(t, "a", "b")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 443}
		pc, _ := query(t, s, handles, metadata.SocksaddrFromNet(peer), peer, true)
		defer pc.Close()
		time.Sleep(time.Second)
		pc.WriteTo([]byte("q"), peer)
		sent := time.Now()
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		require.False(t, isClosed(handles["a"][0]), "with probes passing, no trial is due")
		for _, ob := range obs {
			ob.dial = func(context.Context) (net.Conn, error) { return nil, errors.New("probe endpoint down") }
		}
		s.access.Lock()
		s.forceProbesLocked("a")
		s.forceProbesLocked("b")
		s.access.Unlock()
		synctest.Wait()
		s.access.Lock()
		_, due := s.trialDueForLocked("udp", "a", time.Now())
		s.access.Unlock()
		require.True(t, due, "the probes can't decide")
		assert.False(t, isClosed(handles["a"][0]), "a session that has had replies keeps its grace")
		time.Sleep(time.Until(sent.Add(udpRepeatSilence)))
		synctest.Wait()
		assert.True(t, isClosed(handles["a"][0]), "once it's over the session is closed for the trial")
	})
}

// A session's grace ending after the group has closed leaves the session
// open: a retry would only reach the closed group.
func TestTrial_GraceEndingAfterTheGroupClosesKeepsTheSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs, handles := heldGroup(t, "a", "b")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 443}
		pc, _ := query(t, s, handles, metadata.SocksaddrFromNet(peer), peer, true)
		defer pc.Close()
		time.Sleep(time.Second)
		pc.WriteTo([]byte("q"), peer)
		sent := time.Now()
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		for _, ob := range obs {
			ob.dial = func(context.Context) (net.Conn, error) { return nil, errors.New("probe endpoint down") }
		}
		s.access.Lock()
		s.forceProbesLocked("a")
		s.forceProbesLocked("b")
		s.access.Unlock()
		synctest.Wait()
		s.access.Lock()
		_, due := s.trialDueForLocked("udp", "a", time.Now())
		s.access.Unlock()
		require.True(t, due)
		require.False(t, isClosed(handles["a"][0]))
		require.NoError(t, s.Close())
		time.Sleep(time.Until(sent.Add(udpRepeatSilence)))
		synctest.Wait()
		assert.False(t, isClosed(handles["a"][0]), "the group has closed, so there is nothing to retry through")
	})
}

// Two sessions through a go unanswered to a destination whose earlier reply
// through a is reported before them or after them. Either way the misses
// count and a is held for a trial, so the stuck sessions, which had no
// replies and so have no grace, close for the trial whatever the report
// order, though their app never sends again: on the late reply or on the
// probe outcome it leads to. A session stuck on another destination isn't
// the trial's, and stays.
func TestUDPStreak_HeldByALateReplyClosesTheStuckSessions(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "reply first"
		if late {
			name = "reply late"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, handles := heldGroup(t, "a", "b")
				last := func() *scriptedPacketConn { return handles["a"][len(handles["a"])-1] }
				ntp := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 123), Port: 123}
				pc, _ := query(t, s, handles, metadata.SocksaddrFromNet(ntp), ntp, true)
				time.Sleep(time.Second)
				pc.Close()
				// Stuck on ntp; a later answer voids its miss, so the run
				// that follows is all to one destination.
				other, _ := query(t, s, handles, metadata.SocksaddrFromNet(ntp), ntp, false)
				otherHandle := last()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				pc, _ = query(t, s, handles, metadata.SocksaddrFromNet(ntp), ntp, true)
				time.Sleep(time.Second)
				pc.Close()

				peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
				dest := metadata.SocksaddrFromNet(peer)
				origin := s.originAt("a", s.networkGeneration.Load())
				seen := time.Now()
				reply := func() { s.noteUserResponse(origin, "udp", peer.String(), seen, seen) }
				if !late {
					reply()
				}
				time.Sleep(time.Second)
				open := []net.PacketConn{other}
				var stuck []*scriptedPacketConn
				for range 2 {
					pc, tag := query(t, s, handles, dest, peer, false)
					require.Equal(t, "a", tag)
					open = append(open, pc)
					stuck = append(stuck, last())
					time.Sleep(2 * time.Second)
					synctest.Wait()
				}
				if late {
					// Seen before the misses began, reported ~5s later,
					// within reportLateness.
					reply()
				}
				s.access.Lock()
				only, held := s.heldForTrialLocked("a", "udp")
				_, due := s.trialDueForLocked("udp", "a", time.Now())
				s.access.Unlock()
				require.True(t, held, "the misses count")
				require.Equal(t, destID(peer.String(), 0), only)
				require.True(t, due, "a trial is due")
				time.Sleep(time.Minute)
				synctest.Wait()
				assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
				for i, h := range stuck {
					assert.True(t, isClosed(h), "session %d stuck on the held destination is closed for the trial", i)
				}
				assert.False(t, isClosed(otherHandle), "the session stuck on ntp isn't the trial's")
				for _, pc := range open {
					pc.Close()
				}
			})
		})
	}
}

// A held trial with no member to try leaves the stuck sessions; once the
// member it would go to answers again, so the trial can be made, they close
// for it, though no miss of the selection's follows.
func TestUDPStreak_HeldTrialClosesOnceAMemberToTryAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		b := s.originAt("b", s.networkGeneration.Load())
		answered := time.Now()
		s.noteUserResponse(b, "udp", peer.String(), answered, answered)
		// b's run reaches the limit while b isn't the selection.
		for range 2 {
			time.Sleep(time.Second)
			waiting := time.Now()
			time.Sleep(2 * time.Second)
			s.noteUnansweredAt(b, "udp", peer.String(), 0, waiting, waiting, time.Now())
		}
		pc, _ := query(t, s, handles, dest, peer, true)
		time.Sleep(time.Second)
		pc.Close()
		var open []net.PacketConn
		var stuck []*scriptedPacketConn
		for range 2 {
			pc, tag := query(t, s, handles, dest, peer, false)
			require.Equal(t, "a", tag)
			open = append(open, pc)
			stuck = append(stuck, handles["a"][len(handles["a"])-1])
			time.Sleep(2 * time.Second)
			synctest.Wait()
		}
		s.access.Lock()
		_, held := s.heldForTrialLocked("a", "udp")
		pool := s.trialPoolLocked(time.Now(), "udp", "a", true)
		s.access.Unlock()
		require.True(t, held)
		require.Empty(t, pool, "b has failed since it last answered")
		require.False(t, isClosed(stuck[0]) || isClosed(stuck[1]), "no member to try, so nothing closes")
		now := time.Now()
		s.noteUserResponse(b, "udp", peer.String(), now, now)
		synctest.Wait()
		for i, h := range stuck {
			assert.True(t, isClosed(h), "session %d is closed for the trial b can now take", i)
		}
		for _, pc := range open {
			pc.Close()
		}
	})
}

// closeIfLeft judges a handle stuck, then, still holding the group's lock,
// whether a trial is due. A reply the handle reads meanwhile ends its wait,
// so the handle has recovered by the time the close is made, and stays open.
func TestCloseIfLeft_ReplyDuringTheCheckKeepsTheHandle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs, handles := heldGroup(t, "a", "b")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		pc, _ := query(t, s, handles, dest, peer, true)
		time.Sleep(time.Second)
		pc.Close()
		pc, tag := query(t, s, handles, dest, peer, false)
		defer pc.Close()
		require.Equal(t, "a", tag)
		h := handles["a"][len(handles["a"])-1]
		time.Sleep(2 * time.Second)
		synctest.Wait()
		handle := pc.(*adapter.TaggedPacketConn).PacketConn.(*dataPlanePacket)
		origin := handle.hooks.(*connReport).origin
		// A trial is due, so the stuck handle closes for it.
		s.access.Lock()
		s.suspectOutageLocked(time.Now())
		_, closes := s.closesForTrialLocked("a", peer.String(), time.Now())
		s.access.Unlock()
		_, stuck := handle.awaitingReply(time.Now(), peer.String(), true)
		require.True(t, stuck)
		require.True(t, closes)
		require.False(t, isClosed(h))

		entered, resume := make(chan struct{}), make(chan struct{})
		var once sync.Once
		obs["b"].onNetwork = func() { once.Do(func() { close(entered); <-resume }) }
		done := make(chan struct{})
		go func() {
			s.closeIfLeft(origin, handle, peer.String())
			close(done)
		}()
		<-entered
		h.replies <- scriptedDatagram{b: []byte("r"), from: peer}
		for {
			if _, stuck := handle.awaitingReply(time.Now(), peer.String(), true); !stuck {
				break
			}
			runtime.Gosched()
		}
		close(resume)
		<-done
		synctest.Wait()
		assert.False(t, isClosed(h), "the handle answered before it was closed")
	})
}

// A session that has had replies goes silent on one destination past its
// grace, then sends to another, which a trial is then held for. Its wait there
// has only just begun, so the trial leaves it; once that wait is reported
// unanswered, the session closes for the trial.
func TestUDPStreak_SilenceOnAnotherDestinationDoesNotCloseForTheTrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		held := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		silent := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 443}
		pc, _ := query(t, s, handles, metadata.SocksaddrFromNet(held), held, true)
		defer pc.Close()
		h := handles["a"][0]
		time.Sleep(time.Second)
		pc.WriteTo([]byte("q"), silent)
		time.Sleep(udpRepeatSilence + time.Second)
		synctest.Wait()
		require.False(t, isClosed(h), "nothing is due for the silent destination")

		a := s.originAt("a", s.networkGeneration.Load())
		first := time.Now()
		time.Sleep(2 * time.Second)
		s.noteUnansweredAt(a, "udp", held.String(), 0, first, first, time.Now())
		time.Sleep(time.Second)
		second := time.Now()
		time.Sleep(2 * time.Second)
		pc.WriteTo([]byte("q"), held)
		s.noteUnansweredAt(a, "udp", held.String(), 0, second, second, time.Now())
		synctest.Wait()
		s.access.Lock()
		only, isHeld := s.heldForTrialLocked("a", "udp")
		_, due := s.trialDueForLocked("udp", "a", time.Now())
		s.access.Unlock()
		require.True(t, isHeld)
		require.Equal(t, destID(held.String(), 0), only)
		require.True(t, due)
		assert.False(t, isClosed(h), "its wait on the held destination has only just begun")
		time.Sleep(2 * defaultUDPUnansweredAfter)
		synctest.Wait()
		assert.True(t, isClosed(h), "once that wait goes unanswered, it closes for the trial")
	})
}

// holdOnDest has dest, answered through a, go unanswered through a on two
// fresh sessions, so a's UDP streak is held for a trial.
func holdOnDest(t *testing.T, s *MutableAutoSelect, handles map[string][]*scriptedPacketConn, dest metadata.Socksaddr, peer net.Addr, answerFirst bool) {
	t.Helper()
	if answerFirst {
		pc, _ := query(t, s, handles, dest, peer, true)
		time.Sleep(time.Second)
		pc.Close()
	}
	for range 2 {
		pc, tag := query(t, s, handles, dest, peer, false)
		require.Equal(t, "a", tag)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		pc.Close()
	}
	s.access.Lock()
	_, held := s.heldForTrialLocked("a", "udp")
	s.access.Unlock()
	require.True(t, held)
}

// A held relay whose own probe fails is released as a failing selection is,
// within the release cooldown.
func TestUDPStreak_HeldSelectionFailingItsProbeIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs, handles := heldGroup(t, "a", "b")
		s.selections[ledger.UDP].lastStreakSwitch = time.Now()
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		// a answers since its last release, so only a failed probe allows
		// another within the cooldown.
		pc, _ := query(t, s, handles, dest, peer, true)
		time.Sleep(time.Second)
		pc.Close()
		obs["a"].dial = func(context.Context) (net.Conn, error) { return nil, errors.New("relay down") }
		for range 2 {
			pc, _ := query(t, s, handles, dest, peer, false)
			time.Sleep(2 * time.Second)
			synctest.Wait()
			pc.Close()
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		_, _, err := s.selectOutbound("udp", "")
		require.NoError(t, err)
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "a's failed probe ends the hold, and the release allowed in the cooldown is made")
	})
}

// A held trial waits as a release would: within the cooldown only for a
// selection that hasn't answered since its last release.
func TestUDPStreak_HeldTrialTakesTheReleaseGate(t *testing.T) {
	for _, tc := range []struct {
		name            string
		answeredSince   bool
		wantTrialMember string
	}{
		{"answered since the last release", true, "a"},
		{"silent since the last release", false, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, handles := heldGroup(t, "a", "b")
				peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
				dest := metadata.SocksaddrFromNet(peer)
				if tc.answeredSince {
					s.selections[ledger.UDP].lastStreakSwitch = time.Now()
					time.Sleep(time.Second)
				}
				pc, _ := query(t, s, handles, dest, peer, true)
				time.Sleep(time.Second)
				pc.Close()
				if !tc.answeredSince {
					s.selections[ledger.UDP].lastStreakSwitch = time.Now()
				}
				holdOnDest(t, s, handles, dest, peer, false)
				pc, tag := query(t, s, handles, dest, peer, false)
				defer pc.Close()
				assert.Equal(t, tc.wantTrialMember, tag)
			})
		})
	}
}

// After a held trial fails, the next member gets its trial without waiting
// out the backoff, and an answer for the held destination moves the
// selection at once, though a trial failed before it.
func TestUDPStreak_HeldTrialsTryEachMemberThenMoveOnTheHeldDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b", "c")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		holdOnDest(t, s, handles, dest, peer, true)
		// b's relay is dead too.
		pc, tag := query(t, s, handles, dest, peer, false)
		require.Equal(t, "b", tag)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		pc.Close()
		pc, tag = query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.Equal(t, "c", tag, "the next member is tried without the backoff")
		assert.Equal(t, "c", loadString(&s.selections[ledger.UDP].tag), "its answer for the held destination moves the selection")
	})
}

// A game whose server stopped replying, with other UDP traffic: the server
// is dead everywhere, while another destination answers through every
// member. A trial answered for that destination doesn't move the selection
// off a.
func TestUDPStreak_HeldTrialAnsweredForAnotherDestinationKeepsTheSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		game := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 27015}
		gameDest := metadata.SocksaddrFromNet(game)
		pc, err := s.ListenPacket(context.Background(), gameDest)
		require.NoError(t, err)
		defer pc.Close()
		drain(pc)
		h := handles["a"][0]
		for range 100 {
			pc.WriteTo([]byte("x"), game)
			h.replies <- scriptedDatagram{b: []byte("r"), from: game}
			time.Sleep(100 * time.Millisecond)
		}
		// The game server stops replying; the game keeps sending.
		heldNow := func() bool {
			s.access.Lock()
			defer s.access.Unlock()
			_, held := s.heldForTrialLocked("a", "udp")
			return held
		}
		start := time.Now()
		for time.Since(start) < 30*time.Second && !heldNow() {
			pc.WriteTo([]byte("x"), game)
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
		}
		require.True(t, heldNow())
		resolver := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		lookup, tag := query(t, s, handles, metadata.SocksaddrFromNet(resolver), resolver, true)
		defer lookup.Close()
		synctest.Wait()
		require.Equal(t, "b", tag, "the lookup takes the trial")
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "the resolver answering through b says nothing of the game server")
	})
}

// A held trial that a session to another destination took and that went
// unanswered doesn't space out the held destination's own trial.
func TestUDPStreak_HeldTrialFailedForAnotherDestinationDoesNotBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		holdOnDest(t, s, handles, dest, peer, true)
		// A one-way stream's session takes the trial; nothing comes back.
		stream := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 9000}
		pc, tag := query(t, s, handles, metadata.SocksaddrFromNet(stream), stream, false)
		require.Equal(t, "b", tag)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		pc.Close()
		pc, tag = query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.Equal(t, "b", tag, "the held destination's session still gets its trial")
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag))
	})
}

// A destination the new UDP selection inherits through a reply reported
// after the switch holds its misses for a trial, as one inherited before it
// would, and the trial's answer for it moves the selection.
func TestUDPStreak_DestinationInheritedLateIsHeldForATrial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b", "c")
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		generation := s.networkGeneration.Load()
		time.Sleep(time.Second)
		replied := time.Now()
		s.access.Lock()
		s.switchSelectionLocked("udp", "a", "b", switchReason{text: "beaten on delay"})
		s.access.Unlock()
		// b's relay is dead; its first miss comes before a's reply is
		// reported.
		pc, tag := query(t, s, handles, dest, peer, false)
		require.Equal(t, "b", tag)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		pc.Close()
		s.noteUserResponse(s.originAt("a", generation), "udp", peer.String(), replied.Add(-time.Second), replied)
		pc, tag = query(t, s, handles, dest, peer, false)
		require.Equal(t, "b", tag)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		pc.Close()
		s.access.Lock()
		_, held := s.heldForTrialLocked("b", "udp")
		s.access.Unlock()
		require.True(t, held, "the late reply makes both misses count, to one destination")
		require.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag))
		pc, tag = query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.NotEqual(t, "b", tag, "the next session is a trial")
		assert.Equal(t, tag, loadString(&s.selections[ledger.UDP].tag), "whose answer for the held destination moves the selection")
	})
}

// A member the group released and is still leaving, across an era, isn't
// tried for a held selection: its answer would move the selection back.
func TestUDPStreak_HeldTrialSkipsAMemberBeingLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "b", "a", "c")
		s.selections[ledger.UDP].tag.Store("b")
		s.access.Lock()
		s.switchSelectionLocked("udp", "b", "a", switchReason{text: "consecutive failures", released: true})
		s.access.Unlock()
		// A pause starts a new era; b's departure outlives it.
		time.Sleep(time.Second)
		s.access.Lock()
		s.evidenceLocked().NewEra(time.Now())
		s.access.Unlock()
		time.Sleep(time.Second)
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		holdOnDest(t, s, handles, dest, peer, true)
		s.access.Lock()
		leaving := s.leavingUDPLocked("b")
		s.access.Unlock()
		require.True(t, leaving)
		pc, tag := query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.Equal(t, "c", tag, "the trial goes to c, not b")
	})
}

// While held, a trial answered for another destination doesn't stop failed
// trials to the held one from counting: a game whose dead server's session
// the app reopens each time it is closed backs off, rather than alternating
// between members every few seconds.
func TestUDPStreak_HeldTrialsFailingAfterAnotherDestinationsAnswerBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		game := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 27015}
		gameDest := metadata.SocksaddrFromNet(game)
		open := func() (net.PacketConn, string) {
			pc, err := s.ListenPacket(context.Background(), gameDest)
			require.NoError(t, err)
			drain(pc)
			return pc, pc.(interface{ Tag() string }).Tag()
		}
		pc, _ := open()
		// A failed require ends the bubble's main goroutine: drain's readers
		// must not outlive it.
		t.Cleanup(func() { pc.Close() })
		h := handles["a"][0]
		for range 100 {
			pc.WriteTo([]byte("x"), game)
			h.replies <- scriptedDatagram{b: []byte("r"), from: game}
			time.Sleep(100 * time.Millisecond)
		}
		heldNow := func() bool {
			s.access.Lock()
			defer s.access.Unlock()
			_, held := s.heldForTrialLocked("a", "udp")
			return held
		}
		start := time.Now()
		for time.Since(start) < 30*time.Second && !heldNow() {
			pc.WriteTo([]byte("x"), game)
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
		}
		require.True(t, heldNow())
		// A lookup takes the trial and b answers it.
		resolver := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		lookup, tag := query(t, s, handles, metadata.SocksaddrFromNet(resolver), resolver, true)
		t.Cleanup(func() { lookup.Close() })
		require.Equal(t, "b", tag)
		synctest.Wait()
		s.access.Lock()
		answered := s.trialEvidenceLocked("udp", time.Now())
		s.access.Unlock()
		require.Empty(t, answered.Move, "another destination's answer moves nothing")
		require.Equal(t, "b", answered.Pending)
		lookup.Close()
		synctest.Wait()
		// The game keeps sending, reopening its socket when it is closed.
		trials := 0
		start = time.Now()
		for time.Since(start) < 30*time.Second {
			if isClosed(handles[pc.(interface{ Tag() string }).Tag()][len(handles[pc.(interface{ Tag() string }).Tag()])-1]) {
				pc.Close()
				if pc, tag = open(); tag == "b" {
					trials++
				}
			}
			pc.WriteTo([]byte("x"), game)
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
		}
		pc.Close()
		s.access.Lock()
		ev := s.trialEvidenceLocked("udp", time.Now())
		s.access.Unlock()
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
		assert.Positive(t, ev.Failures(), "failed trials to the game server count while held")
		assert.LessOrEqual(t, trials, 1, "after one fails, the next waits out its backoff")
	})
}

// A member released longer ago than its hold-off is tried for a held
// selection, as a release could go back to it: an old departure doesn't
// leave the hold with nothing to try.
func TestUDPStreak_HeldTrialTriesAMemberReleasedLongAgo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "b", "a")
		s.selections[ledger.UDP].tag.Store("b")
		s.access.Lock()
		s.switchSelectionLocked("udp", "b", "a", switchReason{text: "consecutive failures", released: true})
		s.access.Unlock()
		time.Sleep(time.Second)
		s.access.Lock()
		s.evidenceLocked().NewEra(time.Now())
		s.access.Unlock()
		time.Sleep(time.Hour)
		for _, tag := range []string{"a", "b"} {
			recordSuccess(s, tag, 10)
		}
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		holdOnDest(t, s, handles, dest, peer, true)
		pc, tag := query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.Equal(t, "b", tag, "the trial goes to b")
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag))
	})
}

// A member released twice with no answer between is held off for twice
// streakSwitchCooldown: a held selection's trial skips it until then, and
// tries it after.
func TestUDPStreak_HeldTrialSkipsAMemberReleasedTwiceWithinItsHoldOff(t *testing.T) {
	for _, tc := range []struct {
		wait time.Duration
		// landsOn is the member the session lands on: a for no trial.
		landsOn string
	}{
		{streakSwitchCooldown + time.Minute, "a"},
		{2*streakSwitchCooldown + time.Minute, "b"},
	} {
		synctest.Test(t, func(t *testing.T) {
			s, _, handles := heldGroup(t, "b", "a")
			s.selections[ledger.UDP].tag.Store("b")
			s.access.Lock()
			s.switchSelectionLocked("udp", "b", "a", switchReason{text: "consecutive failures", released: true})
			s.switchSelectionLocked("udp", "a", "b", switchReason{text: "beaten on delay"})
			s.access.Unlock()
			time.Sleep(time.Second)
			s.access.Lock()
			s.switchSelectionLocked("udp", "b", "a", switchReason{text: "consecutive failures", released: true})
			s.access.Unlock()
			time.Sleep(time.Second)
			s.access.Lock()
			s.evidenceLocked().NewEra(time.Now())
			s.access.Unlock()
			time.Sleep(tc.wait)
			for _, tag := range []string{"a", "b"} {
				recordSuccess(s, tag, 10)
			}
			peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
			dest := metadata.SocksaddrFromNet(peer)
			holdOnDest(t, s, handles, dest, peer, true)
			pc, tag := query(t, s, handles, dest, peer, false)
			defer pc.Close()
			assert.Equal(t, tc.landsOn, tag, "%v after b's second release", tc.wait)
		})
	}
}

// Within the streak cooldown, a selection that answered since the last
// release and is held for a trial gets its trial only once its run reaches
// longStreak, as a release would; the trial's answer for the held
// destination then moves it.
func TestUDPStreak_LongHeldRunBringsItsTrialForwardWithinTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, handles := heldGroup(t, "a", "b")
		s.selections[ledger.UDP].lastStreakSwitch = time.Now()
		time.Sleep(time.Second)
		peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
		dest := metadata.SocksaddrFromNet(peer)
		holdOnDest(t, s, handles, dest, peer, true)
		for misses := consecutiveUserFailureLimit; misses < longStreak; misses++ {
			pc, tag := query(t, s, handles, dest, peer, false)
			require.Equal(t, "a", tag, "no trial after %d misses within the cooldown", misses)
			time.Sleep(2 * time.Second)
			synctest.Wait()
			pc.Close()
		}
		require.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag), "a held run isn't released for its length")
		pc, tag := query(t, s, handles, dest, peer, true)
		defer pc.Close()
		synctest.Wait()
		assert.Equal(t, "b", tag, "after longStreak misses the next session is a trial")
		assert.Equal(t, "b", loadString(&s.selections[ledger.UDP].tag), "whose answer moves the selection")
	})
}

// longHeldRun holds a, the UDP selection, on dest with b to try: within the
// streak cooldown, with a run of longStreak misses, or else, outside it, with
// one at the limit.
func longHeldRun(t *testing.T, cooldown bool) (*MutableAutoSelect, map[string][]*scriptedPacketConn, metadata.Socksaddr, net.Addr) {
	t.Helper()
	s, _, handles := heldGroup(t, "a", "b")
	misses := consecutiveUserFailureLimit
	if cooldown {
		s.selections[ledger.UDP].lastStreakSwitch = time.Now()
		misses = longStreak
	}
	time.Sleep(time.Second)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
	dest := metadata.SocksaddrFromNet(peer)
	holdOnDest(t, s, handles, dest, peer, true)
	for range misses - consecutiveUserFailureLimit {
		pc, tag := query(t, s, handles, dest, peer, false)
		require.Equal(t, "a", tag)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		pc.Close()
	}
	s.access.Lock()
	st := s.streakLocked("a", "udp")
	s.access.Unlock()
	require.GreaterOrEqual(t, st.Count, misses)
	return s, handles, dest, peer
}

// A held run of longStreak or more, with no answer since it began, is never
// released within the cooldown: its length brings its trial forward, but
// only a trial's answer for the held destination moves it, and a selection
// whose trials go unanswered stays.
func TestUDPStreak_LongHeldRunIsNeverReleasedWithinTheCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, handles, dest, peer := longHeldRun(t, true)
		for range 20 {
			pc, _ := query(t, s, handles, dest, peer, false)
			time.Sleep(3 * time.Second)
			synctest.Wait()
			pc.Close()
		}
		s.access.Lock()
		st := s.streakLocked("a", "udp")
		_, held := s.heldForTrialLocked("a", "udp")
		s.access.Unlock()
		require.Greater(t, st.Count, longStreak)
		assert.True(t, held)
		assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
	})
}

// A long held run's trials keep the pacing of any held run's: as many in a
// minute of sessions as a run just at the limit outside the cooldown gets,
// one going unanswered spacing the next by trialRetryAfter, and none to a
// member within its hold-off.
func TestUDPStreak_LongHeldRunTrialsKeepTheirPacing(t *testing.T) {
	trials := func(cooldown, heldOff bool) (n int) {
		synctest.Test(t, func(t *testing.T) {
			s, handles, dest, peer := longHeldRun(t, cooldown)
			if heldOff {
				s.access.Lock()
				s.evidenceLocked().Switch(ledger.UDP, s.ownerLocked("b"), s.ownerLocked("a"), time.Now(), true)
				s.access.Unlock()
			}
			for range 30 {
				pc, tag := query(t, s, handles, dest, peer, false)
				if tag == "b" {
					n++
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				pc.Close()
			}
			assert.Equal(t, "a", loadString(&s.selections[ledger.UDP].tag))
		})
		return n
	}
	long, atLimit := trials(true, false), trials(false, false)
	assert.Positive(t, long)
	assert.Equal(t, atLimit, long, "a long held run within the cooldown gets no more trials than one at the limit outside it")
	assert.Zero(t, trials(true, true), "a member within its hold-off is never tried")
}

// heldRace is a schedule for heldTrialRace.
type heldRace struct {
	// failFirst has a first trial go unanswered.
	failFirst bool
	// answerDest is where the last trial's answer is from: "" for d.
	answerDest                              string
	answerAt, answerLate, limitAt, missLate time.Duration
}

// heldTrialRace runs a schedule a group produces, with each trial taken
// while due and each UDP miss waiting at least defaultUDPUnansweredAfter:
//
//   - 1s: a, the UDP selection, answers d.
//   - 2s: every member's probe fails, so the probes can't decide.
//   - 5s: a misses d on handle 1. With failFirst, a trial is taken at 5.5s
//     and goes unanswered at 7.5s.
//   - 22s: a misses d on handle 1 again, too long after the first to chain.
//   - 35s: a's probe endpoint comes back, so the probe the limit triggers
//     passes and keeps a held. 36s: a's 2s probe still stands failed with no
//     member passing since, so a trial is due; it is taken and answers
//     answerDest at answerAt.
//   - limitAt: a misses d on handle 2, which chains with the 22s miss: a is
//     held for a trial on d.
//
// The answer is reported answerLate after answerAt and the miss missLate
// after limitAt. It returns the selection, the last trial's member, and
// whether a streak cooldown started.
func heldTrialRace(t *testing.T, r heldRace) (sel, last string, cooldown bool) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := passingProbesGroup(t, "a", "b", "c")
		s.selections[ledger.UDP].tag.Store("a")
		gen := s.networkGeneration.Load()
		t0 := time.Now()
		at := func(d time.Duration) time.Time { return t0.Add(d) }
		until := func(d time.Duration) { time.Sleep(time.Until(at(d))); synctest.Wait() }
		const d = "192.0.2.1:53"
		require.True(t, s.noteSelectionSetup(s.originAt("a", gen), "udp", true))
		miss := func(handle uint64, waiting, seen time.Duration) {
			o := s.originAt("a", gen)
			o.handle = handle
			s.noteUnansweredAt(o, "udp", d, 0, at(waiting), at(waiting), at(seen))
		}
		take := func() connOrigin {
			s.access.Lock()
			_, due := s.trialDueForLocked("udp", "a", time.Now())
			s.access.Unlock()
			require.True(t, due, "a trial is due at %v", time.Since(t0))
			o, ok := s.takeTrial("udp")
			require.True(t, ok)
			return o
		}

		until(time.Second)
		s.noteUserResponse(s.originAt("a", gen), "udp", d, at(0), at(time.Second))
		until(2 * time.Second)
		up := obs["a"].dial
		s.access.Lock()
		for tag, ob := range obs {
			ob.dial = func(context.Context) (net.Conn, error) { return nil, errors.New("probe endpoint down") }
			s.forceProbesLocked(tag)
		}
		s.access.Unlock()
		until(5 * time.Second)
		miss(1, 3*time.Second, 5*time.Second)
		var first connOrigin
		if r.failFirst {
			until(5500 * time.Millisecond)
			first = take()
			until(7500 * time.Millisecond)
			s.noteTrialOutcomeTo(first, "udp", d, 0, ledger.Unanswered, at(5500*time.Millisecond), at(5500*time.Millisecond), at(7500*time.Millisecond))
		}
		until(22 * time.Second)
		miss(1, 20*time.Second, 22*time.Second)
		until(35 * time.Second)
		obs["a"].dial = up
		until(36 * time.Second)
		trial := take()
		last = trial.out.Tag()
		if r.failFirst {
			require.NotEqual(t, first.out.Tag(), last)
		}
		answerDest := r.answerDest
		if answerDest == "" {
			answerDest = d
		}
		reports := []struct {
			when time.Duration
			do   func()
		}{
			{r.answerAt + r.answerLate, func() {
				// Through the trial conn's report, as the data plane answers.
				rep := &connReport{s: s, origin: trial, network: "udp", opened: at(36 * time.Second)}
				rep.response(at(r.answerAt), answerDest)
			}},
			{r.limitAt + r.missLate, func() { miss(2, r.limitAt-1500*time.Millisecond, r.limitAt) }},
		}
		if reports[1].when < reports[0].when {
			reports[0], reports[1] = reports[1], reports[0]
		}
		for _, r := range reports {
			until(r.when)
			r.do()
		}
		until(reports[1].when + 3*time.Second)
		s.access.Lock()
		sel = s.selected("udp")
		cooldown = !s.selections[ledger.UDP].lastStreakSwitch.IsZero()
		s.access.Unlock()
	})
	return sel, last, cooldown
}

// A held selection moves to the member whose trial answered its destination
// since its run reached the limit, whichever of the two reports lands first.
func TestUDPStreak_HeldSelectionMovesOnAnAnswerSinceTheLimitWhateverTheReportOrder(t *testing.T) {
	for _, missLate := range []time.Duration{0, time.Second} {
		sel, trial, cooldown := heldTrialRace(t, heldRace{failFirst: true, answerAt: 39500 * time.Millisecond, limitAt: 39 * time.Second, missLate: missLate})
		assert.Equal(t, trial, sel, "limit miss reported %v late", missLate)
		assert.True(t, cooldown, "a move the hold names stands in for a release")
	}
}

// An answer from before a selection's run reached the limit doesn't move it
// once held, however late the answer is reported.
func TestUDPStreak_AnswerBeforeTheLimitDoesntMoveAHeldSelection(t *testing.T) {
	for _, answerLate := range []time.Duration{0, 3 * time.Second} {
		sel, _, _ := heldTrialRace(t, heldRace{failFirst: true, answerAt: 37 * time.Second, answerLate: answerLate, limitAt: 39 * time.Second})
		assert.Equal(t, "a", sel, "answer reported %v late", answerLate)
	}
}

// A trial move completed before the selection's run reached the limit
// stands once the run is held, whichever report lands first: the hold came
// after it. Not the hold's move, it starts no streak cooldown.
func TestUDPStreak_MoveCompletedBeforeTheLimitStandsWhateverTheReportOrder(t *testing.T) {
	for _, answerLate := range []time.Duration{0, 3 * time.Second} {
		sel, trial, cooldown := heldTrialRace(t, heldRace{answerAt: 37 * time.Second, answerLate: answerLate, limitAt: 39 * time.Second})
		assert.Equal(t, trial, sel, "answer reported %v late", answerLate)
		assert.False(t, cooldown, "answer reported %v late", answerLate)
	}
}

// An answer for another destination just after the limit moves nothing,
// whether it is reported before the limit miss or after: every miss is on
// the one destination either way, so no report order opens a window for it.
func TestUDPStreak_AnswerForAnotherDestinationAtTheLimitMovesNothing(t *testing.T) {
	const other = "198.51.100.9:53"
	inOrder, _, _ := heldTrialRace(t, heldRace{answerDest: other, answerAt: 39500 * time.Millisecond, limitAt: 39 * time.Second})
	assert.Equal(t, "a", inOrder, "held, another destination's answer says nothing")
	missLate, _, _ := heldTrialRace(t, heldRace{answerDest: other, answerAt: 39500 * time.Millisecond, limitAt: 39 * time.Second, missLate: time.Second})
	assert.Equal(t, "a", missLate, "nor before the hold is known")
}

// A held trial that failed before a suspected outage ended met the outage,
// not its member: once the member it went to passes the probe that ends the
// outage, the next held trial goes to it without the backoff, and its answer
// moves the selection. One that failed after the outage ended still backs
// off.
func TestUDPStreak_HeldTrialFailedBeforeAnOutageEndedDoesNotBackOff(t *testing.T) {
	for _, tc := range []struct {
		name            string
		failBeforeEnd   bool
		wantTrialMember string
	}{
		{"failed before the outage ended", true, "b"},
		{"failed after it ended", false, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, handles := heldGroup(t, "a", "b")
				peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 53), Port: 53}
				dest := metadata.SocksaddrFromNet(peer)
				failTrial := func() {
					t.Helper()
					pc, tag := query(t, s, handles, dest, peer, false)
					require.Equal(t, "b", tag, "a held trial goes to b")
					time.Sleep(2 * time.Second)
					synctest.Wait()
					pc.Close()
				}
				outage := func() {
					t.Helper()
					s.access.Lock()
					s.suspectOutageLocked(time.Now())
					s.access.Unlock()
					time.Sleep(time.Second)
					// A probe of b, as the outage's recheck makes, passes and
					// ends it.
					s.access.Lock()
					s.forceProbesLocked("b")
					s.access.Unlock()
					time.Sleep(time.Second)
					synctest.Wait()
					s.access.Lock()
					defer s.access.Unlock()
					require.False(t, s.outageSuspectedLocked(), "b's passing probe ends the outage")
				}
				start := time.Now()
				holdOnDest(t, s, handles, dest, peer, true)
				if tc.failBeforeEnd {
					failTrial()
					outage()
					// The outage's end cleared a's run: misses after it hold it again.
					holdOnDest(t, s, handles, dest, peer, false)
				} else {
					outage()
					holdOnDest(t, s, handles, dest, peer, false)
					failTrial()
				}
				require.Less(t, time.Since(start), trialRetryAfter, "still within the backoff of the failed trial")
				pc, tag := query(t, s, handles, dest, peer, true)
				defer pc.Close()
				synctest.Wait()
				assert.Equal(t, tc.wantTrialMember, tag)
				assert.Equal(t, tc.wantTrialMember, loadString(&s.selections[ledger.UDP].tag))
			})
		})
	}
}
