package datacap

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// throttleLog records what a connection tells its throttle observer.
type throttleLog struct {
	mu     sync.Mutex
	events []bool
}

func (l *throttleLog) observe(waiting bool) {
	l.mu.Lock()
	l.events = append(l.events, waiting)
	l.mu.Unlock()
}

func (l *throttleLog) seen() []bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]bool(nil), l.events...)
}

// takingConn is a client's connection that takes every write at once and
// counts them.
type takingConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *takingConn) Read(b []byte) (int, error)  { return len(b), nil }
func (c *takingConn) Write(b []byte) (int, error) { c.writes.Add(1); return len(b), nil }
func (c *takingConn) Close() error                { return nil }

func newObservedConn(t *testing.T, under net.Conn, throttler *Throttler) (*Conn, *throttleLog) {
	reporter := NewReporter(nil, log.NewNOPFactory().Logger(), 0)
	t.Cleanup(reporter.Close)
	c := NewConn(ConnConfig{
		Conn:       under,
		Logger:     log.NewNOPFactory().Logger(),
		ClientInfo: clientcontext.ClientInfo{DeviceID: "device-observed"},
		Reporter:   reporter,
		Throttler:  throttler,
	})
	t.Cleanup(func() { c.Close() })
	observed := &throttleLog{}
	c.ObserveThrottle(observed.observe)
	return c, observed
}

// A wrapper above that times writes to tell a client that has stopped
// reading must know which part of a write was the throttle's: the wait
// comes after the client has taken the data, and lasts as long as the
// device's rate makes it.
func TestConnTellsItsObserverOfAWritesThrottleWait(t *testing.T) {
	under := &takingConn{}
	throttler := NewThrottler(1) // one byte a second
	c, observed := newObservedConn(t, under, throttler)

	written := make(chan error, 1)
	go func() {
		_, err := c.Write(make([]byte, 4096))
		written <- err
	}()
	require.Eventually(t, func() bool { return len(observed.seen()) == 1 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []bool{true}, observed.seen(), "the write waits")
	assert.EqualValues(t, 1, under.writes.Load(), "with its data already taken")
	select {
	case err := <-written:
		t.Fatalf("the write was not held by the throttle: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	throttler.Disable()
	require.NoError(t, <-written)
	assert.Equal(t, []bool{true, false}, observed.seen(), "the wait is over before the write returns")

	// No longer throttled: nothing to tell.
	_, err := c.Write(make([]byte, 4096))
	require.NoError(t, err)
	assert.Len(t, observed.seen(), 2)
}

// A read's wait is not a write's, and a write the throttle lets through at
// once is still told, as a wait that began and ended.
func TestConnObserverIsToldOfWritesOnly(t *testing.T) {
	c, observed := newObservedConn(t, &takingConn{}, NewThrottler(1<<20))
	_, err := c.Read(make([]byte, 1024))
	require.NoError(t, err)
	assert.Empty(t, observed.seen())
	_, err = c.Write(make([]byte, 1024))
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false}, observed.seen())
}

// A connection whose wait a context ends tells its observer so too.
func TestConnTellsItsObserverWhenClosingEndsTheWait(t *testing.T) {
	c, observed := newObservedConn(t, &takingConn{}, NewThrottler(1))
	written := make(chan error, 1)
	go func() {
		_, err := c.Write(make([]byte, 4096))
		written <- err
	}()
	require.Eventually(t, func() bool { return len(observed.seen()) == 1 }, 5*time.Second, time.Millisecond)
	require.NoError(t, c.Close())
	require.Error(t, <-written)
	assert.Equal(t, []bool{true, false}, observed.seen())
}

// A packet waits on the throttle before it is written, so its wait is over
// when the connection beneath is given it.
func TestPacketConnTellsItsObserverOfAPacketsThrottleWait(t *testing.T) {
	under := &batchConn{}
	throttler := NewThrottler(1)
	c := newBatchTestConn(t, under, throttler)
	observed := &throttleLog{}
	c.ObserveThrottle(observed.observe)

	written := make(chan error, 1)
	go func() {
		buffers, destinations := batchOf(t, 1200)
		written <- c.WritePacket(buffers[0], destinations[0])
	}()
	require.Eventually(t, func() bool { return len(observed.seen()) == 1 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []bool{true}, observed.seen())

	throttler.Disable()
	require.NoError(t, <-written)
	assert.Equal(t, []bool{true, false}, observed.seen())
	assert.Equal(t, 1, under.singles)
}

// A throttled batch goes out packet by packet, each after a wait of its own.
func TestPacketConnTellsItsObserverOfEachPacketOfAThrottledBatch(t *testing.T) {
	under := &batchConn{}
	c := newBatchTestConn(t, under, NewThrottler(1<<20))
	observed := &throttleLog{}
	c.ObserveThrottle(observed.observe)
	w, ok := bufio.CreatePacketBatchWriter(c)
	require.True(t, ok)

	buffers, destinations := batchOf(t, 100, 200, 300)
	require.NoError(t, w.WritePacketBatch(buffers, destinations))
	assert.Equal(t, []bool{true, false, true, false, true, false}, observed.seen())
	assert.Equal(t, 3, under.singles)

	// Not throttled: the batch goes out in one write, with no wait to tell.
	plain := newBatchTestConn(t, &batchConn{}, NewThrottler(0))
	unobserved := &throttleLog{}
	plain.ObserveThrottle(unobserved.observe)
	w, ok = bufio.CreatePacketBatchWriter(plain)
	require.True(t, ok)
	buffers, destinations = batchOf(t, 100, 200)
	require.NoError(t, w.WritePacketBatch(buffers, destinations))
	require.NoError(t, plain.WritePacket(buf.As(make([]byte, 100)), M.Socksaddr{}))
	assert.Empty(t, unobserved.seen())
}
