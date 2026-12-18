package twiddle

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

// A dial gives up on its own context while a tunnel opening stalls, the
// opener included, and leaves the opening to finish: it spends the
// outbound's only ticket, and the next dial gets the tunnel it opened.
func TestADialThatGivesUpLeavesTheOpening(t *testing.T) {
	for _, mux := range []string{"yamux", "tmux"} {
		t.Run(mux, func(t *testing.T) {
			stall, release := stallFor(t)
			outbound := stalledOutbound(t, heldModel, nil, mux, stall)
			for range 2 {
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				start := time.Now()
				_, err := outbound.DialContext(ctx, "tcp", M.ParseSocksaddr("example.com:443"))
				cancel()
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Less(t, time.Since(start), 2*time.Second, "the dial waited past its context for the opening")
			}
			release()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stream, err := outbound.DialContext(ctx, "tcp", M.ParseSocksaddr("example.com:443"))
			require.NoError(t, err, "the opening the first dial started should serve this one")
			stream.Close()
		})
	}
}

// Retiring a broken session returns at once, though closing it can wait up
// to socketCloseGrace, so the dial that retires it moves on to a new tunnel.
func TestRetiringASessionDoesNotWaitForItsClose(t *testing.T) {
	for _, mux := range []string{"yamux", "tmux"} {
		t.Run(mux, func(t *testing.T) {
			a, b := net.Pipe()
			defer b.Close()
			socket := &socketConn{Conn: a, closed: make(chan struct{})}
			defer socket.Close()
			conn := &closeHeldConn{writeLog: &writeLog{Conn: a}, socketClosed: socket.closed}
			o := &Outbound{}
			retire := func() {}
			if mux == "yamux" {
				sess, err := yamux.Client(newMuxConn(conn, nil), muxConfig())
				require.NoError(t, err)
				o.sess = sess
				retire = func() { o.retireSession(sess, true) }
			} else {
				s := newTmSession(conn, conn, conn, true, tmClient{})
				o.tm = s
				retire = func() { o.retireTmSession(s, true) }
			}
			returned := make(chan struct{})
			go func() { retire(); close(returned) }()
			select {
			case <-returned:
			case <-time.After(2 * time.Second):
				t.Fatal("retiring the session waited for its close")
			}
		})
	}
}

// stallFor is a stall for stalledOutbound, and its release, which cleanup
// also runs, so a failed assertion leaves no egress parked on it.
func stallFor(t *testing.T) (*openingStall, func()) {
	stall := &openingStall{release: make(chan struct{}), accepted: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(stall.release) }) }
	t.Cleanup(release)
	return stall, release
}

// Close wakes a dial waiting for a tunnel opening, rather than leaving it to
// wait for the opening, or its own context, to end, and stops the opening.
func TestCloseWakesADialWaitingForAnOpening(t *testing.T) {
	for _, mux := range []string{"yamux", "tmux"} {
		t.Run(mux, func(t *testing.T) {
			stall, _ := stallFor(t)
			outbound := stalledOutbound(t, heldModel, nil, mux, stall)
			dialed := make(chan error, 1)
			go func() {
				_, err := outbound.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.com:443"))
				dialed <- err
			}()
			select {
			case <-stall.accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("the dial never reached the egress")
			}
			// Past the TCP dial, which a cancelled context stops: the client is in
			// the handshake, which only closing the socket can.
			time.Sleep(100 * time.Millisecond)
			require.NoError(t, outbound.Close())
			select {
			case err := <-dialed:
				require.ErrorIs(t, err, net.ErrClosed)
			case <-time.After(2 * time.Second):
				t.Fatal("the dial kept waiting for the opening after Close")
			}
			// The opening itself stops too, mid-handshake, rather than holding its
			// socket until o.timeout.
			require.Eventually(t, func() bool {
				outbound.sessMu.Lock()
				defer outbound.sessMu.Unlock()
				return outbound.opening == nil
			}, 2*time.Second, 10*time.Millisecond, "the opening outlived Close")
		})
	}
}

// A dial whose context has already ended starts no opening, which would
// spend a ticket on a tunnel nobody is waiting for.
func TestADeadDialStartsNoOpening(t *testing.T) {
	stall, _ := stallFor(t)
	outbound := stalledOutbound(t, heldModel, nil, "yamux", stall)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := outbound.DialContext(ctx, "tcp", M.ParseSocksaddr("example.com:443"))
	require.ErrorIs(t, err, context.Canceled)
	outbound.sessMu.Lock()
	defer outbound.sessMu.Unlock()
	require.Nil(t, outbound.opening, "a dead dial started an opening")
}
