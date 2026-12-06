//go:build with_quic

package e2e

import (
	"bytes"
	"cmp"
	"context"
	stdjson "encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/protocol/socks"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lbOption "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/quicinitial"
	boxTLS "github.com/sagernet/sing-box/common/tls"
)

// TestHysteria2XPreInitialJunk runs a hysteria2x client against a stock
// hysteria2 inbound through a UDP relay that records what the client puts on
// the wire. With pre_initial_junk the flow's first datagram must be the junk and
// the second the QUIC Initial, and the stock server must still accept the
// connection. Without it the first datagram must be the Initial.
func TestHysteria2XPreInitialJunk(t *testing.T) {
	for _, junk := range []bool{true, false} {
		t.Run(fmt.Sprintf("pre_initial_junk=%t", junk), func(t *testing.T) {
			boxCtx := box.BaseContext()
			var serverPort, clientPort uint16
			startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
				serverPort = port("udp")
				return mustOptions(boxCtx, t, fmt.Sprintf(`{
					"log": {"level": "error"},
					"inbounds": [{"type": "hysteria2", "listen": "127.0.0.1", "listen_port": %d,
						"users": [{"password": "pw"}], "tls": {"enabled": true, "insecure": true}}],
					"outbounds": [{"type": "direct"}]
				}`, serverPort))
			})
			relay := startRecordingUDPRelay(t, serverPort)
			startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
				clientPort = port("tcp")
				return mustOptions(boxCtx, t, fmt.Sprintf(`{
					"log": {"level": "error"},
					"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
					"outbounds": [{"type": "hysteria2x", "server": "127.0.0.1", "server_port": %d,
						"password": "pw", "pre_initial_junk": %t,
						"tls": {"enabled": true, "server_name": "example.com", "insecure": true}}]
				}`, clientPort, relay.port, junk))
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

			first := relay.firstDatagrams(2)
			require.Len(t, first, 2)
			if junk {
				require.GreaterOrEqual(t, len(first[0]), 8)
				require.LessOrEqual(t, len(first[0]), 64)
				require.NotZero(t, first[0][0]&0x80, "junk must carry the long-header bit")
				require.True(t, isQUICv1Initial(first[1]), "the Initial must follow the junk")
				require.Equal(t, 0, relay.serverDatagramsBeforeClient(2),
					"the server must stay silent until the client's Initial; a reply to the junk is a recognizable datagram on the flow")
			} else {
				require.True(t, isQUICv1Initial(first[0]), "without junk the Initial comes first")
			}
		})
	}
}

