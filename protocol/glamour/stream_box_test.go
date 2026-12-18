package glamour_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lglamour "github.com/getlantern/lantern-box/protocol/glamour"
)

const nodeHello = "node\n"

func freePort(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return uint16(ln.Addr().(*net.TCPAddr).Port)
}

func parseOptions(t *testing.T, raw string) option.Options {
	t.Helper()
	opts, err := json.UnmarshalExtendedContext[option.Options](box.BaseContext(), []byte(raw))
	require.NoError(t, err)
	return opts
}

// startBox starts a box from raw, closing it when the test ends, and
// returns it with Start's error.
func startBox(t *testing.T, raw string) (*sbox.Box, error) {
	t.Helper()
	b, err := sbox.New(sbox.Options{Context: box.BaseContext(), Options: parseOptions(t, raw)})
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	return b, b.Start()
}

// node stands in for the real service behind the masquerade: it greets each
// connection and sends what it got once the peer closes or goes quiet.
type node struct {
	addr string
	got  chan []byte
}

func startNode(t *testing.T) *node {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	n := &node{addr: ln.Addr().String(), got: make(chan []byte, 16)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.WriteString(c, nodeHello)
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
				n.got <- b
			}()
		}
	}()
	return n
}

func (n *node) wait(t *testing.T) []byte {
	t.Helper()
	select {
	case b := <-n.got:
		return b
	case <-time.After(10 * time.Second):
		t.Fatal("nothing reached the node")
		return nil
	}
}

func (n *node) none(t *testing.T) {
	t.Helper()
	select {
	case b := <-n.got:
		t.Fatalf("the node got %d bytes", len(b))
	default:
	}
}

func streamProg(t *testing.T) (*glamour.Program, []byte) {
	t.Helper()
	prog, err := glamour.CompileJSON([]byte(lglamour.TestStreamSpec), glamour.CompileOptions{})
	require.NoError(t, err)
	key, err := base64.StdEncoding.DecodeString(lglamour.TestKey)
	require.NoError(t, err)
	return prog, key
}

