package quicinitial

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sagernet/quic-go"
	"github.com/stretchr/testify/require"
)

const testServerName = "blocked.example.com"

// rewritingPacketConn applies a Rewriter to what a QUIC client sends, and
// keeps both versions of every datagram that carried an Initial packet.
type rewritingPacketConn struct {
	net.PacketConn
	rewriter *Rewriter

	mu       sync.Mutex
	original [][]byte
	sent     [][]byte
}

func (c *rewritingPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	out := c.rewriter.Outgoing(b)
	if _, err := parseHeader(b); err == nil {
		c.mu.Lock()
		c.original = append(c.original, bytes.Clone(b))
		for _, datagram := range out {
			c.sent = append(c.sent, bytes.Clone(datagram))
		}
		c.mu.Unlock()
	}
	for _, datagram := range out {
		if _, err := c.PacketConn.WriteTo(datagram, addr); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (c *rewritingPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := c.PacketConn.ReadFrom(b)
	if err == nil {
		n = copy(b, c.rewriter.Incoming(b[:n]))
	}
	return n, addr, err
}

func testTLSConfig(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: testServerName},
		DNSNames:     []string{testServerName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	server = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"test"},
	}
	client = &tls.Config{RootCAs: pool, ServerName: testServerName, NextProtos: []string{"test"}}
	return server, client
}

// handshake runs a real QUIC handshake and an echo over one stream, with the
// client's datagrams passed through strategy. It returns the client's socket
// wrapper, which holds the Initial datagrams as built and as sent.
func handshake(t *testing.T, strategy Strategy) (*rewritingPacketConn, error) {
	t.Helper()
	serverTLS, clientTLS := testTLSConfig(t)
	listener, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		conn, err := listener.Accept(context.Background())
		if err != nil {
			return
		}
		stream, err := conn.AcceptStream(context.Background())
		if err != nil {
			return
		}
		_, _ = io.Copy(stream, stream)
		_ = stream.Close()
	}()

	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer udp.Close()
	pc := &rewritingPacketConn{PacketConn: udp, rewriter: NewRewriter(strategy)}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.Dial(ctx, pc, listener.Addr(), clientTLS, &quic.Config{HandshakeIdleTimeout: 3 * time.Second})
	if err != nil {
		return pc, err
	}
	defer conn.CloseWithError(0, "")
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return pc, err
	}
	message := []byte("the handshake survived")
	if _, err := stream.Write(message); err != nil {
		return pc, err
	}
	_ = stream.Close()
	echoed, err := io.ReadAll(stream)
	if err != nil {
		return pc, err
	}
	require.Equal(t, message, echoed)
	return pc, nil
}

// decode opens the Initial packet at the start of a client datagram.
func decode(t *testing.T, keys **keys, datagram []byte) (*Initial, []byte) {
	t.Helper()
	h, err := parseHeader(datagram)
	require.NoError(t, err)
	var pkt *packet
	if *keys != nil {
		pkt, err = (*keys).open(datagram, h)
	}
	if *keys == nil || err != nil {
		*keys, err = deriveClientKeys(h.dcid)
		require.NoError(t, err)
		pkt, err = (*keys).open(datagram, h)
		require.NoError(t, err)
	}
	initial, err := parseFrames(pkt.payload)
	require.NoError(t, err)
	return initial, pkt.payload
}

// cryptoStream reassembles the CRYPTO stream carried by client datagrams.
func cryptoStream(t *testing.T, datagrams [][]byte) []byte {
	t.Helper()
	var (
		k      *keys
		stream []byte
	)
	for _, d := range datagrams {
		initial, _ := decode(t, &k, d)
		for _, c := range initial.Crypto {
			if int(c.End()) > len(stream) {
				stream = append(stream, make([]byte, int(c.End())-len(stream))...)
			}
			copy(stream[c.Offset:], c.Data)
		}
	}
	return stream
}

