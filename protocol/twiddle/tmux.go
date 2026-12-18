package twiddle

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// tmux is twiddle's own multiplexer, which a client opts into with the
// outbound's mux option and an egress recognises from the session's first
// byte (see Inbound.serveSession).
//
// It has no send loop. A writer that finds the tunnel idle writes its frame
// to the twiddle conn itself; one that finds another writer mid-write appends
// its frame to the session's pending buffer and returns, and the writer
// already on the wire sends everything pending before it lets go. Frames
// queued behind one another therefore leave as one twiddle write -- as few
// full-size records and one socket write -- and none waits on a clock. The
// pending buffer is bounded, past which writers wait their turn.
//
// One goroutine per session reads frames and hands DATA straight to the
// stream's receive queue. Datagrams are frames of their own on a datagram
// flow (OPEN_UDP), so UDP needs no UDP-over-stream framing, no per-flow
// stream flow control, and a burst of them from the upstream is one write.
//
// Wire format, after the preface: every frame is a type (1 byte), an id
// (varint) and a length (varint), then length bytes of payload. WINDOW, PING,
// PONG and GO_AWAY carry their value in length and no payload. Varints are
// QUIC's: the top two bits of the first byte give the length (1, 2, 4 or 8
// bytes). Ids are odd and chosen by the client, which alone opens streams and
// flows; id 0 is the session.
const (
	frData    = 0x0 // payload: stream bytes
	frOpen    = 0x1 // payload: destination host:port
	frOpenUDP = 0x2 // payload: connected (1 byte), destination host:port
	frDgram   = 0x3 // payload: datagram, after a UoT address on an unconnected flow
	frFin     = 0x4 // the sender writes no more on the stream
	frRst     = 0x5 // the stream or flow is gone, both ways
	frWindow  = 0x6 // length: credit granted
	frPing    = 0x7 // length: opaque, echoed by PONG
	frPong    = 0x8
	frGoAway  = 0x9 // the sender takes no new streams; the session closes once empty
)

// tmuxPreface opens a tmux session in each direction: the client's first
// application bytes, in the same record as its first frame, and the egress's
// first bytes in reply. yamux's first byte is its version, 0, so an egress
// tells the two apart from the first byte it reads, and a client knows from
// the egress's that it speaks tmux.
var tmuxPreface = []byte{0xf7, 'T', 'M', 0x01}

// yamuxHeaderMin is how many bytes an egress that speaks only yamux reads
// before it rejects the session (yamux's frame header). A client's first
// write is padded to at least this, so such an egress always reads far
// enough to reject it rather than waiting for more.
const yamuxHeaderMin = yamuxHeaderLen

const (
	// tmWindowSize is each stream's receive window. At yamux's 256 KiB a
	// stream moved about half yamux's bulk throughput on loopback.
	tmWindowSize = 1 << 20
	// tmMaxFrame bounds a DATA frame, header and payload: twiddle's 64 KiB
	// write batch, four maximum-size records. A writer with more to send
	// fills frames to exactly this, so a bulk transfer is a run of
	// maximum-size records with no short record between frames: a 32 KiB
	// payload and its header spilled into a short third record, one record
	// in three, where yamux's 256 KiB frames leave one in seventeen.
	tmMaxFrame = 64 << 10
	// tmPendMax bounds the bytes queued behind the writer on the wire; past
	// it writers wait their turn.
	tmPendMax = 256 << 10
	// tmDgramQueue is how many datagrams a flow queues for its reader, past
	// which new ones drop, as a socket's receive buffer would.
	tmDgramQueue = 512
	// tmReadBuffer is the frame reader's buffer, yamux's size. DATA and
	// datagram payloads larger than it are read past it, straight into
	// their own buffers.
	tmReadBuffer = 4 << 10
	// tmMaxOpen bounds an OPEN's payload, as the yamux path's prologue is.
	tmMaxOpen = 1 + 4096
	// tmMaxDgram is the largest DGRAM payload: a UoT address for a 255-byte
	// domain and a 64 KiB datagram.
	tmMaxDgram = 1 + 1 + 255 + 2 + 65535
	// tmDefaultMaxStreams is the egress's default bound on the streams and
	// flows one tmux session holds open (the tmux_max_streams option).
	tmDefaultMaxStreams = 1024
	// tmClientCoalesce caps a client write of frames queued together, so
	// coalescing never makes a client record larger than one frame alone
	// would: a burst of uplink datagrams leaves as packet-sized records, as
	// each would over yamux, rather than as bulk-size records, which from a
	// client read as an upload. A frame larger than it still goes whole.
	tmClientCoalesce = 1400
)

var (
	// tmKeepAlive is how often a client pings. A client that hears nothing
	// from the egress across two pings closes the session. A variable for
	// tests.
	tmKeepAlive = 30 * time.Second
	// tmCloseTimeout bounds how long a stream closed locally waits for the
	// peer's FIN before it resets the stream, as yamux's StreamCloseTimeout
	// does. A variable for tests.
	tmCloseTimeout = time.Minute
)

var (
	errTmuxClosed  = errors.New("tmux: session closed")
	errStreamReset = errors.New("tmux: stream reset")
	errTmGoAway    = errors.New("tmux: session going away")
	// errNotTmux is a session whose egress answered with something other
	// than tmux's preface: an egress that speaks only yamux.
	errNotTmux    = errors.New("tmux: egress does not speak tmux")
	errFlowWindow = errors.New("tmux: peer exceeded a stream's window")
	// errTmBadDestination is a destination tmux cannot carry: the dial's
	// fault, not the tunnel's.
	errTmBadDestination = errors.New("tmux: invalid destination")
)

// graceCloser bounds how long closing a client's tunnel may wait on a write
// stuck behind an egress that stopped reading, as muxConn does an egress's:
// twiddle's Close sends close_notify, which waits behind it. raw, the socket
// under Conn, bounds the rest of the close: see socketCloseGrace.
type graceCloser struct {
	net.Conn
	raw net.Conn
}

func (c graceCloser) Close() error {
	_ = c.SetWriteDeadline(time.Now().Add(closeGrace))
	return closeBounded(c.Conn, c.raw)
}

// tmHandler takes the streams and flows a peer opens. Only the egress has
// one that routes them.
type tmHandler interface {
	// tmStream and tmDgram route what the peer opened. ctx ends when the
	// stream or flow is reset or the session closes, so a dial still under
	// way is abandoned with it.
	tmStream(ctx context.Context, st *tmStream, dest string)
	tmDgram(ctx context.Context, d *tmDgram)
}

// tmSlot is an egress stream's or flow's share of the session's admission
// bound. It is held until the peer is done with the stream (it is forgotten)
// and its routing has returned, so streams reset while their upstream dial is
// still under way keep counting. Guarded by the session's mu.
type tmSlot struct {
	held, routed, gone bool
	cancel             context.CancelFunc
}

func (sl *tmSlot) cancelRoute() {
	if sl.cancel != nil {
		sl.cancel()
	}
}

type tmSession struct {
	r      *bufio.Reader
	w      buffersConn
	closer io.Closer
	client bool
	h      tmHandler
	// reads counts reads from the conn, and groups write groups the
	// transport took, so a client's keepalive can tell a silent egress from
	// a live one.
	reads, groups atomic.Uint64
	// inWrite is set while the transport has a write group; lastBulk is
	// when the last group carrying more than control frames completed, as
	// nanoseconds since base.
	inWrite  atomic.Bool
	lastBulk atomic.Int64
	base     time.Time
	// writeTimeout is tmWriteTimeout as of the session's start.
	writeTimeout time.Duration

	wmu      sync.Mutex
	wcond    sync.Cond
	flushing bool
	pend     []byte
	// pendEnds marks where each queued write ends in pend, on a client,
	// which flushes queued writes in groups of at most coalesce bytes.
	pendEnds []int
	coalesce int
	werr     error
	// spare is a drained pending buffer kept for the next swap while the
	// flusher runs.
	spare     []byte
	spareEnds []int
	// closeAfterFlush closes the session once the writer has put everything
	// pending on the wire: a drained session's last frames are not lost.
	closeAfterFlush bool
	// preface goes out with the session's first write.
	preface []byte

	// wdlSet is when writeOut last pushed the transport's write deadline,
	// and group the slices of its current write. Only the writer holding
	// flushing touches them.
	wdlSet time.Time
	group  [][]byte
	// dlMu orders writeOut's deadline pushes against close, which sets
	// closing before its closer bounds the last write with closeGrace: no
	// push replaces that grace.
	dlMu    sync.Mutex
	closing bool
	// batch numbers the pending buffer being filled; each of flushedWaits
	// runs once its batch is written to the transport.
	batch        uint64
	flushedWaits []flushedWait

	// maxActive bounds the streams and flows a peer may hold open on an
	// egress session, counted by their slots; 0 is no bound.
	maxActive int
	// ctx is the egress session's context, which each admitted route's
	// derives from; cancelCtx ends it when the session closes.
	ctx       context.Context
	cancelCtx context.CancelFunc
	// dgramHeld is the buffer capacity queued on the session's datagram
	// flows, bounded by tmSessionDgramBytes.
	dgramHeld atomic.Int64

	// openSem orders opens, so OPEN frames leave in the order of their ids,
	// which the egress requires to grow; a dial waits for it with its
	// context. The read loop never takes it.
	openSem      chan struct{}
	mu           sync.Mutex
	streams      map[uint64]*tmStream
	dgrams       map[uint64]*tmDgram
	nextID       uint64
	lastPeerID   uint64
	dead         bool
	localGoAway  bool
	remoteGoAway bool
	// admitted counts held slots; admitClosed ends the admission of OPENs
	// racing a GO_AWAY, tmGoAwayGrace after it; goAwayTimers are its two
	// timers.
	admitted     int
	admitClosed  bool
	goAwayTimers []*time.Timer

	// confirmed closes when a client reads the egress's preface.
	confirmed chan struct{}

	closed    chan struct{}
	closeOnce sync.Once
	err       error
}

