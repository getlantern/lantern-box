package twiddle

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/internal/masquerade"
	"github.com/getlantern/lantern-box/protocol/internal/uotrouter"
	tw "github.com/getlantern/twiddle"
)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.TwiddleInboundOptions](registry, constant.TypeTwiddle, NewInbound)
	inbound.Register[option.TwiddleInboundOptions](registry, constant.TypeTwiddle2, NewInbound2)
}

type Inbound struct {
	inbound.Adapter
	ctx                context.Context
	logger             log.ContextLogger
	router             adapter.ConnectionRouterEx
	listener           *listener.Listener
	cfg                tw.ServerConfig
	masqueradeUpstream string
	typ                string

	// tmMu guards the tmux sessions being served, which Close tells to go
	// away.
	tmMu       sync.Mutex
	tmSessions map[*tmSession]struct{}
	tmClosed   bool
	// tmMaxStreams is the tmux_max_streams option: see tmSession.maxActive.
	tmMaxStreams int
	// yamuxOnly serves every session with yamux without looking at its
	// first byte, as an egress from before tmux did. For tests.
	yamuxOnly bool
}

func NewInbound(ctx context.Context, router adapter.Router, lg log.ContextLogger, tag string, options option.TwiddleInboundOptions) (adapter.Inbound, error) {
	return newInbound(ctx, router, lg, tag, options, constant.TypeTwiddle)
}

// NewInbound2 is twiddle2: twiddle with start shaping. See startModel.
func NewInbound2(ctx context.Context, router adapter.Router, lg log.ContextLogger, tag string, options option.TwiddleInboundOptions) (adapter.Inbound, error) {
	return newInbound(ctx, router, lg, tag, options, constant.TypeTwiddle2)
}

func newInbound(ctx context.Context, router adapter.Router, lg log.ContextLogger, tag string, options option.TwiddleInboundOptions, typ string) (adapter.Inbound, error) {
	model, mode, err := startModel(typ, options.StartShaping)
	if err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(options.TicketKey)
	if err != nil {
		return nil, fmt.Errorf("twiddle: bad ticket_key: %w", err)
	}
	key, err := tw.TicketKeyFromWire(raw)
	if err != nil {
		return nil, err
	}
	if options.MasqueradeUpstream == "" {
		return nil, errors.New("twiddle: masquerade_upstream is required; without it an active prober gets a distinguishing reply")
	}

	masqueradeHost, _, err := net.SplitHostPort(options.MasqueradeUpstream)
	if err != nil {
		return nil, fmt.Errorf("twiddle: masquerade_upstream %q is not host:port: %w", options.MasqueradeUpstream, err)
	}
	coverHost := options.CoverHost
	if coverHost == "" {
		coverHost = masqueradeHost
	} else if net.ParseIP(masqueradeHost) == nil && !strings.EqualFold(coverHost, masqueradeHost) {
		return nil, fmt.Errorf("twiddle: cover_host %q does not match masquerade_upstream host %q", coverHost, masqueradeHost)
	}
	cover, err := tw.CoverFor(coverHost)
	if err != nil {
		return nil, err
	}

	maxAge := tw.DefaultTicketMaxAge
	if options.TicketMaxAge != "" {
		if maxAge, err = time.ParseDuration(options.TicketMaxAge); err != nil {
			return nil, fmt.Errorf("twiddle: invalid ticket_max_age: %w", err)
		}
	}

	ib := &Inbound{
		Adapter: inbound.NewAdapter(typ, tag),
		ctx:     ctx,
		logger:  lg,
		router:  uotrouter.New(router, lg),
		cfg: tw.ServerConfig{
			TicketKey: key,
			Cover:     cover,
			MaxAge:    maxAge,
			Replay:    tw.NewReplayCache(0, maxAge),
			Shaper:    tw.BrowsingShaper(true),

			StartShaping: model,
			StartMode:    mode,
		},
		masqueradeUpstream: options.MasqueradeUpstream,
		typ:                typ,
		tmMaxStreams:       tmDefaultMaxStreams,
	}
	switch {
	case options.TmuxMaxStreams < 0:
		ib.tmMaxStreams = 0
	case options.TmuxMaxStreams > 0:
		ib.tmMaxStreams = options.TmuxMaxStreams
	}
	ib.listener = listener.New(listener.Options{
		Context: ctx, Logger: lg, Network: []string{N.NetworkTCP},
		Listen: options.ListenOptions, ConnectionHandler: ib,
	})
	return ib, nil
}