func TestStrategiesCompleteHandshake(t *testing.T) {
	for name, strategy := range Strategies {
		t.Run(name, func(t *testing.T) {
			pc, err := handshake(t, strategy)
			require.NoError(t, err)
			require.NotEmpty(t, pc.sent)
			require.NotEqual(t, pc.original[0], pc.sent[0], "the first Initial should have been re-framed")
			require.Equal(t, cryptoStream(t, pc.original), cryptoStream(t, pc.sent),
				"the server must reassemble the ClientHello the client wrote")
			for i, d := range pc.sent {
				require.GreaterOrEqual(t, len(d), len(pc.original[i]), "an Initial must not shrink")
				require.LessOrEqual(t, len(d), len(pc.original[i])+maxGrowth)
			}
		})
	}
}

func TestUnchangedCompletesHandshake(t *testing.T) {
	_, err := handshake(t, Unchanged)
	require.NoError(t, err)
}

// firstCryptoPacket returns the first sent Initial that carries CRYPTO data,
// decoded, with the SNI span the test's ClientHello has.
func firstCryptoPacket(t *testing.T, pc *rewritingPacketConn) (*Initial, []byte, Span) {
	t.Helper()
	span, result := locateSNI(cryptoStream(t, pc.original))
	require.Equal(t, sniFound, result)
	var k *keys
	for _, d := range pc.sent {
		initial, payload := decode(t, &k, d)
		if len(initial.Crypto) > 0 {
			return initial, payload, span
		}
	}
	t.Fatal("no Initial carried CRYPTO data")
	return nil, nil, Span{}
}

func TestLocateSNIFindsServerName(t *testing.T) {
	pc, err := handshake(t, Unchanged)
	require.NoError(t, err)
	stream := cryptoStream(t, pc.original)
	span, result := locateSNI(stream)
	require.Equal(t, sniFound, result)
	require.Equal(t, testServerName, string(stream[span.Start:span.End]))
}

func TestPaddedSplitLayout(t *testing.T) {
	pc, err := handshake(t, Strategies["padded_split"])
	require.NoError(t, err)
	initial, payload, sni := firstCryptoPacket(t, pc)
	require.Equal(t, byte(framePadding), payload[0], "the packet opens with padding")
	for _, c := range initial.Crypto {
		require.False(t, c.Offset <= sni.Start && sni.End <= c.End(), "no CRYPTO frame holds the whole server name")
	}
}

func TestDecoyCryptoLayout(t *testing.T) {
	pc, err := handshake(t, Strategies["decoy_crypto"])
	require.NoError(t, err)
	initial, payload, _ := firstCryptoPacket(t, pc)
	require.Equal(t, byte(frameCrypto), payload[0])
	decoy := initial.Crypto[0]
	require.NotZero(t, decoy.Offset, "the first CRYPTO frame is not the start of the ClientHello")
	require.GreaterOrEqual(t, len(decoy.Data), minDecoy)
	require.True(t, slices.ContainsFunc(initial.Crypto[1:], func(c Chunk) bool {
		return c.Offset <= decoy.Offset && decoy.End() <= c.End() &&
			bytes.Equal(decoy.Data, c.Data[decoy.Offset-c.Offset:][:len(decoy.Data)])
	}), "the decoy repeats real CRYPTO data at its true offset")
}

func TestReversedSplitLayout(t *testing.T) {
	pc, err := handshake(t, Strategies["reversed_split"])
	require.NoError(t, err)
	initial, _, sni := firstCryptoPacket(t, pc)
	require.NotZero(t, initial.Crypto[0].Offset)
	for _, c := range initial.Crypto {
		require.False(t, c.Offset <= sni.Start && sni.End <= c.End(), "no CRYPTO frame holds the whole server name")
	}
}

func TestLongLengthLayout(t *testing.T) {
	pc, err := handshake(t, Strategies["long_length"])
	require.NoError(t, err)
	h, err := parseHeader(pc.sent[0])
	require.NoError(t, err)
	require.Equal(t, 8, h.lengthSize)
}