func newTmSession(r io.Reader, w buffersConn, closer io.Closer, client bool, h tmHandler) *tmSession {
	s := &tmSession{
		w: w, closer: closer, client: client, h: h,
		streams: map[uint64]*tmStream{}, dgrams: map[uint64]*tmDgram{}, nextID: 1, ctx: context.Background(),
		preface:   tmuxPreface,
		confirmed: make(chan struct{}),
		openSem:   make(chan struct{}, 1),
		closed:    make(chan struct{}),
		base:      time.Now(),
		// Read once: tests change tmWriteTimeout while other sessions run.
		writeTimeout: tmWriteTimeout,
	}
	s.r = bufio.NewReaderSize(countingReader{r, &s.reads}, tmReadBuffer)
	s.wcond.L = &s.wmu
	if client {
		s.coalesce = tmClientCoalesce
		go s.keepalive(tmKeepAlive)
		go s.readLoop()
	}
	return s
}

// setContext derives the session's context from ctx: an egress's routes run
// under it, and it ends when the session closes. Call before readLoop.
func (s *tmSession) setContext(ctx context.Context) {
	s.ctx, s.cancelCtx = context.WithCancel(ctx)
}

// newTmServerSession is newTmSession for the egress, without a goroutine of
// its own: the caller runs readLoop, which returns once the session closes.
func newTmServerSession(r io.Reader, w buffersConn, closer io.Closer, h tmHandler) *tmSession {
	return newTmSession(r, w, closer, false, h)
}

type countingReader struct {
	io.Reader
	n *atomic.Uint64
}

func (r countingReader) Read(b []byte) (int, error) {
	r.n.Add(1)
	return r.Reader.Read(b)
}

// sendPreface sends the egress's preface on its own, at once, so a client
// learns the egress speaks tmux without waiting on its first stream's reply.
func (s *tmSession) sendPreface() { _ = s.write() }

// keepalive pings as yamux's client does, so the egress's idle timeout
// spares a quiet but live session, and closes a session whose egress has not
// answered a ping: every egress answers one.
//
// The clock starts when the ping is written, not queued. Within a ceiling,
// it then restarts while the uplink keeps moving or a write is under way,
// and waits out tmWriteTimeout after the last data write, so a ping waiting
// behind a slow upload's tail in the socket buffer is not taken for a dead
// egress. The ceiling, tmWriteTimeout plus an interval after the ping was
// written, is one writes cannot extend: a completed write only means the
// kernel took the bytes, and it goes on taking them from a client sending
// light traffic to an egress a censor has null-routed, which would
// otherwise hold every new connection on a dead tunnel until TCP gives up.
// The cost is a floor: the egress must be able to read a ping within that
// ceiling of its write, so the uplink queued ahead of it in the socket
// buffer must drain in about 90 seconds.
func (s *tmSession) keepalive(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	type ping struct {
		at, first     time.Time
		reads, groups uint64
	}
	ceiling := s.writeTimeout + interval
	var mu sync.Mutex
	var queued bool
	var written *ping
	for {
		select {
		case <-t.C:
			mu.Lock()
			if w := written; w != nil {
				if s.reads.Load() != w.reads {
					written = nil
				} else if time.Since(w.first) >= ceiling {
					mu.Unlock()
					s.close(fmt.Errorf("tmux: no reply from the egress in %v after a ping, writes or not", ceiling))
					return
				} else if g := s.groups.Load(); g != w.groups || s.inWrite.Load() {
					// The uplink is moving, or a write is under way, which
					// tmWriteTimeout bounds: the ping may still sit in the
					// socket buffer behind it. Wait an interval more.
					w.at, w.groups = time.Now(), g
				} else if time.Since(s.base)-time.Duration(s.lastBulk.Load()) < s.writeTimeout && s.lastBulk.Load() != 0 {
					// An upload finished lately: its tail, and the ping
					// behind it, may still be draining from the socket
					// buffer, which twiddle's conn does not let us measure.
					// Allow it as long as the write timeout allows a group,
					// the same ~1 KB/s floor.
				} else if time.Since(w.at) >= interval {
					mu.Unlock()
					s.close(fmt.Errorf("tmux: no reply from the egress in %v after a ping", interval))
					return
				}
			}
			send := !queued && written == nil
			queued = queued || send
			mu.Unlock()
			if send {
				// Reads counted from now: a reply can arrive before the
				// write that carried the ping returns.
				reads := s.reads.Load()
				s.queueControlThen(frPing, 0, 0, func() {
					mu.Lock()
					now := time.Now()
					queued, written = false, &ping{at: now, first: now, reads: reads, groups: s.groups.Load()}
					mu.Unlock()
				})
			}
		case <-s.closed:
			return
		}
	}
}

func appendVarint(b []byte, v uint64) []byte {
	switch {
	case v < 1<<6:
		return append(b, byte(v))
	case v < 1<<14:
		return append(b, 0x40|byte(v>>8), byte(v))
	case v < 1<<30:
		return append(b, 0x80|byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	default:
		return append(b, 0xc0|byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32), byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
}

func readVarint(r *bufio.Reader) (uint64, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, err
	}
	n := 1 << (b >> 6)
	v := uint64(b & 0x3f)
	for i := 1; i < n; i++ {
		if b, err = r.ReadByte(); err != nil {
			return 0, err
		}
		v = v<<8 | uint64(b)
	}
	return v, nil
}

func appendFrameHeader(b []byte, typ byte, id, length uint64) []byte {
	b = append(b, typ)
	b = appendVarint(b, id)
	return appendVarint(b, length)
}

// write puts bufs on the tunnel as one write, or queues them behind the
// writer already there. bufs are only read until write returns.
func (s *tmSession) write(bufs ...[]byte) error { return s.writeFrames(nil, bufs...) }

// writeCtl is what a writer brings to writeFrames besides its frames.
type writeCtl struct {
	// deadline gives the caller's current write deadline: a write past it
	// fails.
	deadline func() time.Time
	// done, when it fires, makes a waiting writer check stop, which reports
	// why the write should give up (a cancelled dial, a reset or closed
	// stream or flow); setters of what stop reports call wakeWriters.
	done <-chan struct{}
	stop func() error
	// onCommit runs under s.wmu as the frames are ordered on the tunnel
	// (queued, or taken by the writer on the wire), so a caller can publish
	// that a frame is on its way exactly when closeWhenFlushed would wait
	// for it.
	onCommit func()
}

// bounded reports whether the caller wants its wait bounded, by a deadline
// or a cancellation.
func (c *writeCtl) bounded() bool {
	return c != nil && (c.done != nil || (c.deadline != nil && !c.deadline().IsZero()))
}

// check reports why the write should not go ahead, with s.wmu held.
func (c *writeCtl) check() error {
	if c == nil {
		return nil
	}
	if c.stop != nil {
		if err := c.stop(); err != nil {
			return err
		}
	}
	if c.deadline != nil {
		if dl := c.deadline(); !dl.IsZero() && !time.Now().Before(dl) {
			return os.ErrDeadlineExceeded
		}
	}
	return nil
}

// writeFrames is write with the bounds and hook of ctl, which may be nil.
//
// A writer with neither deadline nor cancellation that finds the tunnel idle
// writes its own frames, then sends one batch of what queued behind it; if
// more has queued by then, a flusher goroutine takes over, so a caller
// returns once its own bytes are out however busy the tunnel stays. A writer
// with a deadline or cancellation never writes to the transport itself: once
// its frames are ordered on the tunnel they are committed, a frame cannot be
// cut short without breaking the session, so it queues them (a copy) and
// leaves the write to a flusher, returning at once rather than waiting on a
// transport write its deadline cannot bound. While waiting for room it
// rechecks ctl whenever wakeWriters runs, which deadline setters, resets,
// closes and its own done channel call. Every transport write is bounded by
// tmWriteTimeout, so a peer that stops reading ends the session.
func (s *tmSession) writeFrames(ctl *writeCtl, bufs ...[]byte) error {
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	var timer *time.Timer
	var armed time.Time
	var watch chan struct{}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if watch != nil {
			close(watch)
		}
	}()
	s.wmu.Lock()
	for {
		if s.werr != nil {
			err := s.werr
			s.wmu.Unlock()
			return err
		}
		if err := ctl.check(); err != nil {
			s.wmu.Unlock()
			return err
		}
		if !s.flushing && !ctl.bounded() {
			break
		}
		if len(s.pend)+n <= tmPendMax || len(s.pend) == 0 {
			s.enqueue(bufs...)
			if ctl != nil && ctl.onCommit != nil {
				ctl.onCommit()
			}
			if s.flushing {
				s.wmu.Unlock()
				return nil
			}
			s.flushing = true
			s.wmu.Unlock()
			go s.flush(-1)
			return nil
		}
		if ctl != nil && ctl.deadline != nil {
			if dl := ctl.deadline(); !dl.IsZero() && !dl.Equal(armed) {
				if timer != nil {
					timer.Stop()
				}
				timer, armed = time.AfterFunc(time.Until(dl), s.wakeWriters), dl
			}
		}
		if ctl != nil && ctl.done != nil && watch == nil {
			watch = make(chan struct{})
			go func(done <-chan struct{}) {
				select {
				case <-done:
					s.wakeWriters()
				case <-watch:
				}
			}(ctl.done)
		}
		s.wcond.Wait()
	}
	s.flushing = true
	if ctl != nil && ctl.onCommit != nil {
		ctl.onCommit()
	}
	if s.preface != nil {
		bufs = s.withPreface(s.preface, bufs, n)
		s.preface = nil
	}
	s.wmu.Unlock()
	if err := s.writeOut(bufs...); err != nil {
		s.wmu.Lock()
		s.endFlush(err)
		return err
	}
	// This caller's bytes are on the wire: a failure flushing what others
	// queued is theirs, and closes the session.
	s.flush(1)
	return nil
}

