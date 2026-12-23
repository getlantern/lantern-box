package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"
)

// Probes: after a run's first datagram, one every probeEvery for probeFor
// (glamour DESIGN §19.4). Tests shorten them.
var (
	probeEvery = 250 * time.Millisecond
	probeFor   = 10 * time.Second
)

// counter counts what a client socket sends and receives. It records
// every datagram the client tries to send, and the largest one's size,
// before the write, apart from the bytes and datagrams the socket accepted.
//
// Its totals are complete and bounded: Close stops admitting reads and
// writes, then closes the socket, which releases any blocked on it, and
// totals waits only for those admitted before Close to return. No lock is
// held across a socket read or write. It hides the socket from what is above it, as
// glamour does, so nothing reads or writes around it.
type counter struct {
	net.Conn
	mu       sync.Mutex
	idle     sync.Cond
	inflight int
	closed   bool
	t        totals
	// With trace, every admitted write is recorded in t.sent, timed from
	// the first, and first is closed when the first is admitted.
	trace bool
	first chan struct{}
	t0    time.Time
}

type totals struct {
	out, in, dgs          int64
	attempted, maxAttempt int64
	sent                  []Sent
}

func newCounter(c net.Conn, trace bool) *counter {
	return &counter{Conn: c, trace: trace, first: make(chan struct{})}
}

func (c *counter) cond() *sync.Cond {
	if c.idle.L == nil {
		c.idle.L = &c.mu
	}
	return &c.idle
}

func (c *counter) Write(b []byte) (int, error) { return c.write(b, false) }

func (c *counter) write(b []byte, probe bool) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	c.t.attempted++
	if int64(len(b)) > c.t.maxAttempt {
		c.t.maxAttempt = int64(len(b))
	}
	idx := -1
	if c.trace {
		now := time.Now()
		if len(c.t.sent) == 0 {
			c.t0 = now
			close(c.first)
		}
		idx = len(c.t.sent)
		c.t.sent = append(c.t.sent, Sent{N: idx, TMS: float64(now.Sub(c.t0).Microseconds()) / 1000,
			ID: datagramID(b), Len: len(b), Probe: probe})
	}
	c.inflight++
	c.mu.Unlock()
	n, err := c.Conn.Write(b)
	c.mu.Lock()
	c.t.out += int64(n)
	if err == nil {
		c.t.dgs++
		if idx >= 0 {
			c.t.sent[idx].OK = true
		}
	}
	c.inflight--
	c.cond().Broadcast()
	c.mu.Unlock()
	return n, err
}

// Read counts what the socket received. Like a write, a read is admitted
// only while the counter is open, and totals waits for it to return, so a
// read in flight at Close is counted.
func (c *counter) Read(b []byte) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	c.inflight++
	c.mu.Unlock()
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	c.t.in += int64(n)
	c.inflight--
	c.cond().Broadcast()
	c.mu.Unlock()
	return n, err
}

// Close admits no more writes and closes the socket; it never waits for
// a write.
func (c *counter) Close() error {
	c.mu.Lock()
	already := c.closed
	c.closed = true
	c.mu.Unlock()
	if already {
		return nil
	}
	return c.Conn.Close()
}

// totals waits for the reads and writes admitted so far to return, then
// reports them. Called after Close, it covers every one admitted before
// Close.
func (c *counter) totals() totals {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.inflight > 0 {
		c.cond().Wait()
	}
	t := c.t
	t.sent = append([]Sent(nil), c.t.sent...)
	return t
}

// probe waits for the run's first datagram, then sends a numbered probe
// every probeEvery until probeFor has passed since it, the socket closes,
// or stop is closed. Probes go on the run's own socket, beneath the spec,
// so a censor's block on the flow drops them too.
func (c *counter) probe(stop <-chan struct{}) {
	select {
	case <-c.first:
	case <-stop:
		return
	}
	nonce := make([]byte, 8)
	rand.Read(nonce)
	t := time.NewTicker(probeEvery)
	defer t.Stop()
	until := time.After(probeFor)
	for seq := uint32(0); ; seq++ {
		select {
		case <-t.C:
		case <-until:
			return
		case <-stop:
			return
		}
		b := make([]byte, 0, len(probeMagic)+12)
		b = append(b, probeMagic...)
		b = append(b, nonce...)
		b = binary.BigEndian.AppendUint32(b, seq)
		if _, err := c.write(b, true); errors.Is(err, net.ErrClosed) {
			return
		}
	}
}
