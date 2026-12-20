package glamour_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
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
	return streamProgKey(t, lglamour.TestKey)
}

func streamProgKey(t *testing.T, b64 string) (*glamour.Program, []byte) {
	t.Helper()
	prog, err := glamour.CompileJSON([]byte(lglamour.TestStreamSpec), glamour.CompileOptions{})
	require.NoError(t, err)
	key, err := base64.StdEncoding.DecodeString(b64)
	require.NoError(t, err)
	return prog, key
}

// seedState leaves dir as a clean run five epochs ago would have, so a
// server on it serves at once rather than holding for three epochs.
func seedState(t *testing.T, dir string) {
	t.Helper()
	seedStateKey(t, dir, lglamour.TestKey)
}

func seedStateKey(t *testing.T, dir, b64 string) {
	t.Helper()
	prog, key := streamProgKey(t, b64)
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
	spec                            string // TestStreamSpec if empty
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
	spec := g.spec
	if spec == "" {
		spec = lglamour.TestStreamSpec
	}
	masq := fmt.Sprintf(`{"upstreams": [%q], "seed": "c2VlZA=="}`, g.upstream)
	return fmt.Sprintf(`{"type": "glamour", "tag": %q, "listen": "127.0.0.1", "listen_port": %d,
		"detour": %q, "spec": %q, "key": %q, "state_dir": %q, "masquerade": %s}`,
		g.tag, g.port, detour, spec, key, g.dir, masq)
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
	return getViaKey(t, port, target, lglamour.TestKey)
}

func getViaKey(t *testing.T, port uint16, target, b64 string) (string, []byte, error) {
	t.Helper()
	prog, key := streamProgKey(t, b64)
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer c.Close()
	rec := &recorder{Conn: c}
	stream, err := prog.WrapStream(rec, glamour.Env{Key: key})
	require.NoError(t, err)
	body, err := get(stream, target)
	return body, rec.written(), err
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
	if runtime.GOOS == "windows" {
		t.Skip("chmod doesn't restrict directories on Windows")
	}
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
	servedEventually(t, in.port, target)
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

// startRefused starts a box from raw, which must fail, as a config check
// must, with want; and closes it, letting go of what it claimed.
func startRefused(t *testing.T, raw, wantCheck, wantStart string) {
	t.Helper()
	require.ErrorContains(t, lglamour.CheckOptions(parseOptions(t, raw)), wantCheck)
	b, err := startBox(t, raw)
	require.ErrorContains(t, err, wantStart)
	b.Close() // a failed Start has closed some of it already
}

// Two inbounds with one key are refused, whatever their directories.
func TestDuplicateKey(t *testing.T) {
	a := glamourInbound{tag: "a", dir: t.TempDir(), upstream: "127.0.0.1:1", port: freePort(t)}
	b := glamourInbound{tag: "b", dir: t.TempDir(), upstream: "127.0.0.1:1", port: freePort(t)}
	startRefused(t, serverConfig(t, a, b), "same key", "same key")
}

var otherKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

// Two inbounds on one state_dir are refused, whatever their keys.
func TestDuplicateDir(t *testing.T) {
	dir := t.TempDir()
	a := glamourInbound{tag: "a", dir: dir, upstream: "127.0.0.1:1", port: freePort(t)}
	b := glamourInbound{tag: "b", dir: dir + "/.", upstream: "127.0.0.1:1", key: otherKey, port: freePort(t)}
	startRefused(t, serverConfig(t, a, b), "same state_dir", "belongs to glamour inbound a")
}

// A state_dir named through a symlink is the directory it points to, so
// an inbound on each is refused too.
func TestDuplicateDirSymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	a := glamourInbound{tag: "a", dir: dir, upstream: "127.0.0.1:1", port: freePort(t)}
	b := glamourInbound{tag: "b", dir: link, upstream: "127.0.0.1:1", key: otherKey, port: freePort(t)}
	startRefused(t, serverConfig(t, a, b), "same state_dir", "belongs to glamour inbound a")
}

