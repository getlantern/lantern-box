package glamour

import (
	"net"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	lopt "github.com/getlantern/lantern-box/option"
)

type plainConn struct{ net.Conn }

// closesWrite counts its half-closes.
type closesWrite struct {
	net.Conn
	n *int
}

func (c closesWrite) CloseWrite() error { *c.n++; return nil }

// hidesWriter wraps a conn without letting sing replace it as a writer.
type hidesWriter struct {
	net.Conn
	up net.Conn
}

func (h *hidesWriter) Upstream() any { return h.up }

// halfCloseable offers CloseWrite exactly where sing's relay would find
// one: on the conn, or under a write counter; not under a writer sing
// can't replace, nor where there is none.
func TestHalfCloseable(t *testing.T) {
	n := 0
	cw := closesWrite{n: &n}
	for _, c := range []net.Conn{cw, bufio.NewCounterConn(cw, nil, []N.CountFunc{func(int64) {}})} {
		h, ok := halfCloseable(c).(interface{ CloseWrite() error })
		require.True(t, ok, "%T", c)
		require.NoError(t, h.CloseWrite())
	}
	require.Equal(t, 2, n)
	for _, c := range []net.Conn{&plainConn{}, &hidesWriter{up: cw}} {
		_, ok := halfCloseable(c).(interface{ CloseWrite() error })
		require.False(t, ok, "%T", c)
	}
}

// validate refuses tcp_fast_open, whose conn hides its socket, and
// a detour, through which a TCP Fast Open conn could arrive.
func TestValidateRefusesTCPFastOpen(t *testing.T) {
	spec := `{"shaping":1,"rules":[{"on":{"unit":"tls.client_hello","dir":"out"},"do":[{"segment":{"pieces":2}}]}]}`
	_, _, err := validate(lopt.GlamourOutboundOptions{Spec: spec})
	require.NoError(t, err)
	_, _, err = validate(lopt.GlamourOutboundOptions{DialerOptions: option.DialerOptions{AbstractDialerOptions: option.AbstractDialerOptions{TCPFastOpen: true}}, Spec: spec})
	require.ErrorContains(t, err, "tcp_fast_open")
	_, _, err = validate(lopt.GlamourOutboundOptions{DialerOptions: option.DialerOptions{Detour: "other"}, Spec: spec})
	require.ErrorContains(t, err, "detour")
}

// testStreamSpec is glamour's §18.4 example at the shortest epoch, so a
// test's state directory leaves its hold within minutes.
const testStreamSpec = `{"shaping":1,"name":"bip324-test","key":{"kdf":"raw"},"stream":{
  "flights": [
    {"by": "client", "fields": [
      {"name": "r_c", "bytes": 64, "kind": "random"},
      {"name": "tag", "bytes": 32, "kind": "tag", "prf": "hmac-sha256", "over": ["r_c", "epoch"]},
      {"name": "garbage", "kind": "random", "bytes": {"uniform": [0, 4063]}, "until": "terminator"}]},
    {"by": "server", "after": "tag", "fields": [
      {"name": "r_s", "bytes": 64, "kind": "random"},
      {"name": "garbage", "kind": "random", "bytes": {"uniform": [0, 4095]}, "until": "terminator"},
      {"kind": "terminator"}, {"kind": "record", "empty": true}]},
    {"by": "client", "after": "r_s", "fields": [
      {"kind": "terminator"}, {"kind": "record", "empty": true}]}
  ],
  "opening": [
    {"by": "client", "records": [115]},
    {"by": "server", "waits_for": "client", "records": [115, 13, 13, 13]},
    {"by": "client", "waits_for": "server", "records": [13, 13, 13]}
  ],
  "keys": {"kdf": "hkdf-sha256", "salt": ["r_c", "r_s"], "info": "glamour/bip324-like"},
  "records": {
    "length": {"bytes": 3, "le": true, "cipher": "chacha20"},
    "header": {"bytes": 1, "decoy_bit": 7},
    "aead": "chacha20-poly1305",
    "max_contents": 16384
  },
  "classify": {"accept_ms": 1000, "deadline_ms": 100, "epoch_s": 60, "replay_per_epoch": 1024}
}}`

const testKey = "QkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkI=" // 32 bytes of 0x42

// A stream spec needs a key, refused when missing or not base64 without
// quoting it; a tls.client_hello spec doesn't, and takes no stream.
func TestValidateStreamKey(t *testing.T) {
	prog, key, err := validate(lopt.GlamourOutboundOptions{Spec: testStreamSpec, Key: testKey})
	require.NoError(t, err)
	require.True(t, prog.HasStream())
	require.Len(t, key, 32)

	_, _, err = validate(lopt.GlamourOutboundOptions{Spec: testStreamSpec})
	require.ErrorContains(t, err, "missing key")
	_, _, err = validate(lopt.GlamourOutboundOptions{Spec: testStreamSpec, Key: "not base64 secret!"})
	require.ErrorContains(t, err, "not valid base64")
	require.NotContains(t, err.Error(), "secret")

	_, _, err = validate(lopt.GlamourOutboundOptions{Spec: `{"shaping":1,"rules":[{"on":{"unit":"tls.client_hello","dir":"out"},"do":[{"segment":{"pieces":2}}]}]}`})
	require.NoError(t, err)
	_, _, err = validate(lopt.GlamourOutboundOptions{Spec: `{"shaping":1}`, Key: testKey})
	require.ErrorContains(t, err, "no tls.client_hello rules or stream section")
}
