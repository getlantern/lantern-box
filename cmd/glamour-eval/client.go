//go:build with_quic

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/sagernet/quic-go"
	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	qtls "github.com/sagernet/sing-quic"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/protocol/hysteria2x"
)

// password authenticates the client to the test server's hysteria2
// inbound. It guards an echo service, not a proxy, so it is no secret.
const password = "glamour-eval"

// echoDest is the destination each stream asks for; the test server
// echoes every stream whatever it asks.
var echoDest = M.ParseSocksaddrHostPort("echo.invalid", 7)

// curves leaves out Go's default post-quantum key share, whose 1.2 KB
// would push the ClientHello past one Initial, as glamour-loop does. The
// censors of §4.7 read the SNI from the first Initial alone, so with the
// hybrid share the unshaped control would already evade them.
var curves = []string{"X25519", "P256"}

// Job is what the client runs: a spec and its key, the server's pinned
// certificate and the SNI to send, the transfer, the late exchange, and
// whether to trace. Its targets come apart (runClient).
type Job struct {
	Spec    []byte
	Key     []byte
	SNI     string
	CertPEM []byte
	Bytes   int
	Timeout time.Duration
	Late    Late
	Trace   Trace
}

// outboundJSON is the hysteria2x outbound a run to srv dials through: the
// production outbound with the spec as its shaping, sending the blocked
// SNI and pinned to the server's key (glamour DESIGN §8.3's pinServerCert
// pins the certificate as a root instead, which a certificate able to sign
// others would widen; the harness takes any certificate file, so it pins
// the key, pinSHA256).
func (j Job) outboundJSON(srv *net.UDPAddr) ([]byte, error) {
	// An empty shaping is the outbound's no shaping at all, which would
	// report a run of no spec as the spec's; the unshaped control is
	// {"shaping":1}.
	if len(bytes.TrimSpace(j.Spec)) == 0 {
		return nil, errors.New(`empty spec: the unshaped control is {"shaping":1}`)
	}
	pin, err := pinSHA256(j.CertPEM)
	if err != nil {
		return nil, fmt.Errorf("--cert: %w", err)
	}
	tlsOpts := map[string]any{
		"enabled":                       true,
		"server_name":                   j.SNI,
		"certificate_public_key_sha256": []string{base64.StdEncoding.EncodeToString(pin)},
		"curve_preferences":             curves,
	}
	if j.Timeout > 0 {
		tlsOpts["handshake_timeout"] = j.Timeout.String()
	}
	host := srv.IP.String()
	if srv.Zone != "" {
		host += "%" + srv.Zone // a link-local address means nothing without its interface
	}
	ob := map[string]any{
		"type":        "hysteria2x",
		"tag":         "eval",
		"server":      host,
		"server_port": srv.Port,
		"password":    password,
		"shaping":     string(j.Spec),
		"tls":         tlsOpts,
	}
	if len(j.Key) > 0 {
		ob["shaping_key"] = base64.StdEncoding.EncodeToString(j.Key)
	}
	return stdjson.Marshal(map[string]any{
		"log":       map[string]any{"disabled": true},
		"outbounds": []any{ob},
	})
}

func (j Job) options(ctx context.Context, srv *net.UDPAddr) (option.Options, error) {
	raw, err := j.outboundJSON(srv)
	if err != nil {
		return option.Options{}, err
	}
	return json.UnmarshalExtendedContext[option.Options](ctx, raw)
}

// Check reports why the hysteria2x outbound would refuse the job's spec
// (a compile error, an engine-class spec, a knob hysteria2x doesn't run),
// or nil. A box starts with such an outbound disabled, so it is checked
// first, and the job fails with the reason instead.
func (j Job) Check() error {
	ctx := box.BaseContext()
	opts, err := j.options(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1})
	if err != nil {
		return err
	}
	return hysteria2x.CheckOptions(opts)
}

// wrapSocket stands between a run's socket and its counter; tests replace
// it to see or block the run's datagrams.
var wrapSocket = func(c net.Conn) net.Conn { return c }

// beforeLate runs as a run starts its wait for the late exchange; tests
// replace it.
var beforeLate = func() {}

// errOneFlow refuses a run's second socket. A run is one flow: if its
// connection dies, the hysteria2 client would dial a new one from a fresh
// source port for the late exchange, which would then measure a new flow,
// not whether the censor let the old one live past the onset.
var errOneFlow = errors.New("the run's connection closed, and a run is one flow: a second socket is refused")

// tap dials a run's socket for the hysteria2x outbound, beneath its
// shaping, and counts and traces it.
type tap struct {
	trace Trace
	stop  chan struct{}

	mu    sync.Mutex
	wire  *counter
	local string
}

func newTap(tr Trace) *tap { return &tap{trace: tr, stop: make(chan struct{})} }

func (t *tap) dialer(d N.Dialer) N.Dialer { return &tapDialer{Dialer: d, tap: t} }

