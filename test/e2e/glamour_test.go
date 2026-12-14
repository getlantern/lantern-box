package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
)

const glamourSNI = "proxy.glamour.example"

// TestGlamourDetour sends an HTTPS-proxy outbound through a glamour
// outbound as its detour. The proxy's ClientHello must reach the server cut
// into the records the spec asks for, none holding the whole server name,
// and a page must load through the proxy. The server address is a domain
// that only the route's default domain resolver knows, and the glamour
// outbound resolves it there.
func TestGlamourDetour(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer origin.Close()
	proxyAddr := startTLSConnectProxy(t, origin)
	relay := startRecordingRelay(t, proxyAddr)

	boxCtx := box.BaseContext()
	var clientPort uint16
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		clientPort = port("tcp")
		return glamourOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"dns": {"servers": [
				{"type": "local", "tag": "local"},
				{"type": "hosts", "tag": "hosts", "predefined": {"proxy.glamour.test": "127.0.0.1"}}
			]},
			"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [
				{"type": "http", "tag": "proxy", "server": "proxy.glamour.test", "server_port": %d,
				 "tls": {"enabled": true, "server_name": %q, "insecure": true},
				 "detour": "shape"},
				{"type": "glamour", "tag": "shape", "spec": %q}
			],
			"route": {"final": "proxy", "default_domain_resolver": "hosts"}
		}`, clientPort, relay.port, glamourSNI,
			`{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"},
			  "do": [{"split": {"field": "records", "pieces": 3, "at": ["tls.sni.middle"]}}]}]}`))
	})

	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", clientPort))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}}
	resp, err := client.Get(origin.URL)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, "ok", string(body))

	recs := helloRecords(t, relay.received())
	require.Len(t, recs, 3, "the ClientHello's records")
	for _, r := range recs {
		require.NotContains(t, string(r), glamourSNI, "a record holds the whole server name")
	}
	require.Contains(t, string(bytes.Join(recs, nil)), glamourSNI, "the records rejoin to the ClientHello")
}

// TestGlamourBadSpec builds glamour outbounds whose spec is missing,
// doesn't compile, or has no tls.client_hello rules, or whose dial fields
// it refuses. The box must still
// start, and dialing through each must fail with its reason. The last
// spec's empty objects must reach glamour intact: it compiles, so the
// reason is the missing rules.
func TestGlamourBadSpec(t *testing.T) {
	tls := `{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"}, "do": [{"segment": {"pieces": 2}}]}]}`
	for _, c := range []struct{ spec, extra, want string }{
		{``, ``, "missing spec"},
		{`{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"}, "do": [{"segment": {"pieces": 99}}]}]}`, ``, "compiling spec"},
		{`{"shaping": 1, "rules": [{"on": {"unit": "quic.datagram", "dir": "out"},
			"do": [{"duplicate": {}, "branches": [[], [{"inject": {"size": 8, "content": {"random": {}}}}]]}]}]}`, ``, "no tls.client_hello rules"},
		// sing-box's dialer would refuse this pair, failing the box; the
		// outbound refuses tcp_fast_open before it builds one.
		{tls, `, "tcp_fast_open": true, "network_strategy": "default"`, "tcp_fast_open"},
		{tls, `, "detour": "out"}, {"type": "direct", "tag": "out"`, "dials the network itself"},
		{tls, `, "detour": "missing"`, "dials the network itself"},
	} {
		boxCtx := box.BaseContext()
		b := startBoxOnFreePorts(t, boxCtx, func(func(string) uint16) option.Options {
			return glamourOptions(boxCtx, t, fmt.Sprintf(`{
				"log": {"level": "panic"},
				"outbounds": [{"type": "glamour", "tag": "shape", "spec": %q%s}]
			}`, c.spec, c.extra))
		})
		out, ok := b.Outbound().Outbound("shape")
		require.True(t, ok)
		_, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("127.0.0.1:1"))
		require.ErrorContains(t, err, c.want)
	}
}