// wakeWriters wakes every writer waiting for room, to recheck its deadline.
func (s *tmSession) wakeWriters() {
	s.wmu.Lock()
	s.wcond.Broadcast()
	s.wmu.Unlock()
}

// enqueue appends frames to the pending buffer. Call with s.wmu held.
func (s *tmSession) enqueue(bufs ...[]byte) {
	if s.pend == nil {
		s.pend = (*tmPendPool.Get().(*[]byte))[:0]
	}
	for _, b := range bufs {
		s.pend = append(s.pend, b...)
	}
	if s.coalesce > 0 {
		s.pendEnds = append(s.pendEnds, len(s.pend))
	}
}

// tmWriteTimeout bounds how long the transport may take no write group: a
// peer that stops reading for this long, while its reads still reach us,
// ends the session. It bounds progress, not a whole write: writeOut writes in
// groups of at most tmWriteGroup bytes and pushes the deadline before each,
// so a link that moves a group a minute, about 1 KB/s, keeps its session. A
// variable for tests.
var tmWriteTimeout = time.Minute

// tmWriteGroup is the most writeOut hands the transport at once: twiddle's
// write batch, four maximum-size records, so grouping changes no record
// boundary that a whole write would have had.
const tmWriteGroup = 64 << 10

// tmBulkGroup is the size past which a write group is taken to carry data,
// not just control frames, for the keepalive's drain allowance.
const tmBulkGroup = 256

var errStalled = errors.New("tmux: the peer took no write group in the write timeout")

// writeOut writes bufs to the transport, as the writer holding s.flushing,
// in groups of at most tmWriteGroup bytes, pushing the write deadline before
// each (at most every 64th of tmWriteTimeout, so small writes do not reset a
// timer each). It stops once the session is closing.
func (s *tmSession) writeOut(bufs ...[]byte) error {
	for len(bufs) > 0 {
		g, size := s.group[:0], 0
		for len(bufs) > 0 && size < tmWriteGroup {
			b := bufs[0]
			if room := tmWriteGroup - size; len(b) > room {
				g = append(g, b[:room])
				bufs[0] = b[room:]
				size += room
				break
			}
			g = append(g, b)
			size += len(b)
			bufs = bufs[1:]
		}
		s.group = g
		if err := s.pushWriteDeadline(); err != nil {
			return err
		}
		s.inWrite.Store(true)
		_, err := s.w.WriteBuffers(g...)
		s.inWrite.Store(false)
		clear(g)
		if err == nil {
			s.groups.Add(1)
			if size > tmBulkGroup {
				s.lastBulk.Store(int64(time.Since(s.base)))
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return fmt.Errorf("%w: %w", errStalled, err)
			}
			return err
		}
	}
	return nil
}

func (s *tmSession) pushWriteDeadline() error {
	s.dlMu.Lock()
	defer s.dlMu.Unlock()
	if s.closing {
		return errTmuxClosed
	}
	if now := time.Now(); now.Sub(s.wdlSet) >= s.writeTimeout/64 {
		_ = s.w.SetWriteDeadline(now.Add(s.writeTimeout))
		s.wdlSet = now
	}
	return nil
}

// flush sends what is pending, as the writer that holds s.flushing: at most
// turns batches, then it hands the rest to a flusher goroutine. turns < 0 is
// no limit.
func (s *tmSession) flush(turns int) {
	s.wmu.Lock()
	for (len(s.pend) > 0 || s.preface != nil) && s.werr == nil {
		if turns == 0 {
			s.wmu.Unlock()
			go s.flush(-1)
			return
		}
		turns--
		out, ends := s.pend, s.pendEnds
		s.pend, s.pendEnds = s.spare, s.spareEnds
		s.spare, s.spareEnds = nil, nil
		taken := s.batch
		if len(out) > 0 {
			s.batch++
		}
		pre := s.preface
		s.preface = nil
		s.wcond.Broadcast()
		s.wmu.Unlock()
		var err error
		if pre != nil {
			// The session's first frames were queued, by a bounded writer
			// or as control frames: the preface goes out with them.
			err = s.writeOut(s.withPreface(pre, [][]byte{out}, len(out))...)
		} else if len(out) > 0 {
			err = s.flushPending(out, ends)
		}
		s.wmu.Lock()
		if s.spare == nil && out != nil {
			s.spare, s.spareEnds = out[:0], ends[:0]
		}
		if err != nil {
			s.endFlush(err)
			return
		}
		if len(out) > 0 && len(s.flushedWaits) > 0 {
			var due []func()
			keep := s.flushedWaits[:0]
			for _, w := range s.flushedWaits {
				if taken >= w.batch {
					due = append(due, w.fn)
				} else {
					keep = append(keep, w)
				}
			}
			s.flushedWaits = keep
			if len(due) > 0 {
				s.wmu.Unlock()
				for _, fn := range due {
					fn()
				}
				s.wmu.Lock()
			}
		}
	}
	s.endFlush(nil)
}

// endFlush gives up the tunnel, with s.wmu held, which it releases. Pending
// buffers go back to the pool while the session is idle: an idle session
// holds none.
func (s *tmSession) endFlush(err error) {
	for _, b := range [][]byte{s.spare, s.pend} {
		if b != nil && len(b) == 0 && cap(b) <= tmPendMax*2 {
			tmPendPool.Put(&b)
		}
	}
	s.spare, s.spareEnds = nil, nil
	if len(s.pend) == 0 {
		s.pend, s.pendEnds = nil, nil
	}
	s.flushing = false
	if err != nil && s.werr == nil {
		s.werr = err
	}
	closeNow := s.closeAfterFlush && len(s.pend) == 0
	s.wcond.Broadcast()
	s.wmu.Unlock()
	switch {
	case err != nil:
		s.close(err)
	case closeNow:
		_ = s.Close()
	}
}

// closeWhenFlushed closes the session once everything queued to it, data and
// control frames alike, is on the wire.
func (s *tmSession) closeWhenFlushed() {
	s.wmu.Lock()
	if s.flushing {
		s.closeAfterFlush = true
		s.wmu.Unlock()
		return
	}
	s.wmu.Unlock()
	_ = s.Close()
}

type flushedWait struct {
	batch uint64
	fn    func()
}

var tmPendPool = sync.Pool{New: func() any { b := make([]byte, 0, tmPendMax); return &b }}

// withPreface puts preface before bufs, n bytes of frames. A client's first
// write is padded with pings to the length a yamux-only egress reads before
// it rejects the session.
func (s *tmSession) withPreface(preface []byte, bufs [][]byte, n int) [][]byte {
	out := make([][]byte, 0, len(bufs)+2)
	out = append(out, preface)
	out = append(out, bufs...)
	if s.client {
		var pad []byte
		for total := len(preface) + n; total < yamuxHeaderMin; total += 3 {
			pad = appendFrameHeader(pad, frPing, 0, 0)
		}
		if pad != nil {
			out = append(out, pad)
		}
	}
	return out
}

// flushPending writes what was queued. On a client it writes groups of whole
// queued writes of at most s.coalesce bytes each: see tmClientCoalesce.
func (s *tmSession) flushPending(out []byte, ends []int) error {
	if s.coalesce == 0 {
		return s.writeOut(out)
	}
	start, cut := 0, 0
	for _, end := range ends {
		if end-start > s.coalesce && cut > start {
			if err := s.writeOut(out[start:cut]); err != nil {
				return err
			}
			start = cut
		}
		cut = end
	}
	if cut > start {
		return s.writeOut(out[start:cut])
	}
	return nil
}