// TestHysteria2XInitialLayout runs a hysteria2x client with each initial_layout
// against a stock hysteria2 inbound. The server must accept the connection, and
// the first Initial on the wire must have the layout's shape.
func TestHysteria2XInitialLayout(t *testing.T) {
	checks := map[string]func(t *testing.T, datagram, payload []byte, initial *quicinitial.Initial){
		"padded_split": func(t *testing.T, _, payload []byte, initial *quicinitial.Initial) {
			require.Zero(t, payload[0], "the packet opens with padding")
			require.GreaterOrEqual(t, len(initial.Crypto), 2)
		},
		"decoy_crypto": func(t *testing.T, _, _ []byte, initial *quicinitial.Initial) {
			decoy := initial.Crypto[0]
			require.NotZero(t, decoy.Offset, "the first CRYPTO frame is not the start of the ClientHello")
			require.True(t, slices.ContainsFunc(initial.Crypto[1:], func(c quicinitial.Chunk) bool {
				return c.Offset <= decoy.Offset && decoy.End() <= c.End() &&
					bytes.Equal(decoy.Data, c.Data[decoy.Offset-c.Offset:][:len(decoy.Data)])
			}), "the decoy repeats real CRYPTO data at its true offset")
		},
		"reversed_split": func(t *testing.T, _, _ []byte, initial *quicinitial.Initial) {
			require.GreaterOrEqual(t, len(initial.Crypto), 2)
			require.True(t, slices.IsSortedFunc(initial.Crypto, func(a, b quicinitial.Chunk) int {
				return cmp.Compare(b.Offset, a.Offset)
			}), "CRYPTO frames run from the end of the ClientHello to its start")
		},
		"long_frame_type": func(t *testing.T, _, payload []byte, _ *quicinitial.Initial) {
			require.Equal(t, []byte{0x40, 0x06}, payload[:2], "the CRYPTO frame's type takes two bytes")
		},
		"long_length": func(t *testing.T, datagram, _ []byte, _ *quicinitial.Initial) {
			// Flags, version, then the two connection IDs and the token, each
			// behind its length; the Length field follows.
			pos := 5
			pos += 1 + int(datagram[pos])
			pos += 1 + int(datagram[pos])
			require.Less(t, datagram[pos], byte(0x40), "the test expects a one-byte token length")
			pos += 1 + int(datagram[pos])
			require.Equal(t, byte(3), datagram[pos]>>6, "Length is an 8-byte varint")
		},
	}
	require.Len(t, checks, len(quicinitial.Strategies), "every built-in layout needs a check here")
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			// With Chrome parrot mode quic-go's own Initial is a shuffle of
			// small frames. The layout must still connect on top of it; its
			// shape is checked on the plain Initial.
			hysteria2XGet(t, fmt.Sprintf(`"chrome_parrot": true, "initial_layout": %q`, name))
			relay := hysteria2XGet(t, fmt.Sprintf(`"initial_layout": %q`, name))
			for _, datagram := range relay.firstDatagrams(4) {
				initial, payload, err := quicinitial.Decode(datagram)
				require.NoError(t, err, "the client's first datagrams are Initials under its own keys")
				if len(initial.Crypto) > 0 {
					check(t, datagram, payload, initial)
					return
				}
			}
			t.Fatal("no Initial carried CRYPTO data")
		})
	}
}

// A layout written out in the config must do what it says, with no code in the
// client that knows it by name.
func TestHysteria2XInitialLayoutFromSpec(t *testing.T) {
	relay := hysteria2XGet(t, `"initial_layout": {
		"note": "PING first, then every CRYPTO frame with a two-byte type",
		"frames": [{"ping": 3}, {"crypto": {"type_size": 2}}]
	}`)
	_, payload, err := quicinitial.Decode(relay.firstDatagrams(1)[0])
	require.NoError(t, err)
	require.Equal(t, []byte{1, 1, 1, 0x40, 0x06}, payload[:5])
}

// Every layout in testdata/initial_layouts must be one this client applies and
// a stock hysteria2 server accepts. A layout found elsewhere, such as by a
// CircumVolve run, goes in that directory before it goes into anyone's config.
func TestHysteria2XInitialLayoutFiles(t *testing.T) {
	files, err := filepath.Glob("testdata/initial_layouts/*.json")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			require.NoError(t, err)
			// The client ignores what it doesn't understand. Here that is a
			// failure: a layout that isn't applied has not been tested.
			spec, err := quicinitial.ParseSpec(raw)
			require.NoError(t, err)
			strategy, err := spec.Compile()
			require.NoError(t, err)
			// A packet with room to spare, so a layout that changes nothing
			// can't pass for one that didn't fit.
			roomy := func() *quicinitial.Initial {
				return &quicinitial.Initial{
					Crypto:  []quicinitial.Chunk{{Data: make([]byte, 600)}},
					Padding: 500,
					Room:    64,
				}
			}
			// The layout must also survive the way a client loads its config,
			// which is not the way this test just read the file: sing-box's
			// loader drops empty objects, for one.
			loaded := mustOptions(box.BaseContext(), t, `{"outbounds": [{"type": "hysteria2x", "server": "127.0.0.1",
				"server_port": 1, "password": "pw", "initial_layout": `+string(raw)+`}]}`)
			layout := loaded.Outbounds[0].Options.(*lbOption.Hysteria2XOutboundOptions).InitialLayout
			require.NotNil(t, layout)
			loadedSpec, err := quicinitial.ParseSpec(layout.Raw)
			require.NoError(t, err)
			require.Equal(t, spec, loadedSpec, "the config loader must hand the client the layout in the file")
			_, err = layout.Strategy()
			require.NoError(t, err)

			packet := roomy()
			laidOut := [][]byte{strategy(packet)}
			if len(packet.Packets) > 0 {
				laidOut = packet.Packets
			}
			require.NotNil(t, laidOut[0], "the layout must fit an ordinary packet")
			require.NotEqual(t, [][]byte{quicinitial.Unchanged(roomy())}, laidOut, "the layout must change the packet")

			hysteria2XGet(t, `"initial_layout": `+string(raw))
			hysteria2XGet(t, `"chrome_parrot": true, "initial_layout": `+string(raw))
			hysteria2XGet(t, `"pre_initial_junk": true, "server_ports": [], "initial_layout": `+string(raw))
		})
	}
}