func TestLongFrameTypeLayout(t *testing.T) {
	pc, err := handshake(t, Strategies["long_frame_type"])
	require.NoError(t, err)
	_, payload, _ := firstCryptoPacket(t, pc)
	require.Equal(t, []byte{0x40, frameCrypto}, payload[:2], "the CRYPTO frame's type takes two bytes")
}

// The layouts below are CircumVolve's originals. They are here to record why
// the built-in strategies differ from them: a quic-go server, which is what a
// hysteria2 server runs, ends the handshake on each.

func TestOriginalBogusCryptoBreaksHandshake(t *testing.T) {
	_, err := handshake(t, func(p *Initial) []byte {
		if len(p.Crypto) == 0 {
			return nil
		}
		b := AppendCrypto(nil, 4096, make([]byte, 128))
		for _, c := range p.Crypto {
			b = AppendCrypto(b, c.Offset, c.Data)
		}
		return b
	})
	require.Error(t, err)
}

func TestOriginalAckPrefixBreaksHandshake(t *testing.T) {
	_, err := handshake(t, func(p *Initial) []byte {
		if len(p.Crypto) == 0 {
			return nil
		}
		b := AppendPadding(nil, 16)
		b = append(b, frameAck)
		for _, v := range []uint64{10_000_000, 0, 1, 0, 2, 0} {
			b = AppendVarint(b, v)
		}
		for _, c := range p.Crypto {
			b = AppendCrypto(b, c.Offset, c.Data)
		}
		return b
	})
	require.Error(t, err)
}

func TestRewriteLeavesOtherTrafficAlone(t *testing.T) {
	r := NewRewriter(Strategies["padded_split"])
	for _, datagram := range [][]byte{
		nil,
		{0x40, 1, 2, 3},                  // short header
		bytes.Repeat([]byte{0xc0}, 1200), // long header, unknown version
		append([]byte{0xc0, 0, 0, 0, 1}, bytes.Repeat([]byte{0}, 1195)...), // Initial that doesn't decrypt
	} {
		require.Equal(t, datagram, r.Rewrite(datagram))
	}
}

func TestRewriteSurvivesPanickingStrategy(t *testing.T) {
	_, err := handshake(t, func(*Initial) []byte { panic("generated code") })
	require.NoError(t, err)
}

func compile(t *testing.T, raw string) (Strategy, error) {
	t.Helper()
	var spec Spec
	require.NoError(t, json.Unmarshal([]byte(raw), &spec))
	return spec.Compile()
}

// A layout that arrives as JSON must work like a built-in one. This one uses
// what the built-ins don't: fixed-size pieces, a shuffle, PING frames and raw
// bytes (a PADDING frame whose type is written in two bytes).
func TestSpecFromJSONCompletesHandshake(t *testing.T) {
	strategy, err := compile(t, `{
		"version": 1,
		"note": "made up for the test",
		"split": {"at": "sni_mid", "every": 300},
		"order": "shuffle",
		"frames": [
			{"ping": 2},
			{"raw": "4000"},
			{"crypto": {"count": 2, "offset_size": 8, "length_size": 4}},
			{"padding": {"min": 10, "max": 30}},
			{"other": true},
			{"crypto": {"type_size": 2}}
		]
	}`)
	require.NoError(t, err)
	pc, err := handshake(t, strategy)
	require.NoError(t, err)
	require.Equal(t, cryptoStream(t, pc.original), cryptoStream(t, pc.sent))
	_, payload, _ := firstCryptoPacket(t, pc)
	require.Equal(t, []byte{framePing, framePing, 0x40, 0x00, frameCrypto}, payload[:5])
}