// seedState leaves dir as a clean run five epochs ago would have, so a
// server on it serves at once rather than holding for three epochs.
func seedState(t *testing.T, dir string) {
	t.Helper()
	prog, key := streamProg(t)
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

type glamourInbound struct {
	tag, dir, upstream, key, detour string
	port                            uint16
	// upstreams, if set, replace upstream, with no seed.
	upstreams []string
}

func (g glamourInbound) json() string {
	key := g.key
	if key == "" {
		key = lglamour.TestKey
	}
	detour := g.detour
	if detour == "" {
		detour = "proxy-in"
	}
	masq := fmt.Sprintf(`{"upstreams": [%q], "seed": "c2VlZA=="}`, g.upstream)
	if g.upstreams != nil {
		ups, _ := json.Marshal(g.upstreams)
		masq = fmt.Sprintf(`{"upstreams": %s}`, ups)
	}
	return fmt.Sprintf(`{"type": "glamour", "tag": %q, "listen": "127.0.0.1", "listen_port": %d,
		"detour": %q, "spec": %q, "key": %q, "state_dir": %q, "masquerade": %s}`,
		g.tag, g.port, detour, lglamour.TestStreamSpec, key, g.dir, masq)
}

// serverConfig is a box whose glamour inbounds hand served streams to an
// HTTP proxy inbound.
func serverConfig(t *testing.T, ins ...glamourInbound) string {
	t.Helper()
	var js []string
	for _, in := range ins {
		js = append(js, in.json())
	}
	return fmt.Sprintf(`{"log": {"level": "error"},
		"inbounds": [%s, {"type": "mixed", "tag": "proxy-in", "listen": "127.0.0.1", "listen_port": %d}],
		"outbounds": [{"type": "direct", "tag": "direct"}]}`, strings.Join(js, ", "), freePort(t))
}

func startServer(t *testing.T, ins ...glamourInbound) {
	t.Helper()
	_, err := startBox(t, serverConfig(t, ins...))
	require.NoError(t, err)
}

func startOrigin(t *testing.T) string {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	t.Cleanup(origin.Close)
	return origin.URL
}

// get asks for target through the HTTP proxy on the far side of stream.
func get(stream net.Conn, target string) (string, error) {
	stream.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(stream, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, strings.TrimPrefix(target, "http://")); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(stream), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

// recorder keeps what is written through it.
type recorder struct {
	net.Conn
	mu  sync.Mutex
	out []byte
}

func (r *recorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	r.out = append(r.out, b...)
	r.mu.Unlock()
	return r.Conn.Write(b)
}

func (r *recorder) written() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Clone(r.out)
}

// getVia frames a connection to port with the stream spec and asks for
// target through it, returning what the client wrote.
func getVia(t *testing.T, port uint16, target string) (string, []byte, error) {
	t.Helper()
	prog, key := streamProg(t)
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer c.Close()
	rec := &recorder{Conn: c}
	stream, err := prog.WrapStream(rec, glamour.Env{Key: key})
	require.NoError(t, err)
	body, err := get(stream, target)
	return body, rec.written(), err
}

// Two inbounds on one state_dir share one stream server, so an opening
// served by one is spliced when replayed to the other.
func TestSharedStateDirReplay(t *testing.T) {
	target := startOrigin(t)
	n := startNode(t)
	dir := t.TempDir()
	seedState(t, dir)
	a := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	b := glamourInbound{tag: "b", dir: dir, upstream: n.addr, port: freePort(t)}
	startServer(t, a, b)

	body, sent, err := getVia(t, a.port, target)
	require.NoError(t, err)
	require.Equal(t, "ok", body)
	body, _, err = getVia(t, b.port, target)
	require.NoError(t, err, "the second inbound serves too")
	require.Equal(t, "ok", body)
	n.none(t)

	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", b.port))
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write(sent)
	require.NoError(t, err)
	require.Equal(t, sent, n.wait(t), "the replay is spliced to the node")
}

// Inbounds that disagree are refused, by a config check and at Start: on
// one state_dir with different masquerades, or with one key on two.
func TestConflictingInbounds(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	otherKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	for _, c := range []struct {
		a, b glamourInbound
		want string
	}{
		{glamourInbound{tag: "a", dir: dir, upstream: "127.0.0.1:1"}, glamourInbound{tag: "b", dir: dir, upstream: "127.0.0.1:2"}, "different spec, key or masquerade"},
		{glamourInbound{tag: "a", dir: dir, upstream: "127.0.0.1:1"}, glamourInbound{tag: "b", dir: dir + "/.", upstream: "127.0.0.1:1", key: otherKey}, "different spec, key or masquerade"},
		{glamourInbound{tag: "a", dir: dir, upstream: "127.0.0.1:1"}, glamourInbound{tag: "b", dir: other, upstream: "127.0.0.1:1"}, "same key"},
	} {
		c.a.port, c.b.port = freePort(t), freePort(t)
		raw := serverConfig(t, c.a, c.b)
		require.ErrorContains(t, lglamour.CheckOptions(parseOptions(t, raw)), c.want)
		b, err := startBox(t, raw)
		require.Error(t, err)
		require.Contains(t, err.Error(), strings.Split(c.want, " ")[0])
		b.Close() // a failed Start has closed some of it already
	}
	// Agreeing inbounds pass, and every stream server above was let go:
	// the key is free for another directory.
	n := startNode(t)
	seedState(t, other)
	in := glamourInbound{tag: "c", dir: other, upstream: n.addr, port: freePort(t)}
	require.NoError(t, lglamour.CheckOptions(parseOptions(t, serverConfig(t, in, glamourInbound{tag: "d", dir: other, upstream: n.addr, port: freePort(t)}))))
	startServer(t, in)
	body, _, err := getVia(t, in.port, startOrigin(t))
	require.NoError(t, err)
	require.Equal(t, "ok", body)
}

// A box closed and replaced on the same state_dir serves at once: Close
// released the directory's lock, and recorded a clean shutdown.
func TestRestartOnStateDir(t *testing.T) {
	target := startOrigin(t)
	n := startNode(t)
	dir := t.TempDir()
	seedState(t, dir)
	in := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	b, err := startBox(t, serverConfig(t, in))
	require.NoError(t, err)
	body, _, err := getVia(t, in.port, target)
	require.NoError(t, err)
	require.Equal(t, "ok", body)
	require.NoError(t, b.Close())

	in.port = freePort(t)
	startServer(t, in)
	body, _, err = getVia(t, in.port, target)
	require.NoError(t, err, "the new box serves")
	require.Equal(t, "ok", body)
	n.none(t)
}

// A stream server that can't start on an unwritable state_dir is retried,
// and once the directory is writable, clients are served.
func TestServerRetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	t.Cleanup(lglamour.SetServerRetry(100 * time.Millisecond))
	target := startOrigin(t)
	n := startNode(t)
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	seedState(t, dir)
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	in := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	startServer(t, in)

	_, sent, err := getVia(t, in.port, target)
	require.Error(t, err, "served with no stream server")
	require.Equal(t, sent, n.wait(t), "spliced from the first byte")

	require.NoError(t, os.Chmod(dir, 0o700))
	time.Sleep(500 * time.Millisecond)
	body, _, err := getVia(t, in.port, target)
	require.NoError(t, err, "served after the retry")
	require.Equal(t, "ok", body)
}

