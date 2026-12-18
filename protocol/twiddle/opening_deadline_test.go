package twiddle

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
)

// An authenticated session outlives the opening's deadline: it is cleared
// once the opening succeeds, so a session that idles past it still carries
// traffic, with and without start shaping.
func TestSessionOutlivesOpeningTimeout(t *testing.T) {
	old := openingTimeout
	openingTimeout = 300 * time.Millisecond
	t.Cleanup(func() { openingTimeout = old })
	for _, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			testOutboundRoutes(t, v.inbound, v.outbound, v.typ, "tcp", 2*openingTimeout)
		})
	}
}

// A peer that sends one record of a ClientHello split across records and
// stalls is handed to the cover site, with every byte it sent, helloRestTimeout
// after that record: not before, as it may yet send the rest, and not as late
// as the opening's deadline, which would start the cover site's own timeout
// noticeably later than on a direct connection.
// What it sends after that reaches the cover site too, so the relay isn't
// cut off by the expired deadline.
func TestStalledOpeningGoesToCoverSite(t *testing.T) {
	oldOpening, oldRest := openingTimeout, helloRestTimeout
	openingTimeout, helloRestTimeout = 5*time.Second, 200*time.Millisecond
	t.Cleanup(func() { openingTimeout, helloRestTimeout = oldOpening, oldRest })

	cover, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { cover.Close() })
	partial := append([]byte{22, 3, 1, 0, 30, 1, 0, 0, 100}, make([]byte, 26)...)
	more := []byte("the rest, after the hand-off")
	first := make(chan time.Time, 1)
	got := make(chan []byte, 1)
	go func() {
		c, err := cover.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, len(partial)+len(more))
		n, _ := io.ReadFull(c, b[:len(partial)])
		first <- time.Now()
		m, _ := io.ReadFull(c, b[n:])
		got <- b[:n+m]
	}()

	key, _, _ := creds(t)
	ib, err := NewInbound(context.Background(), &echoRouter{routed: make(chan adapter.InboundContext, 1)}, log.NewNOPFactory().Logger(), "in",
		option.TwiddleInboundOptions{TicketKey: key, MasqueradeUpstream: cover.Addr().String(), CoverHost: "www.cloudflare.com"})
	require.NoError(t, err)
	t.Cleanup(func() { ib.Close() })

	server, client := net.Pipe()
	served := make(chan struct{})
	go func() {
		ib.(*Inbound).NewConnection(context.Background(), server, adapter.InboundContext{}, func(error) {})
		close(served)
	}()
	// Wait for NewConnection before the timeouts are put back.
	t.Cleanup(func() { client.Close(); <-served })
	// A handshake record holding the first 30 bytes of a ClientHello whose
	// header declares 100: a whole record, with more of the hello promised.
	start := time.Now()
	go client.Write(partial)
	select {
	case at := <-first:
		require.GreaterOrEqual(t, at.Sub(start), helloRestTimeout*8/10, "handed off before the deadline")
		require.Less(t, at.Sub(start), 2*time.Second, "handed off at the opening's deadline, not helloRestTimeout after the record")
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled opening never reached the cover site")
	}
	go client.Write(more)
	select {
	case b := <-got:
		require.True(t, bytes.Equal(b, append(partial, more...)), "the cover site got %q", b)
	case <-time.After(5 * time.Second):
		t.Fatal("bytes after the hand-off never reached the cover site")
	}
}

// A connection that sends nothing is handed to the cover site at the
// opening's deadline.
func TestSilentOpeningGoesToCoverSite(t *testing.T) {
	old := openingTimeout
	openingTimeout = 200 * time.Millisecond
	t.Cleanup(func() { openingTimeout = old })
	cover, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { cover.Close() })
	accepted := make(chan time.Time, 1)
	go func() {
		c, err := cover.Accept()
		if err == nil {
			accepted <- time.Now()
			c.Close()
		}
	}()
	key, _, _ := creds(t)
	ib, err := NewInbound(context.Background(), &echoRouter{routed: make(chan adapter.InboundContext, 1)}, log.NewNOPFactory().Logger(), "in",
		option.TwiddleInboundOptions{TicketKey: key, MasqueradeUpstream: cover.Addr().String(), CoverHost: "www.cloudflare.com"})
	require.NoError(t, err)
	t.Cleanup(func() { ib.Close() })
	server, client := net.Pipe()
	served := make(chan struct{})
	start := time.Now()
	go func() {
		ib.(*Inbound).NewConnection(context.Background(), server, adapter.InboundContext{}, func(error) {})
		close(served)
	}()
	t.Cleanup(func() { client.Close(); <-served })
	select {
	case at := <-accepted:
		require.GreaterOrEqual(t, at.Sub(start), openingTimeout*8/10)
	case <-time.After(5 * time.Second):
		t.Fatal("a silent connection never reached the cover site")
	}
}