// A layout that names no CRYPTO pieces, or too few, still sends them all.
func TestSpecNeverDropsCryptoData(t *testing.T) {
	for _, raw := range []string{
		`{"frames": [{"padding": {"min": 20}}]}`,
		`{"split": {"every": 200}, "frames": [{"crypto": {"count": 1}}, {"ping": 1}]}`,
	} {
		strategy, err := compile(t, raw)
		require.NoError(t, err)
		pc, err := handshake(t, strategy)
		require.NoError(t, err, raw)
		require.Equal(t, cryptoStream(t, pc.original), cryptoStream(t, pc.sent), raw)
	}
}

// A layout that doesn't fit goes out as the packet the client built.
func TestSpecThatDoesNotFitLeavesPacketAlone(t *testing.T) {
	strategy, err := compile(t, `{"split": {"every": 1}}`)
	require.NoError(t, err)
	pc, err := handshake(t, strategy)
	require.NoError(t, err)
	require.Equal(t, pc.original[0], pc.sent[0])
}

func TestSpecRejectsWhatItDoesNotUnderstand(t *testing.T) {
	for name, raw := range map[string]string{
		"newer version":     `{"version": 2}`,
		"unknown order":     `{"order": "spiral"}`,
		"unknown split":     `{"split": {"at": "alpn"}}`,
		"unknown item":      `{"frames": [{"datagram": 1}]}`,
		"two kinds in item": `{"frames": [{"ping": 1, "other": true}]}`,
		"bad varint size":   `{"frames": [{"crypto": {"type_size": 3}}]}`,
		"bad length size":   `{"length_size": 1}`,
		"bad hex":           `{"frames": [{"raw": "zz"}]}`,
		"huge padding":      `{"frames": [{"padding": {"min": 100000}}]}`,
	} {
		_, err := compile(t, raw)
		require.Error(t, err, name)
	}
}

// A layout that splits a packet puts packet numbers on the wire the client's
// QUIC stack never issued. The handshake only completes if the server's ACKs
// for them are translated back.
func TestSpecSplitsPacketAcrossDatagrams(t *testing.T) {
	strategy, err := compile(t, `{
		"split": {"at": "sni_mid"},
		"order": "ascending",
		"frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]
	}`)
	require.NoError(t, err)
	pc, err := handshake(t, strategy)
	require.NoError(t, err)
	require.Greater(t, len(pc.sent), len(pc.original), "a packet was split in two datagrams")
	require.Equal(t, cryptoStream(t, pc.original), cryptoStream(t, pc.sent))
	for _, d := range pc.sent {
		require.GreaterOrEqual(t, len(d), 1200, "a datagram with an Initial packet must be 1200 bytes or more")
	}
	// Wire packet numbers run on without gaps or repeats.
	var decoder Decoder
	for i, d := range pc.sent {
		initial, _, err := decoder.Decode(d)
		require.NoError(t, err)
		require.Equal(t, uint64(i), initial.PacketNumber)
	}
}

func TestSpecCoalescesSplitPackets(t *testing.T) {
	strategy, err := compile(t, `{
		"coalesce": true,
		"frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]
	}`)
	require.NoError(t, err)
	pc, err := handshake(t, strategy)
	require.NoError(t, err)
	require.Len(t, pc.sent, len(pc.original), "coalesced packets share the original's datagram")
	first, err := parseHeader(pc.sent[0])
	require.NoError(t, err)
	_, err = parseHeader(pc.sent[0][first.end:])
	require.NoError(t, err, "a second Initial packet follows the first in the datagram")
}

