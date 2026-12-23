package dataplane

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

type stallConn struct{ net.Conn }

func (stallConn) Read(p []byte) (int, error)       { return 0, errors.New("idle") }
func (stallConn) Write(p []byte) (int, error)      { return 0, errors.New("idle") }
func (stallConn) Close() error                     { return nil }
func (stallConn) LocalAddr() net.Addr              { return nil }
func (stallConn) RemoteAddr() net.Addr             { return nil }
func (stallConn) SetDeadline(time.Time) error      { return nil }
func (stallConn) SetReadDeadline(time.Time) error  { return nil }
func (stallConn) SetWriteDeadline(time.Time) error { return nil }

func TestDataPlaneStream_StallSuppressedUntilProven(t *testing.T) {
	var calls atomic.Uint32
	const provedReadBytes = 100
	d := NewStream(stallConn{}, 10*time.Millisecond, provedReadBytes,
		dataPlaneHooks{OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, uint32(0), calls.Load(),
		"unproven conn going idle is not a stall")
}

func TestDataPlaneStream_CloseIsIdempotent(t *testing.T) {
	d := NewStream(stallConn{}, time.Hour, 0, dataPlaneHooks{})
	require.NoError(t, d.Close())
	assert.NoError(t, d.Close(), "second Close should be a no-op")
}

func TestDataPlaneStream_StallFiresAfterProven(t *testing.T) {
	// Once cumulative Read bytes cross provedReadBytes AND the most recent
	// IO was at least MinUnanswered unanswered bytes of
	// Writes, the next idle window reports one stall.
	var calls atomic.Uint32
	const provedReadBytes = 50
	d := NewStream(grouptest.EchoConn{}, 30*time.Millisecond, provedReadBytes,
		dataPlaneHooks{OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	// Drive enough Read bytes to prove the conn.
	_, err := d.Read(make([]byte, provedReadBytes))
	require.NoError(t, err, "Read should succeed on echoConn")

	require.True(t, d.proven.Load(), "Read should have proven the conn")

	// Drive a Write so the watchdog sees "we sent bytes, no response."
	_, err = d.Write(make([]byte, MinUnanswered))
	require.NoError(t, err, "Write should succeed on echoConn")

	require.True(t, d.snapshotIO().LastWasWrite, "Write should set the last-was-write gate")
	// Wait past the idle window.
	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "proven stall should have fired by now")

	d.fireStall()
	assert.Equal(t, uint32(1), calls.Load(), "fired CAS should suppress duplicate fires")
}

func TestDataPlaneStream_StallSuppressedOnReadOnlyIdle(t *testing.T) {
	// A proven conn whose last IO was a Read is user-idle, not broken:
	// the response arrived and the user stopped sending. Suppress the
	// stall to avoid demoting a healthy outbound on a quiet HTTPS
	// keep-alive.
	var calls atomic.Uint32
	const provedReadBytes = 50
	d := NewStream(grouptest.EchoConn{}, 30*time.Millisecond, provedReadBytes,
		dataPlaneHooks{OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	_, err := d.Read(make([]byte, provedReadBytes))
	require.NoError(t, err, "Read should succeed on echoConn")

	require.True(t, d.proven.Load(), "Read should have proven the conn")
	require.False(t, d.snapshotIO().LastWasWrite, "Read-only conn must not set the last-was-write gate")
	time.Sleep(80 * time.Millisecond)
	assert.Equal(t, uint32(0), calls.Load(),
		"proven conn with read-only history must not fire stall")
}

func TestDataPlaneStream_NoStallAfterClose(t *testing.T) {
	var calls atomic.Uint32
	d := NewStream(stallConn{}, time.Hour, 0, dataPlaneHooks{OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	d.proven.Store(true)                // simulate a proven conn so fireStall isn't gated on the proven check
	d.noteIO(MinUnanswered, nil, false) // ...nor on the unanswered-bytes gate
	d.Close()
	d.fireStall()
	assert.Equal(t, uint32(0), calls.Load(), "no stall callbacks must fire after Close")
}

func TestDataPlanePacket_NoStallAfterClose(t *testing.T) {
	var calls atomic.Uint32
	d := NewPacket(stallPacketConn{}, time.Hour, 0, dataPlaneHooks{OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	d.proven.Store(true)
	d.noteIO(MinUnanswered, nil, false)
	d.Close()
	d.fireStall()
	assert.Equal(t, uint32(0), calls.Load(), "no stall callbacks must fire after Close")
}

type stallPacketConn struct{ net.PacketConn }

func (stallPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	return 0, nil, errors.New("idle")
}
func (stallPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return 0, errors.New("idle") }
func (stallPacketConn) Close() error                              { return nil }
func (stallPacketConn) LocalAddr() net.Addr                       { return nil }
func (stallPacketConn) SetDeadline(time.Time) error               { return nil }
func (stallPacketConn) SetReadDeadline(time.Time) error           { return nil }
func (stallPacketConn) SetWriteDeadline(time.Time) error          { return nil }
func TestDataPlaneStream_MidStreamReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reset := grouptest.ConnResetErr()
		var noted atomic.Bool
		var failures atomic.Int32
		d := NewStream(&grouptest.FailingConn{Err: reset, FirstN: 16}, time.Hour, 1<<20, dataPlaneHooks{
			OnReset: func() { noted.Store(true) },
			OnFailure: func(kind adapter.UserFailureKind, cause error) {
				assert.Equal(t, adapter.UserFailureReset, kind)
				assert.Same(t, reset, cause)
				failures.Add(1)
			},
		})
		defer d.Close()

		buf := make([]byte, 32)
		n, err := d.Read(buf)
		require.NoError(t, err)
		require.Equal(t, 16, n)
		require.False(t, d.proven.Load())
		require.False(t, noted.Load())

		_, err = d.Read(buf)
		require.ErrorIs(t, err, reset)
		require.True(t, noted.Load(), "the reset is noted before Read returns")
		synctest.Wait()
		require.EqualValues(t, 1, failures.Load())
	})
}

func TestDataPlaneStream_Stall_AttributesStallKind(t *testing.T) {
	// The idle-timeout path must report a stall, complementing the reset path.
	synctest.Test(t, func(t *testing.T) {
		const idle = time.Second
		var got atomic.Value // adapter.UserFailureKind
		d := NewStream(stallConn{}, idle, 0, dataPlaneHooks{OnFailure: func(kind adapter.UserFailureKind, _ error) { got.Store(kind) }})
		defer d.Close()
		d.proven.Store(true)
		d.noteIO(MinUnanswered, nil, false)
		time.Sleep(2 * idle)
		synctest.Wait()

		require.NotNil(t, got.Load(), "a stall must attribute a failure")
		assert.Equal(t, adapter.UserFailureStall, got.Load().(adapter.UserFailureKind),
			"an idle stall must be recorded as a stall")
	})
}

func TestDataPlaneStream_NoAttributeAfterClose(t *testing.T) {
	// After our own Close, closeWatchdog has set stalled; a racing read that
	// surfaces net.ErrClosed must short-circuit, not attribute a phantom
	// failure.
	var calls atomic.Uint32
	c := &grouptest.FailingConn{Err: net.ErrClosed}
	d := NewStream(c, time.Hour, 1, dataPlaneHooks{OnFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	require.True(t, d.closeWatchdog(), "first close")

	_, err := d.Read(make([]byte, 8))
	require.Error(t, err, "Read after Close should return an error")

	require.Never(t, func() bool { return calls.Load() != 0 }, 200*time.Millisecond, 5*time.Millisecond,
		"post-Close error must not attribute a failure")
}

func TestDataPlaneWatchdog_ActivityCountsAfterStall(t *testing.T) {
	var activity int
	var w watchdog
	w.init(time.Hour, 0, dataPlaneHooks{OnActivity: func(time.Time) { activity++ }})
	defer w.closeWatchdog()
	// A stall marks the watchdog but leaves the conn open.
	w.stalled.Store(true)

	w.noteIO(10, nil, true)
	assert.Equal(t, 1, activity, "traffic that resumes after a stall is still use of the group")
}