// TestGlamourDNSRule resolves the proxy's server name through a DNS rule
// that matches the glamour outbound by tag: the outbound must say it is the
// one dialing, or the rule is skipped and the name doesn't resolve.
func TestGlamourDNSRule(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer origin.Close()
	proxyAddr := startTLSConnectProxy(t, origin)
	_, proxyPort, _ := net.SplitHostPort(proxyAddr)

	boxCtx := box.BaseContext()
	var clientPort uint16
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		clientPort = port("tcp")
		return glamourOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"dns": {
				"servers": [
					{"type": "local", "tag": "local"},
					{"type": "hosts", "tag": "hosts", "predefined": {"proxy.glamour.test": "127.0.0.1"}}
				],
				"rules": [{"outbound": ["shape"], "server": "hosts"}]
			},
			"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [
				{"type": "http", "tag": "proxy", "server": "proxy.glamour.test", "server_port": %s,
				 "tls": {"enabled": true, "server_name": %q, "insecure": true},
				 "detour": "shape"},
				{"type": "glamour", "tag": "shape", "spec": %q}
			],
			"route": {"final": "proxy"}
		}`, clientPort, proxyPort, glamourSNI,
			`{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"}, "do": [{"segment": {"pieces": 2}}]}]}`))
	})

	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", clientPort))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}}
	resp, err := client.Get(origin.URL)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, "ok", string(body))
}

// TestGlamourSegment sends the proxy's ClientHello through a segment-only
// spec, cut inside the server name with a gap long enough that TCP can't
// coalesce the writes. The relay must see the first write end at the
// middle of the name, the ClientHello must stay one record, and the page
// must load.
func TestGlamourSegment(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer origin.Close()
	relay := startRecordingRelay(t, startTLSConnectProxy(t, origin))

	boxCtx := box.BaseContext()
	var clientPort uint16
	startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
		clientPort = port("tcp")
		return glamourOptions(boxCtx, t, fmt.Sprintf(`{
			"log": {"level": "error"},
			"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
			"outbounds": [
				{"type": "http", "tag": "proxy", "server": "127.0.0.1", "server_port": %d,
				 "tls": {"enabled": true, "server_name": %q, "insecure": true},
				 "detour": "shape"},
				{"type": "glamour", "tag": "shape", "spec": %q}
			],
			"route": {"final": "proxy"}
		}`, clientPort, relay.port, glamourSNI,
			`{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"},
			  "do": [{"segment": {"pieces": 2, "at": ["tls.sni.middle"], "delay_ms": 200}}]}]}`))
	})

	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", clientPort))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}}
	resp, err := client.Get(origin.URL)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, "ok", string(body))

	require.Len(t, helloRecords(t, relay.received()), 1, "segmenting keeps the stack's one record")
	before := relay.beforeGap(100 * time.Millisecond)
	half := glamourSNI[:len(glamourSNI)/2]
	require.True(t, bytes.HasSuffix(before, []byte(half)), "the first write ends at the middle of the name")
}

// TestGlamourHalfClose routes a TCP connection straight through a glamour
// outbound to a server that answers only once it reads EOF. The client's
// half-close must reach the server as a half-close, after every byte sent,
// even a partial TLS record the outbound held, so the answer comes back.
func TestGlamourHalfClose(t *testing.T) {
	// Plain bytes, and the start of a TLS handshake record, which the
	// outbound holds as a possible ClientHello until the half-close.
	for _, sent := range []string{"hello", "\x16\x03\x01\x02\x00\x01\x00\x01\xfc\x03\x03"} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { ln.Close() })
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			got, _ := io.ReadAll(c) // until the client's EOF
			io.WriteString(c, "got "+string(got))
		}()

		boxCtx := box.BaseContext()
		var clientPort uint16
		startBoxOnFreePorts(t, boxCtx, func(port func(string) uint16) option.Options {
			clientPort = port("tcp")
			return glamourOptions(boxCtx, t, fmt.Sprintf(`{
				"log": {"level": "error"},
				"inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": %d}],
				"outbounds": [{"type": "glamour", "tag": "shape", "spec": %q}],
				"route": {"final": "shape"}
			}`, clientPort,
				`{"shaping": 1, "rules": [{"on": {"unit": "tls.client_hello", "dir": "out"}, "do": [{"segment": {"pieces": 2}}]}]}`))
		})

		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", clientPort))
		require.NoError(t, err)
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr(), ln.Addr())
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		io.WriteString(c, sent)
		require.NoError(t, c.(*net.TCPConn).CloseWrite())
		reply, err := io.ReadAll(br)
		require.NoError(t, err)
		require.Equal(t, "got "+sent, string(reply), "%q", sent)
	}
}