func TestTranslateAck(t *testing.T) {
	var n numbering
	n.assign(0, 2) // wire 0, 1
	n.assign(1, 1) // wire 2
	n.assign(3, 2) // wire 3, 4
	ack := func(largest, first uint64, ranges ...uint64) []byte {
		b := []byte{frameAck}
		for _, v := range append([]uint64{largest, 7, uint64(len(ranges) / 2), first}, ranges...) {
			b = AppendVarint(b, v)
		}
		return b
	}
	// Wire 0 alone covers no whole packet of the stack's.
	out, ok := n.translate(ack(0, 0))
	require.True(t, ok)
	require.Empty(t, out)
	// Wire 4 and 2 (with 0 from before): the stack's packet 1 only.
	out, ok = n.translate(append([]byte{framePing}, ack(4, 0, 0, 0)...))
	require.True(t, ok)
	require.Equal(t, append([]byte{framePing}, ack(1, 0)...), out)
	// Everything: the stack's 3, then 1 and 0, with its own gap at 2.
	out, ok = n.translate(ack(4, 4))
	require.True(t, ok)
	require.Equal(t, ack(3, 0, 0, 1), out)
	_, ok = n.translate([]byte{0x1e})
	require.False(t, ok, "a frame it doesn't know")
}

// An item of defaults is written true, because configuration loaders drop the
// empty object and leave an item that names nothing.
func TestSpecDefaultItems(t *testing.T) {
	var fromTrue, fromEmpty Spec
	require.NoError(t, json.Unmarshal([]byte(`{"frames": [{"decoy": true}, {"padding": true}, {"crypto": true}]}`), &fromTrue))
	require.NoError(t, json.Unmarshal([]byte(`{"frames": [{"decoy": {}}, {"padding": {}}, {"crypto": {}}]}`), &fromEmpty))
	require.Equal(t, fromTrue, fromEmpty)
	_, err := fromTrue.Compile()
	require.NoError(t, err)

	out, err := json.Marshal(fromTrue)
	require.NoError(t, err)
	require.JSONEq(t, `{"frames": [{"decoy": true}, {"padding": true}, {"crypto": true}]}`, string(out))

	var dropped Spec
	require.NoError(t, json.Unmarshal([]byte(`{"frames": [{}]}`), &dropped))
	_, err = dropped.Compile()
	require.ErrorContains(t, err, `{"crypto": true}`)

	require.Error(t, json.Unmarshal([]byte(`{"frames": [{"crypto": {"count": 1, "colour": 2}}]}`), new(Spec)))
	require.Error(t, json.Unmarshal([]byte(`{"frames": [{"crypto": false}]}`), new(Spec)))
}

// A layout is read strictly at every level, so a field from a newer client
// costs the whole layout and never half of it.
func TestParseSpecRejectsUnknownFields(t *testing.T) {
	_, err := ParseSpec([]byte(`{"coalesce": true, "split": {"at": "sni_mid"}, "frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]}`))
	require.NoError(t, err)
	for _, raw := range []string{
		`{"coalese": true}`,
		`{"split": {"at": "sni_mid", "jitter": 3}}`,
		`{"frames": [{"ping": 3, "repeat": 2}]}`,
		`{"frames": [{"crypto": {"count": 1, "future": 2}}]}`,
		`{"order": 5}`,
		`true`,
		`null`,
		`{"frames": [{"ping": 3}]} {"not_yet_invented": 1}`,
		`{"frames": [{"ping": 3}]} }`,
		`{"frames": [{"ping": 3}]} ]`,
	} {
		_, err := ParseSpec([]byte(raw))
		require.Error(t, err, raw)
	}
}

// A longer Length field and padding that fills the packet draw on the same
// allowance. Counted apart, the layout came out a few bytes too big and the
// packet went out unchanged.
func TestSpecLengthSizeWithFillingPadding(t *testing.T) {
	for _, size := range []int{4, 8} {
		strategy, err := compile(t, fmt.Sprintf(`{"length_size": %d, "frames": [{"padding": {"min": 400}}, {"crypto": true}]}`, size))
		require.NoError(t, err)
		pc, err := handshake(t, strategy)
		require.NoError(t, err)
		_, payload, err := Decode(pc.sent[0])
		require.NoError(t, err)
		require.Equal(t, byte(framePadding), payload[0], "the layout was applied")
		h, err := parseHeader(pc.sent[0])
		require.NoError(t, err)
		require.Equal(t, size, h.lengthSize)
	}
}