// An inbound created into a running box, with the inbound manager in its
// context, doesn't deadlock on the manager's lock, and serves; one whose
// detour is bad, which the manager can't be asked about until creation
// ends, splices every connection.
func TestLiveCreate(t *testing.T) {
	target := startOrigin(t)
	n := startNode(t)
	b, err := startBox(t, fmt.Sprintf(`{"log": {"level": "error"},
		"inbounds": [{"type": "mixed", "tag": "proxy-in", "listen": "127.0.0.1", "listen_port": %d}],
		"outbounds": [{"type": "direct", "tag": "direct"}]}`, freePort(t)))
	require.NoError(t, err)
	ctx := service.ContextWith[adapter.InboundManager](box.BaseContext(), b.Inbound())
	// Each late detour check reports here, by tag; installed before any
	// inbound can read it.
	checked := map[string]chan error{"good": make(chan error, 1), "bad": make(chan error, 1)}
	t.Cleanup(lglamour.SetDetourChecked(func(tag string, err error) { checked[tag] <- err }))
	waitChecked := func(tag string) error {
		t.Helper()
		select {
		case err := <-checked[tag]:
			return err
		case <-time.After(10 * time.Second):
			t.Fatalf("the late detour check of %s never ended", tag)
			return nil
		}
	}
	create := func(in glamourInbound) {
		t.Helper()
		opts := parseOptions(t, serverConfig(t, in)).Inbounds[0].Options
		done := make(chan error, 1)
		go func() {
			done <- b.Inbound().Create(ctx, b.Router(), log.NewNOPFactory().NewLogger(in.tag), in.tag, "glamour", opts)
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("creating a glamour inbound into a running box hangs")
		}
	}

	good := glamourInbound{tag: "good", dir: t.TempDir(), upstream: n.addr, port: freePort(t)}
	seedState(t, good.dir)
	// Hold the good inbound's check pending: a client meanwhile is
	// spliced, not served.
	hold := make(chan struct{})
	t.Cleanup(lglamour.SetBeforeDetourCheck(func(tag string) {
		if tag == "good" {
			<-hold
		}
	}))
	create(good)
	_, sent, err := getVia(t, good.port, target)
	require.Error(t, err, "served before the detour check")
	require.Equal(t, sent, n.wait(t), "spliced from the first byte")
	close(hold)
	require.NoError(t, waitChecked("good"))
	body, _, err := getVia(t, good.port, target)
	require.NoError(t, err)
	require.Equal(t, "ok", body)
	n.none(t)

	// The bad inbound could serve its key but for the detour.
	bad := glamourInbound{tag: "bad", dir: t.TempDir(), upstream: n.addr, key: otherKey, detour: "nope", port: freePort(t)}
	seedStateKey(t, bad.dir, otherKey)
	create(bad)
	require.ErrorContains(t, waitChecked("bad"), "no such inbound")
	_, sent, err = getViaKey(t, bad.port, target, otherKey)
	require.Error(t, err)
	require.Equal(t, sent, n.wait(t), "spliced from the first byte")
}

// A state_dir whose path can't be resolved, under a directory that can't
// be searched, neither fails the box nor its start: the inbound splices
// and retries, and serves once the directory can be reached.
func TestStateDirUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod doesn't restrict directories on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root searches any directory")
	}
	t.Cleanup(lglamour.SetServerRetry(100 * time.Millisecond))
	target := startOrigin(t)
	n := startNode(t)
	parent := filepath.Join(t.TempDir(), "parent")
	dir := filepath.Join(parent, "state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	seedState(t, dir)
	require.NoError(t, os.Chmod(parent, 0))
	t.Cleanup(func() { os.Chmod(parent, 0o700) })
	in := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	startServer(t, in)

	_, sent, err := getVia(t, in.port, target)
	require.Error(t, err)
	require.Equal(t, sent, n.wait(t), "spliced from the first byte")

	require.NoError(t, os.Chmod(parent, 0o700))
	servedEventually(t, in.port, target)
}

