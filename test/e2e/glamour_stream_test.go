package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lopt "github.com/getlantern/lantern-box/option"
)

// streamSpec is glamour's §18.4 example at its shortest epoch, 60 s, so a
// state directory seeded in the past leaves its hold at once.
const streamSpec = `{"shaping":1,"name":"bip324-test","key":{"kdf":"raw"},"stream":{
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

var streamKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))

const nodeHello = "node\n"

// fakeNode stands in for bitcoind behind the masquerade: it greets each
// connection and records what it receives until the peer closes or goes
// quiet for a second.
type fakeNode struct {
	addr string
	mu   sync.Mutex
	got  [][]byte
	done chan struct{}
}

func startFakeNode(t *testing.T) *fakeNode {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	n := &fakeNode{addr: ln.Addr().String(), done: make(chan struct{}, 16)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.WriteString(c, nodeHello)
				// Until the peer closes, or a second passes with nothing.
				var b []byte
				buf := make([]byte, 4096)
				for {
					c.SetReadDeadline(time.Now().Add(time.Second))
					k, err := c.Read(buf)
					b = append(b, buf[:k]...)
					if err != nil {
						break
					}
				}
				n.mu.Lock()
				n.got = append(n.got, b)
				n.mu.Unlock()
				n.done <- struct{}{}
			}()
		}
	}()
	return n
}

func (n *fakeNode) conns() [][]byte {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([][]byte(nil), n.got...)
}

func (n *fakeNode) waitConn(t *testing.T) []byte {
	t.Helper()
	select {
	case <-n.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the masquerade never relayed to the node")
	}
	got := n.conns()
	return got[len(got)-1]
}

// seedStreamState leaves dir as a clean run of a stream server five epochs
// ago would have, using only glamour's API: a new state directory holds for
// about three epochs, and this lets the inbound serve at once.
func seedStreamState(t *testing.T, dir string) {
	t.Helper()
	prog, err := glamour.CompileJSON([]byte(streamSpec), glamour.CompileOptions{})
	require.NoError(t, err)
	key, _ := base64.StdEncoding.DecodeString(streamKey)
	masq, err := glamour.NewDialMasquerade(glamour.DialMasqueradeConfig{Upstreams: []string{"127.0.0.1:1"}})
	require.NoError(t, err)
	past := time.Now().Add(-5 * time.Minute).UnixNano()
	srv, err := prog.NewStreamServer(glamour.StreamServerConfig{
		Env:        glamour.Env{Key: key, Clock: func() int64 { return 0 }, WallStart: past},
		Masquerade: masq,
		StateDir:   dir,
	})
	require.NoError(t, err)
	require.NoError(t, srv.Close())
}

// startStreamServer starts a box with a glamour inbound on stateDir that
// hands served streams to a shadowsocks inbound, and returns its port.
func startStreamServer(t *testing.T, stateDir string, node *fakeNode) uint16 {
	t.Helper()
	boxCtx := box.BaseContext()
	var port uint16
	startBoxOnFreePorts(t, boxCtx, func(free func(string) uint16) option.Options {
		port = free("tcp")
		return glamourOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [
				{"type": "glamour", "tag": "bitcoin", "listen": "127.0.0.1", "listen_port": %d,
				 "detour": "ss-in", "spec": %q, "key": %q, "state_dir": %q,
				 "masquerade": {"upstreams": [%q], "seed": "c2VlZA=="}},
				{"type": "shadowsocks", "tag": "ss-in", "listen": "127.0.0.1", "listen_port": %d,
				 "network": "tcp", "method": "2022-blake3-chacha20-poly1305", "password": %q}
			],
			"outbounds": [{"type": "direct", "tag": "direct"}]
		}`, port, streamSpec, streamKey, stateDir, node.addr, free("tcp"), ssPassword))
	})
	return port
}