// NewConnection authenticates the opening, or hands the connection to the
// cover site.
//
// twiddle answers a harvested ClientHello with a synthesised ServerHello, so it
// cannot complete a genuine handshake with a peer it does not recognise. Every
// unauthenticated connection therefore MUST reach a real server -- an active
// prober that gets anything else has confirmed the transport.
func (i *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	// tw.Server leaves bounding the opening to its caller: a ClientHello may
	// span TLS records, and a peer that sends part of one and stalls would
	// otherwise hold the connection. Once a whole first record is in, the
	// rest of the hello gets only helloRestTimeout (peekConn.Read).
	opening := time.Now().Add(openingTimeout)
	peeked := &peekConn{Conn: conn, deadline: opening}
	conn.SetReadDeadline(opening)
	tconn, err := tw.Server(peeked, i.cfg)
	// Stop recording either way. On success the session continues reading through
	// peekConn, and without this every byte of an authenticated connection would
	// be buffered for the lifetime of the session.
	if err != nil {
		peeked.stop()
		// The cover relay reads on from conn.
		conn.SetReadDeadline(time.Time{})
		i.logger.DebugContext(ctx, "twiddle: unauthenticated connection from ", metadata.Source,
			"; masquerading to ", i.masqueradeUpstream)
		ferr := masquerade.Forward(ctx, conn, i.masqueradeUpstream, peeked.replay())
		if ferr != nil {
			i.logger.DebugContext(ctx, "twiddle: masquerade forward error: ", ferr)
		}
		conn.Close()
		if onClose != nil {
			onClose(ferr)
		}
		return
	}
	peeked.release()
	// Through tconn rather than conn: under start shaping it holds a deadline
	// back until the schedule, which sets its own on the socket, has ended.
	tconn.SetReadDeadline(time.Time{})
	go i.serveSession(ctx, tconn, conn, metadata, onClose)
}

// openingTimeout bounds how long a connection has to send its ClientHello,
// as samizdat's server bounds it. One that doesn't goes to the cover site
// with what it sent, which then answers or times it out by its own rules.
var openingTimeout = 10 * time.Second

// helloRestTimeout bounds the rest of a ClientHello once its first record is
// in. A split hello's records arrive within a round trip and the gaps a
// shaper adds (glamour's are at most 200 ms), and a peer that sends one
// record of an incomplete hello and stalls is handed to the cover site this
// soon after it, rather than openingTimeout, so the cover site's own
// timeout starts about when it would on a direct connection.
var helloRestTimeout = time.Second

// serveSession runs the session's multiplexer: tmux when the client's first
// bytes are tmux's preface, yamux otherwise. Every client from before tmux
// speaks yamux, whose first byte is its version, 0. The byte read to tell
// them apart is handed back to yamux's first read, so a yamux session costs
// only that one-byte read, of a record that is a stream's opening.
//
// raw is the socket under tconn, which closing the session closes if
// twiddle's Close outlasts socketCloseGrace.
func (i *Inbound) serveSession(ctx context.Context, tconn buffersConn, raw net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	mc := newServerMuxConn(tconn, serverIdleTimeout, raw)
	if !i.yamuxOnly {
		var first [1]byte
		if _, err := io.ReadFull(mc, first[:]); err != nil {
			_ = mc.Close()
			if onClose != nil {
				onClose(masquerade.FirstRealError(err))
			}
			return
		}
		if first[0] == tmuxPreface[0] {
			i.serveTmux(ctx, mc, tconn, metadata, onClose)
			return
		}
		mc.prefix, mc.hasPrefix = first[0], true
	}
	sess, err := yamux.Server(mc, serverMuxConfig())
	if err != nil {
		_ = N.CloseOnHandshakeFailure(mc, onClose, err)
		return
	}
	i.acceptStreams(ctx, sess, metadata, onClose)
}

// serveTmux serves a tmux session whose preface's first byte mc has read.
func (i *Inbound) serveTmux(ctx context.Context, mc *muxConn, tconn buffersConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	var rest [3]byte
	if _, err := io.ReadFull(mc, rest[:]); err != nil || !bytes.Equal(rest[:], tmuxPreface[1:]) {
		if err == nil {
			err = errors.New("twiddle: bad tmux preface")
		}
		_ = N.CloseOnHandshakeFailure(mc, onClose, err)
		return
	}
	s := newTmServerSession(mc, tconn, mc, &tmServer{i: i, metadata: metadata})
	s.maxActive = i.tmMaxStreams
	s.setContext(ctx)
	i.tmMu.Lock()
	closing := i.tmClosed
	if !closing {
		if i.tmSessions == nil {
			i.tmSessions = map[*tmSession]struct{}{}
		}
		i.tmSessions[s] = struct{}{}
	}
	i.tmMu.Unlock()
	s.sendPreface()
	if closing {
		s.GoAway()
	}
	s.readLoop()
	i.tmMu.Lock()
	delete(i.tmSessions, s)
	i.tmMu.Unlock()
	if onClose != nil {
		onClose(tmEndError(s.err))
	}
}

