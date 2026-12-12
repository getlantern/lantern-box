package twiddle

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A tunnel whose transport keeps taking writes but never answers, as one to
// a null-routed egress does while the kernel buffers light traffic, closes
// within the keepalive ceiling even though writes keep completing.
func TestTmuxKeepaliveCeilingUnderLightTraffic(t *testing.T) {
	oldKA, oldWT := tmKeepAlive, tmWriteTimeout
	tmKeepAlive, tmWriteTimeout = 30*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { tmKeepAlive, tmWriteTimeout = oldKA, oldWT })
	pr, pw := io.Pipe()
	c := newHookConn(pr, nil) // takes every write at once
	go func() { _, _ = pw.Write(tmuxPreface) }()
	cl := newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close(); _ = pw.Close() })
	<-cl.confirmed
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		chunk := make([]byte, 1024)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			if _, err := st.Write(chunk); err != nil {
				return
			}
		}
	}()
	start := time.Now()
	select {
	case <-cl.closed:
		require.ErrorContains(t, cl.err, "no reply")
		require.Less(t, time.Since(start), 2*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("light traffic kept a tunnel to a silent egress open")
	}
}
