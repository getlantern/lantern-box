package main

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	N "github.com/sagernet/sing/common/network"
)

const (
	probeFlows       = 4
	probeMessageSize = 64
	probeInterval    = 250 * time.Millisecond
	// probeEchoTimeout is how long a connection may go without an echo
	// before it is given up as stalled. A slow one that keeps echoing stays.
	probeEchoTimeout = 3 * time.Second
	probeBackoff     = time.Second
)

// probe is a well-behaved device: a few echo flows whose round trips show
// what a client of the proxy experiences. The canary is one, and so is each
// late device.
type probe struct {
	g   *generator
	id  string
	out adapter.Outbound
	// startedAt is the time since the generator's start at which the probe
	// began.
	startedAt time.Duration

	// firstFail and firstEcho are the times since the generator's start of
	// the first failed message and of the first echo, or 0.
	firstFail, firstEcho atomic.Int64

	// mu also orders the probe's events against the generator's change of
	// phase: an event is of the phase that is current while it holds mu.
	mu sync.Mutex
	// counts and rtts hold the events and every round trip by the phase
	// they happened in, and reported how much of each phase the interval
	// reports have covered.
	counts   [phaseCount]probeCounts
	rtts     [phaseCount][]time.Duration
	reported [phaseCount]struct {
		counts probeCounts
		rtts   int
	}
}

type probeCounts struct{ ok, fail, reconnects int64 }

func (c *probeCounts) add(o probeCounts) {
	c.ok += o.ok
	c.fail += o.fail
	c.reconnects += o.reconnects
}

// probeStats is a probe's counts and round trips over some span of the run.
// The round-trip times are nil when no echo returned in it.
type probeStats struct {
	OK         int64    `json:"ok"`
	Fail       int64    `json:"fail"`
	Reconnects int64    `json:"reconnects"`
	RTTP50     *float64 `json:"rtt_ms_p50"`
	RTTMax     *float64 `json:"rtt_ms_max"`
}

// startProbe starts a probe that runs until the generator closes its probes.
func startProbe(g *generator, id string, out adapter.Outbound) *probe {
	g.probeMu.Lock()
	defer g.probeMu.Unlock()
	if g.probesClosing.Load() {
		return nil
	}
	p := &probe{g: g, id: id, out: out, startedAt: time.Since(g.start)}
	for range probeFlows {
		f := new(probeFlow)
		g.probeWG.Go(func() { p.send(f) })
		g.probeWG.Go(func() { p.connect(f) })
	}
	return p
}

type probeFlow struct {
	// conn is the flow's connection, or nil while it has none.
	conn atomic.Pointer[probeConn]
	// dialed is set once the first dial has returned. Until then the flow
	// is starting, not failing.
	dialed atomic.Bool
}

// probeConn is one connection of a probe flow.
type probeConn struct {
	conn     net.Conn
	received atomic.Int64
	// lastEcho is the time since the generator's start of the last echo,
	// or of the first message while none has returned.
	lastEcho atomic.Int64

	mu sync.Mutex
	// sent counts messages handed to conn. Once closed is set no more are,
	// and those without an echo have been counted as failed.
	sent   int64
	closed bool

	closeOnce sync.Once
}

// close closes the connection once. Every call returns only when that one
// Close has, so whoever waits for a caller waits for the Close.
func (pc *probeConn) close() {
	pc.closeOnce.Do(func() { pc.conn.Close() })
}

// count applies add to the counts of the current phase.
func (p *probe) count(add func(*probeCounts)) {
	p.mu.Lock()
	add(&p.counts[p.g.phase.Load()])
	p.mu.Unlock()
}

// send writes a message to the flow's connection every probeInterval, and
// counts a failure for each interval the flow has no usable connection.
func (p *probe) send(f *probeFlow) {
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.g.probeCtx.Done():
			return
		case <-ticker.C:
		}
		pc := f.conn.Load()
		if pc == nil && !f.dialed.Load() {
			continue
		}
		var sequence int64
		if pc != nil {
			sequence = pc.reserve(time.Since(p.g.start))
		}
		if sequence == 0 {
			p.failed(1)
			continue
		}
		_ = pc.conn.SetWriteDeadline(time.Now().Add(time.Second))
		if err := p.writeMessage(pc.conn, sequence); err != nil {
			// The reader counts the message as unanswered when it sees the
			// close.
			pc.close()
		}
	}
}

// probeMarker starts every message. It is not the first byte of a
// client-info frame marker, so a flow without a frame is not held back as a
// possible one.
const probeMarker = 1

// writeMessage writes the connection's message number sequence, counted from
// 1, carrying the time since start. The write deadline is the caller's to
// set.
func (p *probe) writeMessage(conn net.Conn, sequence int64) error {
	var message [probeMessageSize]byte
	message[0] = probeMarker
	binary.BigEndian.PutUint64(message[1:], uint64(time.Since(p.g.start)))
	binary.BigEndian.PutUint64(message[9:], uint64(sequence))
	_, err := conn.Write(message[:])
	return err
}

