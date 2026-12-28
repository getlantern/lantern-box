package admission

import (
	"io"
	"slices"
	"sync"
	"time"

	"github.com/sagernet/sing/common"
)

const (
	// closerWorkers is how many goroutines close the flows the registry
	// ends. A close can block for seconds, on a stream whose session is
	// stalled, so there are enough for a few of those not to hold up the rest.
	closerWorkers = 32

	// closerWorkersMax is the most goroutines that close flows at a time:
	// the closerWorkers that always run, and those started while closes
	// wait too long.
	closerWorkersMax = 512

	// closerWaitTicks is how many clock ticks a close waits for a worker
	// before more workers are started for those that wait.
	closerWaitTicks = 2

	// closerQueueKeep is the most queue memory, in entries, the closers
	// keep for the next burst once they have caught up.
	closerQueueKeep = 4096

	// closerQueueCompact is how many entries the closers take off the front
	// of a queue that is not empty before they move the rest up.
	closerQueueCompact = 1024

	// closerDrainTimeout is how long stopping the closers waits for them to
	// close what is queued. A stream of a stalled session can take longer
	// than a proxy should to shut down or reload.
	closerDrainTimeout = 5 * time.Second
)

// aborter is what the closers close: a flow, with both of its connections,
// or an orphan.
type aborter interface {
	abort()
}

// orphan is a connection the registry closes that is not, or no longer, part
// of a registered flow: the client's connection of a refused flow, or a
// destination connection reported for a flow that has ended.
type orphan struct {
	io.Closer
}

func (o orphan) abort() { abort(o.Closer) }

// closerPool closes the connections of flows the registry ends, off the
// goroutine that ended them. A close can wait on a peer for seconds, and the
// goroutines that end flows must not: the clock's, which would stop the
// clock, the overload ladder's in Shed, and those admitting other clients'
// flows. So while the pool runs nothing is ever closed by the caller, and no
// caller waits: what the workers have not got to waits in a queue.
//
// A flow in the queue, or being closed, is out of the registry and of its
// counts, yet its connections are still open. What bounds how many there
// are is the workers: closerWorkers of them always, and when a close has
// waited closerWaitTicks clock ticks, one more for every close that waits,
// up to closerWorkersMax in all, each of which ends when the queue is empty.
// With that many closes blocked at once the queue has no bound: it grows by
// one entry, three words, for each flow ended, and the flows in it keep
// their connections until a worker comes free. The gauge
// proxy.admission.closes.pending is how many flows are in that state.
//
// The memory of the queue is in proportion to what waits in it, not to what
// has passed through it.
type closerPool struct {
	mu      sync.Mutex
	ready   sync.Cond // signalled when the queue gains entries or the pool stops; its lock is mu
	running bool
	queue   []queuedClose
	next    int   // the first entry not yet taken
	tick    int64 // the calls of check so far
	live    int   // the workers running
	closing int   // the entries taken that are not closed yet
	workers sync.WaitGroup
	drain   time.Duration // how long stop waits for the workers
}

type queuedClose struct {
	a  aborter
	at int64 // the pool's tick when it was queued
}

func (p *closerPool) start() {
	p.mu.Lock()
	p.ready.L = &p.mu
	p.running = true
	if p.drain == 0 {
		p.drain = closerDrainTimeout
	}
	p.live += closerWorkers
	p.mu.Unlock()
	for range closerWorkers {
		p.workers.Go(func() { p.work(false) })
	}
}

// work closes what is queued. A worker that is not extra waits for more
// while the pool runs; an extra one ends when the queue is empty.
func (p *closerPool) work(extra bool) {
	p.mu.Lock()
	for {
		for p.next == len(p.queue) && p.running && !extra {
			p.ready.Wait()
		}
		if p.next == len(p.queue) {
			p.live--
			p.mu.Unlock()
			return
		}
		a := p.pop()
		p.closing++
		p.mu.Unlock()
		a.abort()
		p.mu.Lock()
		p.closing--
	}
}

// check is called once a clock tick. It starts a worker for each close that
// waits, up to closerWorkersMax workers in all, if the one that has waited
// longest has waited closerWaitTicks ticks: the workers there are do not get
// to it, as when each of them is in a close that does not return.
//
// The length of the queue alone starts none. Shedding queues tens of
// thousands of flows at once, which the workers there are close in a
// fraction of a second, and it does so when memory is short: no time for
// hundreds of new stacks.
func (p *closerPool) check() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tick++
	waiting := len(p.queue) - p.next
	if !p.running || waiting == 0 || p.tick-p.queue[p.next].at < closerWaitTicks {
		return
	}
	for n := min(waiting, closerWorkersMax-p.live); n > 0; n-- {
		p.live++
		p.workers.Go(func() { p.work(true) })
	}
}