// A decoy takes whatever room is left, and its header is a byte longer once
// it carries 64 bytes or more. It must still fit, whatever the room.
func TestSpecDecoyFitsAnyRoom(t *testing.T) {
	strategy := Strategies["decoy_crypto"]
	for padding := range 140 {
		applied := 0
		for range 40 {
			p := &Initial{Crypto: []Chunk{{Data: make([]byte, 900)}}, Padding: padding}
			if out := strategy(p); out != nil {
				require.LessOrEqual(t, len(out), p.Size())
				applied++
			}
		}
		require.Equal(t, 40, applied, "room %d", padding)
	}
	// With only a maximum given, the decoy never exceeds it.
	capped, err := compile(t, `{"frames": [{"decoy": {"max": 50}}, {"crypto": true}]}`)
	require.NoError(t, err)
	for range 400 {
		p := &Initial{Crypto: []Chunk{{Data: make([]byte, 600)}}, Padding: 300}
		initial, err := parseFrames(capped(p))
		require.NoError(t, err)
		// A pick of zero leaves the decoy out, and the real frame comes first.
		if len(initial.Crypto) == 2 {
			require.LessOrEqual(t, len(initial.Crypto[0].Data), 50)
		}
	}
}

// Sockets that carry one connection share a Rewriter, and a Rewriter that has
// seen one connection starts over for the next.
func TestRewriterStartsOverForANewConnection(t *testing.T) {
	strategy, err := compile(t, `{"frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]}`)
	require.NoError(t, err)
	first, err := handshake(t, func(*Initial) []byte { return nil })
	require.NoError(t, err)
	second, err := handshake(t, func(*Initial) []byte { return nil })
	require.NoError(t, err)

	rewriter := NewRewriter(strategy)
	for _, original := range [][]byte{first.original[0], second.original[0]} {
		out := rewriter.Outgoing(bytes.Clone(original))
		require.Len(t, out, 2)
		var decoder Decoder
		for want, datagram := range out {
			initial, _, err := decoder.Decode(datagram)
			require.NoError(t, err)
			require.Equal(t, uint64(want), initial.PacketNumber)
		}
	}
}

// A QUIC stack given a bare UDP socket sends on its file descriptor and
// skips the socket's Write. The wrapper must stand in the way of that.
func TestWrapIsNotBypassedOnARealSocket(t *testing.T) {
	serverTLS, clientTLS := testTLSConfig(t)
	listener, err := quic.ListenAddr("127.0.0.1:0", serverTLS, nil)
	require.NoError(t, err)
	defer listener.Close()
	udp, err := net.DialUDP("udp", nil, listener.Addr().(*net.UDPAddr))
	require.NoError(t, err)
	defer udp.Close()

	var calls atomic.Int32
	wrapped := Wrap(udp, NewRewriter(func(*Initial) []byte {
		calls.Add(1)
		return nil
	}))
	_, exposed := net.Conn(wrapped).(syscall.Conn)
	require.False(t, exposed)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.DialConn(ctx, wrapped, clientTLS, &quic.Config{HandshakeIdleTimeout: 3 * time.Second})
	require.NoError(t, err)
	defer conn.CloseWithError(0, "")
	require.Positive(t, calls.Load(), "the layout saw the Initial packets")
}

