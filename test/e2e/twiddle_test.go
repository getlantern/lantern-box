package e2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/protocol/socks"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lboption "github.com/getlantern/lantern-box/option"
	tw "github.com/getlantern/twiddle"
)

// TestTwiddleCarriesTCPAndUDPOverOneTunnel exercises what the droplet e2e never
// has: the multiplexed outbound, and UDP through it.
//
// The shell e2e drives curl through a client box, which only ever opens TCP --
// it has no UDP coverage at all. And it predates muxing, so the one thing this
// transport now does differently on the wire (N inner destinations over one
// outer twiddle connection, UDP included via UoT) has never been run end to end.
//
// Both boxes run in-process, so this needs no droplet, no Docker and no
// credentials: what is actually under test is two lantern-box instances talking
// to each other, which is exactly what the remote host was standing in for.
func TestTwiddleCarriesTCPAndUDPOverOneTunnel(t *testing.T) {
	ctx := context.Background()
	boxCtx := box.BaseContext()

	key, err := tw.NewTicketKey()
	require.NoError(t, err)
	cover, err := tw.CoverFor("www.cloudflare.com")
	require.NoError(t, err)
	cred, err := key.Issue(1, cover.TicketLen)
	require.NoError(t, err)

	// The embedded pool would do, but naming it keeps the test honest about
	// which hellos are on the wire.
	pool := tw.FormatPool(tw.DefaultPool()[:1])

	serverOpts := twiddleOptions(boxCtx, t, "testdata/twiddle_server.json", map[string]string{
		"TICKET_KEY": hex.EncodeToString(key[:]),
	})
	clientOpts := twiddleOptions(boxCtx, t, "testdata/twiddle_client.json", map[string]string{
		"TICKET":     base64.StdEncoding.EncodeToString(cred.Ticket),
		"PSK":        hex.EncodeToString(cred.PSK[:]),
		"HELLO_POOL": strings.TrimSpace(pool),
	})

	var serverPort, clientPort uint16
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		serverPort = port("tcp")
		serverOpts.Inbounds[0].Options.(*lboption.TwiddleInboundOptions).ListenPort = serverPort
		return serverOpts
	})
	relay := startCountingRelay(t, serverPort)
	clientOpts.Outbounds[0].Options.(*lboption.TwiddleOutboundOptions).ServerPort = relay.port
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		clientPort = port("tcp")
		clientOpts.Inbounds[0].Options.(*option.HTTPMixedInboundOptions).ListenPort = clientPort
		return clientOpts
	})

	client := socks.NewClient(
		N.SystemDialer, M.ParseSocksaddrHostPort("127.0.0.1", clientPort), socks.Version5, "", "")

	t.Run("tcp", func(t *testing.T) {
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "through the tunnel")
		}))
		defer origin.Close()

		var innerDials atomic.Int64
		hc := &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				// Without this the transport hands the second request its idle
				// connection from the first, so no second stream is ever opened
				// and the loop below proves nothing about reuse.
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					innerDials.Add(1)
					return client.DialContext(ctx, network, M.ParseSocksaddr(addr))
				},
			},
		}
		for i := range 2 {
			resp, err := hc.Get(origin.URL)
			require.NoErrorf(t, err, "request %d", i+1)
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			require.Equal(t, "through the tunnel", string(body))
		}
		require.EqualValues(t, 2, innerDials.Load(),
			"each request must open its own inner connection, or the loop tests nothing")
	})

	t.Run("udp", func(t *testing.T) {
		// A UDP echo origin: what comes back proves the datagram made the whole
		// round trip through UoT and the mux, not merely that a socket opened.
		origin, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		defer origin.Close()
		go func() {
			buf := make([]byte, 2048)
			for {
				n, addr, err := origin.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = origin.WriteTo(buf[:n], addr)
			}
		}()

		conn, err := client.ListenPacket(ctx, M.ParseSocksaddr(origin.LocalAddr().String()))
		require.NoError(t, err, "SOCKS5 UDP associate through twiddle")
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))

		target := M.ParseSocksaddr(origin.LocalAddr().String()).UDPAddr()
		for i, payload := range [][]byte{
			[]byte("first datagram"),
			[]byte(strings.Repeat("x", 1200)),
		} {
			_, err = conn.WriteTo(payload, target)
			require.NoErrorf(t, err, "datagram %d", i+1)

			buf := make([]byte, 2048)
			n, _, err := conn.ReadFrom(buf)
			require.NoErrorf(t, err, "datagram %d reply", i+1)
			require.Equal(t, payload, buf[:n])
		}
	})

	// Three inner connections have now crossed the relay -- two TCP and one UoT
	// carrier for the UDP association -- and muxing means they shared a single
	// outer twiddle connection. One opening on the wire, not three.
	require.EqualValues(t, 1, relay.conns.Load(),
		"TCP and UDP must share one outer twiddle tunnel; a fresh opening per destination is the fingerprint muxing exists to remove")
}