// socket is the run's counted socket, or nil before it is dialed.
func (t *tap) socket() *counter {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.wire
}

type tapDialer struct {
	N.Dialer
	tap *tap
}

func (d *tapDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	t := d.tap
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wire != nil {
		return nil, errOneFlow
	}
	conn, err := d.Dialer.DialContext(ctx, network, destination)
	if err != nil {
		return nil, err
	}
	// The counter hides the socket from sing-quic and quic-go, as a
	// glamour.Conn does, so its buffers are sized here.
	qtls.SetDesiredBufferSizes(conn)
	t.wire = newCounter(wrapSocket(conn), t.trace.On || t.trace.Probe)
	t.local = conn.LocalAddr().String()
	if t.trace.Probe {
		go t.wire.probe(t.stop)
	}
	return t.wire, nil
}

// closeWait bounds a run's teardown: the box's close waits on QUIC's,
// which a write blocked on the socket could hold.
const closeWait = time.Second

// Run makes one run to srv: a handshake through the hysteria2x outbound
// with the job's spec, then Bytes random bytes echoed back and compared,
// then the late exchange if the job asks for one.
func (j Job) Run(srv *net.UDPAddr) (r Result) {
	if err := checkBytes(j.Bytes); err != nil {
		return Result{Stage: StageArgs, Error: err.Error()}
	}
	if err := checkTimeouts(j.Timeout, j.Late); err != nil {
		return Result{Stage: StageArgs, Error: err.Error()}
	}
	if _, err := parseCert(j.CertPEM); err != nil {
		return Result{Stage: StageArgs, Error: "--cert: " + err.Error()}
	}
	start := time.Now()
	t := newTap(j.Trace)
	ctx := hysteria2x.ContextWithSocketDialer(box.BaseContext(), t.dialer)
	var b *sbox.Box
	defer func() {
		close(t.stop)
		if b != nil {
			closeWithin(b, closeWait)
		}
		r.ServerAddr = srv.String()
		r.ElapsedMS = time.Since(start).Milliseconds()
		w := t.socket()
		if w == nil {
			return
		}
		// Close first: it releases any write blocked on the socket, and
		// totals then holds every write admitted before it.
		w.Close()
		tot := w.totals()
		r.LocalAddr = t.local
		r.WireOut, r.WireIn, r.Datagrams = tot.out, tot.in, tot.dgs
		r.Attempted, r.MaxDatagram = tot.attempted, tot.maxAttempt
		r.WireBytes = r.WireOut + r.WireIn
		r.Trace = tot.sent
	}()
	opts, err := j.options(ctx, srv)
	if err != nil {
		return Result{Stage: StageCompile, Error: err.Error()}
	}
	b, err = sbox.New(sbox.Options{Context: ctx, Options: opts})
	if err != nil {
		return Result{Stage: StageCompile, Error: err.Error()}
	}
	if err := b.Start(); err != nil {
		return Result{Stage: StageCompile, Error: err.Error()}
	}
	out, ok := b.Outbound().Outbound("eval")
	if !ok {
		return Result{Stage: StageCompile, Error: "no hysteria2x outbound"}
	}
	runCtx, cancel := context.WithTimeout(context.Background(), j.Timeout)
	defer cancel()
	conn, err := out.DialContext(runCtx, N.NetworkTCP, echoDest)
	if err != nil {
		stage := StageHandshake
		if t.socket() == nil {
			stage = StageDial
		}
		return Result{Stage: stage, Error: err.Error()}
	}
	r.Stage = StageTransfer
	deadline, _ := runCtx.Deadline()
	conn.SetDeadline(deadline)
	msg := make([]byte, j.Bytes)
	rand.Read(msg)
	r.BytesSent = j.Bytes
	got, err := echo(conn, msg)
	// Held open through the late exchange: a read of it is what reports why
	// the connection closed.
	defer conn.Close()
	r.BytesEchoed = len(got)
	r.ByteExact = bytes.Equal(got, msg)
	switch {
	case err != nil:
		r.Error = err.Error()
		r.setClosed(err)
	case !r.ByteExact:
		r.Error = fmt.Sprintf("echo differs: %d bytes back for %d sent", len(got), j.Bytes)
	case j.Late.After > 0:
		r.Stage = StageLate
		closed := watch(conn)
		beforeLate()
		time.Sleep(j.Late.After)
		if err := exchange(out, j.Late.Timeout); err != nil {
			r.Error = "late exchange: " + err.Error()
			// Refused a new socket, the exchange can't say why the old one's
			// connection closed, but the watch can.
			if r.setClosed(err); r.Closed == "" {
				select {
				case err := <-closed:
					r.setClosed(err)
				case <-time.After(closedWait):
				}
			}
			return r
		}
		r.LateBytes = LateBytes
		r.Stage = StageDone
	default:
		r.Stage = StageDone
	}
	return r
}

