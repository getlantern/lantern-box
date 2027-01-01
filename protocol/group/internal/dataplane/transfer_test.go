package dataplane

import (
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func TestSlowTransferLongReads(t *testing.T) {
	type read struct {
		gap, blocked time.Duration
		bytes        int
		unanswered   uint64
	}
	const bulk = 32 << 10
	slow := read{blocked: 8 * time.Second, bytes: bulk}
	for _, tc := range []struct {
		name  string
		reads []read
		want  bool
	}{
		{"one slow bulk read", []read{slow}, false},
		{"two slow bulk reads", []read{slow, slow}, true},
		{"parked, then active", []read{slow, {blocked: 10 * time.Millisecond, bytes: 1 << 10}}, false},
		{"parked small reads", []read{{blocked: 8 * time.Second, bytes: 1 << 10}, {blocked: 8 * time.Second, bytes: 1 << 10}}, false},
		{"fast bulk between", []read{slow, {blocked: 6 * time.Second, bytes: 1 << 20}, slow}, false},
		{"idle caller between", []read{slow, {gap: 2 * time.Second, blocked: 8 * time.Second, bytes: bulk}}, false},
		{"replies to requests", []read{{blocked: 8 * time.Second, bytes: bulk, unanswered: MinUnanswered}, {blocked: 8 * time.Second, bytes: bulk, unanswered: MinUnanswered}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p transferProgress
			var last time.Time
			now := time.Now()
			for _, r := range append([]read{{blocked: 10 * time.Millisecond, bytes: bulk}}, tc.reads...) {
				start := now.Add(r.gap)
				now = start.Add(r.blocked)
				p.read(r.bytes, start, now, last, r.unanswered, true, false)
				last = now
			}
			require.Equal(t, tc.want, p.slow)
		})
	}
}

// dataAtEOF returns n bytes with every read, and io.EOF with those after the
// first.
type dataAtEOF struct {
	net.Conn
	n    int
	read bool
}

func (c *dataAtEOF) Read(p []byte) (int, error) {
	if c.read {
		return c.n, io.EOF
	}
	c.read = true
	return c.n, nil
}

func TestFreezeTrialCountsDataAtEOF(t *testing.T) {
	d := NewStream(&dataAtEOF{Conn: grouptest.EchoConn{}, n: 1 << 10}, time.Hour, 1, dataPlaneHooks{})
	defer d.Close()
	d.UnansweredAfter = UnansweredAfter
	confirmed := 0
	d.FreezeTarget = 2 << 10
	d.FreezeTrial = func(at time.Time) {
		confirmed++
		require.False(t, at.IsZero())
	}
	p := make([]byte, 1<<10)
	_, err := d.Read(p)
	require.NoError(t, err)
	require.Zero(t, confirmed)
	for range 2 {
		n, err := d.Read(p)
		require.Equal(t, len(p), n)
		require.ErrorIs(t, err, io.EOF)
		require.Equal(t, 1, confirmed)
	}
}

func TestReceivedCountsOvertakenReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held, release := make(chan struct{}), make(chan struct{})
		start := time.Now()
		d := NewStream(grouptest.EchoConn{}, time.Hour, 1, dataPlaneHooks{OnActivity: func(at time.Time) {
			if at.Equal(start) {
				close(held)
				<-release
			}
		}})
		defer d.Close()
		d.UnansweredAfter = UnansweredAfter
		confirmed := 0
		d.FreezeTarget = 2 << 10
		var confirmedAt time.Time
		d.FreezeTrial = func(at time.Time) { confirmed++; confirmedAt = at }
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.Read(make([]byte, 1<<10))
		}()
		<-held
		time.Sleep(time.Second)
		d.Read(make([]byte, 1<<10))
		latest := d.lastReadAt
		require.Zero(t, confirmed)
		close(release)
		<-done
		_, _, _, received := d.ReadWindow()
		require.EqualValues(t, 2<<10, received)
		require.Equal(t, 1, confirmed)
		require.Equal(t, latest, confirmedAt)
		require.Equal(t, latest, d.lastReadAt)
	})
}
