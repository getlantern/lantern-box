package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type sinkMode string

const (
	modeHold    sinkMode = "hold"
	modeEcho    sinkMode = "echo"
	modeDiscard sinkMode = "discard"
	modeSource  sinkMode = "source"
	modeStall   sinkMode = "stall"
	modeSlow    sinkMode = "slow"
)

func parseMode(s string) (sinkMode, error) {
	switch m := sinkMode(s); m {
	case modeHold, modeEcho, modeDiscard, modeSource, modeStall, modeSlow:
		return m, nil
	}
	return "", fmt.Errorf("unknown mode %q: want hold, echo, discard, source, stall or slow", s)
}

// withholdsReads reports whether connections in mode m leave data unread, so
// that a peer's close can sit behind it unseen.
func (m sinkMode) withholdsReads() bool { return m == modeStall || m == modeSlow }

const (
	// idleReadSize is all an idle connection holds besides its goroutine.
	idleReadSize = 512
	busyReadSize = 32 << 10
	// busyReadWait bounds how long a connection keeps a busy buffer once
	// its data stops.
	busyReadWait = 50 * time.Millisecond
)

var busyBuffers = sync.Pool{New: func() any { return new([busyReadSize]byte) }}

type listenSpec struct {
	addr string
	mode sinkMode
}

type sinkConfig struct {
	tcp, udp []listenSpec
	// rateBytesPerSec is what a source listener writes to each connection;
	// 0 writes as fast as the connection takes.
	rateBytesPerSec int64
	// readBytesPerSec is what a slow listener reads from each connection.
	readBytesPerSec int64
}

type sinkCounters struct {
	open, in, out atomic.Int64
}

type sink struct {
	tcp []*tcpSink
	udp []*udpSink
	wg  sync.WaitGroup
}

// startSink listens on every address of cfg and serves until Close.
func startSink(cfg sinkConfig) (*sink, error) {
	s := &sink{}
	for _, spec := range cfg.tcp {
		if spec.mode == modeSlow && cfg.readBytesPerSec <= 0 {
			s.Close()
			return nil, fmt.Errorf("listener %s: slow mode needs a read rate of at least 8 bits per second", spec.addr)
		}
		// Nothing reads a stalled connection, so only the poll can end it.
		if spec.mode == modeStall && !canSeePeerClose {
			s.Close()
			return nil, fmt.Errorf("listener %s: stall mode is not supported on %s: the sink cannot see a peer close a connection it does not read", spec.addr, runtime.GOOS)
		}
		l, err := net.Listen("tcp", spec.addr)
		if err != nil {
			s.Close()
			return nil, err
		}
		t := &tcpSink{
			listener: l,
			mode:     spec.mode,
			rate:     cfg.rateBytesPerSec,
			readRate: cfg.readBytesPerSec,
			conns:    make(map[net.Conn]struct{}),
			done:     make(chan struct{}),
		}
		s.tcp = append(s.tcp, t)
		s.wg.Go(t.accept)
		if spec.mode.withholdsReads() && canSeePeerClose {
			s.wg.Go(t.reap)
		}
	}
	for _, spec := range cfg.udp {
		addr, err := net.ResolveUDPAddr("udp", spec.addr)
		if err != nil {
			s.Close()
			return nil, err
		}
		conn, err := net.ListenUDP("udp", addr)
		if err != nil {
			s.Close()
			return nil, err
		}
		_ = conn.SetReadBuffer(4 << 20)
		u := &udpSink{conn: conn, mode: spec.mode}
		s.udp = append(s.udp, u)
		s.wg.Go(u.serve)
	}
	return s, nil
}

// Close stops the listeners, closes every open connection and waits for
// their goroutines.
func (s *sink) Close() error {
	for _, t := range s.tcp {
		t.close()
	}
	for _, u := range s.udp {
		u.conn.Close()
	}
	s.wg.Wait()
	return nil
}

// printStats writes one line per interval to w until ctx ends.
func (s *sink) printStats(ctx context.Context, w io.Writer, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	type last struct{ in, out int64 }
	tcpLast := make([]last, len(s.tcp))
	udpLast := make([]last, len(s.udp))
	var line strings.Builder
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			line.Reset()
			var open, in, out int64
			for i, t := range s.tcp {
				cur := last{t.counters.in.Load(), t.counters.out.Load()}
				o := t.counters.open.Load()
				fmt.Fprintf(&line, " | %s %s open=%d in=%d out=%d", t.listener.Addr(), t.mode, o, cur.in-tcpLast[i].in, cur.out-tcpLast[i].out)
				open += o
				in += cur.in - tcpLast[i].in
				out += cur.out - tcpLast[i].out
				tcpLast[i] = cur
			}
			for i, u := range s.udp {
				cur := last{u.counters.in.Load(), u.counters.out.Load()}
				fmt.Fprintf(&line, " | udp %s %s in=%d out=%d", u.conn.LocalAddr(), u.mode, cur.in-udpLast[i].in, cur.out-udpLast[i].out)
				in += cur.in - udpLast[i].in
				out += cur.out - udpLast[i].out
				udpLast[i] = cur
			}
			fmt.Fprintf(w, "%s open=%d in=%d out=%d%s\n", now.UTC().Format(time.RFC3339), open, in, out, line.String())
		}
	}
}