func (s *tmSession) writeControl(typ byte, id, value uint64) error {
	var hdr [24]byte
	return s.write(appendFrameHeader(hdr[:0], typ, id, value))
}

// tmControlSlack is how far control frames may take the pending buffer past
// tmPendMax, where data writers wait. A peer that makes us queue more
// (resets for refused opens, pongs) while not reading what we send is ended.
const tmControlSlack = 16 << 10

var errControlBacklog = errors.New("tmux: control frames backed up")

// queueControl sends a control frame without waiting on the tunnel: for the
// read loop, which must not wait on a write (a peer blocked writing to us
// until we read would deadlock it), and for timers and the keepalive. It
// joins the pending buffer, in order with data, and when no writer is on the
// wire a flusher goroutine takes it out.
func (s *tmSession) queueControl(typ byte, id, value uint64) { s.queueControlThen(typ, id, value, nil) }

// queueControlThen is queueControl that runs written, if not nil, once the
// frame has been written to the transport.
func (s *tmSession) queueControlThen(typ byte, id, value uint64, written func()) {
	var hdr [24]byte
	f := appendFrameHeader(hdr[:0], typ, id, value)
	s.wmu.Lock()
	if s.werr != nil {
		s.wmu.Unlock()
		return
	}
	if len(s.pend)+len(f) > tmPendMax+tmControlSlack {
		s.wmu.Unlock()
		s.close(errControlBacklog)
		return
	}
	s.enqueue(f)
	if written != nil {
		s.flushedWaits = append(s.flushedWaits, flushedWait{s.batch, written})
	}
	if s.flushing {
		s.wmu.Unlock()
		return
	}
	s.flushing = true
	s.wmu.Unlock()
	go s.flush(-1)
}

func (s *tmSession) close(err error) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.err = err
		s.dead = true
		streams, dgrams := s.streams, s.dgrams
		s.streams, s.dgrams = map[uint64]*tmStream{}, map[uint64]*tmDgram{}
		timers := s.goAwayTimers
		s.mu.Unlock()
		for _, t := range timers {
			t.Stop()
		}
		s.wmu.Lock()
		if s.werr == nil {
			s.werr = errTmuxClosed
		}
		s.wcond.Broadcast()
		s.wmu.Unlock()
		for _, st := range streams {
			st.fail(errTmuxClosed)
		}
		for _, d := range dgrams {
			d.fail()
		}
		s.dlMu.Lock()
		s.closing = true
		s.dlMu.Unlock()
		_ = s.closer.Close()
		// Routes still dialing, for streams already forgotten too.
		if s.cancelCtx != nil {
			s.cancelCtx()
		}
		// Last, so whoever waits on closed finds every stream and flow
		// already failed and the conn closed.
		close(s.closed)
	})
}

// Close ends the session and every stream and flow on it at once.
func (s *tmSession) Close() error {
	s.close(errTmuxClosed)
	return nil
}

func (s *tmSession) IsClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

var (
	// tmGoAwayGrace bounds how long after GO_AWAY is written an egress waits
	// for the client's echo before it stops admitting opens anyway: a
	// fallback for a client that never echoes, generous because a slow link
	// can hold GO_AWAY in the socket buffers for long. A variable for tests.
	tmGoAwayGrace = time.Minute
	// tmDrainTimeout bounds how long a session going away may carry the
	// streams it already had. A variable for tests.
	tmDrainTimeout = 5 * time.Minute
)

// GoAway asks the client to open no more streams or flows on this session.
// The client echoes GO_AWAY when it reads it, after the last OPEN it sent
// before then, so the egress serves every OPEN that arrives before the echo,
// as HTTP/2 serves streams the peer already sent, and no dial racing it
// fails; it refuses those after. Without an echo, admission ends
// tmGoAwayGrace after GO_AWAY is written. The session then closes once its
// streams and flows end, or at tmDrainTimeout from the call. It does not
// wait on the tunnel.
func (s *tmSession) GoAway() {
	s.mu.Lock()
	if s.localGoAway || s.dead {
		s.mu.Unlock()
		return
	}
	s.localGoAway = true
	s.goAwayTimers = []*time.Timer{
		time.AfterFunc(tmDrainTimeout, func() { s.close(errors.New("tmux: drain timed out")) }),
	}
	s.mu.Unlock()
	s.queueControlThen(frGoAway, 0, 0, func() {
		s.mu.Lock()
		if !s.dead {
			s.goAwayTimers = append(s.goAwayTimers, time.AfterFunc(tmGoAwayGrace, s.endAdmission))
		}
		s.mu.Unlock()
	})
}

// endAdmission refuses opens from now on, closing the session if it has
// nothing left to drain.
func (s *tmSession) endAdmission() {
	s.mu.Lock()
	s.admitClosed = true
	drained := !s.dead && s.admitted == 0
	s.mu.Unlock()
	if drained {
		s.closeWhenFlushed()
	}
}

// goingAway reports whether either end has sent GO_AWAY: a client opens no
// new streams on it.
func (s *tmSession) goingAway() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localGoAway || s.remoteGoAway
}

// active is how many streams and flows the session holds.
func (s *tmSession) active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams) + len(s.dgrams)
}

func (s *tmSession) readLoop() {
	err := s.readPreface()
	if err == nil {
		err = s.readFrames()
	}
	s.close(err)
}

// readPreface reads the egress's preface on a client. The egress has read
// the client's before the session exists.
func (s *tmSession) readPreface() error {
	if !s.client {
		return nil
	}
	var p [4]byte
	if _, err := io.ReadFull(s.r, p[:1]); err != nil {
		return err
	}
	if p[0] != tmuxPreface[0] {
		return errNotTmux
	}
	if _, err := io.ReadFull(s.r, p[1:]); err != nil {
		return err
	}
	if !bytes.Equal(p[:], tmuxPreface) {
		return errNotTmux
	}
	close(s.confirmed)
	return nil
}

func (s *tmSession) readFrames() error {
	for {
		typ, err := s.r.ReadByte()
		if err != nil {
			return err
		}
		id, err := readVarint(s.r)
		if err != nil {
			return err
		}
		length, err := readVarint(s.r)
		if err != nil {
			return err
		}
		switch typ {
		case frData:
			if length > tmMaxFrame {
				return fmt.Errorf("tmux: DATA frame of %d bytes", length)
			}
			if err := s.handleData(id, int(length)); err != nil {
				return err
			}
		case frDgram:
			if length > tmMaxDgram {
				return fmt.Errorf("tmux: datagram of %d bytes", length)
			}
			if err := s.handleDgram(id, int(length)); err != nil {
				return err
			}
		case frOpen, frOpenUDP:
			if err := s.handleOpen(typ, id, length); err != nil {
				return err
			}
		case frFin:
			if st := s.stream(id); st != nil {
				st.remoteFin()
			}
		case frRst:
			s.mu.Lock()
			st, d := s.streams[id], s.dgrams[id]
			s.mu.Unlock()
			if st != nil {
				st.fail(errStreamReset)
				st.forget()
			}
			if d != nil {
				d.fail()
				s.forget(id, &d.slot)
			}
		case frWindow:
			if length > tmWindowSize {
				return fmt.Errorf("tmux: WINDOW of %d", length)
			}
			if st := s.stream(id); st != nil {
				if err := st.grant(int64(length)); err != nil {
					return err
				}
			}
		case frPing:
			s.queueControl(frPong, 0, length)
		case frPong:
		case frGoAway:
			if !s.client {
				// The client's echo: every OPEN it sent before reading our
				// GO_AWAY has been read.
				s.mu.Lock()
				ours := s.localGoAway
				s.mu.Unlock()
				if ours {
					s.endAdmission()
				}
				break
			}
			s.mu.Lock()
			first := !s.remoteGoAway
			s.remoteGoAway = true
			empty := len(s.streams)+len(s.dgrams) == 0
			s.mu.Unlock()
			if first {
				// Echo it behind any OPEN already past register, which
				// holds openSem until its frame is queued; no OPEN follows,
				// since register now refuses. Not on the read loop, which
				// must not wait on an opener.
				go func() {
					s.openSem <- struct{}{}
					s.queueControl(frGoAway, 0, 0)
					<-s.openSem
					if empty {
						s.closeWhenFlushed()
					}
				}()
			}
		default:
			return fmt.Errorf("tmux: unknown frame type %d", typ)
		}
	}
}

func (s *tmSession) stream(id uint64) *tmStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams[id]
}

