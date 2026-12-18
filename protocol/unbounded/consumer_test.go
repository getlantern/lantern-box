package unbounded

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing-box/adapter"
	sblog "github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbAdapter "github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/internal/probe"
	"github.com/getlantern/lantern-box/option"
)

type stalledDiscovery struct {
	starts atomic.Int32
	stops  atomic.Int32
}

func (d *stalledDiscovery) RoundTrip(req *http.Request) (*http.Response, error) {
	d.starts.Add(1)
	<-req.Context().Done()
	d.stops.Add(1)
	return nil, req.Context().Err()
}

func newPoolConsumer(t *testing.T, d *stalledDiscovery) *Outbound {
	t.Helper()
	ctx := lbAdapter.ContextWithDirectTransport(t.Context(), d)
	out, err := NewOutbound(ctx, nil, sblog.NewNOPFactory().Logger(), "unbounded-out-pool1", option.UnboundedOutboundOptions{
		DiscoverySrv: "https://discovery.invalid", InsecureDoNotVerifyClientCert: true,
	})
	require.NoError(t, err)
	o := out.(*Outbound)
	t.Cleanup(func() { assert.NoError(t, o.Close()) })
	return o
}

func TestPoolConsumerOnDemand(t *testing.T) {
	d := &stalledDiscovery{}
	o := newPoolConsumer(t, d)
	o.retention = 80 * time.Millisecond
	dst := M.ParseSocksaddr("example.com:443")
	probe := lbAdapter.ContextWithProbe(t.Context())
	for _, stage := range []adapter.StartStage{adapter.StartStateStart, adapter.StartStatePostStart} {
		require.NoError(t, o.Start(stage))
		_, err := o.DialContext(probe, "tcp", dst)
		require.ErrorIs(t, err, lbAdapter.ErrProbeSkipped)
		_, err = o.ListenPacket(probe, dst)
		require.ErrorIs(t, err, lbAdapter.ErrProbeSkipped)
		require.Nil(t, o.current)
	}
	require.Zero(t, d.starts.Load())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan error, 3)
	go func() { _, err := o.DialContext(ctx, "tcp", dst); results <- err }()
	go func() { _, err := o.DialContext(ctx, "udp", dst); results <- err }()
	go func() { _, err := o.ListenPacket(ctx, dst); results <- err }()
	require.Eventually(t, func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.users == 3 && d.starts.Load() == 1
	}, 3*time.Second, 5*time.Millisecond)
	cancel()
	for range 3 {
		select {
		case err := <-results:
			require.Error(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("pending dial didn't stop")
		}
	}
	require.Eventually(t, func() bool { return d.stops.Load() == 1 }, 3*time.Second, 5*time.Millisecond)
	assert.EqualValues(t, 1, d.starts.Load())

	o.WarmUp()
	require.Eventually(t, func() bool { return d.starts.Load() == 2 }, 3*time.Second, 5*time.Millisecond)
	require.NoError(t, o.Close())
	require.Eventually(t, func() bool { return d.stops.Load() == 2 }, 3*time.Second, 5*time.Millisecond)
	_, err := o.DialContext(t.Context(), "tcp", dst)
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestPoolConsumerCloseCancelsPendingDial(t *testing.T) {
	d := &stalledDiscovery{}
	o := newPoolConsumer(t, d)
	require.NoError(t, o.Start(adapter.StartStatePostStart))
	done := make(chan error, 1)
	go func() {
		_, err := o.DialContext(lbAdapter.ContextWithEvaluationProbe(t.Context()), "tcp", M.ParseSocksaddr("example.com:443"))
		done <- err
	}()
	require.Eventually(t, func() bool { return d.starts.Load() == 1 }, 3*time.Second, 5*time.Millisecond)
	require.NoError(t, o.Close())
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("Close left a dial waiting for pairing")
	}
}

func TestPoolConsumerRetainsLastFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newPoolConsumer(t, &stalledDiscovery{})
		require.NoError(t, o.Start(adapter.StartStatePostStart))
		c := o.newConsumer()
		c.dial = func(context.Context, string, string) (net.Conn, error) {
			conn, peer := net.Pipe()
			t.Cleanup(func() { _ = peer.Close() })
			return conn, nil
		}
		o.current = c
		dst := M.ParseSocksaddr("example.com:443")
		tcp, err := o.DialContext(t.Context(), "tcp", dst)
		require.NoError(t, err)
		udp, err := o.ListenPacket(t.Context(), dst)
		require.NoError(t, err)
		require.Implements(t, (*N.NetPacketConn)(nil), udp)
		_ = tcp.Close()
		_ = tcp.Close()
		time.Sleep(2 * o.retention)
		require.NoError(t, c.ctx.Err())
		_ = udp.Close()
		time.Sleep(o.retention / 2)
		next, err := o.DialContext(t.Context(), "udp", dst)
		require.NoError(t, err)
		time.Sleep(o.retention)
		require.NoError(t, c.ctx.Err())
		_ = next.Close()
		time.Sleep(o.retention / 2)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = o.DialContext(canceled, "tcp", dst)
		require.ErrorIs(t, err, context.Canceled)
		check, err := o.DialContext(lbAdapter.ContextWithProbe(t.Context()), "tcp", dst)
		require.NoError(t, err)
		require.NoError(t, check.Close())
		time.Sleep(o.retention / 2)
		synctest.Wait()
		require.ErrorIs(t, c.ctx.Err(), context.Canceled)
		require.Nil(t, o.current)
	})
}

func TestPoolConsumerProbeAfterFailedDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newPoolConsumer(t, &stalledDiscovery{})
		require.NoError(t, o.Start(adapter.StartStatePostStart))
		c := o.newConsumer()
		c.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			if lbAdapter.IsBackgroundProbe(ctx) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, assert.AnError
		}
		o.current = c
		dst := M.ParseSocksaddr("example.com:443")
		_, err := o.DialContext(t.Context(), "tcp", dst)
		require.ErrorIs(t, err, assert.AnError)

		started := time.Now()
		_, err = o.DialContext(lbAdapter.ContextWithProbe(t.Context()), "tcp", dst)
		require.ErrorIs(t, err, lbAdapter.ErrProbeSkipped)
		require.Equal(t, o.retention, time.Since(started))
		require.Nil(t, o.current)
	})
}

func TestPoolConsumerRetiresDuringProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newPoolConsumer(t, &stalledDiscovery{})
		require.NoError(t, o.Start(adapter.StartStatePostStart))
		c := o.newConsumer()
		o.current = c
		o.WarmUp()

		run := func(retire bool) error {
			c.dial = func(context.Context, string, string) (net.Conn, error) {
				conn, peer := net.Pipe()
				go func() {
					_, err := http.ReadRequest(bufio.NewReader(peer))
					assert.NoError(t, err)
					if retire {
						<-c.ctx.Done()
					}
					assert.NoError(t, peer.Close())
				}()
				return conn, nil
			}
			_, err := probe.Run(t.Context(), o, "http://probe.test/", 2*o.retention)
			return err
		}

		err := run(false)
		require.Error(t, err)
		require.NotErrorIs(t, err, lbAdapter.ErrProbeSkipped)
		require.ErrorIs(t, run(true), lbAdapter.ErrProbeSkipped)
		require.Nil(t, o.current)
	})
}

func TestPoolConsumerFailedStartBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newPoolConsumer(t, &stalledDiscovery{})
		o.tlsCfg.insecure = false
		o.tlsCfg.ca = ""
		require.NoError(t, o.Start(adapter.StartStatePostStart))
		dst := M.ParseSocksaddr("example.com:443")
		_, err := o.DialContext(t.Context(), "tcp", dst)
		require.Error(t, err)
		_, again := o.ListenPacket(t.Context(), dst)
		require.Same(t, err, again)
		time.Sleep(time.Minute)
		_, retry := o.ListenPacket(t.Context(), dst)
		require.Error(t, retry)
		require.NotSame(t, err, retry)
	})
}
