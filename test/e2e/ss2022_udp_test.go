package e2e

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/getlantern/geo"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/bufio"
	sjson "github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	sbox "github.com/sagernet/sing-box"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
	"github.com/getlantern/lantern-box/tracker/datacap"
	"github.com/getlantern/lantern-box/tracker/metrics"
)

const (
	ss2022Method   = "2022-blake3-aes-128-gcm"
	ss2022Password = "MDEyMzQ1Njc4OWFiY2RlZg=="
)

// batchProbe records whether the packet conns the router hands on can be
// read and written in batches through the trackers before it.
type batchProbe struct {
	access sync.Mutex
	conns  int
	reads  int
	writes int
}

func (p *batchProbe) RoutedConnection(_ context.Context, conn net.Conn, _ adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) net.Conn {
	return conn
}

func (p *batchProbe) RoutedPacketConnection(_ context.Context, conn N.PacketConn, _ adapter.InboundContext, _ adapter.Rule, _ adapter.Outbound) N.PacketConn {
	_, reads := bufio.CreatePacketBatchReadWaiter(conn)
	_, writes := bufio.CreatePacketBatchWriter(conn)
	p.access.Lock()
	defer p.access.Unlock()
	p.conns++
	if reads {
		p.reads++
	}
	if writes {
		p.writes++
	}
	return conn
}

func (p *batchProbe) RoutedFlow(context.Context, adapter.InboundContext, adapter.Rule, adapter.Outbound) tun.FlowTracker {
	return nil
}

// echoPair starts two echo servers on network, returning their addresses,
// or nil if network isn't available.
func echoPair(t *testing.T, network, address string) []M.Socksaddr {
	t.Helper()
	var out []M.Socksaddr
	for range 2 {
		e := echoServer(t, network, address)
		if e == nil {
			return nil
		}
		out = append(out, M.SocksaddrFromNet(e.LocalAddr()).Unwrap())
	}
	return out
}

// echoServer returns each datagram to its sender.
func echoServer(t *testing.T, network, address string) *net.UDPConn {
	t.Helper()
	addr, err := net.ResolveUDPAddr(network, address)
	require.NoError(t, err)
	conn, err := net.ListenUDP(network, addr)
	if err != nil {
		return nil
	}
	_ = conn.SetReadBuffer(4 << 20)
	t.Cleanup(func() { conn.Close() })
	go func() {
		b := make([]byte, 65535)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			_, _ = conn.WriteToUDPAddrPort(b[:n], from)
		}
	}()
	return conn
}

type datacapSidecar struct {
	access sync.Mutex
	bytes  map[string]int64
}