// twiddleOptions reads a config and substitutes the credentials generated for
// this run, so nothing secret-shaped is checked in and every run is independent.
func twiddleOptions(ctx context.Context, t *testing.T, path string, subs map[string]string) option.Options {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	body := string(raw)
	for k := range subs {
		// As a whole word: TICKET_KEY must not count as TICKET.
		word := regexp.MustCompile(`(^|[^A-Z_])` + regexp.QuoteMeta(k) + `([^A-Z_]|$)`)
		require.Truef(t, word.MatchString(body), "%s has no %s placeholder", path, k)
	}
	opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(fillPlaceholders(body, subs)))
	require.NoError(t, err)
	return opts
}

// fillPlaceholders replaces every placeholder in one pass. Replacing them one
// at a time, in map order, rescanned values already substituted: a random
// base64 ticket that happened to contain "PSK" had the hex PSK spliced into it
// whenever TICKET went first. Longer placeholders are listed first so that
// TICKET_KEY is never read as TICKET.
func fillPlaceholders(body string, subs map[string]string) string {
	keys := make([]string, 0, len(subs))
	for k := range subs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	pairs := make([]string, 0, 2*len(keys))
	for _, k := range keys {
		pairs = append(pairs, k, subs[k])
	}
	return strings.NewReplacer(pairs...).Replace(body)
}

// countingRelay sits between the client box and the twiddle inbound and counts
// the OUTER connections opened through it.
//
// Without it the muxing claim is unfalsifiable from out here: a regression that
// opened a fresh twiddle tunnel per inner destination still serves every
// request correctly, so the test would pass while the property it exists for
// had been lost. Counting is what makes "one tunnel" an assertion rather than a
// comment.
type countingRelay struct {
	port   uint16
	conns  atomic.Int64
	reject atomic.Bool
	latest atomic.Pointer[net.TCPConn]
}

func startCountingRelay(t *testing.T, upstreamPort uint16) *countingRelay {
	t.Helper()
	ln := listenLoopbackTCP(t)

	r := &countingRelay{port: uint16(ln.Addr().(*net.TCPAddr).Port)}
	go func() {
		for {
			down, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			r.latest.Store(down)
			r.conns.Add(1)
			if r.reject.Load() {
				down.Close()
				continue
			}
			go func() {
				defer down.Close()
				up, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", upstreamPort))
				if err != nil {
					return
				}
				defer up.Close()
				go func() {
					io.Copy(up, down)
					up.Close()
				}()
				io.Copy(down, up)
			}()
		}
	}()
	return r
}

// TestFillPlaceholdersNeverRescansAValue: a substituted value containing
// another placeholder's name is left as it is, and TICKET_KEY is not read as
// TICKET.
func TestFillPlaceholdersNeverRescansAValue(t *testing.T) {
	body := `{"ticket": "TICKET", "psk": "PSK", "key": "TICKET_KEY"}`
	subs := map[string]string{"TICKET": "abPSKcd", "PSK": "00ff", "TICKET_KEY": "TICKETx"}
	want := `{"ticket": "abPSKcd", "psk": "00ff", "key": "TICKETx"}`
	require.Equal(t, want, fillPlaceholders(body, subs))
}