// servedEventually asks for target through the inbound at port until it is
// served, as it must be within a few retries.
func servedEventually(t *testing.T, port uint16, target string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		body, _, err := getVia(t, port, target)
		if err == nil && body == "ok" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not served after the retry: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// A served stream injected into the glamour inbound by another inbound
// keeps the glamour inbound's detour, which the router cleared.
func TestDetourChain(t *testing.T) {
	target := startOrigin(t)
	n := startNode(t)
	dir := t.TempDir()
	seedState(t, dir)
	in := glamourInbound{tag: "a", dir: dir, upstream: n.addr, port: freePort(t)}
	front := freePort(t)
	_, err := startBox(t, fmt.Sprintf(`{"log": {"level": "error"},
		"inbounds": [{"type": "direct", "tag": "front", "listen": "127.0.0.1", "listen_port": %d, "network": "tcp", "detour": "a"},
			%s,
			{"type": "mixed", "tag": "proxy-in", "listen": "127.0.0.1", "listen_port": %d}],
		"outbounds": [{"type": "direct", "tag": "direct"}]}`, front, in.json(), freePort(t)))
	require.NoError(t, err)
	body, _, err := getVia(t, front, target)
	require.NoError(t, err)
	require.Equal(t, "ok", body)
	n.none(t)
}

// Connections are spliced while a stream server is being made, as on a
// stalled volume: handlers never wait on its construction.
func TestHandlersDontWaitOnConstruction(t *testing.T) {
	t.Cleanup(lglamour.SetServerRetry(50 * time.Millisecond))
	release, building := make(chan struct{}), make(chan struct{}, 1)
	calls := 0
	t.Cleanup(lglamour.SetNewStreamServer(func(*glamour.Program, glamour.StreamServerConfig) (*glamour.StreamServer, error) {
		calls++
		if calls > 1 {
			select {
			case building <- struct{}{}:
			default:
			}
			<-release
		}
		return nil, errors.New("no server")
	}))
	n := startNode(t)
	in := glamourInbound{tag: "a", dir: t.TempDir(), upstream: n.addr, port: freePort(t)}
	startServer(t, in)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock) // before the box closes, which waits for the retry
	select {
	case <-building:
	case <-time.After(10 * time.Second):
		t.Fatal("the retry never started building")
	}

	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", in.port))
	require.NoError(t, err)
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	hello := make([]byte, len(nodeHello))
	_, err = io.ReadFull(c, hello)
	require.NoError(t, err, "spliced while the server is built")
	require.Equal(t, nodeHello, string(hello))
	unblock()
}

// Close ends the splices the inbound holds, closing the peer and the
// upstream, though both would stay open.
func TestCloseEndsSplices(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	ups := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			ups <- c
		}
	}()
	in := glamourInbound{tag: "a", dir: t.TempDir(), upstream: ln.Addr().String(), port: freePort(t)}
	b, err := startBox(t, serverConfig(t, in))
	require.NoError(t, err)

	peer, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", in.port))
	require.NoError(t, err)
	defer peer.Close()
	probe := bytes.Repeat([]byte("probe!"), 50)
	_, err = peer.Write(probe)
	require.NoError(t, err)
	var up net.Conn
	select {
	case up = <-ups:
	case <-time.After(10 * time.Second):
		t.Fatal("never spliced")
	}
	defer up.Close()
	// The relay has passed on everything the peer sent, so Close leaves no
	// unread bytes to reset either side.
	got := make([]byte, len(probe))
	up.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err = io.ReadFull(up, got)
	require.NoError(t, err)
	require.Equal(t, probe, got)
	require.NoError(t, b.Close())

	for name, c := range map[string]net.Conn{"peer": peer, "upstream": up} {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err := io.ReadAll(c)
		require.NoError(t, err, "%s is still open after Close", name)
	}
}