// A layout the client doesn't know, as a config written for a newer client may
// carry, must leave the connection working and the Initial as quic-go built it.
func TestHysteria2XIgnoresLayoutItCannotApply(t *testing.T) {
	for name, extra := range map[string]string{
		"unknown name":  `"initial_layout": "no_such_layout"`,
		"newer version": `"initial_layout": {"version": 99, "frames": [{"ping": 3}]}`,
		"unknown item":  `"initial_layout": {"frames": [{"ping": 3}, {"not_yet_invented": true}]}`,
		// Each of these must cost the layout and nothing else: a config that
		// failed to load over one would take every outbound down with it.
		"unknown field in an item": `"initial_layout": {"frames": [{"crypto": {"count": 1, "not_yet_invented": 2}}]}`,
		"unknown field beside one": `"initial_layout": {"frames": [{"ping": 3, "not_yet_invented": 2}]}`,
		"unknown top-level field":  `"initial_layout": {"not_yet_invented": true, "frames": [{"ping": 3}]}`,
		"unknown split field":      `"initial_layout": {"split": {"at": "sni_mid", "not_yet_invented": 3}, "frames": [{"ping": 3}]}`,
		"wrong type for a field":   `"initial_layout": {"order": 5, "frames": [{"ping": 3}]}`,
		"neither name nor object":  `"initial_layout": true`,
	} {
		t.Run(name, func(t *testing.T) {
			relay := hysteria2XGet(t, extra)
			_, payload, err := quicinitial.Decode(relay.firstDatagrams(1)[0])
			require.NoError(t, err)
			require.Equal(t, byte(0x06), payload[0], "quic-go's own Initial opens with a CRYPTO frame")
		})
	}
}

