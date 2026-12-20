//go:build with_quic

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	stdjson "encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/protocol/socks"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
)

// TestHysteria2XPreInitialJunk runs a hysteria2x client against a stock
// hysteria2 inbound through a UDP relay that records what the client puts on
// the wire. With pre_initial_junk the flow's first datagram must be the junk and
// the second the QUIC Initial, and the stock server must still accept the
// connection. Without it the first datagram must be the Initial. The junk
// leaves QUIC's own Initial size alone.
func TestHysteria2XPreInitialJunk(t *testing.T) {
	baseline := runHysteria2X(t, "", `"pre_initial_junk": false`).firstDatagrams(1)
	require.Len(t, baseline, 1)
	require.True(t, isQUICv1Initial(baseline[0]))
	unshapedInitial := len(baseline[0])
	for _, junk := range []bool{false, true} {
		t.Run(fmt.Sprintf("pre_initial_junk=%t", junk), func(t *testing.T) {
			relay := runHysteria2X(t, "", fmt.Sprintf(`"pre_initial_junk": %t`, junk))
			first := relay.firstDatagrams(2)
			require.Len(t, first, 2)
			if junk {
				require.GreaterOrEqual(t, len(first[0]), 8)
				require.LessOrEqual(t, len(first[0]), 64)
				require.NotZero(t, first[0][0]&0x80, "junk must carry the long-header bit")
				require.True(t, isQUICv1Initial(first[1]), "the Initial must follow the junk")
				require.Len(t, first[1], unshapedInitial, "the junk must leave QUIC's Initial size alone")
				require.Equal(t, 0, relay.serverDatagramsBeforeClient(2),
					"the server must stay silent until the client's Initial; a reply to the junk is a recognizable datagram on the flow")
			} else {
				require.True(t, isQUICv1Initial(first[0]), "without junk the Initial comes first")
			}
		})
	}
}

// TestHysteria2XShaping runs a hysteria2x client with a client_only glamour
// spec against a stock hysteria2 inbound, through the recording relay. The
// connection must carry data, and the wire must open as the spec says: its
// two fixed preludes, then the Initial. QUIC sizes the Initial by the
// spec's QUIC hints, and the rewrite may grow it by up to what they
// reserve, so it still fits a 1232-byte path.
func TestHysteria2XShaping(t *testing.T) {
	const prelude = "c0ffeeee0011223344556677"
	spec := `{"shaping": 1, "name": "e2e",
		"prelude": [{"when": "flow_start", "count": 2, "content": {"hex": "` + prelude + `"}}],
		"initial": {"crypto": {"pieces": 3, "split_sni": true, "order": "shuffle"}, "ping": 1}}`
	prog, err := glamour.CompileJSON([]byte(spec), glamour.CompileOptions{})
	require.NoError(t, err)
	require.Equal(t, glamour.ClientOnly, prog.Class())
	specJSON, err := stdjson.Marshal(spec)
	require.NoError(t, err)

	relay := runHysteria2X(t, "", `"shaping": {"spec": `+string(specJSON)+`}`)
	first := relay.firstDatagrams(3)
	require.Len(t, first, 3)
	want, err := hex.DecodeString(prelude)
	require.NoError(t, err)
	require.Equal(t, want, first[0])
	require.Equal(t, want, first[1])
	require.True(t, isQUICv1Initial(first[2]), "the Initial must follow the preludes")
	hint := int(prog.QUICHints(false).InitialPacketSize)
	require.Less(t, hint, 1232)
	require.GreaterOrEqual(t, len(first[2]), hint, "QUIC must size the Initial by the spec's QUIC hints")
	require.LessOrEqual(t, len(first[2]), 1232, "the rewritten Initial must fit a 1232-byte path")
	require.Equal(t, 0, relay.serverDatagramsBeforeClient(3))
}

// TestHysteria2XShapingUnderSalamander runs a client_only spec under the
// outbound's own Salamander obfs. Salamander's salt goes on above glamour,
// so every datagram on the wire, the Initial included, must still fit a
// 1232-byte path.
func TestHysteria2XShapingUnderSalamander(t *testing.T) {
	spec, err := glamour.BuiltinJSON("pre-initial-junk")
	require.NoError(t, err)
	specJSON, err := stdjson.Marshal(string(spec))
	require.NoError(t, err)
	obfs := `"obfs": {"type": "salamander", "password": "obfs-pw"},`
	relay := runHysteria2X(t, obfs, obfs+` "shaping": {"spec": `+string(specJSON)+`}`)
	sent := relay.allDatagrams()
	require.Greater(t, len(sent), 2)
	largest := 0
	for _, d := range sent {
		largest = max(largest, len(d))
	}
	require.LessOrEqual(t, largest, 1232)
	require.Equal(t, 1232, len(sent[1]), "the Initial, under Salamander, fills the 1232 bytes")
}

// TestHysteria2XStockCompatibleShaping runs a hysteria2x client with
// glamour's Salamander spec against a stock hysteria2 inbound whose own
// Salamander obfs undoes it.
func TestHysteria2XStockCompatibleShaping(t *testing.T) {
	spec, err := glamour.BuiltinJSON("salamander-compat")
	require.NoError(t, err)
	specJSON, err := stdjson.Marshal(string(spec))
	require.NoError(t, err)
	relay := runHysteria2X(t, `"obfs": {"type": "salamander", "password": "obfs-pw"},`,
		`"shaping": {"spec": `+string(specJSON)+`, "key": "`+base64.StdEncoding.EncodeToString([]byte("obfs-pw"))+`"}`)
	first := relay.firstDatagrams(1)
	require.Len(t, first, 1)
	require.False(t, isQUICv1Initial(first[0]), "Salamander must hide the Initial")
}