func (s *tmSession) handleOpen(typ byte, id, length uint64) error {
	if s.client {
		return errors.New("tmux: egress opened a stream")
	}
	if length == 0 || length > tmMaxOpen {
		return fmt.Errorf("tmux: OPEN of %d bytes", length)
	}
	b := make([]byte, length)
	if _, err := io.ReadFull(s.r, b); err != nil {
		return err
	}
	s.mu.Lock()
	// Ids only grow, so one forgotten is never reused: frames for it are
	// stale and dropped.
	if id&1 == 0 || id <= s.lastPeerID {
		s.mu.Unlock()
		return fmt.Errorf("tmux: OPEN of id %d after %d", id, s.lastPeerID)
	}
	s.lastPeerID = id
	var dest M.Socksaddr
	if typ == frOpenUDP && len(b) > 1 {
		dest = M.ParseSocksaddr(string(b[1:]))
	}
	if s.dead || s.admitClosed || (s.maxActive > 0 && s.admitted >= s.maxActive) || (typ == frOpenUDP && !dest.IsValid()) {
		s.mu.Unlock()
		s.queueControl(frRst, id, 0)
		return nil
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.admitted++
	if typ == frOpen {
		st := newTmStream(s, id)
		st.slot = tmSlot{held: true, cancel: cancel}
		s.streams[id] = st
		s.mu.Unlock()
		go func() {
			s.h.tmStream(ctx, st, string(b))
			s.routeDone(&st.slot)
		}()
		return nil
	}
	d := newTmDgram(s, id, b[0] == 1, dest)
	d.slot = tmSlot{held: true, cancel: cancel}
	s.dgrams[id] = d
	s.mu.Unlock()
	go func() {
		s.h.tmDgram(ctx, d)
		s.routeDone(&d.slot)
	}()
	return nil
}

// routeDone records that a stream's or flow's routing has returned.
func (s *tmSession) routeDone(sl *tmSlot) {
	s.mu.Lock()
	sl.routed = true
	drained := s.release(sl)
	s.mu.Unlock()
	if drained {
		s.closeWhenFlushed()
	}
}

// release frees sl once its stream is both forgotten and routed, with s.mu
// held. It reports whether that drained a session that takes no more opens.
func (s *tmSession) release(sl *tmSlot) bool {
	if !sl.held || !sl.routed || !sl.gone {
		return false
	}
	sl.held = false
	sl.cancelRoute()
	s.admitted--
	return !s.dead && s.admitClosed && s.admitted == 0
}

// tmChunk is a DATA payload held in a pooled buffer until it is read.
type tmChunk struct {
	bp  *[]byte
	off int
	n   int
}

var tmChunkPools = [...]struct {
	size int
	pool sync.Pool
}{{size: 2 << 10}, {size: 4 << 10}, {size: 8 << 10}, {size: 16 << 10}, {size: 32 << 10}, {size: tmMaxFrame}}

// tmMaxHeld bounds the buffer capacity a stream's queue may hold. The window
// counts payload bytes; this counts the buffers holding them, so a peer
// sending many small frames to a stream nobody reads cannot pin far more
// memory than the window. Small frames share a buffer and a larger one gets
// a buffer less than twice its size, so a peer within the window stays
// within this.
const tmMaxHeld = 2*tmWindowSize + tmMaxFrame

var errHeldMemory = errors.New("tmux: peer's frames hold too much memory")

func getChunk(n int) *[]byte {
	for i := range tmChunkPools {
		p := &tmChunkPools[i]
		if n <= p.size {
			if bp, ok := p.pool.Get().(*[]byte); ok {
				return bp
			}
			b := make([]byte, p.size)
			return &b
		}
	}
	b := make([]byte, n)
	return &b
}

func putChunk(bp *[]byte) {
	for i := range tmChunkPools {
		if p := &tmChunkPools[i]; len(*bp) == p.size {
			p.pool.Put(bp)
			return
		}
	}
}

func (s *tmSession) handleData(id uint64, n int) error {
	st := s.stream(id)
	if st == nil || n == 0 {
		_, err := s.r.Discard(n)
		return err
	}
	if n <= tmReadBuffer {
		// Small: copied from the reader's buffer onto the end of the
		// stream's last chunk when it has room.
		p, err := s.r.Peek(n)
		if err != nil {
			return err
		}
		err = st.pushSmall(p)
		if _, derr := s.r.Discard(n); err == nil {
			err = derr
		}
		return err
	}
	bp := getChunk(n)
	if _, err := io.ReadFull(s.r, (*bp)[:n]); err != nil {
		putChunk(bp)
		return err
	}
	return st.push(tmChunk{bp: bp, n: n})
}

func (s *tmSession) handleDgram(id uint64, n int) error {
	s.mu.Lock()
	d := s.dgrams[id]
	s.mu.Unlock()
	if d == nil {
		_, err := s.r.Discard(n)
		return err
	}
	b := d.newBuffer(n)
	if _, err := io.ReadFull(s.r, b.Extend(n)); err != nil {
		b.Release()
		return err
	}
	d.postReturn(b)
	dest := d.dest
	if !d.connect {
		var err error
		if dest, err = cutUoTAddr(b); err != nil {
			b.Release()
			return err
		}
	}
	d.push(b, dest)
	return nil
}

// cutUoTAddr removes a UoT address from the front of b and returns it.
func cutUoTAddr(b *buf.Buffer) (M.Socksaddr, error) {
	p := b.Bytes()
	var d M.Socksaddr
	var alen int
	if len(p) < 1 {
		return d, io.ErrUnexpectedEOF
	}
	switch p[0] {
	case 0x00:
		alen = 4
	case 0x01:
		alen = 16
	case 0x02:
		if len(p) < 2 {
			return d, io.ErrUnexpectedEOF
		}
		alen = 1 + int(p[1])
	default:
		return d, fmt.Errorf("tmux: unknown address family %d", p[0])
	}
	if len(p) < 1+alen+2 {
		return d, io.ErrUnexpectedEOF
	}
	switch p[0] {
	case 0x00:
		d.Addr = netip.AddrFrom4([4]byte(p[1:5]))
	case 0x01:
		// sing's UoT reader unmaps an IPv4-mapped address, and route rules
		// and destination NAT compare against the IPv4 form.
		d.Addr = netip.AddrFrom16([16]byte(p[1:17])).Unmap()
	default:
		d = M.ParseSocksaddrHostPort(string(p[2:2+int(p[1])]), 0)
	}
	d.Port = binary.BigEndian.Uint16(p[1+alen:])
	b.Advance(1 + alen + 2)
	return d, nil
}

// appendUoTAddr appends d as a UoT address: the form an unconnected flow's
// datagrams carry their address in.
func appendUoTAddr(w []byte, d M.Socksaddr) ([]byte, error) {
	switch {
	case d.IsDomain():
		if len(d.Fqdn) > 255 {
			return w, fmt.Errorf("tmux: domain too long")
		}
		w = append(w, 0x02, byte(len(d.Fqdn)))
		w = append(w, d.Fqdn...)
	case d.Addr.Is4() || d.Addr.Is4In6():
		a := d.Addr.Unmap().As4()
		w = append(w, 0x00)
		w = append(w, a[:]...)
	case d.Addr.Is6():
		a := d.Addr.As16()
		w = append(w, 0x01)
		w = append(w, a[:]...)
	default:
		return w, fmt.Errorf("tmux: invalid destination %v", d)
	}
	return binary.BigEndian.AppendUint16(w, d.Port), nil
}

// register adds a stream or flow the client is opening. It fails once the
// session is closed or going away.
func (s *tmSession) register(st *tmStream, d *tmDgram) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.dead:
		return 0, errTmuxClosed
	case s.localGoAway || s.remoteGoAway:
		return 0, errTmGoAway
	}
	id := s.nextID
	s.nextID += 2
	if st != nil {
		st.setID(id)
		s.streams[id] = st
	} else {
		d.id = id
		s.dgrams[id] = d
	}
	return id, nil
}

// acquireOpen takes openSem, or gives up with ctx or the session.
func (s *tmSession) acquireOpen(ctx context.Context) error {
	select {
	case s.openSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closed:
		return errTmuxClosed
	}
}

// openCtl bounds an OPEN's wait for room by the dial's context.
func openCtl(ctx context.Context) *writeCtl {
	if ctx.Done() == nil {
		return nil
	}
	return &writeCtl{done: ctx.Done(), stop: ctx.Err}
}

// checkStreamDest and checkDgramDest fail for a destination tmux cannot
// carry, before any tunnel is spent on it.
func checkStreamDest(dest string) error {
	if len(dest) == 0 || len(dest) > tmMaxOpen-1 {
		return fmt.Errorf("%w: length %d", errTmBadDestination, len(dest))
	}
	return nil
}

func checkDgramDest(dest M.Socksaddr) error {
	if !dest.IsValid() || len(dest.String()) > tmMaxOpen-1 {
		return fmt.Errorf("%w: %v", errTmBadDestination, dest)
	}
	return nil
}

// openStream opens a TCP stream to dest, sending its destination with the
// open: no prologue, no round trip.
func (s *tmSession) openStream(ctx context.Context, dest string) (*tmStream, error) {
	if err := checkStreamDest(dest); err != nil {
		return nil, err
	}
	st := newTmStream(s, 0)
	if err := s.acquireOpen(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.openSem }()
	id, err := s.register(st, nil)
	if err != nil {
		return nil, err
	}
	var hdr [24]byte
	if err := s.writeFrames(openCtl(ctx), appendFrameHeader(hdr[:0], frOpen, id, uint64(len(dest))), []byte(dest)); err != nil {
		st.forget()
		return nil, err
	}
	return st, nil
}