// closedWait is how long a failed late exchange waits to hear that the
// connection had closed: the watch is told as it closes, so only for its
// goroutine to run.
const closedWait = 100 * time.Millisecond

// watch reads conn, a stream with nothing left to receive, and sends the
// error that ends the read: its connection's, if that closes first. It puts
// nothing on the wire, and ends when conn is closed.
func watch(conn net.Conn) <-chan error {
	conn.SetDeadline(time.Time{})
	ended := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		ended <- err
	}()
	return ended
}

// setClosed records why the run's connection closed, if err is of that. An
// error of the stream alone, a timeout of our own among them, isn't.
func (r *Result) setClosed(err error) {
	if r.Closed = closeCause(err); r.Closed != "" {
		r.ClosedError = err.Error()
	}
}

// closeCause is the Closed of an error quic-go ends a connection with, or
// "" for any other.
func closeCause(err error) string {
	var (
		idle      *quic.IdleTimeoutError
		reset     *quic.StatelessResetError
		app       *quic.ApplicationError
		transport *quic.TransportError
		socket    *net.OpError
	)
	remote := false
	switch {
	case errors.As(err, &idle):
		return ClosedIdle
	case errors.As(err, &reset):
		return ClosedReset
	case unreachable(err):
		return ClosedUnreachable
	case errors.As(err, &app):
		remote = app.Remote
	case errors.As(err, &transport):
		remote = transport.Remote
	case errors.As(err, &socket): // the socket's own, which quic-go passes on
	default:
		return ""
	}
	if remote {
		return ClosedPeer
	}
	return ClosedLocal
}

// unreachable reports whether err is one that Linux gives a socket for an
// ICMP destination unreachable: EACCES is for ICMPv6's prohibited codes. A
// firewall on this host gives EPERM, which isn't one.
func unreachable(err error) bool {
	for _, e := range []error{
		syscall.ECONNREFUSED, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EHOSTDOWN,
		syscall.EACCES, syscall.EPROTO, syscall.ENOPROTOOPT,
	} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// echo writes msg and reads back as many bytes, which the server echoes.
// A hysteria2 stream can't be half-closed, so the read stops at len(msg).
func echo(conn net.Conn, msg []byte) ([]byte, error) {
	werr := make(chan error, 1)
	go func() {
		_, err := conn.Write(msg)
		werr <- err
	}()
	got := make([]byte, len(msg))
	n, err := io.ReadFull(conn, got)
	got = got[:n]
	if err == nil {
		err = <-werr
	}
	return got, err
}

// exchange echoes LateBytes random bytes on a new stream of the run's
// connection within timeout. The outbound opens it on the connection it
// already has; if that one closed, the tap refuses the new socket.
func exchange(out adapter.Outbound, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := out.DialContext(ctx, N.NetworkTCP, echoDest)
	if err != nil {
		return err
	}
	defer conn.Close()
	// One deadline for the whole exchange, opening the stream included.
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	msg := make([]byte, LateBytes)
	rand.Read(msg)
	got, err := echo(conn, msg)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, msg) {
		return fmt.Errorf("echo differs: %d bytes back for %d sent", len(got), LateBytes)
	}
	return nil
}

// closeWithin closes c, waiting at most d.
func closeWithin(c io.Closer, d time.Duration) {
	done := make(chan struct{})
	go func() {
		c.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// runClient checks the job, then makes one run to each target, printing
// each run's Result as a JSON line on out. It reports whether every run
// was done, and the first error writing out: a result that can't be
// written is lost, so the job stops there. A spec the outbound refuses
// makes one compile-stage line, as a spec that doesn't compile does in
// glamour-loop.
func runClient(j Job, targets []*net.UDPAddr, out io.Writer) (bool, error) {
	enc := stdjson.NewEncoder(out)
	if err := checkTimeouts(j.Timeout, j.Late); err != nil {
		return false, enc.Encode(Result{Stage: StageArgs, Error: err.Error()})
	}
	if _, err := parseCert(j.CertPEM); err != nil {
		return false, enc.Encode(Result{Stage: StageArgs, Error: "--cert: " + err.Error()})
	}
	if err := j.Check(); err != nil {
		return false, enc.Encode(Result{Stage: StageCompile, Error: err.Error()})
	}
	ok := true
	for _, t := range targets {
		r := j.Run(t)
		if err := enc.Encode(r); err != nil {
			return false, err
		}
		ok = ok && r.Stage == StageDone
	}
	return ok, nil
}

// targets is one target per port at the server's host, or runs targets at
// the server's own port.
func targets(server *net.UDPAddr, ports []int, runs int) []*net.UDPAddr {
	var out []*net.UDPAddr
	if len(ports) > 0 {
		for _, p := range ports {
			out = append(out, &net.UDPAddr{IP: server.IP, Port: p, Zone: server.Zone})
		}
		return out
	}
	for range runs {
		out = append(out, server)
	}
	return out
}