// echoOf returns the time since start at which the connection's message
// number sequence was sent, if message is its echo arriving at now.
func echoOf(message *[probeMessageSize]byte, sequence int64, now time.Duration) (sent time.Duration, ok bool) {
	sent = time.Duration(binary.BigEndian.Uint64(message[1:]))
	ok = message[0] == probeMarker && binary.BigEndian.Uint64(message[9:]) == uint64(sequence) && sent >= 0 && sent <= now
	return sent, ok
}

// reserve counts one more message as sent at now since the generator's
// start, and returns its number. It returns 0 if none may be sent, closing
// a connection that has returned no echo for probeEchoTimeout.
func (pc *probeConn) reserve(now time.Duration) int64 {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.closed {
		return 0
	}
	if now-time.Duration(pc.lastEcho.Load()) >= probeEchoTimeout {
		pc.close()
		return 0
	}
	pc.sent++
	return pc.sent
}

// connect keeps the flow connected, redialing probeBackoff after each loss.
func (p *probe) connect(f *probeFlow) {
	ctx := p.g.probeCtx
	for attempt := 0; ctx.Err() == nil; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(probeBackoff):
			}
			p.count(func(c *probeCounts) { c.reconnects++ })
		}
		p.session(f)
	}
}

// session dials one connection and reads its echoes until it fails or
// returns something that is not the next echo.
func (p *probe) session(f *probeFlow) {
	o := p.g.startOpening(p.g.probeCtx)
	defer o.done()
	conn, err := p.out.DialContext(o.ctx, N.NetworkTCP, p.g.cfg.canaryTarget)
	if err != nil {
		f.dialed.Store(true)
		return
	}
	pc := &probeConn{conn: conn, sent: 1}
	// Waits for the Close the probes' closing may have begun below, so that
	// the session, which the probes' wait group holds, outlasts it.
	defer pc.close()
	// An outbound that postpones its handshake to the first write must
	// finish that write before anything reads or closes the connection. The
	// deadline is set before the interrupt can be, which nothing then
	// overwrites until the write has returned.
	_ = conn.SetWriteDeadline(o.deadline)
	release := o.interruptOnEnd(conn)
	err = p.writeMessage(conn, 1)
	inTime := o.established()
	release()
	f.dialed.Store(true)
	if err != nil || !inTime {
		return
	}
	// From here only the probes' closing ends the context.
	stop := context.AfterFunc(o.ctx, pc.close)
	defer stop()

	pc.lastEcho.Store(int64(time.Since(p.g.start)))
	f.conn.Store(pc)
	var message [probeMessageSize]byte
	for {
		if _, err := io.ReadFull(conn, message[:]); err != nil {
			break
		}
		now := time.Since(p.g.start)
		sent, ok := echoOf(&message, pc.received.Load()+1, now)
		if !ok {
			break
		}
		pc.received.Add(1)
		pc.lastEcho.Store(int64(now))
		p.echoed(now, now-sent)
	}
	f.conn.Store(nil)
	pc.mu.Lock()
	pc.closed = true
	unanswered := pc.sent - pc.received.Load()
	pc.mu.Unlock()
	p.failed(unanswered)
}

// echoed counts an echo that arrived at now since start, rtt after its
// message was sent.
func (p *probe) echoed(now, rtt time.Duration) {
	p.firstEcho.CompareAndSwap(0, max(int64(now), 1))
	// The count and its round trip change together, so that a report holds
	// one round trip for every echo it counts.
	p.mu.Lock()
	phase := p.g.phase.Load()
	p.counts[phase].ok++
	p.rtts[phase] = append(p.rtts[phase], rtt)
	p.mu.Unlock()
}

func (p *probe) failed(n int64) {
	if n == 0 || p.g.probesClosing.Load() {
		return
	}
	p.count(func(c *probeCounts) { c.fail += n })
	p.firstFail.CompareAndSwap(0, max(int64(time.Since(p.g.start)), 1))
}

// takeInterval returns the counts of phase since the previous call for it
// and appends its round trips since then to rtts. Called for a phase after
// the generator has left it, it returns all that the earlier calls had not.
func (p *probe) takeInterval(phase int32, rtts []time.Duration) (probeCounts, []time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	total, reported := p.counts[phase], &p.reported[phase]
	counts := probeCounts{total.ok - reported.counts.ok, total.fail - reported.counts.fail, total.reconnects - reported.counts.reconnects}
	rtts = append(rtts, p.rtts[phase][reported.rtts:]...)
	reported.counts, reported.rtts = total, len(p.rtts[phase])
	return counts, rtts
}

// stats returns the probe's counts and round trips in the phases from
// first to last.
func (p *probe) stats(first, last int32) probeStats {
	var counts probeCounts
	var rtts []time.Duration
	p.mu.Lock()
	defer p.mu.Unlock()
	for phase := first; phase <= last; phase++ {
		counts.add(p.counts[phase])
		rtts = append(rtts, p.rtts[phase]...)
	}
	return newProbeStats(counts, rtts)
}

// newProbeStats sorts rtts.
func newProbeStats(counts probeCounts, rtts []time.Duration) probeStats {
	s := probeStats{OK: counts.ok, Fail: counts.fail, Reconnects: counts.reconnects}
	if len(rtts) > 0 {
		slices.Sort(rtts)
		s.RTTP50, s.RTTMax = milliseconds(rtts[len(rtts)/2]), milliseconds(rtts[len(rtts)-1])
	}
	return s
}