// startStreamClient starts a box whose mixed inbound goes out through
// shadowsocks, framed by a glamour outbound, to serverPort, and returns
// the mixed inbound's port.
func startStreamClient(t *testing.T, serverPort uint16) uint16 {
	t.Helper()
	boxCtx := box.BaseContext()
	var port uint16
	startBoxOnFreePorts(t, boxCtx, func(free func(string) uint16) option.Options {
		port = free("tcp")
		return glamourOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [
				{"type": "shadowsocks", "tag": "ss-out", "server": "127.0.0.1", "server_port": %d,
				 "method": "2022-blake3-chacha20-poly1305", "password": %q, "detour": "stream"},
				{"type": "glamour", "tag": "stream", "spec": %q, "key": %q}
			],
			"route": {"final": "ss-out"}
		}`, port, serverPort, ssPassword, streamSpec, streamKey))
	})
	return port
}

func getThrough(proxyPort uint16, target string) (string, error) {
	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxyPort))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
	}}
	resp, err := client.Get(target)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s: %s", resp.Status, body)
	}
	return string(body), err
}

// probe writes garbage to the glamour inbound at port and returns what the
// node behind the masquerade received from it, after checking the node's
// greeting came back.
func probe(t *testing.T, port uint16, node *fakeNode) []byte {
	t.Helper()
	garbage := bytes.Repeat([]byte("probe!"), 50)
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	_, err = c.Write(garbage)
	require.NoError(t, err)
	hello := make([]byte, len(nodeHello))
	_, err = io.ReadFull(c, hello)
	require.NoError(t, err)
	require.Equal(t, nodeHello, string(hello), "the node's greeting")
	c.Close()
	got := node.waitConn(t)
	require.Equal(t, garbage, got, "the node gets the prober's bytes, prefix and all")
	return got
}

// TestGlamourStreamOptions parses the glamour inbound's and outbound's
// stream options from JSON.
func TestGlamourStreamOptions(t *testing.T) {
	opts := glamourOptions(box.BaseContext(), t, `{
		"inbounds": [
			{"type": "glamour", "tag": "bitcoin", "listen": "::", "listen_port": 8333, "detour": "ss-in",
			 "spec": "{}", "key": "a2V5", "state_dir": "/var/lib/lantern-box/glamour",
			 "masquerade": {"upstreams": ["192.0.2.1:8333", "192.0.2.2:8333"], "seed": "c2VlZA=="}},
			{"type": "glamour", "tag": "bitcoin-t", "listen_port": 8334, "detour": "ss-in",
			 "spec": "{}", "key": "a2V5", "state_dir": "/var/lib/lantern-box/glamour-t",
			 "masquerade": {"mode": "transparent", "upstream": "10.0.0.2:8333", "mark": 51}}
		],
		"outbounds": [{"type": "glamour", "tag": "stream", "spec": "{}", "key": "a2V5"}]
	}`)
	in, ok := opts.Inbounds[0].Options.(*lopt.GlamourInboundOptions)
	require.True(t, ok, "%T", opts.Inbounds[0].Options)
	require.Equal(t, "ss-in", in.Detour) //nolint:staticcheck
	require.Equal(t, uint16(8333), in.ListenPort)
	require.Equal(t, "{}", in.Spec)
	require.Equal(t, "a2V5", in.Key)
	require.Equal(t, "/var/lib/lantern-box/glamour", in.StateDir)
	require.Equal(t, lopt.GlamourMasqueradeOptions{Upstreams: []string{"192.0.2.1:8333", "192.0.2.2:8333"}, Seed: "c2VlZA=="}, in.Masquerade)
	tr := opts.Inbounds[1].Options.(*lopt.GlamourInboundOptions)
	require.Equal(t, lopt.GlamourMasqueradeOptions{Mode: "transparent", Upstream: "10.0.0.2:8333", Mark: 51}, tr.Masquerade)
	out, ok := opts.Outbounds[0].Options.(*lopt.GlamourOutboundOptions)
	require.True(t, ok, "%T", opts.Outbounds[0].Options)
	require.Equal(t, "a2V5", out.Key)
}

// TestGlamourStreamNoKey builds a glamour outbound with a stream spec and
// no key. The box must start, and dialing must fail with the reason.
func TestGlamourStreamNoKey(t *testing.T) {
	boxCtx := box.BaseContext()
	b := startBoxOnFreePorts(t, boxCtx, func(func(string) uint16) option.Options {
		return glamourOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "panic"},
			"outbounds": [{"type": "glamour", "tag": "stream", "spec": %q}]
		}`, streamSpec))
	})
	out, ok := b.Outbound().Outbound("stream")
	require.True(t, ok)
	_, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("127.0.0.1:1"))
	require.ErrorContains(t, err, "missing key")
}

// TestGlamourStream loads a page through shadowsocks framed by a glamour
// outbound and served by a glamour inbound, which hands the stream to a
// shadowsocks inbound. The node behind the masquerade must see nothing of
// it, and must get a prober's garbage, which comes back with its answer.
func TestGlamourStream(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer origin.Close()
	node := startFakeNode(t)
	stateDir := t.TempDir()
	seedStreamState(t, stateDir)
	serverPort := startStreamServer(t, stateDir, node)
	clientPort := startStreamClient(t, serverPort)

	for range 3 {
		body, err := getThrough(clientPort, origin.URL)
		require.NoError(t, err)
		require.Equal(t, "ok", body)
	}
	require.Empty(t, node.conns(), "a served stream reached the masquerade")

	probe(t, serverPort, node)
}

// TestGlamourStreamServerFails gives the glamour inbound a state directory
// it can't write, so glamour's stream server can't start. The listener
// must stay up, splicing every connection to the masquerade from its first
// byte, a real client's too.
func TestGlamourStreamServerFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod doesn't restrict directories on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	node := startFakeNode(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(stateDir, 0o500))
	t.Cleanup(func() { os.Chmod(stateDir, 0o700) })
	serverPort := startStreamServer(t, stateDir, node)

	probe(t, serverPort, node)

	clientPort := startStreamClient(t, serverPort)
	_, err := getThrough(clientPort, "http://127.0.0.1:1/")
	require.Error(t, err)
	got := node.waitConn(t)
	require.GreaterOrEqual(t, len(got), 64+32, "the client's opening reaches the node whole")
}
