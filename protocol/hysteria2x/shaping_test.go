package hysteria2x

import (
	"bytes"
	"encoding/base64"
	"math"
	"net"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/internal/quicjunk"
)

func builtinSpec(t *testing.T, name string) string {
	t.Helper()
	b, err := glamour.BuiltinJSON(name)
	require.NoError(t, err)
	return string(b)
}

func shapingOpts(spec, key string) option.Hysteria2XOutboundOptions {
	return option.Hysteria2XOutboundOptions{Shaping: &option.Hysteria2XShapingOptions{Spec: spec, Key: key}}
}

func TestCompileShaping(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("route-key"))
	for _, tc := range []struct {
		name    string
		options option.Hysteria2XOutboundOptions
		err     string
	}{
		{name: "none", options: option.Hysteria2XOutboundOptions{}},
		{name: "pre_initial_junk", options: option.Hysteria2XOutboundOptions{PreInitialJunk: true}},
		{name: "client_only", options: shapingOpts(builtinSpec(t, "initial-split"), "")},
		{name: "stock_compatible", options: shapingOpts(builtinSpec(t, "salamander-compat"), key)},
		{name: "initial packet size", options: shapingOpts(`{"shaping":1,"transport":{"quic":{"initial_packet_size":1210}}}`, "")},
		{name: "server knobs", options: shapingOpts(`{"shaping":1,"transport":{"server":{"ignore_client_bandwidth":true,"udp_timeout_ms":60000}}}`, "")},
		{
			name: "both set",
			options: option.Hysteria2XOutboundOptions{PreInitialJunk: true,
				Shaping: &option.Hysteria2XShapingOptions{Spec: builtinSpec(t, "initial-split")}},
			err: "pre_initial_junk and shaping are exclusive",
		},
		{name: "engine initial", options: shapingOpts(builtinSpec(t, "initial-decoy"), key), err: "spec class engine"},
		{name: "engine framing", options: shapingOpts(builtinSpec(t, "utp-bt"), key), err: "spec class engine"},
		{name: "missing spec", options: shapingOpts("", ""), err: "missing spec"},
		{name: "bad spec", options: shapingOpts(`{"shaping":2}`, ""), err: "compiling spec"},
		{name: "bad key", options: shapingOpts(builtinSpec(t, "salamander-compat"), "not base64!"), err: "key is not valid base64"},
		{name: "missing key", options: shapingOpts(builtinSpec(t, "salamander-compat"), ""), err: "needs a key"},
		{
			name: "stock_compatible with obfs",
			options: option.Hysteria2XOutboundOptions{
				Hysteria2OutboundOptions: O.Hysteria2OutboundOptions{Obfs: &O.Hysteria2Obfs{Type: "salamander", Password: "pw"}},
				Shaping:                  &option.Hysteria2XShapingOptions{Spec: builtinSpec(t, "salamander-compat"), Key: key},
			},
			err: "remove obfs",
		},
		{
			name:    "tls rules",
			options: shapingOpts(`{"shaping":1,"rules":[{"on":{"unit":"tls.client_hello","dir":"out"},"do":[{"segment":{"pieces":2}}]}]}`, ""),
			err:     "shapes QUIC datagrams only",
		},
		{
			name: "initial rewrite under obfs",
			options: option.Hysteria2XOutboundOptions{
				Hysteria2OutboundOptions: O.Hysteria2OutboundOptions{Obfs: &O.Hysteria2Obfs{Type: "salamander", Password: "pw"}},
				Shaping:                  &option.Hysteria2XShapingOptions{Spec: builtinSpec(t, "initial-split")},
			},
			err: "spec rewrites Initials or injects on a ClientHello",
		},
		{
			name: "quic.initial rule under obfs",
			options: option.Hysteria2XOutboundOptions{
				Hysteria2OutboundOptions: O.Hysteria2OutboundOptions{Obfs: &O.Hysteria2Obfs{Type: "salamander", Password: "pw"}},
				Shaping:                  &option.Hysteria2XShapingOptions{Spec: `{"shaping":1,"rules":[{"on":{"unit":"quic.initial","dir":"out"},"do":[{"split":{"field":"crypto","pieces":2}}]}]}`},
			},
			err: "spec rewrites Initials or injects on a ClientHello",
		},
		{
			name: "client_hello prelude under obfs",
			options: option.Hysteria2XOutboundOptions{
				Hysteria2OutboundOptions: O.Hysteria2OutboundOptions{Obfs: &O.Hysteria2Obfs{Type: "salamander", Password: "pw"}},
				Shaping:                  &option.Hysteria2XShapingOptions{Spec: builtinSpec(t, "quicprelude-default")},
			},
			err: "injects on a ClientHello",
		},
		{
			name: "client_hello predicate under obfs",
			options: option.Hysteria2XOutboundOptions{
				Hysteria2OutboundOptions: O.Hysteria2OutboundOptions{Obfs: &O.Hysteria2Obfs{Type: "salamander", Password: "pw"}},
				Shaping:                  &option.Hysteria2XShapingOptions{Spec: `{"shaping":1,"rules":[{"on":{"unit":"quic.datagram","dir":"out","where":{"client_hello":true}},"do":[{"inject":{"size":16,"content":{"random":{}}}}]}]}`},
			},
			err: "injects on a ClientHello",
		},
		{name: "client_hello prelude", options: shapingOpts(builtinSpec(t, "quicprelude-default"), "")},
		{
			name: "prelude under obfs",
			options: option.Hysteria2XOutboundOptions{
				Hysteria2OutboundOptions: O.Hysteria2OutboundOptions{Obfs: &O.Hysteria2Obfs{Type: "salamander", Password: "pw"}},
				Shaping:                  &option.Hysteria2XShapingOptions{Spec: builtinSpec(t, "pre-initial-junk")},
			},
		},
		{name: "chrome parrot", options: shapingOpts(`{"shaping":1,"transport":{"chrome_parrot":true}}`, ""), err: "transport knobs"},
		{name: "sni transform", options: shapingOpts(`{"shaping":1,"transport":{"tls":{"sni":"none"}}}`, ""), err: "transport knobs"},
		{name: "quic versions", options: shapingOpts(`{"shaping":1,"transport":{"quic":{"versions":["v2","v1"]}}}`, ""), err: "transport knobs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := compileShaping(tc.options)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.options.Shaping != nil, s.prog != nil)
		})
	}
}

