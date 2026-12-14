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

// A peer that sends part of a ClientHello split across records and stalls
// is handed to the cover site, with every byte it sent, once the opening's
// deadline passes: not before, as it may yet send the rest, and not never.
// What it sends after that reaches the cover site too, so the relay isn't
// cut off by the expired deadline.
func TestStalledOpeningGoesToCoverSite(t *testing.T) {
	old := openingTimeout
	openingTimeout = 200 * time.Millisecond
	t.Cleanup(func() { openingTimeout = old })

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
	defer client.Close()
	go ib.(*Inbound).NewConnection(context.Background(), server, adapter.InboundContext{}, func(error) {})
	// A handshake record holding the first 30 bytes of a ClientHello whose
	// header declares 100: a whole record, with more of the hello promised.
	start := time.Now()
	go client.Write(partial)
	select {
	case at := <-first:
		require.GreaterOrEqual(t, at.Sub(start), openingTimeout*8/10, "handed off before the deadline")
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