func (s *datacapSidecar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var report datacap.DataCapReport
		if err := json.NewDecoder(r.Body).Decode(&report); err == nil {
			s.access.Lock()
			s.bytes[report.DeviceID] += report.BytesUsed
			s.access.Unlock()
		}
	} else {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{}`))
}

func (s *datacapSidecar) snapshot() map[string]int64 {
	s.access.Lock()
	defer s.access.Unlock()
	out := make(map[string]int64, len(s.bytes))
	for k, v := range s.bytes {
		out[k] = v
	}
	return out
}

var (
	ss2022MetricsOnce sync.Once
	ss2022Reader      *sdkmetric.ManualReader
)

// ss2022MetricsReader installs a meter provider for the metrics tracker
// once per process: the tracker's instruments are global, and conns of an
// earlier run of the test may still be closing.
func ss2022MetricsReader() *sdkmetric.ManualReader {
	ss2022MetricsOnce.Do(func() {
		ss2022Reader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(ss2022Reader)))
		metrics.SetupMetricsManager(geo.NoLookup{}, "ss2022-udp-e2e")
	})
	return ss2022Reader
}

// proxyIO sums proxy.io by network.io.direction.
func proxyIO(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "proxy.io" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				direction, _ := dp.Attributes.Value(attribute.Key("network.io.direction"))
				out[direction.AsString()] += dp.Value
			}
		}
	}
	return out
}

// TestShadowsocks2022UDPRelay relays bursts of datagrams from several
// shadowsocks 2022 sessions, over IPv4 and IPv6, through an inbound with
// production's trackers, and checks each session gets back exactly what it
// sent, from where it sent it, in order per destination; that the trackers
// count every byte once; and that every session can be read and written in
// batches through the trackers.
func TestShadowsocks2022UDPRelay(t *testing.T) {
	// Each session sends to two destinations of one family: a session's
	// outbound socket takes the family of its first destination.
	families := [][]M.Socksaddr{echoPair(t, "udp4", "127.0.0.1:0")}
	if v6 := echoPair(t, "udp6", "[::1]:0"); v6 != nil {
		families = append(families, v6)
	} else {
		t.Log("no IPv6 loopback; relaying IPv4 only")
	}

	reader := ss2022MetricsReader()
	baseIO := proxyIO(t, reader)

	sidecar := &datacapSidecar{bytes: map[string]int64{}}
	sidecarServer := httptest.NewServer(sidecar)
	t.Cleanup(sidecarServer.Close)

	ctx := box.BaseContext()
	logger := log.NewNOPFactory().NewLogger("")
	probe := &batchProbe{}
	var port uint16
	startBoxOnFreePortsWith(t, ctx, func(free func(string) uint16) option.Options {
		port = free("udp")
		raw := fmt.Sprintf(`{
		  "log": {"disabled": true},
		  "inbounds": [{"type": "shadowsocks", "tag": "ss", "network": "udp", "listen": "127.0.0.1", "listen_port": %d, "method": %q, "password": %q}],
		  "outbounds": [{"type": "direct", "tag": "direct"}]
		}`, port, ss2022Method, ss2022Password)
		opts, err := sjson.UnmarshalExtendedContext[option.Options](ctx, []byte(raw))
		require.NoError(t, err)
		return opts
	}, func(b *sbox.Box) {
		b.Router().AppendTracker(clientcontext.NewManager(clientcontext.MatchBounds{Inbound: []string{""}, Outbound: []string{""}}, logger))
		// Each attempt's trackers run background loops; their cleanups run
		// after the box's, which is registered once it starts.
		mt := metrics.NewTracker(ctx)
		t.Cleanup(func() { _ = mt.Close() })
		b.Router().AppendTracker(mt)
		dc, err := datacap.NewDatacapTracker(datacap.Options{URL: sidecarServer.URL, ReportInterval: "1s"}, logger)
		require.NoError(t, err)
		t.Cleanup(dc.Close)
		b.Router().AppendTracker(dc)
		b.Router().AppendTracker(probe)
	})

	method, err := shadowaead_2022.NewWithPassword(ss2022Method, ss2022Password, time.Now)
	require.NoError(t, err)

	// At most flows*burst datagrams are in flight at once, within the
	// listener's 64-packet output queue, which drops what overflows it.
	const (
		flows   = 4
		devices = 2
		rounds  = 60
		burst   = 12
	)
	sent := map[string]int64{}
	var wantUp, wantDown int64
	var mu sync.Mutex
	var wg sync.WaitGroup
	var warmup sync.Mutex
	var ready sync.WaitGroup
	ready.Add(flows)
	for f := range flows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			markReady := sync.OnceFunc(ready.Done)
			defer markReady()
			device := fmt.Sprintf("ss2022-device-%d", f%devices)
			uc, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
			if !assert.NoError(t, err) {
				return
			}
			defer uc.Close()
			_ = uc.SetReadBuffer(4 << 20)
			pc := method.DialPacketConn(uc)
			destinations := families[f%len(families)]
			info, _ := json.Marshal(clientcontext.ClientInfo{DeviceID: device, Platform: "android", CountryCode: "IR", Version: "9.0.0"})
			if _, err := pc.WriteTo(append([]byte("CLIENTINFO2 "), info...), destinations[0].UDPAddr()); !assert.NoError(t, err) {
				return
			}
			var flowBytes int64
			b := make([]byte, 65535)
			// Open the session one flow at a time, one datagram per
			// destination: a burst from every flow at once, as the
			// sessions are being routed, can overflow the listener's
			// socket buffer.
			warmup.Lock()
			for d, destination := range destinations {
				probe := []byte(fmt.Sprintf("warmup %d %d", f, d))
				_, err := pc.WriteTo(probe, destination.UDPAddr())
				if err == nil {
					_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
					var n int
					n, _, err = pc.ReadFrom(b)
					if err == nil && string(b[:n]) != string(probe) {
						err = fmt.Errorf("warmup echo %q", b[:n])
					}
				}
				if !assert.NoError(t, err, "flow %d warmup", f) {
					warmup.Unlock()
					return
				}
				flowBytes += int64(len(probe))
			}
			warmup.Unlock()
			markReady()
			ready.Wait()
			for r := range rounds {
				pending := map[M.Socksaddr][][]byte{}
				for i := range burst {
					size := 16 + (f*131+r*17+i*29)%1385
					payload := make([]byte, size)
					binary.BigEndian.PutUint32(payload, uint32(f))
					binary.BigEndian.PutUint32(payload[4:], uint32(r))
					binary.BigEndian.PutUint32(payload[8:], uint32(i))
					for j := 12; j < size; j++ {
						payload[j] = byte(f + r + i + j)
					}
					destination := destinations[i%len(destinations)]
					if _, err := pc.WriteTo(payload, destination.UDPAddr()); !assert.NoError(t, err) {
						return
					}
					pending[destination] = append(pending[destination], payload)
					flowBytes += int64(size)
				}
				for got := 0; got < burst; got++ {
					_ = pc.SetReadDeadline(time.Now().Add(5 * time.Second))
					n, from, err := pc.ReadFrom(b)
					if !assert.NoError(t, err, "flow %d round %d: read %d of %d echoes", f, r, got, burst) {
						return
					}
					source := M.SocksaddrFromNet(from).Unwrap()
					queue := pending[source]
					if !assert.NotEmpty(t, queue, "flow %d: echo from %v, which wasn't sent to", f, source) {
						return
					}
					if !bytesEqual(queue[0], b[:n]) {
						t.Errorf("flow %d round %d: echo from %v is %s, want %s", f, r, source, describe(b[:n]), describe(queue[0]))
						return
					}
					pending[source] = queue[1:]
				}
			}
			mu.Lock()
			sent[device] += flowBytes
			wantUp += flowBytes
			wantDown += flowBytes
			mu.Unlock()
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	// Each byte relayed is counted once up and once down: proxy.io by
	// direction, and datacap by device.
	wantDevices := map[string]int64{}
	for device, n := range sent {
		wantDevices[device] = 2 * n
	}
	var gotIO map[string]int64
	var gotDevices map[string]int64
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		gotIO = proxyIO(t, reader)
		for direction, n := range baseIO {
			gotIO[direction] -= n
		}
		gotDevices = sidecar.snapshot()
		if gotIO["receive"] == wantUp && gotIO["transmit"] == wantDown && assert.ObjectsAreEqual(wantDevices, gotDevices) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	assert.Equal(t, map[string]int64{"receive": wantUp, "transmit": wantDown}, gotIO, "proxy.io")
	assert.Equal(t, wantDevices, gotDevices, "datacap bytes by device")

	probe.access.Lock()
	defer probe.access.Unlock()
	t.Logf("%d sessions routed: %d batch-readable, %d batch-writable through the trackers", probe.conns, probe.reads, probe.writes)
	assert.Equal(t, flows, probe.conns, "sessions routed")
	assert.Equal(t, flows, probe.reads, "sessions readable in batches")
	assert.Equal(t, flows, probe.writes, "sessions writable in batches")
}

func bytesEqual(a, b []byte) bool {
	return string(a) == string(b)
}

// describe names a test datagram by its flow, round and index.
func describe(p []byte) string {
	if len(p) < 12 {
		return fmt.Sprintf("%d bytes", len(p))
	}
	return fmt.Sprintf("flow %d round %d #%d (%d bytes)", binary.BigEndian.Uint32(p), binary.BigEndian.Uint32(p[4:]), binary.BigEndian.Uint32(p[8:]), len(p))
}

// pacedServer answers a datagram of a count with that many datagrams,
// one every interval, each carrying its index.
func pacedServer(t *testing.T, interval time.Duration) M.Socksaddr {
	t.Helper()
	conn := echoServer(t, "udp4", "127.0.0.1:0")
	conn.Close()
	paced, err := net.ListenUDP("udp4", conn.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	t.Cleanup(func() { paced.Close() })
	go func() {
		b := make([]byte, 65535)
		for {
			n, from, err := paced.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			if n != 4 {
				continue
			}
			count := binary.BigEndian.Uint32(b)
			go func() {
				for i := range count {
					reply := binary.BigEndian.AppendUint32(nil, i)
					if _, err := paced.WriteToUDPAddrPort(reply, from); err != nil {
						return
					}
					time.Sleep(interval)
				}
			}()
		}
	}()
	return M.SocksaddrFromNet(paced.LocalAddr()).Unwrap()
}

// TestShadowsocks2022UDPNATTimeout checks the batched relay keeps a
// session's NAT mapping as before: a downlink longer than the UDP timeout,
// written back in batches, keeps the mapping alive, and a session idle
// past the timeout gets a new one.
func TestShadowsocks2022UDPNATTimeout(t *testing.T) {
	const (
		timeout  = 2 * time.Second
		interval = 20 * time.Millisecond
		count    = 200 // 4s, twice the timeout
	)
	upstream := pacedServer(t, interval)
	ctx := box.BaseContext()
	probe := &batchProbe{}
	var port uint16
	startBoxOnFreePortsWith(t, ctx, func(free func(string) uint16) option.Options {
		port = free("udp")
		raw := fmt.Sprintf(`{
		  "log": {"disabled": true},
		  "inbounds": [{"type": "shadowsocks", "tag": "ss", "network": "udp", "listen": "127.0.0.1", "listen_port": %d, "udp_timeout": %q, "method": %q, "password": %q}],
		  "outbounds": [{"type": "direct", "tag": "direct"}]
		}`, port, timeout.String(), ss2022Method, ss2022Password)
		opts, err := sjson.UnmarshalExtendedContext[option.Options](ctx, []byte(raw))
		require.NoError(t, err)
		return opts
	}, func(b *sbox.Box) {
		b.Router().AppendTracker(probe)
	})
	method, err := shadowaead_2022.NewWithPassword(ss2022Method, ss2022Password, time.Now)
	require.NoError(t, err)
	uc, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
	require.NoError(t, err)
	defer uc.Close()
	pc := method.DialPacketConn(uc)
	sessions := func() int {
		probe.access.Lock()
		defer probe.access.Unlock()
		return probe.conns
	}
	request := func(n uint32) {
		_, err := pc.WriteTo(binary.BigEndian.AppendUint32(nil, n), upstream.UDPAddr())
		require.NoError(t, err)
	}
	b := make([]byte, 65535)
	read := func(n int) {
		for i := range n {
			require.NoError(t, pc.SetReadDeadline(time.Now().Add(2*time.Second)))
			got, _, err := pc.ReadFrom(b)
			require.NoError(t, err, "reply %d of %d", i, n)
			require.Equal(t, uint32(i), binary.BigEndian.Uint32(b[:got]))
		}
	}

	request(count)
	read(count)
	require.Equal(t, 1, sessions())
	// The client was silent for twice the timeout; only the downlink kept
	// the mapping, so the session continues.
	request(1)
	read(1)
	require.Equal(t, 1, sessions(), "the downlink didn't keep the NAT mapping alive")

	// Idle past the timeout, the next packet opens a new NAT session. (Its
	// replies carry a new server session ID, which the client refuses for a
	// minute after the last one, so they aren't read here.)
	time.Sleep(timeout + 1500*time.Millisecond)
	request(1)
	require.Eventually(t, func() bool { return sessions() == 2 }, 2*time.Second, 20*time.Millisecond, "an idle session outlived the UDP timeout")
}