func (s *tmSession) openDgram(ctx context.Context, dest M.Socksaddr, connect bool) (*tmDgram, error) {
	if err := checkDgramDest(dest); err != nil {
		return nil, err
	}
	addr := dest.String()
	d := newTmDgram(s, 0, connect, dest)
	if err := s.acquireOpen(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.openSem }()
	id, err := s.register(nil, d)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 1, 1+len(addr))
	if connect {
		payload[0] = 1
	}
	payload = append(payload, addr...)
	var hdr [24]byte
	if err := s.writeFrames(openCtl(ctx), appendFrameHeader(hdr[:0], frOpenUDP, id, uint64(len(payload))), payload); err != nil {
		d.fail()
		s.forget(id, &d.slot)
		return nil, err
	}
	return d, nil
}

// forget drops id from the session. A client whose egress sent GO_AWAY
// closes the session once it has nothing left, after its last frames are on
// the wire.
func (s *tmSession) forget(id uint64, sl *tmSlot) {
	s.mu.Lock()
	delete(s.streams, id)
	delete(s.dgrams, id)
	drained := !s.dead && s.remoteGoAway && len(s.streams)+len(s.dgrams) == 0
	if sl != nil {
		sl.gone = true
		drained = s.release(sl) || drained
	}
	s.mu.Unlock()
	if drained {
		s.closeWhenFlushed()
	}
}

// tmStream is one TCP stream: a net.Conn.
//
// Close is a full close, as yamux's is: it sends FIN, and drops what arrives
// afterwards. The stream is forgotten once both ends have sent FIN, on a
// reset, or tmCloseTimeout after a local Close the peer never answered.
// CloseWrite sends FIN alone.
type tmStream struct {
	s  *tmSession
	id uint64

	mu sync.Mutex
	q  []tmChunk
	// qlen is the bytes queued; unacked the bytes received and not yet
	// credited back, which the peer may not take past the window; consumed
	// the bytes read since the last credit.
	qlen, unacked, consumed int
	// held is the capacity of the buffers queued: see tmMaxHeld.
	held      int
	rfin      bool
	rerr      error
	closed    bool
	forgotten bool
	rdeadline time.Time
	// notify wakes a reader for new data. wake is closed, and replaced, when
	// the stream ends or its read deadline changes, so every blocked reader
	// sees it.
	notify     chan struct{}
	wake       chan struct{}
	closeTimer *time.Timer
	// slot is the stream's admission on an egress, guarded by s.mu.
	slot tmSlot

	maxPayload int64
	// wctl bounds a Write's wait for room by its deadline, a reset and a
	// close.
	wctl      writeCtl
	credit    atomic.Int64
	creditCh  chan struct{}
	broken    atomic.Bool
	wclosed   atomic.Bool
	wmu       sync.Mutex
	wdeadline atomic.Pointer[time.Time]
	// finSent is set under wmu, so no DATA follows FIN, and read without
	// it, so the read loop never waits on a writer.
	finSent atomic.Bool
	hdr     [24]byte
}

func newTmStream(s *tmSession, id uint64) *tmStream {
	st := &tmStream{s: s, id: id, notify: make(chan struct{}, 1), wake: make(chan struct{}), creditCh: make(chan struct{}, 1)}
	st.credit.Store(tmWindowSize)
	st.setID(id)
	st.wctl = writeCtl{deadline: st.writeDeadline, stop: st.writeStop}
	return st
}

// writeStop reports why a Write must give up: a reset, the session's close,
// or a local close or CloseWrite.
func (st *tmStream) writeStop() error {
	if st.broken.Load() {
		return st.readErr()
	}
	if st.finSent.Load() || st.wclosed.Load() {
		return net.ErrClosed
	}
	return nil
}

// setID sets the stream's id and the largest payload that, with its header,
// fills a frame to tmMaxFrame.
func (st *tmStream) setID(id uint64) {
	st.id = id
	st.maxPayload = int64(tmMaxFrame - len(appendFrameHeader(st.hdr[:0], frData, id, tmMaxFrame)))
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// admit checks n more payload bytes against the window, with st.mu held. It
// reports false, with no error, for a stream that takes no more data.
func (st *tmStream) admit(n int) (bool, error) {
	if st.rerr != nil || st.closed || st.rfin {
		return false, nil
	}
	st.unacked += n
	if st.unacked > tmWindowSize {
		return false, errFlowWindow
	}
	return true, nil
}

func (st *tmStream) push(c tmChunk) error {
	st.mu.Lock()
	ok, err := st.admit(c.n)
	if ok {
		st.held += len(*c.bp)
		if st.held > tmMaxHeld {
			ok, err = false, errHeldMemory
		}
	}
	if !ok {
		st.mu.Unlock()
		putChunk(c.bp)
		return err
	}
	st.q = append(st.q, c)
	st.qlen += c.n
	st.mu.Unlock()
	signal(st.notify)
	return nil
}

// pushSmall queues a copy of p, on the end of the last chunk when it has
// room.
func (st *tmStream) pushSmall(p []byte) error {
	st.mu.Lock()
	if ok, err := st.admit(len(p)); !ok {
		st.mu.Unlock()
		return err
	}
	if k := len(st.q); k > 0 {
		c := &st.q[k-1]
		if end := c.off + c.n; end+len(p) <= len(*c.bp) {
			copy((*c.bp)[end:], p)
			c.n += len(p)
			st.qlen += len(p)
			st.mu.Unlock()
			signal(st.notify)
			return nil
		}
	}
	bp := getChunk(len(p))
	st.held += len(*bp)
	if st.held > tmMaxHeld {
		st.mu.Unlock()
		putChunk(bp)
		return errHeldMemory
	}
	copy(*bp, p)
	st.q = append(st.q, tmChunk{bp: bp, n: len(p)})
	st.qlen += len(p)
	st.mu.Unlock()
	signal(st.notify)
	return nil
}

// wakeAll wakes every blocked reader. Call with st.mu held.
func (st *tmStream) wakeAll() {
	close(st.wake)
	st.wake = make(chan struct{})
}

func (st *tmStream) remoteFin() {
	st.mu.Lock()
	st.rfin = true
	st.wakeAll()
	st.mu.Unlock()
	if st.finSent.Load() {
		st.forget()
	}
}

// fail ends the stream both ways with err.
func (st *tmStream) fail(err error) {
	st.mu.Lock()
	if st.rerr == nil {
		st.rerr = err
	}
	st.releaseQueue()
	st.wakeAll()
	st.mu.Unlock()
	st.broken.Store(true)
	signal(st.creditCh)
	st.s.wakeWriters()
	// A reset abandons the route, a dial under way included.
	st.slot.cancelRoute()
}

// releaseQueue returns what is queued to the pools. Call with st.mu held.
func (st *tmStream) releaseQueue() {
	for _, c := range st.q {
		putChunk(c.bp)
	}
	st.q, st.qlen, st.held = nil, 0, 0
}

func (st *tmStream) forget() {
	st.mu.Lock()
	if st.forgotten {
		st.mu.Unlock()
		return
	}
	st.forgotten = true
	t := st.closeTimer
	st.mu.Unlock()
	if t != nil {
		t.Stop()
	}
	st.s.forget(st.id, &st.slot)
}

// grant adds credit the peer granted. Credit never exceeds the window: a
// grant past it is the peer's error, and ends the session.
func (st *tmStream) grant(n int64) error {
	if st.credit.Add(n) > tmWindowSize {
		return fmt.Errorf("tmux: WINDOW past the window on stream %d", st.id)
	}
	signal(st.creditCh)
	return nil
}

// wait blocks until ch or wake fires, the session closes or deadline
// passes. wake is a channel closed for every waiter; either may be nil.
func wait(ch, wake, closed chan struct{}, deadline time.Time) error {
	var tc <-chan time.Time
	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return os.ErrDeadlineExceeded
		}
		t := time.NewTimer(d)
		defer t.Stop()
		tc = t.C
	}
	select {
	case <-ch:
		return nil
	case <-wake:
		return nil
	case <-closed:
		return errTmuxClosed
	case <-tc:
		return os.ErrDeadlineExceeded
	}
}

func (st *tmStream) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return 0, net.ErrClosed
		}
		if st.qlen > 0 {
			n := 0
			for n < len(b) && len(st.q) > 0 {
				c := &st.q[0]
				k := copy(b[n:], (*c.bp)[c.off:c.off+c.n])
				n += k
				c.off += k
				c.n -= k
				if c.n == 0 {
					st.held -= len(*c.bp)
					putChunk(c.bp)
					st.q[0] = tmChunk{}
					st.q = st.q[1:]
				}
			}
			if len(st.q) == 0 {
				st.q = st.q[:0:0]
			}
			st.qlen -= n
			st.consumed += n
			var credit int
			if st.consumed >= tmWindowSize/2 && !st.rfin {
				credit, st.consumed = st.consumed, 0
				st.unacked -= credit
			}
			more := st.qlen > 0
			st.mu.Unlock()
			if more {
				// Another reader may be waiting for what is left.
				signal(st.notify)
			}
			if credit > 0 {
				// Queued, so a read that has its data never waits on an
				// upload filling the tunnel.
				st.s.queueControl(frWindow, st.id, uint64(credit))
			}
			return n, nil
		}
		if st.rerr != nil {
			err := st.rerr
			st.mu.Unlock()
			return 0, err
		}
		if st.rfin {
			st.mu.Unlock()
			return 0, io.EOF
		}
		deadline, wake := st.rdeadline, st.wake
		st.mu.Unlock()
		if err := wait(st.notify, wake, st.s.closed, deadline); err != nil {
			return 0, err
		}
	}
}