// tmEndError is acceptEndError for tmux: a session that ended because
// either end closed it reports nil.
func tmEndError(err error) error {
	if err == nil || errors.Is(err, errTmuxClosed) {
		return nil
	}
	return masquerade.FirstRealError(err)
}

// tmServer routes a tmux session's streams and datagram flows, each under
// the context the session gives it, which ends on a reset.
type tmServer struct {
	i        *Inbound
	metadata adapter.InboundContext
}

func (h *tmServer) tmStream(ctx context.Context, st *tmStream, dest string) {
	destination := M.ParseSocksaddr(dest)
	h.i.logger.TraceContext(ctx, "twiddle tmux stream from ", h.metadata.Source, " to ", destination)
	md := h.metadata
	md.Inbound = h.i.Tag()
	md.InboundType = h.i.typ
	md.Destination = destination
	h.i.router.RouteConnectionEx(ctx, st, md, nil)
}

func (h *tmServer) tmDgram(ctx context.Context, d *tmDgram) {
	h.i.logger.TraceContext(ctx, "twiddle tmux datagram flow from ", h.metadata.Source, " to ", d.dest)
	md := h.metadata
	md.Inbound = h.i.Tag()
	md.InboundType = h.i.typ
	md.Network = N.NetworkUDP
	md.Destination = d.dest
	h.i.router.RoutePacketConnectionEx(ctx, d, md, nil)
}

func (i *Inbound) acceptStreams(ctx context.Context, sess *yamux.Session, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	defer sess.Close()
	var acceptErr error
	defer func() {
		if onClose != nil {
			onClose(acceptErr)
		}
	}()
	for {
		stream, err := sess.Accept()
		if err != nil {
			acceptErr = acceptEndError(err)
			return
		}
		go i.routeStream(ctx, stream, metadata)
	}
}

// acceptEndError maps the accept loop's exit to what onClose should report.
//
// Everything downstream reads a non-nil onClose as a fault -- mutableselector
// records it on the span, and the autoselect health scoring demotes an outbound
// on it -- so a peer that simply hung up has to arrive as nil, or ordinary
// teardown is indistinguishable from a broken tunnel. yamux reports its own
// clean shutdown as ErrSessionShutdown; the underlying conn reports the same
// event as EOF or a closed socket, which FirstRealError already filters.
func acceptEndError(err error) error {
	if errors.Is(err, yamux.ErrSessionShutdown) {
		return nil
	}
	return masquerade.FirstRealError(err)
}

// destinationReadTimeout bounds the stream prologue. A variable so tests can
// shorten it.
var destinationReadTimeout = 10 * time.Second

func (i *Inbound) routeStream(ctx context.Context, stream net.Conn, metadata adapter.InboundContext) {
	// A stream that opens and then says nothing would park this goroutine for
	// as long as the peer cared to hold it. Mux is what makes that cheap to do
	// at scale: one authenticated connection can open many streams, so the cost
	// to the egress is per stream while the cost to the peer stays per
	// connection. The deadline covers the prologue only and is cleared before
	// the router takes over, which owns its own timeouts from there.
	_ = stream.SetReadDeadline(time.Now().Add(destinationReadTimeout))
	dest, err := readDestination(stream)
	if err != nil {
		stream.Close()
		return
	}
	if err := stream.SetReadDeadline(time.Time{}); err != nil {
		stream.Close()
		return
	}
	destination := M.ParseSocksaddr(dest)
	i.logger.TraceContext(ctx, "twiddle stream from ", metadata.Source, " to ", destination)

	md := metadata
	md.Inbound = i.Tag()
	md.InboundType = i.typ
	md.Destination = destination
	i.router.RouteConnectionEx(ctx, stream, md, nil)
}

func readDestination(r io.Reader) (string, error) {
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return "", fmt.Errorf("twiddle: read destination length: %w", err)
	}
	n := binary.BigEndian.Uint16(lenBuf[:])
	if n == 0 || n > 4096 {
		return "", fmt.Errorf("twiddle: invalid destination length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", fmt.Errorf("twiddle: read destination: %w", err)
	}
	return string(buf), nil
}