// The outbound handshakes at dial, so a client that waits past the
// server's accept_ms before writing is still served.
func TestOutboundHandshakesAtDial(t *testing.T) {
	target := startOrigin(t)
	n := startNode(t)
	dir := t.TempDir()
	seedState(t, dir)
	in := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	startServer(t, in)
	client, err := startBox(t, fmt.Sprintf(`{"log": {"level": "error"},
		"outbounds": [{"type": "glamour", "tag": "stream", "spec": %q, "key": %q}]}`, lglamour.TestStreamSpec, lglamour.TestKey))
	require.NoError(t, err)
	out, ok := client.Outbound().Outbound("stream")
	require.True(t, ok)

	stream, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddrHostPort("127.0.0.1", in.port))
	require.NoError(t, err)
	defer stream.Close()
	time.Sleep(1500 * time.Millisecond) // the spec's accept_ms is 1000
	body, err := get(stream, target)
	require.NoError(t, err)
	require.Equal(t, "ok", body)
	n.none(t)
}

// A detour that names no inbound fails Start, before the listener opens.
func TestDetourChecked(t *testing.T) {
	in := glamourInbound{tag: "a", dir: t.TempDir(), upstream: "127.0.0.1:1", detour: "nope", port: freePort(t)}
	_, err := startBox(t, serverConfig(t, in))
	require.ErrorContains(t, err, `detour "nope": no such inbound`)
	in.detour = "a"
	_, err = startBox(t, serverConfig(t, in))
	require.ErrorContains(t, err, "detour names itself")
}

// An inbound added to a running box whose listener fails to bind lets go
// of its stream server: its key is free for another state_dir.
func TestFailedStartReleases(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer busy.Close()
	late := glamourInbound{tag: "late", dir: t.TempDir(), upstream: "127.0.0.1:1", port: uint16(busy.Addr().(*net.TCPAddr).Port)}
	opts := parseOptions(t, serverConfig(t, late)).Inbounds[0].Options

	b, err := startBox(t, fmt.Sprintf(`{"log": {"level": "error"},
		"inbounds": [{"type": "mixed", "tag": "proxy-in", "listen": "127.0.0.1", "listen_port": %d}]}`, freePort(t)))
	require.NoError(t, err)
	err = b.Inbound().Create(box.BaseContext(), b.Router(), log.NewNOPFactory().NewLogger("late"), "late", "glamour", opts)
	require.Error(t, err, "the port is taken")

	n := startNode(t)
	dir := t.TempDir()
	seedState(t, dir)
	in := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	startServer(t, in)
	body, _, err := getVia(t, in.port, startOrigin(t))
	require.NoError(t, err)
	require.Equal(t, "ok", body)
}

// A state_dir named through a symlink is the directory it points to: the
// inbounds share one stream server, and the key one directory.
func TestStateDirSymlink(t *testing.T) {
	target := startOrigin(t)
	n := startNode(t)
	dir := t.TempDir()
	seedState(t, dir)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	a := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	b := glamourInbound{tag: "b", dir: link, upstream: n.addr, port: freePort(t)}
	raw := serverConfig(t, a, b)
	require.NoError(t, lglamour.CheckOptions(parseOptions(t, raw)))
	_, err := startBox(t, raw)
	require.NoError(t, err)
	for _, port := range []uint16{a.port, b.port} {
		body, _, err := getVia(t, port, target)
		require.NoError(t, err)
		require.Equal(t, "ok", body)
	}
	n.none(t)
}

// Inbounds on one state_dir splice through one masquerade, with the
// stream server or without, so a peer meets one upstream however its
// seed was drawn.
func TestSharedMasquerade(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	ups := []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"}
	a := glamourInbound{tag: "a", dir: dir, upstreams: ups, port: freePort(t)}
	b := glamourInbound{tag: "b", dir: dir, upstreams: ups, port: freePort(t)}
	bx, err := startBox(t, serverConfig(t, a, b))
	require.NoError(t, err)
	ia, _ := bx.Inbound().Get("a")
	ib, _ := bx.Inbound().Get("b")
	require.Same(t, lglamour.InboundMasquerade(ia), lglamour.InboundMasquerade(ib))
}