func glamourOptions(ctx context.Context, t *testing.T, raw string) option.Options {
	t.Helper()
	opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(raw))
	require.NoError(t, err)
	return opts
}

// startTLSConnectProxy serves HTTP CONNECT over TLS, with origin's test
// certificate, to origin only.
func startTLSConnectProxy(t *testing.T, origin *httptest.Server) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: origin.TLS.Certificates})
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	target := origin.Listener.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				go func() { io.Copy(up, br); up.Close() }()
				io.Copy(c, up)
			}()
		}
	}()
	return ln.Addr().String()
}

// recordingRelay forwards TCP connections to a target and keeps the bytes
// the first connection's client sent.
type recordingRelay struct {
	port  uint16
	mu    sync.Mutex
	buf   []byte
	reads []timedRead
	seen  bool
}

type timedRead struct {
	at time.Time
	n  int
}

func startRecordingRelay(t *testing.T, target string) *recordingRelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	r := &recordingRelay{port: uint16(ln.Addr().(*net.TCPAddr).Port)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			first := !r.seen
			r.seen = true
			r.mu.Unlock()
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { io.Copy(c, up); c.Close() }()
				b := make([]byte, 4096)
				for {
					n, err := c.Read(b)
					if n > 0 {
						if first {
							r.mu.Lock()
							r.buf = append(r.buf, b[:n]...)
							r.reads = append(r.reads, timedRead{time.Now(), n})
							r.mu.Unlock()
						}
						if _, werr := up.Write(b[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						up.(*net.TCPConn).CloseWrite()
						return
					}
				}
			}()
		}
	}()
	return r
}

// beforeGap returns the bytes the first connection's client sent before the
// first pause of at least gap between two reads.
func (r *recordingRelay) beforeGap(gap time.Duration) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for i, rd := range r.reads {
		if i > 0 && rd.at.Sub(r.reads[i-1].at) >= gap {
			return bytes.Clone(r.buf[:n])
		}
		n += rd.n
	}
	return bytes.Clone(r.buf)
}

func (r *recordingRelay) received() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Clone(r.buf)
}

// helloRecords returns the payloads of the TLS records that carry the
// ClientHello at the start of b.
func helloRecords(t *testing.T, b []byte) [][]byte {
	t.Helper()
	var recs [][]byte
	var msg []byte
	for len(b) >= 5 {
		require.Equal(t, byte(0x16), b[0], "a handshake record")
		n := int(binary.BigEndian.Uint16(b[3:]))
		require.GreaterOrEqual(t, len(b), 5+n, "a whole record")
		recs = append(recs, b[5:5+n])
		msg = append(msg, b[5:5+n]...)
		b = b[5+n:]
		if len(msg) >= 4 && len(msg) >= 4+(int(msg[1])<<16|int(msg[2])<<8|int(msg[3])) {
			require.Equal(t, byte(1), msg[0], "a ClientHello")
			return recs
		}
	}
	t.Fatalf("no whole ClientHello in %d bytes: %s", len(b), strings.TrimSpace(fmt.Sprintf("%x", b[:min(len(b), 16)])))
	return nil
}
