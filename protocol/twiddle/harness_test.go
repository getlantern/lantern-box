//go:build unix

package twiddle

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	boxoption "github.com/sagernet/sing-box/option"
	sbufio "github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/option"
	tw "github.com/getlantern/twiddle"
)

// The egress harness measures what twiddle costs an egress: memory per idle
// session and per idle stream, and CPU per GB in each direction. The egress
// runs in a child process -- this test binary re-executed -- through the real
// inbound path (peek, tw.Server, yamux, router), so its CPU and memory are
// measured apart from the clients driving it.
//
//	TWIDDLE_HARNESS=1 go test ./protocol/twiddle -run TestEgressHarness -v -timeout 30m
//
// Measure on Linux, as egresses run. On macOS the loopback write and kevent
// cost several times what they do on Linux and swamp the transport's own CPU.
// From a Mac, cross-compile with CGO_ENABLED=0 GOOS=linux go test -c and run
// the binary in a container.
//
// Optional: TWIDDLE_HARNESS_SESSIONS (default 1000), TWIDDLE_HARNESS_MB
// (default 1024, per direction), TWIDDLE_HARNESS_STREAMS (default 4, for the
// throughput phases), TWIDDLE_HARNESS_OUT (write the results as JSON there),
// TWIDDLE_HARNESS_ACTIVE (default 200, 0 to skip: sessions moving data to a
// slow reader at once, for live memory per busy session),
// TWIDDLE_HARNESS_PROFILE (a directory for the egress's heap profiles, idle
// and per active phase, and one CPU profile per throughput phase:
// egress-1.cpu download, egress-2.cpu upload, egress-5.cpu datagrams),
// TWIDDLE_HARNESS_MUX (the clients' mux, "yamux" or "tmux"; default yamux),
// TWIDDLE_HARNESS_UDP_MB (default 256, 0 to skip: datagrams of
// TWIDDLE_HARNESS_UDP_SIZE bytes, default 1200, echoed by the egress, counted
// both ways).
//
// To compare the muxes, run it once with each and compare the CPU-s/GB:
//
//	TWIDDLE_HARNESS=1 TWIDDLE_HARNESS_SESSIONS=200 TWIDDLE_HARNESS_ACTIVE=0 TWIDDLE_HARNESS_MUX=yamux \
//	  go test ./protocol/twiddle -run TestEgressHarness -v -timeout 30m
//	TWIDDLE_HARNESS=1 TWIDDLE_HARNESS_SESSIONS=200 TWIDDLE_HARNESS_ACTIVE=0 TWIDDLE_HARNESS_MUX=tmux \
//	  go test ./protocol/twiddle -run TestEgressHarness -v -timeout 30m
const (
	envHarness      = "TWIDDLE_HARNESS"
	envHarnessChild = "TWIDDLE_HARNESS_EGRESS"
	envHarnessKey   = "TWIDDLE_HARNESS_KEY"

	// The router reads the requested behaviour from the destination port.
	portDownload = 1
	portUpload   = 2
	portIdle     = 3
	// portSlowUpload is an upload the stand-in upstream drains slowly, so the
	// egress buffers what the client sends faster than the upstream takes.
	portSlowUpload = 4
	// portDatagrams echoes datagrams through the relay's batch copy.
	portDatagrams = 5

	harnessCover = "www.cloudflare.com"
)

// egressStats is what the child reports. Memory is read after a forced GC, so
// it is live memory rather than garbage awaiting collection.
type egressStats struct {
	CPUNanos   int64  `json:"cpu_ns"`
	HeapInuse  uint64 `json:"heap_inuse"`
	StackInuse uint64 `json:"stack_inuse"`
	Sys        uint64 `json:"sys"`
	Goroutines int    `json:"goroutines"`
}

func (s egressStats) live() int64 { return int64(s.HeapInuse + s.StackInuse) }

func processCPU() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	tv := func(t syscall.Timeval) int64 { return int64(t.Sec)*1e9 + int64(t.Usec)*1e3 }
	return tv(ru.Utime) + tv(ru.Stime)
}

