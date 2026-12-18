package twiddle

import (
	"context"
	"net"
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
			stall := make(chan struct{})
			outbound := stalledOutbound(t, heldModel, nil, mux, stall)
			for range 2 {
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				start := time.Now()
				_, err := outbound.DialContext(ctx, "tcp", M.ParseSocksaddr("example.com:443"))
				cancel()
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Less(t, time.Since(start), 2*time.Second, "the dial waited past its context for the opening")
			}
			close(stall)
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