// An Initial left over from one connection must not disturb another that
// shares the Rewriter.
func TestRewriterKeepsConnectionsApart(t *testing.T) {
	strategy, err := compile(t, `{"frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]}`)
	require.NoError(t, err)
	noop := func(*Initial) []byte { return nil }
	a, err := handshake(t, noop)
	require.NoError(t, err)
	b, err := handshake(t, noop)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(b.original), 2)

	numbers := func(datagrams [][]byte) (out []uint64) {
		var decoder Decoder
		for _, datagram := range datagrams {
			initial, _, err := decoder.Decode(datagram)
			require.NoError(t, err)
			out = append(out, initial.PacketNumber)
		}
		return out
	}
	rewriter := NewRewriter(strategy)
	require.Equal(t, []uint64{0, 1}, numbers(rewriter.Outgoing(bytes.Clone(b.original[0]))))
	// A straggler from connection a, then b carries on where it was.
	rewriter.Outgoing(bytes.Clone(a.original[0]))
	next := numbers(rewriter.Outgoing(bytes.Clone(b.original[1])))
	require.Equal(t, uint64(2), next[0])
}

// A longer Length field in a datagram that can't grow is paid for out of the
// packet's padding.
func TestSpecLengthSizeInAFullSizeDatagram(t *testing.T) {
	strategy, err := compile(t, `{"length_size": 4, "frames": [{"crypto": true}]}`)
	require.NoError(t, err)
	original := sealTestInitial(t, AppendCrypto(nil, 0, make([]byte, 300)), maxDatagram)
	out := NewRewriter(strategy).Outgoing(bytes.Clone(original))
	require.Len(t, out, 1)
	require.Len(t, out[0], maxDatagram)
	h, err := parseHeader(out[0])
	require.NoError(t, err)
	require.Equal(t, 4, h.lengthSize)
}

// sealTestInitial returns a client Initial packet that carries frames, padded
// to fill a datagram of the given size.
func sealTestInitial(t *testing.T, frames []byte, size int) []byte {
	t.Helper()
	pc, err := handshake(t, func(*Initial) []byte { return nil })
	require.NoError(t, err)
	template := pc.original[0]
	h, err := parseHeader(template)
	require.NoError(t, err)
	k, _, err := deriveKeys(h.dcid)
	require.NoError(t, err)
	pkt, err := k.open(template, h)
	require.NoError(t, err)
	payload := AppendPadding(frames, len(pkt.payload)+size-h.end-len(frames))
	sealed := k.seal(template, pkt, payload, h.lengthSize)
	require.Len(t, sealed, size)
	return sealed
}

// A packet too small to give up bytes for a longer Length field is left alone.
func TestSpecLengthSizeLeavesATinyPacketAlone(t *testing.T) {
	// A PING and a little padding, ahead of the rest of a full-size datagram.
	tiny := sealTestInitial(t, []byte{framePing}, 60)
	original := append(tiny, make([]byte, maxDatagram-len(tiny))...)
	out := NewRewriter(Strategies["long_length"]).Outgoing(bytes.Clone(original))
	require.Equal(t, [][]byte{original}, out)
}

// The connection dropped when a Rewriter follows too many is the one idle
// longest, not the one that started first.
func TestRewriterKeepsTheConnectionInUse(t *testing.T) {
	strategy, err := compile(t, `{"frames": [{"crypto": {"count": 1}}, {"new_packet": true}, {"crypto": true}]}`)
	require.NoError(t, err)
	noop := func(*Initial) []byte { return nil }
	live, err := handshake(t, noop)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(live.original), 2)
	rewriter := NewRewriter(strategy)
	require.Len(t, rewriter.Outgoing(bytes.Clone(live.original[0])), 2)
	for range maxConnections + 1 {
		other, err := handshake(t, noop)
		require.NoError(t, err)
		rewriter.Outgoing(bytes.Clone(other.original[0]))
		// The live connection keeps sending between the others.
		rewriter.Outgoing(bytes.Clone(live.original[0]))
	}
	var decoder Decoder
	next, _, err := decoder.Decode(rewriter.Outgoing(bytes.Clone(live.original[1]))[0])
	require.NoError(t, err)
	// Two wire numbers for each of the sends above. A connection dropped and
	// started again would be back near zero.
	require.Equal(t, uint64(2*(maxConnections+2)), next.PacketNumber, "the numbering carried on")
}