type tcpSink struct {
	listener net.Listener
	mode     sinkMode
	rate     int64
	readRate int64
	counters sinkCounters
	// done is closed when the listener closes.
	done chan struct{}

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

func (t *tcpSink) accept() {
	defer t.wg.Wait()
	for {
		conn, err := t.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Out of file descriptors: wait for connections to close.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			conn.Close()
			return
		}
		t.conns[conn] = struct{}{}
		t.counters.open.Add(1)
		// A stalled connection is never read, so it needs no goroutine.
		if t.mode != modeStall {
			t.wg.Go(func() { t.serve(conn) })
		}
		t.mu.Unlock()
	}
}

func (t *tcpSink) close() {
	t.listener.Close()
	t.mu.Lock()
	if !t.closed {
		t.closed = true
		close(t.done)
	}
	for conn := range t.conns {
		conn.Close()
	}
	t.mu.Unlock()
}

// forget closes conn and stops counting it as open. Only the first call for
// a connection has an effect.
func (t *tcpSink) forget(conn net.Conn) {
	conn.Close()
	t.mu.Lock()
	_, open := t.conns[conn]
	delete(t.conns, conn)
	t.mu.Unlock()
	if open {
		t.counters.open.Add(-1)
	}
}

// reap closes the connections whose peer has closed or reset them. A
// connection that withholds reads would otherwise learn of it only once it
// had read everything queued before it.
func (t *tcpSink) reap() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var conns []net.Conn
	for {
		select {
		case <-t.done:
			return
		case <-ticker.C:
		}
		conns = conns[:0]
		t.mu.Lock()
		for conn := range t.conns {
			conns = append(conns, conn)
		}
		t.mu.Unlock()
		for _, conn := range conns {
			if peerGone(conn) {
				t.forget(conn)
			}
		}
	}
}

func (t *tcpSink) serve(conn net.Conn) {
	defer t.forget(conn)
	if t.mode == modeSlow {
		t.readSlow(conn)
		return
	}
	if t.mode == modeSource {
		done := make(chan struct{})
		defer close(done)
		// It ends when the deferred Close fails its write, or on done
		// between writes.
		t.wg.Go(func() { _ = writeAtRate(conn, t.rate, done, &t.counters.out) })
	}
	idle := make([]byte, idleReadSize)
	for {
		n, err := t.read(conn, idle)
		if err != nil {
			return
		}
		if n == len(idle) && !t.readBusy(conn) {
			return
		}
	}
}

// readSlow reads conn at readRate until it fails.
func (t *tcpSink) readSlow(conn net.Conn) {
	// At most a second's worth per read, so the pause between reads is at
	// most a second.
	buffer := make([]byte, min(idleReadSize, t.readRate))
	for {
		n, err := conn.Read(buffer)
		t.counters.in.Add(int64(n))
		if err != nil {
			return
		}
		time.Sleep(time.Second * time.Duration(n) / time.Duration(t.readRate))
	}
}

// read reads once into b and, in echo mode, writes it back.
func (t *tcpSink) read(conn net.Conn, b []byte) (int, error) {
	n, err := conn.Read(b)
	t.counters.in.Add(int64(n))
	if n > 0 && t.mode == modeEcho {
		w, werr := conn.Write(b[:n])
		t.counters.out.Add(int64(w))
		if werr != nil {
			return n, werr
		}
	}
	return n, err
}

// readBusy reads with a pooled buffer until the connection has no more data
// ready. It reports false if the connection failed.
func (t *tcpSink) readBusy(conn net.Conn) bool {
	buffer := busyBuffers.Get().(*[busyReadSize]byte)
	defer busyBuffers.Put(buffer)
	_ = conn.SetReadDeadline(time.Now().Add(busyReadWait))
	for {
		n, err := t.read(conn, buffer[:])
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return conn.SetReadDeadline(time.Time{}) == nil
		}
		if err != nil {
			return false
		}
		if n < len(buffer) {
			return conn.SetReadDeadline(time.Time{}) == nil
		}
	}
}

type udpSink struct {
	conn     *net.UDPConn
	mode     sinkMode
	counters sinkCounters
}

func (u *udpSink) serve() {
	buffer := make([]byte, 65535)
	for {
		n, from, err := u.conn.ReadFromUDPAddrPort(buffer)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		u.counters.in.Add(int64(n))
		if u.mode == modeEcho {
			if w, err := u.conn.WriteToUDPAddrPort(buffer[:n], from); err == nil {
				u.counters.out.Add(int64(w))
			}
		}
	}
}

// payload is what rate-paced writers send. Its content never matters, and
// its first byte must not start a client-info frame marker.
var payload [16 << 10]byte

// writeAtRate writes to w at rate bytes per second, or as fast as w takes
// with rate 0, adding what it wrote to written. It returns when a write fails
// or done is closed.
func writeAtRate(w io.Writer, rate int64, done <-chan struct{}, written *atomic.Int64) error {
	if rate <= 0 {
		for {
			select {
			case <-done:
				return nil
			default:
			}
			n, err := w.Write(payload[:])
			written.Add(int64(n))
			if err != nil {
				return err
			}
		}
	}
	// About one packet per write, between 1 and 20 writes a second.
	interval := min(max(time.Second*1400/time.Duration(rate), 50*time.Millisecond), time.Second)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	start := time.Now()
	var sent int64
	for {
		select {
		case <-done:
			return nil
		case <-ticker.C:
		}
		target := int64(float64(rate) * time.Since(start).Seconds())
		// A writer that was blocked resumes at its rate instead of bursting
		// what it missed.
		if target-sent > rate {
			sent = target - rate
		}
		for sent < target {
			n, err := w.Write(payload[:min(target-sent, int64(len(payload)))])
			written.Add(int64(n))
			sent += int64(n)
			if err != nil {
				return err
			}
		}
	}
}