// scriptConn serves reads from chunks and records the read deadlines set.
type scriptConn struct {
	net.Conn
	chunks    [][]byte
	deadlines []time.Time
}

func (c *scriptConn) Read(b []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(b, c.chunks[0])
	c.chunks = c.chunks[1:]
	return n, nil
}

func (c *scriptConn) SetReadDeadline(t time.Time) error {
	c.deadlines = append(c.deadlines, t)
	return nil
}

// peekConn shortens the opening's deadline only while a split ClientHello
// is incomplete, and puts the opening's back once the hello is whole, so the
// rest of the opening (the client's ChangeCipherSpec and Finished) keeps it.
// A hello in one record never shortens it.
func TestPeekConnShortensOnlyAnIncompleteHello(t *testing.T) {
	hello := append([]byte{22, 3, 1, 0, 104, 1, 0, 0, 100}, make([]byte, 100)...)
	split := append([]byte{22, 3, 1, 0, 30}, hello[5:35]...)
	split = append(split, 22, 3, 1, 0, 74)
	split = append(split, hello[35:]...)
	opening := time.Now().Add(time.Hour)
	read := func(chunks ...[]byte) *scriptConn {
		sc := &scriptConn{chunks: chunks}
		pc := &peekConn{Conn: sc, deadline: opening}
		b := make([]byte, 4096)
		for {
			if _, err := pc.Read(b); err != nil {
				return sc
			}
		}
	}

	if sc := read(hello); len(sc.deadlines) != 0 {
		t.Errorf("a one-record hello set deadlines %v", sc.deadlines)
	}
	sc := read(split[:35], split[35:])
	if len(sc.deadlines) != 2 || !sc.deadlines[0].Before(opening) || !sc.deadlines[1].Equal(opening) {
		t.Fatalf("a split hello: deadlines %v, want one shortened, then the opening's", sc.deadlines)
	}
	if d := time.Until(sc.deadlines[0]); d > helloRestTimeout || d < helloRestTimeout/2 {
		t.Errorf("shortened to %v from now, want about %v", d, helloRestTimeout)
	}
}

func TestHelloProgress(t *testing.T) {
	hello := append([]byte{22, 3, 1, 0, 8, 1, 0, 0, 4}, 0, 0, 0, 0)
	for _, tc := range []struct {
		name         string
		b            []byte
		first, whole bool
	}{
		{"nothing", nil, false, false},
		{"part of a record", hello[:7], false, false},
		{"a whole hello", hello, true, true},
		{"first of two records", []byte{22, 3, 1, 0, 3, 1, 0, 0}, true, false},
		{"both records", []byte{22, 3, 1, 0, 3, 1, 0, 0, 22, 3, 1, 0, 5, 4, 0, 0, 0, 0}, true, true},
		{"not handshake", []byte{23, 3, 3, 0, 1, 0}, true, false},
	} {
		if first, whole := helloProgress(tc.b); first != tc.first || whole != tc.whole {
			t.Errorf("%s: %v %v, want %v %v", tc.name, first, whole, tc.first, tc.whole)
		}
	}
}

// helloProgress copies nothing, however many records it scans.
func TestHelloProgressAllocatesNothing(t *testing.T) {
	var b []byte
	for range 40 {
		b = append(b, 22, 3, 1, 0, 1, 1)
	}
	if n := testing.AllocsPerRun(100, func() { helloProgress(b) }); n != 0 {
		t.Errorf("%v allocations per call", n)
	}
}