func (st *tmStream) readErr() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.rerr != nil {
		return st.rerr
	}
	return net.ErrClosed
}

func (st *tmStream) Write(b []byte) (int, error) {
	st.wmu.Lock()
	defer st.wmu.Unlock()
	written := 0
	for len(b) > 0 {
		if st.broken.Load() {
			return written, st.readErr()
		}
		if st.finSent.Load() || st.wclosed.Load() {
			return written, net.ErrClosed
		}
		credit := st.credit.Load()
		if credit <= 0 {
			deadline := st.writeDeadline()
			if err := wait(st.creditCh, nil, st.s.closed, deadline); err != nil {
				return written, err
			}
			continue
		}
		n := min(int64(len(b)), credit, st.maxPayload)
		st.credit.Add(-n)
		if err := st.s.writeFrames(&st.wctl, appendFrameHeader(st.hdr[:0], frData, st.id, uint64(n)), b[:n]); err != nil {
			// Unsent, so the credit is still ours.
			st.credit.Add(n)
			return written, err
		}
		written += int(n)
		b = b[n:]
	}
	return written, nil
}

func (st *tmStream) writeDeadline() time.Time {
	if d := st.wdeadline.Load(); d != nil {
		return *d
	}
	return time.Time{}
}

// sendFin sends FIN once, after any Write in progress gives up, and reports
// whether the peer had already sent its own. finSent is published as FIN is
// ordered on the tunnel, under the lock closeWhenFlushed takes: a peer FIN
// that finds it set can forget the stream, and so close a drained session,
// knowing FIN is queued or on the wire, and one that finds it unset leaves
// the forgetting to this call.
func (st *tmStream) sendFin() (bool, error) {
	st.wclosed.Store(true)
	signal(st.creditCh)
	st.s.wakeWriters()
	st.wmu.Lock()
	var err error
	if !st.finSent.Load() {
		if !st.broken.Load() {
			var hdr [24]byte
			err = st.s.writeFrames(&writeCtl{onCommit: func() { st.finSent.Store(true) }}, appendFrameHeader(hdr[:0], frFin, st.id, 0))
		}
		st.finSent.Store(true)
	}
	st.wmu.Unlock()
	st.mu.Lock()
	done := st.rfin || st.rerr != nil
	st.mu.Unlock()
	return done, err
}

// Close ends the stream: see tmStream.
func (st *tmStream) Close() error {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return nil
	}
	st.closed = true
	st.releaseQueue()
	st.wakeAll()
	st.mu.Unlock()
	done, err := st.sendFin()
	if done {
		st.forget()
		return err
	}
	st.mu.Lock()
	if !st.forgotten {
		st.closeTimer = time.AfterFunc(tmCloseTimeout, st.closeTimedOut)
	}
	st.mu.Unlock()
	return err
}

// closeTimedOut resets a stream whose peer never answered its FIN.
func (st *tmStream) closeTimedOut() {
	st.mu.Lock()
	gone := st.forgotten
	st.mu.Unlock()
	if gone {
		return
	}
	st.fail(errStreamReset)
	st.s.queueControl(frRst, st.id, 0)
	st.forget()
}

// CloseWrite sends FIN, leaving the stream readable.
func (st *tmStream) CloseWrite() error {
	done, err := st.sendFin()
	if done {
		st.forget()
	}
	return err
}

func (st *tmStream) LocalAddr() net.Addr  { return tmAddr{} }
func (st *tmStream) RemoteAddr() net.Addr { return tmAddr{} }

func (st *tmStream) SetDeadline(t time.Time) error {
	_ = st.SetReadDeadline(t)
	return st.SetWriteDeadline(t)
}

func (st *tmStream) SetReadDeadline(t time.Time) error {
	st.mu.Lock()
	st.rdeadline = t
	st.wakeAll()
	st.mu.Unlock()
	return nil
}

func (st *tmStream) SetWriteDeadline(t time.Time) error {
	st.wdeadline.Store(&t)
	signal(st.creditCh)
	st.s.wakeWriters()
	return nil
}

type tmAddr struct{}

func (tmAddr) Network() string { return "tmux" }
func (tmAddr) String() string  { return "tmux" }

// tmDgram is one UDP flow: an N.PacketConn with batch reads and writes for
// the egress's relay, and a net.PacketConn (and, connected, a net.Conn) for
// the client. It keeps its own idle timeout, so sing-box's canceler uses it
// as it is rather than wrapping it in a conn that hides the batch read.
type tmDgram struct {
	s       *tmSession
	id      uint64
	connect bool
	dest    M.Socksaddr

	mu        sync.Mutex
	q         []*buf.Buffer
	qd        []M.Socksaddr
	out       []*buf.Buffer
	outd      []M.Socksaddr
	closed    bool
	rdeadline time.Time
	// notify wakes a reader for a datagram; wake is closed, and replaced,
	// when the flow ends or its read deadline or timeout changes.
	notify    chan struct{}
	wake      chan struct{}
	wdeadline atomic.Pointer[time.Time]
	// qbytes is the buffer capacity queued, bounded by tmFlowDgramBytes and,
	// across the session, tmSessionDgramBytes.
	qbytes int
	// slot is the flow's admission on an egress, guarded by s.mu.
	slot tmSlot
	// wctl bounds a write's wait for room by its deadline and the flow's
	// close.
	wctl writeCtl
	// options is the copy loop's read options, so the read loop can leave
	// the headroom it asks for in each datagram's buffer and a batch read
	// needs no copy.
	options atomic.Pointer[N.ReadWaitOptions]

	timeout atomic.Int64
	// active is when the last datagram went either way, as an offset from
	// base, so idleness is timed on the monotonic clock.
	base   time.Time
	active atomic.Int64

	wmu  sync.Mutex
	hdrs []byte
	ends []int
	vec  [][]byte
}

var (
	_ N.PacketConn            = (*tmDgram)(nil)
	_ N.PacketBatchWriter     = (*tmDgram)(nil)
	_ N.PacketBatchReadWaiter = (*tmDgram)(nil)
)

func newTmDgram(s *tmSession, id uint64, connect bool, dest M.Socksaddr) *tmDgram {
	d := &tmDgram{s: s, id: id, connect: connect, dest: dest, notify: make(chan struct{}, 1), wake: make(chan struct{}), base: time.Now()}
	d.wctl = writeCtl{deadline: d.writeDeadline, stop: func() error {
		if d.isClosed() {
			return net.ErrClosed
		}
		return nil
	}}
	return d
}

func (d *tmDgram) touch() {
	now := int64(time.Since(d.base))
	for {
		last := d.active.Load()
		if now <= last || d.active.CompareAndSwap(last, now) {
			return
		}
	}
}

func (d *tmDgram) newBuffer(n int) *buf.Buffer {
	if o := d.options.Load(); o != nil && o.NeedHeadroom() {
		return o.NewBufferSize(n)
	}
	return buf.NewSize(n)
}

func (d *tmDgram) postReturn(b *buf.Buffer) {
	if o := d.options.Load(); o != nil && o.RearHeadroom > 0 && b.Cap()+o.RearHeadroom <= b.RawCap() {
		o.PostReturn(b)
	}
}

const (
	// tmFlowDgramBytes bounds the buffer capacity one flow queues for its
	// reader, and tmSessionDgramBytes all of a session's flows together:
	// past either, new datagrams drop, as a socket's receive buffer drops
	// them.
	tmFlowDgramBytes    = 1 << 20
	tmSessionDgramBytes = 16 << 20
)

func (d *tmDgram) push(b *buf.Buffer, from M.Socksaddr) {
	c := b.RawCap()
	d.mu.Lock()
	if d.closed || len(d.q) >= tmDgramQueue || d.qbytes+c > tmFlowDgramBytes {
		d.mu.Unlock()
		b.Release()
		return
	}
	if d.s.dgramHeld.Add(int64(c)) > tmSessionDgramBytes {
		d.s.dgramHeld.Add(-int64(c))
		d.mu.Unlock()
		b.Release()
		return
	}
	d.qbytes += c
	d.q = append(d.q, b)
	d.qd = append(d.qd, from)
	d.mu.Unlock()
	d.touch()
	signal(d.notify)
}