// harnessRouter is the egress's upstream: it serves or swallows bytes in
// process, so nothing but the tunnel is measured.
type harnessRouter struct {
	adapter.Router
}

var harnessChunk = make([]byte, 32<<10)

func (r *harnessRouter) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	r.RouteConnectionEx(ctx, conn, metadata, nil)
	return nil
}

func (r *harnessRouter) RouteConnectionEx(_ context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	defer conn.Close()
	var err error
	switch metadata.Destination.Port {
	case portDownload:
		var size [8]byte
		if _, err = io.ReadFull(conn, size[:]); err != nil {
			break
		}
		for left := int64(binary.BigEndian.Uint64(size[:])); left > 0 && err == nil; {
			n := min(left, int64(len(harnessChunk)))
			_, err = conn.Write(harnessChunk[:n])
			left -= n
		}
		if err == nil {
			_, err = io.Copy(io.Discard, conn)
		}
	case portUpload:
		var size [8]byte
		if _, err = io.ReadFull(conn, size[:]); err != nil {
			break
		}
		if _, err = io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint64(size[:]))); err == nil {
			_, err = conn.Write([]byte{1})
		}
	case portSlowUpload:
		err = slowRead(conn)
	default:
		// Held with a 1-byte read so the stream's cost is the tunnel's, not a
		// copy buffer this stand-in upstream would otherwise park on it.
		var b [1]byte
		for err == nil {
			_, err = conn.Read(b[:])
		}
	}
	closeHandled(onClose, err)
}

func (r *harnessRouter) RoutePacketConnectionEx(_ context.Context, conn N.PacketConn, md adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if md.Destination.Port != portDatagrams {
		_ = conn.Close()
		closeHandled(onClose, nil)
		return
	}
	go func() {
		// The copy loop a relay runs, batching where both ends can.
		_, err := sbufio.CopyPacket(conn, conn)
		_ = conn.Close()
		closeHandled(onClose, err)
	}()
}

// TestHarnessEgress is the child: an egress that answers "stats" on stdin.
func TestHarnessEgress(t *testing.T) {
	if os.Getenv(envHarnessChild) != "1" {
		t.Skip("run by TestEgressHarness")
	}
	ctx := context.Background()
	ib, err := NewInbound(ctx, &harnessRouter{}, log.NewNOPFactory().Logger(), "in", option.TwiddleInboundOptions{
		TicketKey: os.Getenv(envHarnessKey), MasqueradeUpstream: harnessCover + ":443",
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go ib.(*Inbound).NewConnection(ctx, c, adapter.InboundContext{}, func(error) {})
		}
	}()
	fmt.Println("ADDR", ln.Addr())
	in := bufio.NewScanner(os.Stdin)
	var cpuProfile *os.File
	for in.Scan() {
		cmd, arg, _ := strings.Cut(in.Text(), " ")
		switch cmd {
		case "cpu-start":
			if cpuProfile, err = os.Create(arg); err == nil {
				err = pprof.StartCPUProfile(cpuProfile)
			}
			fmt.Println("OK", err)
			continue
		case "cpu-stop":
			pprof.StopCPUProfile()
			if cpuProfile != nil {
				cpuProfile.Close()
			}
			fmt.Println("OK")
			continue
		case "heap":
			runtime.GC()
			f, ferr := os.Create(arg)
			if ferr == nil {
				ferr = pprof.Lookup("heap").WriteTo(f, 0)
				f.Close()
			}
			fmt.Println("OK", ferr)
			continue
		case "cpu":
			// Collect first, before and after a window alike, so each window
			// pays for its own garbage and none of the window before's.
			runtime.GC()
			fmt.Println("CPU", processCPU())
			continue
		case "stats":
		default:
			return
		}
		runtime.GC()
		debug.FreeOSMemory()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		b, _ := json.Marshal(egressStats{
			CPUNanos: processCPU(), HeapInuse: ms.HeapInuse, StackInuse: ms.StackInuse,
			Sys: ms.Sys, Goroutines: runtime.NumGoroutine(),
		})
		fmt.Println("STATS", string(b))
	}
}

type egressChild struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Scanner
	addr *net.TCPAddr
}