func TestCheckOptions(t *testing.T) {
	options := O.Options{Outbounds: []O.Outbound{
		{Type: constant.TypeHysteria2X, Tag: "good", Options: &option.Hysteria2XOutboundOptions{PreInitialJunk: true}},
		{Type: "direct", Tag: "direct", Options: &O.DirectOutboundOptions{}},
	}}
	require.NoError(t, CheckOptions(options))
	options.Outbounds = append(options.Outbounds, O.Outbound{Type: constant.TypeHysteria2X, Tag: "bad",
		Options: &option.Hysteria2XOutboundOptions{Shaping: &option.Hysteria2XShapingOptions{Spec: builtinSpec(t, "utp-bt"), Key: "a2V5"}}})
	require.ErrorContains(t, CheckOptions(options), "outbound bad: spec class engine")
}

// preInitialJunkCanonical is glamour DESIGN §4.1's spec, canonical: the
// spec pre_initial_junk is meant to become.
const preInitialJunkCanonical = `{"name":"pre-initial-junk","prelude":[{"content":{"random":{}},"count":1,"set":[{"byte":0,"or":128}],"size":{"uniform":[8,64]},"when":"flow_start"}],"shaping":1}`

// recordConn is a connected UDP socket that keeps every datagram written to
// it.
type recordConn struct {
	net.Conn
	sent [][]byte
}

func (c *recordConn) Write(b []byte) (int, error) {
	c.sent = append(c.sent, bytes.Clone(b))
	return len(b), nil
}

func (c *recordConn) Close() error                     { return nil }
func (c *recordConn) SetWriteDeadline(time.Time) error { return nil }

// fakeInitial is a client Initial's shape: long header, QUIC v1, 1200 bytes.
func fakeInitial() []byte {
	p := make([]byte, 1200)
	p[0] = 0xc3
	p[4] = 1
	p[5] = 8
	return p
}

// TestPreInitialJunkGolden proves glamour's pre-initial-junk spec sends
// what pre_initial_junk's quicjunk sends, so pre_initial_junk can become
// sugar for it: on each new flow, before the first datagram QUIC writes,
// exactly one datagram of 8 to 64 uniformly random bytes with the
// long-header bit set, and nothing else, with QUIC's own datagrams
// unchanged.
func TestPreInitialJunkGolden(t *testing.T) {
	s := shaping{prog: glamour.PreInitialJunk()}
	require.Equal(t, preInitialJunkCanonical, string(s.prog.CanonicalJSON()))
	require.Equal(t, glamour.ClientOnly, s.prog.Class())
	require.Equal(t, 1, s.prog.Level())

	const flows = 4000
	seen := map[int]bool{}
	oldSeen := map[int]bool{}
	var ones, bits, oldOnes, oldBits int
	for range flows {
		rc := &recordConn{}
		conn, err := s.prog.WrapConn(rc, glamour.Env{Role: glamour.RoleClient})
		require.NoError(t, err)
		initial := fakeInitial()
		_, err = conn.Write(initial)
		require.NoError(t, err)
		short := []byte{0x40, 1, 2, 3, 4, 5, 6, 7, 8, 9}
		_, err = conn.Write(short)
		require.NoError(t, err)
		require.Len(t, rc.sent, 3, "one junk datagram, then QUIC's two")
		junk := rc.sent[0]
		require.GreaterOrEqual(t, len(junk), 8)
		require.LessOrEqual(t, len(junk), 64)
		require.NotZero(t, junk[0]&0x80, "long-header bit")
		require.Equal(t, initial, rc.sent[1])
		require.Equal(t, short, rc.sent[2])
		seen[len(junk)] = true
		ones += popcount(junk[1:])
		bits += 8 * (len(junk) - 1)

		old, err := quicjunk.New()
		require.NoError(t, err)
		oldSeen[len(old)] = true
		oldOnes += popcount(old[1:])
		oldBits += 8 * (len(old) - 1)
	}
	// Both draw every length in [8, 64].
	require.Len(t, seen, 57)
	require.Equal(t, oldSeen, seen)
	// Both fill the rest uniformly: each sets half its bits, within five
	// standard deviations of a fair coin over the bits it drew.
	for _, c := range []struct {
		name       string
		ones, bits int
	}{{"glamour", ones, bits}, {"quicjunk", oldOnes, oldBits}} {
		require.InDelta(t, 0.5, float64(c.ones)/float64(c.bits), 5*0.5/math.Sqrt(float64(c.bits)), c.name)
	}
}

func popcount(b []byte) int {
	n := 0
	for _, c := range b {
		for ; c != 0; c &= c - 1 {
			n++
		}
	}
	return n
}