// peekConn records what is read during authentication so a failed attempt can be
// replayed to the cover site byte for byte. A prober must see its own bytes
// arrive at a real server, not a truncated stream.
//
// Recording is bounded twice over. stop() or release() ends it as soon as
// authentication resolves -- otherwise an authenticated session would buffer
// its entire lifetime's traffic -- and maxPeek caps what an unauthenticated peer can make
// us hold before it resolves, since a prober controls how much it sends.
type peekConn struct {
	mu sync.Mutex
	// stopped is read without mu on every Read, so an authenticated session's
	// reads, which outlive the handshake by hours, take no lock.
	stopped atomic.Bool
	seen    []byte
	// deadline is the opening's read deadline. While seen holds a whole
	// first record but not the whole ClientHello, Read moves it up to
	// helloRestTimeout from that record; once the hello is whole, it puts the
	// opening's back, for the rest of the opening (twiddle reads the client's
	// ChangeCipherSpec and Finished after its own flight).
	deadline  time.Time
	shortened bool
	restored  bool
	net.Conn
}

// maxPeek bounds the replay buffer. A ClientHello is ~2 KB; 64 KB leaves room
// for a peer whose opening spans several records without letting one hold
// unbounded memory.
const maxPeek = 64 << 10

func (c *peekConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && !c.stopped.Load() {
		c.mu.Lock()
		if !c.stopped.Load() && len(c.seen) < maxPeek {
			room := maxPeek - len(c.seen)
			if room > n {
				room = n
			}
			c.seen = append(c.seen, b[:room]...)
		}
		if !c.restored && !c.deadline.IsZero() {
			switch first, whole := helloProgress(c.seen); {
			case whole:
				c.restored = true
				if c.shortened {
					c.Conn.SetReadDeadline(c.deadline)
				}
			case first && !c.shortened:
				c.shortened = true
				if rest := time.Now().Add(helloRestTimeout); rest.Before(c.deadline) {
					c.Conn.SetReadDeadline(rest)
				}
			}
		}
		c.mu.Unlock()
	}
	return n, err
}

// helloProgress reports whether b, a connection's first bytes, holds a whole
// first TLS record, and whether its handshake records hold a whole message,
// the ClientHello. It runs on every read of an incomplete hello, so it copies
// nothing: it keeps only the message's 4-byte header and a running length,
// and stops at the 64 records twiddle's Server reads at most.
func helloProgress(b []byte) (firstRecord, wholeHello bool) {
	var hdr [4]byte
	have := 0 // message bytes in the records so far
	for records := 0; len(b) >= 5 && records < 64; records++ {
		n := int(binary.BigEndian.Uint16(b[3:5]))
		if len(b) < 5+n {
			break
		}
		firstRecord = true
		if b[0] != 22 {
			return firstRecord, false
		}
		if have < 4 {
			copy(hdr[have:], b[5:5+n])
		}
		have += n
		b = b[5+n:]
		if have >= 4 && have >= 4+(int(hdr[1])<<16|int(hdr[2])<<8|int(hdr[3])) {
			return true, true
		}
	}
	return firstRecord, false
}

// stop ends recording and keeps what was seen, for replay to the cover site.
func (c *peekConn) stop() {
	c.mu.Lock()
	c.stopped.Store(true)
	c.mu.Unlock()
}

// release ends recording and drops what was seen. An authenticated session
// never replays its opening, so keeping it would hold the ClientHello and its
// flight for the session's lifetime.
func (c *peekConn) release() {
	c.mu.Lock()
	c.stopped.Store(true)
	c.seen = nil
	c.mu.Unlock()
}

func (c *peekConn) replay() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

func (i *Inbound) Start(stage adapter.StartStage) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	return i.listener.Start()
}

// Close stops accepting connections and tells every tmux session to go away:
// its streams and flows run on, and its client opens new ones on a new
// tunnel. yamux sessions run on as they always have.
func (i *Inbound) Close() error {
	i.tmMu.Lock()
	i.tmClosed = true
	sessions := make([]*tmSession, 0, len(i.tmSessions))
	for s := range i.tmSessions {
		sessions = append(sessions, s)
	}
	i.tmMu.Unlock()
	for _, s := range sessions {
		s.GoAway()
	}
	if i.listener != nil {
		return i.listener.Close()
	}
	return nil
}