func startEgress(t *testing.T, key *tw.TicketKey) *egressChild {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHarnessEgress$", "-test.count=1", "-test.timeout=0")
	cmd.Env = append(os.Environ(), envHarnessChild+"=1", envHarnessKey+"="+hex.EncodeToString(key[:]))
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &egressChild{cmd: cmd, in: in, out: bufio.NewScanner(stdout)}
	t.Cleanup(func() { in.Close(); cmd.Wait() })
	line := c.next(t, "ADDR ")
	addr, err := net.ResolveTCPAddr("tcp", line)
	if err != nil {
		t.Fatal(err)
	}
	c.addr = addr
	return c
}

func (c *egressChild) next(t *testing.T, prefix string) string {
	t.Helper()
	for c.out.Scan() {
		if rest, ok := strings.CutPrefix(c.out.Text(), prefix); ok {
			return rest
		}
	}
	t.Fatalf("egress exited before reporting %q: %v", prefix, c.out.Err())
	return ""
}

// cpu reads the egress's CPU time after a GC, without stats's scavenge, so a
// measured window holds the egress's own work and the collection of its own
// garbage.
func (c *egressChild) cpu(t *testing.T) int64 {
	t.Helper()
	if _, err := io.WriteString(c.in, "cpu\n"); err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseInt(c.next(t, "CPU "), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (c *egressChild) stats(t *testing.T) egressStats {
	t.Helper()
	if _, err := io.WriteString(c.in, "stats\n"); err != nil {
		t.Fatal(err)
	}
	var s egressStats
	if err := json.Unmarshal([]byte(c.next(t, "STATS ")), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// profile asks the egress to act on a profile and waits for it to confirm.
// It is a no-op unless TWIDDLE_HARNESS_PROFILE names a directory.
func (c *egressChild) profile(t *testing.T, cmd, name string) {
	t.Helper()
	dir := os.Getenv("TWIDDLE_HARNESS_PROFILE")
	if dir == "" {
		return
	}
	line := cmd
	if name != "" {
		line += " " + filepath.Join(dir, name)
	}
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(c.next(t, "OK")); got != "" && got != "<nil>" {
		t.Fatalf("egress %s: %s", cmd, got)
	}
}

func harnessEnvInt(t *testing.T, name string, def int) int {
	return harnessEnvIntMin(t, name, def, 1)
}

func harnessEnvIntMin(t *testing.T, name string, def, least int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < least {
		t.Fatalf("%s=%q is not an integer of at least %d", name, v, least)
	}
	return n
}

// harnessResult is one run, in the units a before/after comparison needs.
type harnessResult struct {
	Sessions             int     `json:"sessions"`
	BytesPerIdleSession  float64 `json:"bytes_per_idle_session"`
	GoroutinesPerSession float64 `json:"goroutines_per_session"`
	BytesPerIdleStream   float64 `json:"bytes_per_idle_stream"`
	// Live egress memory per session while every session moves data to a
	// slow reader: a slow client on download, a slow upstream on upload.
	ActiveSessions                int      `json:"active_sessions"`
	BytesPerActiveDownloadSession float64  `json:"bytes_per_active_download_session"`
	BytesPerActiveUploadSession   float64  `json:"bytes_per_active_upload_session"`
	Streams                       int      `json:"streams"`
	MB                            int      `json:"mb"`
	Download                      flowCost `json:"download"`
	Upload                        flowCost `json:"upload"`
	Datagrams                     flowCost `json:"datagrams"`
	Mux                           string   `json:"mux"`
}

type flowCost struct {
	MBps              float64 `json:"mb_per_s"`
	ServerCPUSecPerGB float64 `json:"server_cpu_s_per_gb"`
	ClientCPUSecPerGB float64 `json:"client_cpu_s_per_gb"`
}

func TestEgressHarness(t *testing.T) {
	if os.Getenv(envHarness) != "1" {
		t.Skip("set " + envHarness + "=1 to run the egress harness")
	}
	sessions := harnessEnvInt(t, "TWIDDLE_HARNESS_SESSIONS", 1000)
	mb := harnessEnvInt(t, "TWIDDLE_HARNESS_MB", 1024)
	streams := harnessEnvInt(t, "TWIDDLE_HARNESS_STREAMS", 4)
	udpMB := harnessEnvIntMin(t, "TWIDDLE_HARNESS_UDP_MB", 256, 0)
	udpSize := harnessEnvInt(t, "TWIDDLE_HARNESS_UDP_SIZE", 1200)
	mux := os.Getenv("TWIDDLE_HARNESS_MUX")

	key, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	egress := startEgress(t, key)
	ctx := context.Background()
	logger := log.NewNOPFactory().Logger()
	clientID := uint64(0)
	newOutbound := func() *Outbound {
		clientID++
		cred, err := key.Issue(clientID, tw.DefaultTicketLen)
		if err != nil {
			t.Fatal(err)
		}
		ob, err := NewOutbound(ctx, nil, logger, "out", option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(egress.addr.Port)},
			Ticket:        base64.StdEncoding.EncodeToString(cred.Ticket),
			PSK:           hex.EncodeToString(cred.PSK[:]),
			CoverSNI:      harnessCover,
			Mux:           mux,
		})
		if err != nil {
			t.Fatal(err)
		}
		return ob.(*Outbound)
	}
	res := harnessResult{Sessions: sessions, Streams: streams, MB: mb, Mux: mux}

	// Idle sessions, then one idle stream on each.
	base := egress.stats(t)
	obs := make([]*Outbound, sessions)
	for i := range obs {
		obs[i] = newOutbound()
		if err := harnessIdleSession(ctx, obs[i]); err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
	}
	time.Sleep(time.Second)
	idle := egress.stats(t)
	res.BytesPerIdleSession = float64(idle.live()-base.live()) / float64(sessions)
	res.GoroutinesPerSession = float64(idle.Goroutines-base.Goroutines) / float64(sessions)

	idleDest := M.ParseSocksaddrHostPort("192.0.2.1", portIdle)
	conns := make([]net.Conn, sessions)
	for i, ob := range obs {
		if conns[i], err = ob.DialContext(ctx, N.NetworkTCP, idleDest); err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
	}
	time.Sleep(time.Second)
	withStreams := egress.stats(t)
	res.BytesPerIdleStream = float64(withStreams.live()-idle.live()) / float64(sessions)
	egress.profile(t, "heap", "egress-idle.heap")
	for i, ob := range obs {
		conns[i].Close()
		ob.Close()
	}
	// Let both ends finish tearing those sessions down, so that work is not
	// counted against the phases that follow.
	settle(t, egress)

	// Active sessions: each moves data to a reader slower than the tunnel, as
	// phones on mobile links are, so writes back up where a fast loopback
	// reader would hide them.
	active := harnessEnvIntMin(t, "TWIDDLE_HARNESS_ACTIVE", 200, 0)
	res.ActiveSessions = active
	activePhase := func(port uint16, name string) float64 {
		settle(t, egress)
		before := egress.stats(t)
		actx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		var moving atomic.Int32
		errs := make(chan error, active)
		aobs := make([]*Outbound, active)
		for i := range aobs {
			aobs[i] = newOutbound()
			wg.Add(1)
			go func(ob *Outbound) {
				defer wg.Done()
				// Errors once the phase is cancelled are its teardown.
				if err := runSlowFlow(actx, ob, port, func() { moving.Add(1) }); err != nil && actx.Err() == nil {
					errs <- err
				}
			}(aobs[i])
		}
		stop := func() {
			cancel()
			for _, ob := range aobs {
				ob.Close()
			}
			wg.Wait()
		}
		// Sample only once every session is moving data: memory is divided
		// by active, so a transfer that failed or never started would
		// understate the cost of one that runs.
		for deadline := time.Now().Add(30 * time.Second); int(moving.Load()) < active; time.Sleep(50 * time.Millisecond) {
			select {
			case err := <-errs:
				stop()
				t.Fatalf("%s: a transfer failed: %v", name, err)
			default:
			}
			if time.Now().After(deadline) {
				stop()
				t.Fatalf("%s: %d of %d transfers moving after 30s", name, moving.Load(), active)
			}
		}
		time.Sleep(3 * time.Second)
		during := egress.stats(t)
		egress.profile(t, "heap", name)
		stop()
		// After stop has joined every transfer, errs holds every failure from
		// before the cancel, including one sent after the sample was taken.
		select {
		case err := <-errs:
			t.Fatalf("%s: a transfer failed: %v", name, err)
		default:
		}
		return float64(during.live()-before.live()) / float64(active)
	}
	if active > 0 {
		res.BytesPerActiveDownloadSession = activePhase(portDownload, "egress-active-download.heap")
		res.BytesPerActiveUploadSession = activePhase(portSlowUpload, "egress-active-upload.heap")
	}
	settle(t, egress)

	// Throughput: one session, several concurrent streams, as a browser tab
	// multiplexes.
	ob := newOutbound()
	defer ob.Close()
	flow := func(port uint16) flowCost {
		total := int64(mb) << 20
		per := total / int64(streams)
		egress.profile(t, "cpu-start", fmt.Sprintf("egress-%d.cpu", port))
		before := egress.cpu(t)
		runtime.GC()
		clientBefore, start := processCPU(), time.Now()
		var wg sync.WaitGroup
		errs := make(chan error, streams)
		for range streams {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- runFlow(ctx, ob, port, per)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		elapsed := time.Since(start)
		runtime.GC()
		clientCPU := processCPU() - clientBefore
		after := egress.cpu(t)
		egress.profile(t, "cpu-stop", "")
		gb := float64(per*int64(streams)) / (1 << 30)
		return flowCost{
			MBps:              float64(per*int64(streams)) / (1 << 20) / elapsed.Seconds(),
			ServerCPUSecPerGB: float64(after-before) / 1e9 / gb,
			ClientCPUSecPerGB: float64(clientCPU) / 1e9 / gb,
		}
	}
	res.Download = flow(portDownload)
	res.Upload = flow(portUpload)
	if udpMB > 0 {
		egress.profile(t, "cpu-start", fmt.Sprintf("egress-%d.cpu", portDatagrams))
		before := egress.cpu(t)
		start := time.Now()
		moved, err := runDatagrams(ctx, ob, int64(udpMB)<<20, udpSize)
		if err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(start)
		after := egress.cpu(t)
		egress.profile(t, "cpu-stop", "")
		gb := float64(moved) / (1 << 30)
		res.Datagrams = flowCost{MBps: float64(moved) / (1 << 20) / elapsed.Seconds(), ServerCPUSecPerGB: float64(after-before) / 1e9 / gb}
		t.Logf("datagram %7.0f MB/s  egress %.2f CPU-s/GB  (%d-byte datagrams echoed, both ways counted)",
			res.Datagrams.MBps, res.Datagrams.ServerCPUSecPerGB, udpSize)
	}

	t.Logf("idle session: %.0f B live on the egress, %.1f goroutines (over %d sessions)",
		res.BytesPerIdleSession, res.GoroutinesPerSession, sessions)
	t.Logf("idle stream:  %.0f B live on the egress", res.BytesPerIdleStream)
	t.Logf("active session: %.0f B live on the egress downloading, %.0f B uploading (over %d sessions)",
		res.BytesPerActiveDownloadSession, res.BytesPerActiveUploadSession, active)
	for _, f := range []struct {
		name string
		c    flowCost
	}{{"download", res.Download}, {"upload", res.Upload}} {
		t.Logf("%-8s %7.0f MB/s  egress %.2f CPU-s/GB  client %.2f CPU-s/GB  (%d MB over %d streams)",
			f.name, f.c.MBps, f.c.ServerCPUSecPerGB, f.c.ClientCPUSecPerGB, mb, streams)
	}
	if out := os.Getenv("TWIDDLE_HARNESS_OUT"); out != "" {
		b, _ := json.MarshalIndent(res, "", "  ")
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func runFlow(ctx context.Context, ob *Outbound, port uint16, size int64) error {
	conn, err := ob.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddrHostPort("192.0.2.1", port))
	if err != nil {
		return err
	}
	defer conn.Close()
	var hdr [8]byte
	binary.BigEndian.PutUint64(hdr[:], uint64(size))
	if _, err := conn.Write(hdr[:]); err != nil {
		return err
	}
	if port == portDownload {
		_, err = io.CopyN(io.Discard, conn, size)
		return err
	}
	for left := size; left > 0; {
		n := min(left, int64(len(harnessChunk)))
		if _, err := conn.Write(harnessChunk[:n]); err != nil {
			return err
		}
		left -= n
	}
	var ack [1]byte
	_, err = io.ReadFull(conn, ack[:])
	return err
}

// settle waits for the egress's goroutine count to stop falling, so sessions
// torn down by one phase are not counted against the next.
func settle(t *testing.T, egress *egressChild) {
	for prev, steady, deadline := -1, 0, time.Now().Add(30*time.Second); steady < 3; {
		g := egress.stats(t).Goroutines
		if g == prev {
			steady++
		} else {
			steady = 0
		}
		prev = g
		if time.Now().After(deadline) {
			t.Logf("egress still settling after 30s at %d goroutines; measuring anyway", g)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// slowRate is how fast a slow reader takes bytes: 4 KiB every 4 ms, about
// 1 MB/s, a phone on a fair mobile link.
const (
	slowChunk = 4 << 10
	slowEvery = 4 * time.Millisecond
)

func slowRead(r io.Reader) error {
	buf := make([]byte, slowChunk)
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		time.Sleep(slowEvery)
	}
}

// runSlowFlow streams until ctx ends or a transfer fails: on portDownload
// the client reads slowly, on portSlowUpload it writes as fast as the tunnel
// takes. moving is called once data has gone through.
func runSlowFlow(ctx context.Context, ob *Outbound, port uint16, moving func()) error {
	conn, err := ob.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddrHostPort("192.0.2.1", port))
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); conn.Close() }()
	if port == portDownload {
		var hdr [8]byte
		binary.BigEndian.PutUint64(hdr[:], 1<<40)
		if _, err := conn.Write(hdr[:]); err != nil {
			return err
		}
		buf := make([]byte, slowChunk)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return err
		}
		moving()
		return slowRead(conn)
	}
	for first := true; ; first = false {
		if _, err := conn.Write(harnessChunk); err != nil {
			return err
		}
		if first {
			moving()
		}
	}
}

// harnessIdleSession opens ob's tunnel and has it reach the egress's mux, so
// the egress holds a session as it would for a client between requests.
func harnessIdleSession(ctx context.Context, ob *Outbound) error {
	if !ob.wantTmux {
		_, _, err := ob.ensureSession(ctx)
		return err
	}
	s, _, err := ob.ensureTmSession(ctx)
	if err != nil {
		return err
	}
	// A tmux client sends nothing until its first frame; a ping makes the
	// egress read the preface and build the session.
	if err := s.writeControl(frPing, 0, 0); err != nil {
		return err
	}
	select {
	case <-s.confirmed:
		return nil
	case <-s.closed:
		return s.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runDatagrams sends total bytes of size-byte datagrams for the egress to
// echo, keeping a bounded number in flight so none is dropped for want of
// room, and returns the bytes moved both ways.
func runDatagrams(ctx context.Context, ob *Outbound, total int64, size int) (int64, error) {
	conn, err := ob.DialContext(ctx, N.NetworkUDP, M.ParseSocksaddrHostPort("192.0.2.1", portDatagrams))
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	count := int(total / int64(size))
	const inFlight = 128
	credits := make(chan struct{}, inFlight)
	for range inFlight {
		credits <- struct{}{}
	}
	errc := make(chan error, 1)
	go func() {
		p := make([]byte, size)
		for range count {
			<-credits
			if _, err := conn.Write(p); err != nil {
				errc <- err
				return
			}
		}
		errc <- nil
	}()
	p := make([]byte, size+64)
	var got int64
	for i := 0; i < count; i++ {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := conn.Read(p)
		if err != nil {
			return 2 * got, fmt.Errorf("after %d of %d datagrams: %w", i, count, err)
		}
		got += int64(n)
		credits <- struct{}{}
	}
	return 2 * got, <-errc
}