func TestHysteria2XInitialLayoutRejectsBadConfig(t *testing.T) {
	for name, extra := range map[string]string{
		"with obfs": `"initial_layout": "padded_split", "obfs": {"type": "salamander", "password": "x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			boxCtx := box.BaseContext()
			b, err := sbox.New(sbox.Options{Context: boxCtx, Options: mustOptions(boxCtx, t, fmt.Sprintf(`{
				"log": {"level": "error"},
				"outbounds": [{"type": "hysteria2x", "server": "127.0.0.1", "server_port": 443,
					"password": "pw", %s,
					"tls": {"enabled": true, "server_name": "example.com", "insecure": true}}]
			}`, extra))})
			if err == nil {
				b.Close()
			}
			require.ErrorContains(t, err, "initial_layout")
		})
	}
}

// A layout can split an Initial packet in two. The server acknowledges packet
// numbers the client's QUIC stack never issued, so this only works if those
// acknowledgements are translated on the way back.
func TestHysteria2XInitialLayoutSplitsPackets(t *testing.T) {
	const cut = `"split": {"at": "sni_mid"}, "order": "ascending",
		"frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]`

	relay := hysteria2XGet(t, `"initial_layout": {`+cut+`}`)
	var decoder quicinitial.Decoder
	var numbers []uint64
	for _, datagram := range relay.firstDatagrams(3) {
		initial, _, err := decoder.Decode(datagram)
		require.NoError(t, err, "the flight opens with three Initial datagrams where quic-go sends two")
		require.GreaterOrEqual(t, len(datagram), 1200)
		numbers = append(numbers, initial.PacketNumber)
	}
	require.Equal(t, []uint64{0, 1, 2}, numbers)

	relay = hysteria2XGet(t, `"initial_layout": {"coalesce": true, `+cut+`}`)
	datagram := relay.firstDatagrams(1)[0]
	packets, err := new(quicinitial.Decoder).DecodeAll(datagram)
	require.NoError(t, err)
	require.Len(t, packets, 2, "two Initial packets share the datagram")
	require.Equal(t, uint64(0), packets[0].PacketNumber)
	require.Equal(t, uint64(1), packets[1].PacketNumber)
}

// clientHello puts together the CRYPTO stream of the client's first Initial
// packets, as a middlebox that reassembles across packets would.
func (r *recordingUDPRelay) clientHello(t *testing.T) []byte {
	t.Helper()
	var (
		decoder quicinitial.Decoder
		stream  []byte
	)
	for _, datagram := range r.firstDatagrams(6) {
		packets, _ := decoder.DecodeAll(datagram)
		for _, packet := range packets {
			for _, chunk := range packet.Crypto {
				if need := int(chunk.End()); need > len(stream) {
					stream = append(stream, make([]byte, need-len(stream))...)
				}
				copy(stream[chunk.Offset:], chunk.Data)
			}
		}
	}
	require.NotEmpty(t, stream)
	return stream
}

// What the ClientHello says is set in the outbound's tls options, which
// hysteria2x takes as hysteria2 does. These are the ones that change what a
// censor reading the server name sees, and they need no code here: the test is
// that they reach the wire and work together with a layout.
func TestHysteria2XClientHelloOptions(t *testing.T) {
	const layout = `"initial_layout": "reversed_split"`
	name := func(hello []byte) string {
		span, ok := quicinitial.FindSNI(hello)
		require.True(t, ok)
		return string(hello[span.Start:span.End])
	}

	t.Run("server name case", func(t *testing.T) {
		hello := hysteria2XGetTLS(t, layout, `"server_name": "eXaMpLe.CoM"`, "").clientHello(t)
		require.Equal(t, "eXaMpLe.CoM", name(hello), "the name goes out as it is written")
	})

	t.Run("key shares", func(t *testing.T) {
		// Go offers a post-quantum key share by default, which makes the
		// ClientHello too big for one packet. Without it the hello fits.
		large := hysteria2XGetTLS(t, layout, `"server_name": "example.com"`, "").clientHello(t)
		small := hysteria2XGetTLS(t, layout, `"server_name": "example.com", "curve_preferences": ["X25519"]`, "").clientHello(t)
		require.Greater(t, len(large), 1200)
		require.Less(t, len(small), 600)
	})

	t.Run("encrypted client hello", func(t *testing.T) {
		config, key, err := boxTLS.ECHKeygenDefault("public.example")
		require.NoError(t, err)
		lines := func(pem string) string {
			out, err := stdjson.Marshal(strings.Split(strings.TrimSpace(pem), "\n"))
			require.NoError(t, err)
			return string(out)
		}
		hello := hysteria2XGetTLS(t, layout,
			`"server_name": "example.com", "ech": {"enabled": true, "config": `+lines(config)+`}`,
			`"ech": {"enabled": true, "key": `+lines(key)+`}`).clientHello(t)
		require.Equal(t, "public.example", name(hello), "the outer hello names the ECH provider")
		require.NotContains(t, string(hello), "example.com", "the real name is only in the encrypted hello")
	})
}

// A layout that makes frames bigger must not push a datagram past what a
// server reads. At the largest initial_packet_size there is no room to grow,
// so the layout is skipped for the full packets and the connection still works.
func TestHysteria2XInitialLayoutKeepsDatagramsReadable(t *testing.T) {
	for _, layout := range []string{
		`{"length_size": 8, "frames": [{"crypto": {"type_size": 8, "offset_size": 8, "length_size": 8}}]}`,
		`{"coalesce": true, "split": {"every": 40}, "frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]}`,
	} {
		relay := hysteria2XGet(t, `"initial_packet_size": 1452, "initial_layout": `+layout)
		for _, datagram := range relay.firstDatagrams(6) {
			require.LessOrEqual(t, len(datagram), 1452)
		}
	}
}

// A layout may grow a datagram by up to 64 bytes. A smaller
// initial_packet_size keeps the grown datagram within the usual 1280.
func TestHysteria2XInitialLayoutWithinDefaultSize(t *testing.T) {
	relay := hysteria2XGet(t, `"initial_packet_size": 1216, "initial_layout": "decoy_crypto"`)
	grown := false
	for _, datagram := range relay.firstDatagrams(4) {
		require.LessOrEqual(t, len(datagram), 1280)
		grown = grown || len(datagram) > 1216
	}
	require.True(t, grown, "the layout used the room it was given")
}

// TestHysteria2XPassesHysteria2Options checks options hysteria2x shares with
// the stock outbound reach the QUIC stack: the Initial's size follows
// initial_packet_size and Chrome parrot mode, and the junk follows its spec.
func TestHysteria2XPassesHysteria2Options(t *testing.T) {
	first := func(extra string) []byte {
		return hysteria2XGet(t, extra).firstDatagrams(1)[0]
	}
	require.Len(t, first(`"disable_chrome_parrot": false`), 1280, "Chrome parrot mode is off unless asked for")
	require.Len(t, first(`"chrome_parrot": true`), 1250)
	require.Len(t, first(`"initial_packet_size": 1350`), 1350)

	relay := hysteria2XGet(t, `"pre_initial_junk": {"count": 3, "min": 100, "max": 120}`)
	datagrams := relay.firstDatagrams(4)
	require.Len(t, datagrams, 4)
	for _, junk := range datagrams[:3] {
		require.GreaterOrEqual(t, len(junk), 100)
		require.LessOrEqual(t, len(junk), 120)
	}
	require.True(t, isQUICv1Initial(datagrams[3]), "the Initial follows the junk")
	require.Equal(t, 0, relay.serverDatagramsBeforeClient(4), "the server must not answer junk")
}

// hysteria2XGet fetches a page through a hysteria2x client and a stock
// hysteria2 inbound, and returns the relay that recorded the client's
// datagrams. clientExtra is JSON for the outbound's hysteria2x options.
func hysteria2XGet(t *testing.T, clientExtra string) *recordingUDPRelay {
	t.Helper()
	return hysteria2XGetTLS(t, clientExtra, `"server_name": "example.com"`, "")
}

// hysteria2XGetTLS is hysteria2XGet with the client's and the server's tls
// options given, each a list of JSON members or empty.
func hysteria2XGetTLS(t *testing.T, clientExtra, clientTLS, serverTLS string) *recordingUDPRelay {
	t.Helper()
	member := func(s string) string {
		if s == "" {
			return ""
		}
		return ", " + s
	}
	boxCtx := box.BaseContext()
	var serverPort, clientPort uint16
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		serverPort = port("udp")
		return mustOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [{"type": "hysteria2", "listen": "127.0.0.1", "listen_port": %d,
				"users": [{"password": "pw"}], "tls": {"enabled": true, "insecure": true%s}}],
			"outbounds": [{"type": "direct"}]
		}`, serverPort, member(serverTLS)))
	})
	relay := startRecordingUDPRelay(t, serverPort)
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		clientPort = port("tcp")
		return mustOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [{"type": "hysteria2x", "server": "127.0.0.1", "server_port": %d,
				"password": "pw"%s,
				"tls": {"enabled": true, "insecure": true%s}}]
		}`, clientPort, relay.port, member(clientExtra), member(clientTLS)))
	})

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "through hysteria2x")
	}))
	t.Cleanup(origin.Close)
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