// take removes the first k queued datagrams into d.out and d.outd, for the
// batch reader, with d.mu held, which it releases. It passes the wakeup on
// when datagrams remain, so another blocked reader takes them.
func (d *tmDgram) take(k int) {
	clear(d.out)
	d.out = append(d.out[:0], d.q[:k]...)
	d.outd = append(d.outd[:0], d.qd[:k]...)
	rest := copy(d.q, d.q[k:])
	copy(d.qd, d.qd[k:])
	clear(d.q[rest:])
	d.q, d.qd = d.q[:rest], d.qd[:rest]
	n := 0
	for _, b := range d.out {
		n += b.RawCap()
	}
	d.qbytes -= n
	d.s.dgramHeld.Add(-int64(n))
	d.mu.Unlock()
	if rest > 0 {
		signal(d.notify)
	}
}

// takeOne removes the first queued datagram, with d.mu held, which it
// releases, passing the wakeup on when datagrams remain.
func (d *tmDgram) takeOne() (*buf.Buffer, M.Socksaddr) {
	b, from := d.q[0], d.qd[0]
	d.q[0], d.qd[0] = nil, M.Socksaddr{}
	d.q, d.qd = d.q[1:], d.qd[1:]
	d.qbytes -= b.RawCap()
	d.s.dgramHeld.Add(-int64(b.RawCap()))
	rest := len(d.q)
	d.mu.Unlock()
	if rest > 0 {
		signal(d.notify)
	}
	return b, from
}

func (d *tmDgram) fail() {
	d.mu.Lock()
	d.closed = true
	buf.ReleaseMulti(d.q)
	d.s.dgramHeld.Add(-int64(d.qbytes))
	d.q, d.qd, d.qbytes = nil, nil, 0
	d.wakeAll()
	d.mu.Unlock()
	d.s.wakeWriters()
	d.slot.cancelRoute()
}

// wakeAll wakes every blocked reader. Call with d.mu held.
func (d *tmDgram) wakeAll() {
	close(d.wake)
	d.wake = make(chan struct{})
}

func (d *tmDgram) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

// Timeout and SetTimeout make the flow a canceler.PacketConn: a flow silent
// both ways for the timeout ends with its next read.
func (d *tmDgram) Timeout() time.Duration { return time.Duration(d.timeout.Load()) }

func (d *tmDgram) SetTimeout(t time.Duration) bool {
	d.timeout.Store(int64(t))
	d.mu.Lock()
	d.wakeAll()
	d.mu.Unlock()
	return true
}

// waitQueue waits for queued datagrams, honouring the read deadline and the
// idle timeout. d.mu is held on return when err is nil.
func (d *tmDgram) waitQueue() error {
	for {
		d.mu.Lock()
		if len(d.q) > 0 {
			return nil
		}
		if d.closed {
			d.mu.Unlock()
			return net.ErrClosed
		}
		deadline, wake := d.rdeadline, d.wake
		d.mu.Unlock()
		if t := time.Duration(d.timeout.Load()); t > 0 {
			idle := d.base.Add(time.Duration(d.active.Load()) + t)
			if !time.Now().Before(idle) {
				return os.ErrDeadlineExceeded
			}
			if deadline.IsZero() || idle.Before(deadline) {
				deadline = idle
			}
		}
		err := wait(d.notify, wake, d.s.closed, deadline)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			d.mu.Lock()
			own := d.rdeadline
			d.mu.Unlock()
			if !own.IsZero() && !time.Now().Before(own) {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
	}
}

func (d *tmDgram) ReadPacket(b *buf.Buffer) (M.Socksaddr, error) {
	if err := d.waitQueue(); err != nil {
		return M.Socksaddr{}, err
	}
	p, from := d.takeOne()
	defer p.Release()
	if p.Len() > b.FreeLen() {
		return from, io.ErrShortBuffer
	}
	_, err := b.Write(p.Bytes())
	return from, err
}

func (d *tmDgram) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	d.options.Store(&options)
	return false
}

// WaitReadPackets hands over the queued datagrams, up to the copy loop's
// batch size, each with the headroom it asked for.
func (d *tmDgram) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	if err := d.waitQueue(); err != nil {
		return nil, nil, err
	}
	k := len(d.q)
	o := d.options.Load()
	if o != nil && o.BatchSize > 0 && k > o.BatchSize {
		k = o.BatchSize
	}
	d.take(k)
	if o != nil && o.NeedHeadroom() {
		for i, b := range d.out {
			if o.FrontHeadroom > b.Start() || o.RearHeadroom > b.FreeLen() {
				nb := o.NewBufferSize(b.Len())
				_, _ = nb.Write(b.Bytes())
				o.PostReturn(nb)
				b.Release()
				d.out[i] = nb
			}
		}
	}
	return d.out, d.outd, nil
}

func (d *tmDgram) WritePacket(b *buf.Buffer, dest M.Socksaddr) error {
	return d.WritePacketBatch([]*buf.Buffer{b}, []M.Socksaddr{dest})
}

// WritePacketBatch sends the datagrams as DGRAM frames, gathered straight
// from the buffers: from the egress in writes of at most tmPendMax bytes, the
// most a write may queue, and from a client in writes of at most
// tmClientCoalesce bytes, unless one datagram is larger. It releases the
// buffers.
func (d *tmDgram) WritePacketBatch(buffers []*buf.Buffer, destinations []M.Socksaddr) error {
	defer buf.ReleaseMulti(buffers)
	if len(destinations) != len(buffers) {
		return os.ErrInvalid
	}
	if len(buffers) == 0 {
		return nil
	}
	if d.isClosed() {
		return net.ErrClosed
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	h, ends := d.hdrs[:0], d.ends[:0]
	for i, b := range buffers {
		var addr [260]byte
		a := addr[:0]
		if !d.connect {
			var err error
			if a, err = appendUoTAddr(a, destinations[i]); err != nil {
				return err
			}
		}
		if len(a)+b.Len() > tmMaxDgram {
			return fmt.Errorf("tmux: datagram too long: %d", b.Len())
		}
		h = appendFrameHeader(h, frDgram, d.id, uint64(len(a)+b.Len()))
		h = append(h, a...)
		ends = append(ends, len(h))
	}
	vec := d.vec[:0]
	var err error
	limit := d.s.coalesce
	if limit == 0 {
		limit = tmPendMax
	}
	start, size, hstart := 0, 0, 0
	for i, b := range buffers {
		frame := ends[i] - hstart + b.Len()
		if size > 0 && size+frame > limit {
			if err = d.s.writeFrames(&d.wctl, vec[start:]...); err != nil {
				break
			}
			start, size = len(vec), 0
		}
		vec = append(vec, h[hstart:ends[i]], b.Bytes())
		size += frame
		hstart = ends[i]
	}
	if err == nil {
		err = d.s.writeFrames(&d.wctl, vec[start:]...)
	}
	clear(vec)
	d.hdrs, d.vec, d.ends = h[:0], vec[:0], ends[:0]
	if err == nil {
		d.touch()
	}
	return err
}

func (d *tmDgram) writeDeadline() time.Time {
	if t := d.wdeadline.Load(); t != nil {
		return *t
	}
	return time.Time{}
}

// ReadFrom reads a datagram into p, as sing's UoT conn does: one too big for
// p is consumed and reported as io.ErrShortBuffer.
func (d *tmDgram) ReadFrom(p []byte) (int, net.Addr, error) {
	if err := d.waitQueue(); err != nil {
		return 0, nil, err
	}
	b, from := d.takeOne()
	defer b.Release()
	if b.Len() > len(p) {
		return 0, nil, io.ErrShortBuffer
	}
	return copy(p, b.Bytes()), from.UDPAddr(), nil
}

func (d *tmDgram) WriteTo(p []byte, addr net.Addr) (int, error) {
	if err := d.WritePacket(buf.As(p), M.SocksaddrFromNet(addr)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (d *tmDgram) Read(p []byte) (int, error) {
	n, _, err := d.ReadFrom(p)
	return n, err
}

func (d *tmDgram) Write(p []byte) (int, error) {
	if err := d.WritePacket(buf.As(p), d.dest); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close ends the flow both ways and tells the peer.
func (d *tmDgram) Close() error {
	d.mu.Lock()
	was := d.closed
	d.mu.Unlock()
	d.fail()
	if was {
		return nil
	}
	// Queued whatever the flow's write deadline, so the egress always learns
	// the flow is gone and frees its slot; and before forget, which may
	// close a drained session.
	d.s.queueControl(frRst, d.id, 0)
	d.s.forget(d.id, &d.slot)
	return nil
}

func (d *tmDgram) LocalAddr() net.Addr { return tmAddr{} }

// RemoteAddr is the destination as sing's UoT conn gives it, a domain kept as
// one: sing's connected-UDP adapter answers with it.
func (d *tmDgram) RemoteAddr() net.Addr { return d.dest }

func (d *tmDgram) SetDeadline(t time.Time) error {
	_ = d.SetWriteDeadline(t)
	return d.SetReadDeadline(t)
}

func (d *tmDgram) SetReadDeadline(t time.Time) error {
	d.mu.Lock()
	d.rdeadline = t
	d.wakeAll()
	d.mu.Unlock()
	return nil
}

func (d *tmDgram) SetWriteDeadline(t time.Time) error {
	d.wdeadline.Store(&t)
	d.s.wakeWriters()
	return nil
}