// TestHysteria2XBadShapingDisablesOutbound starts a box whose hysteria2x
// outbound has a spec it can't run. The box starts, and the outbound
// refuses every dial rather than dial unshaped.
func TestHysteria2XBadShapingDisablesOutbound(t *testing.T) {
	boxCtx := box.BaseContext()
	spec, err := glamour.BuiltinJSON("initial-decoy")
	require.NoError(t, err)
	specJSON, err := stdjson.Marshal(string(spec))
	require.NoError(t, err)
	b := startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		return mustOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "panic"},
			"outbounds": [{"type": "hysteria2x", "tag": "hy", "server": "127.0.0.1", "server_port": %d,
				"password": "pw", "shaping": {"spec": %s, "key": "a2V5"},
				"tls": {"enabled": true, "server_name": "example.com", "insecure": true}}]
		}`, port("udp"), specJSON))
	})
	out, ok := b.Outbound().Outbound("hy")
	require.True(t, ok)
	_, err = out.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("127.0.0.1", 80))
	require.ErrorContains(t, err, "spec class engine")
	_, err = out.ListenPacket(context.Background(), M.ParseSocksaddrHostPort("127.0.0.1", 53))
	require.ErrorContains(t, err, "spec class engine")
}

// runHysteria2X starts a stock hysteria2 inbound, with serverExtra in its
// options, and a hysteria2x client, with clientExtra in its outbound's,
// through a recording relay, fetches a page through them, and returns the
// relay.
func runHysteria2X(t *testing.T, serverExtra, clientExtra string) *recordingUDPRelay {
	t.Helper()
	boxCtx := box.BaseContext()
	var serverPort, clientPort uint16
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		serverPort = port("udp")
		return mustOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [{"type": "hysteria2", "listen": "127.0.0.1", "listen_port": %d, %s
				"users": [{"password": "pw"}], "tls": {"enabled": true, "insecure": true}}],
			"outbounds": [{"type": "direct"}]
		}`, serverPort, serverExtra))
	})
	relay := startRecordingUDPRelay(t, serverPort)
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		clientPort = port("tcp")
		return mustOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [{"type": "hysteria2x", "server": "127.0.0.1", "server_port": %d,
				"password": "pw", %s,
				"tls": {"enabled": true, "server_name": "example.com", "insecure": true}}]
		}`, clientPort, relay.port, clientExtra))
	})

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "through hysteria2x")
	}))
	defer origin.Close()
	client := socks.NewClient(N.SystemDialer, M.ParseSocksaddrHostPort("127.0.0.1", clientPort), socks.Version5, "", "")
	hc := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return client.DialContext(ctx, network, M.ParseSocksaddr(addr))
		},
	}}
	resp, err := hc.Get(origin.URL)
	require.NoError(t, err, "stock hysteria2 server must accept the connection")
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, "through hysteria2x", string(body))
	return relay
}

// isQUICv1Initial reports whether b is a long-header QUIC v1 Initial padded to
// the RFC 9000 minimum.
func isQUICv1Initial(b []byte) bool {
	return len(b) >= 1200 && b[0]&0xf0 == 0xc0 &&
		b[1] == 0 && b[2] == 0 && b[3] == 0 && b[4] == 1
}

func mustOptions(ctx context.Context, t *testing.T, raw string) option.Options {
	t.Helper()
	opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(raw))
	require.NoError(t, err)
	return opts
}

// recordingUDPRelay forwards one client flow to the server and keeps a copy of
// every client-to-server datagram, in order.
type recordingUDPRelay struct {
	port uint16
	mu   sync.Mutex
	sent [][]byte
	// order logs each datagram's direction as it crossed the relay: true for
	// client-to-server.
	order []bool
}

func startRecordingUDPRelay(t *testing.T, serverPort uint16) *recordingUDPRelay {
	t.Helper()
	front, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	back, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(serverPort)})
	require.NoError(t, err)
	t.Cleanup(func() { front.Close(); back.Close() })

	r := &recordingUDPRelay{port: uint16(front.LocalAddr().(*net.UDPAddr).Port)}
	var clientAddr net.Addr
	var addrMu sync.Mutex
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := front.ReadFrom(buf)
			if err != nil {
				return
			}
			addrMu.Lock()
			clientAddr = addr
			addrMu.Unlock()
			r.mu.Lock()
			r.sent = append(r.sent, append([]byte(nil), buf[:n]...))
			r.order = append(r.order, true)
			r.mu.Unlock()
			_, _ = back.Write(buf[:n])
		}
	}()
	go func() {
		buf := make([]byte, 65535)
		for {
			n, err := back.Read(buf)
			if err != nil {
				return
			}
			r.mu.Lock()
			r.order = append(r.order, false)
			r.mu.Unlock()
			addrMu.Lock()
			addr := clientAddr
			addrMu.Unlock()
			if addr != nil {
				_, _ = front.WriteTo(buf[:n], addr)
			}
		}
	}()
	return r
}

func (r *recordingUDPRelay) allDatagrams() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent)
}

func (r *recordingUDPRelay) firstDatagrams(n int) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sent[:min(n, len(r.sent))]
}

// serverDatagramsBeforeClient counts server-to-client datagrams that crossed
// the relay before the client's nth datagram.
func (r *recordingUDPRelay) serverDatagramsBeforeClient(n int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	fromServer, fromClient := 0, 0
	for _, c := range r.order {
		if c {
			if fromClient++; fromClient == n {
				break
			}
		} else {
			fromServer++
		}
	}
	return fromServer
}