// pending returns how many flows and other connections handed to the pool
// are not closed yet: those that wait and those being closed.
func (p *closerPool) pending() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queue) - p.next + p.closing
}

// pop takes the next entry off the queue, which is not empty. The caller
// holds mu.
func (p *closerPool) pop() aborter {
	a := p.queue[p.next].a
	p.queue[p.next].a = nil
	p.next++
	waiting := len(p.queue) - p.next
	switch {
	case waiting == 0:
		// Caught up: start the queue over, and let go of the memory of a
		// large one.
		p.queue, p.next = p.queue[:0], 0
		if cap(p.queue) > closerQueueKeep {
			p.queue = nil
		}
	case p.next >= closerQueueCompact && p.next >= waiting:
		// A queue that is never empty would grow by every entry that
		// passes through it: move what waits to its front, into a smaller
		// array if it has become a small part of this one.
		if cap(p.queue) > closerQueueKeep && cap(p.queue) > 4*waiting {
			p.queue = append(make([]queuedClose, 0, max(2*waiting, closerQueueKeep)), p.queue[p.next:]...)
		} else {
			copy(p.queue, p.queue[p.next:])
			clear(p.queue[waiting:])
			p.queue = p.queue[:waiting]
		}
		p.next = 0
	}
	return a
}

// stop has the workers close what is queued and end, and waits for them up
// to the pool's drain time. It returns how many connections were not closed
// by then, waiting for a worker or in a close that has not returned: those
// are closed whenever the workers get through, after stop has returned.
// Connections handed to close after stop are closed on the caller's
// goroutine, so whatever ends flows must have stopped before the pool is.
func (p *closerPool) stop() (left int) {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return 0
	}
	p.running = false
	p.ready.Broadcast()
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.workers.Wait()
		close(done)
	}()
	timer := time.NewTimer(p.drain)
	defer timer.Stop()
	select {
	case <-done:
		return 0
	case <-timer.C:
		return p.pending()
	}
}

// close has a closed by a worker. Without workers, before start and after
// stop, it closes a here.
func (p *closerPool) close(a aborter) {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		a.abort()
		return
	}
	p.queue = append(p.queue, queuedClose{a, p.tick})
	p.ready.Signal()
	p.mu.Unlock()
}

// closeFlows is close for a batch of flows, queued together.
func (p *closerPool) closeFlows(flows []*flow) {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		for _, f := range flows {
			f.abort()
		}
		return
	}
	p.queue = slices.Grow(p.queue, len(flows))
	for _, f := range flows {
		p.queue = append(p.queue, queuedClose{f, p.tick})
	}
	p.ready.Broadcast()
	p.mu.Unlock()
}

// tcpSocket is what a flow's own TCP connection offers.
type tcpSocket interface {
	SetLinger(sec int) error
	Close() error
}

// abort closes one connection of a flow the registry ends, the client's or
// the destination's, without waiting on its peer.
//
// A connection that has a TCP socket of its own is reset: the socket is
// closed first, with linger 0. The kernel then drops what the socket has
// queued for a peer that is not reading, instead of keeping the buffers of an
// orphaned socket until it gives up, and the close of the layers above, done
// next, cannot wait on that peer: a TLS connection's close writes an alert
// under a deadline of seconds, which fails at once on a closed socket.
//
// The close of the layers above starts at the top of the client's
// connection as the registry got it, so the wrapper of every tracker before
// the registry closes too: the datacap wrapper ends a write waiting for its
// throttle, the metrics wrapper records the flow's end.
//
// The socket is found as sing finds it to reset a connection whose outbound
// failed: down the Upstream and NetConn chain. A flow that is a stream of a
// multiplexed session or of a QUIC connection has no socket there, because
// the chain ends at the stream: sing-mux, hysteria2 and samizdat streams
// expose nothing beneath them. Such a flow is closed as a stream, and the
// session it shares with other flows is left alone.
func abort(c io.Closer) {
	if socket, ok := common.Cast[tcpSocket](c); ok {
		socket.SetLinger(0)
		socket.Close()
	}
	c.Close()
}