// Two spellings of one directory on a case-insensitive volume are one
// state_dir.
func TestDuplicateDirCase(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "State")
	require.NoError(t, os.Mkdir(dir, 0o700))
	other := filepath.Join(base, "STATE")
	if _, err := os.Stat(other); err != nil {
		t.Skip("the volume is case-sensitive")
	}
	a := glamourInbound{tag: "a", dir: dir, upstream: "127.0.0.1:1", port: freePort(t)}
	b := glamourInbound{tag: "b", dir: other, upstream: "127.0.0.1:1", key: otherKey, port: freePort(t)}
	startRefused(t, serverConfig(t, a, b), "same state_dir", "belongs to glamour inbound a")
}

// A state_dir whose symlink can't be followed, its target's parent being
// unsearchable, serves nothing, and builds nothing on the path as spelled;
// once the parent can be searched it resolves, through the link and "..",
// and serves from the directory it names.
func TestStateDirUnresolvedSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod doesn't restrict directories on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root searches any directory")
	}
	t.Cleanup(lglamour.SetServerRetry(100 * time.Millisecond))
	target := startOrigin(t)
	n := startNode(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	locked := filepath.Join(base, "locked")
	require.NoError(t, os.MkdirAll(filepath.Join(locked, "v1"), 0o700))
	real := filepath.Join(locked, "cache")
	require.NoError(t, os.Mkdir(real, 0o700))
	seedState(t, real)
	require.NoError(t, os.Symlink(filepath.Join(locked, "v1"), filepath.Join(base, "link")))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	in := glamourInbound{tag: "a", dir: base + "/link/../cache", upstream: n.addr, port: freePort(t)}
	startServer(t, in)

	_, sent, err := getVia(t, in.port, target)
	require.Error(t, err)
	require.Equal(t, sent, n.wait(t), "spliced from the first byte")
	_, err = os.Stat(filepath.Join(base, "cache"))
	require.ErrorIs(t, err, os.ErrNotExist, "a server built on the path as spelled")

	require.NoError(t, os.Chmod(locked, 0o700))
	servedEventually(t, in.port, target)
	_, err = os.Stat(filepath.Join(base, "cache"))
	require.ErrorIs(t, err, os.ErrNotExist, "a server built on the path as spelled")
}

// Two spellings of one directory not made yet, on a case-insensitive
// volume, are one state_dir.
func TestDuplicateDirCaseMissing(t *testing.T) {
	base := t.TempDir()
	probe := filepath.Join(base, "Probe")
	require.NoError(t, os.Mkdir(probe, 0o700))
	if _, err := os.Stat(filepath.Join(base, "PROBE")); err != nil {
		t.Skip("the volume is case-sensitive")
	}
	a := glamourInbound{tag: "a", dir: filepath.Join(base, "State"), upstream: "127.0.0.1:1", port: freePort(t)}
	b := glamourInbound{tag: "b", dir: filepath.Join(base, "STATE"), upstream: "127.0.0.1:1", key: otherKey, port: freePort(t)}
	require.ErrorContains(t, lglamour.CheckOptions(parseOptions(t, serverConfig(t, a, b))), "same state_dir")
}

// Two inbounds whose configured keys differ but derive the same stream key
// are duplicates: kdf raw over SHA-256(K), and kdf sha256-prefix with no
// info over K.
func TestDuplicateStreamKeyAlias(t *testing.T) {
	k := bytes.Repeat([]byte{0x5a}, 32)
	h := sha256.Sum256(k)
	prefixSpec := strings.Replace(lglamour.TestStreamSpec, `"key":{"kdf":"raw"}`, `"key":{"kdf":"sha256-prefix"}`, 1)
	require.NotEqual(t, lglamour.TestStreamSpec, prefixSpec)
	a := glamourInbound{tag: "a", dir: t.TempDir(), upstream: "127.0.0.1:1", key: base64.StdEncoding.EncodeToString(h[:]), port: freePort(t)}
	b := glamourInbound{tag: "b", dir: t.TempDir(), upstream: "127.0.0.1:1", key: base64.StdEncoding.EncodeToString(k), spec: prefixSpec, port: freePort(t)}
	startRefused(t, serverConfig(t, a, b), "same key", "same key")
}
