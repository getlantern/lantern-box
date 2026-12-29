package admission

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// deviceConn is a connection whose client info names a device.
type deviceConn struct {
	net.Conn
	device string
}

func (c deviceConn) ClientInfo() (clientcontext.ClientInfo, bool) {
	return clientcontext.ClientInfo{DeviceID: c.device}, c.device != ""
}

func from(ip string) adapter.InboundContext {
	return adapter.InboundContext{Source: M.SocksaddrFrom(netip.MustParseAddr(ip), 1000)}
}

func testTracker(state doorState) *Tracker {
	t := newTracker(func() bool { return true }, log.NewNOPFactory().Logger())
	t.enforce.Store(true)
	t.door.Store(int32(state))
	return t
}

func TestFullProxyTurnsAwayOnlyNewClients(t *testing.T) {
	tr, now := testTracker(open), time.Now()
	admit := func(device, ip string, at time.Time) (func(), bool) {
		return tr.admit(context.Background(), deviceConn{device: device}, from(ip), at)
	}
	release, ok := admit("here", "192.0.2.1", now)
	require.True(t, ok)

	tr.door.Store(int32(closedToNew))
	_, ok = admit("new", "192.0.2.2", now)
	assert.False(t, ok, "a new device")
	_, ok = admit("", "192.0.2.2", now)
	assert.False(t, ok, "a new address")
	second, ok := admit("here", "192.0.2.9", now)
	require.True(t, ok, "a device on the proxy, from anywhere")
	unnamed, ok := admit("", "192.0.2.1", now)
	require.True(t, ok, "its flow without client info")

	for _, r := range []func(){release, release, second, unnamed} {
		r()
	}
	last, ok := admit("here", "192.0.2.1", time.Now().Add(stayFor-time.Minute))
	require.True(t, ok, "it is still on the proxy a while after its last flow")
	last()
	tr.forgetGone(time.Now().Add(stayFor + time.Minute))
	assert.Empty(t, tr.clients, "every flow was counted out once")
	_, ok = admit("here", "192.0.2.1", now)
	assert.False(t, ok, "it has left")

	tr.door.Store(int32(open))
	_, ok = admit("new", "192.0.2.2", now)
	assert.True(t, ok, "space has opened up")
	tr.door.Store(int32(closedToAll))
	_, ok = admit("new", "192.0.2.2", now)
	assert.False(t, ok, "nobody opens flows on a proxy about to run out")
}

func TestDeviceLimit(t *testing.T) {
	tr := testTracker(open)
	admit := func(device string) (func(), bool) {
		return tr.admit(context.Background(), deviceConn{device: device}, from("192.0.2.1"), time.Now())
	}
	var release func()
	for range maxFlowsPerDevice {
		var ok bool
		release, ok = admit("greedy")
		require.True(t, ok)
	}
	_, ok := admit("greedy")
	assert.False(t, ok)
	_, ok = admit("other")
	assert.True(t, ok, "another device behind the same address")
	release()
	_, ok = admit("greedy")
	assert.True(t, ok, "one of its flows closed")
}

// An admitted connection stays open when the door closes; a refused one is
// closed and reads as such.
func TestRoutedConnection(t *testing.T) {
	tr := testTracker(open)
	route := func(device, ip string) (client, routed net.Conn) {
		client, server := net.Pipe()
		t.Cleanup(func() { client.Close() })
		return client, tr.RoutedConnection(context.Background(), deviceConn{server, device}, from(ip), nil, nil)
	}
	client, admitted := route("here", "192.0.2.1")
	tr.door.Store(int32(closedToAll))
	go client.Write([]byte("x"))
	_, err := admitted.Read(make([]byte, 1))
	assert.NoError(t, err)

	client, refused := route("new", "192.0.2.2")
	_, err = refused.Read(make([]byte, 1))
	assert.ErrorIs(t, err, net.ErrClosed)
	_, err = client.Read(make([]byte, 1))
	assert.Error(t, err, "the client is told")
}

func TestDoorStates(t *testing.T) {
	for _, tt := range []struct {
		cur  doorState
		m    memory
		want doorState
	}{
		{open, memory{own: 0.69}, open},
		{open, memory{own: 0.70}, closedToNew},
		{closedToNew, memory{own: 0.63}, closedToNew},
		{closedToNew, memory{own: 0.61}, open},
		{closedToNew, memory{own: 0.90}, closedToAll},
		{closedToAll, memory{own: 0.86}, closedToAll},
		{closedToAll, memory{own: 0.84}, closedToNew},
		{closedToAll, memory{own: 0.10}, open},
		{open, memory{own: 0.10, host: 0.85}, closedToNew},
		{closedToNew, memory{own: 0.10, host: 0.81}, closedToNew},
		{open, memory{own: 0.10, host: 0.99}, closedToNew},
	} {
		assert.Equal(t, tt.want, tt.m.next(tt.cur), "%v at %+v", tt.cur, tt.m)
	}
}

func TestRestartedProxyLetsItsClientsBackIn(t *testing.T) {
	fullHost := memory{own: 0.05, host: 0.96}
	assert.Equal(t, open, fullHost.admitBy(closedToNew, time.Minute))
	assert.Equal(t, closedToNew, fullHost.admitBy(closedToNew, returnWindow))
	fullItself := memory{own: 0.75, host: 0.96}
	assert.Equal(t, closedToNew, fullItself.admitBy(closedToNew, time.Minute))
}

func TestKeeper(t *testing.T) {
	used, garbage, failing := 0.75, 0.10, false
	k := keeper{
		read: func() (memory, error) {
			if failing {
				return memory{}, errors.New("unreadable")
			}
			return memory{own: used + garbage}, nil
		},
		release: func() { garbage = 0 },
	}
	now := time.Now()
	used = 0.65
	_, state, _ := k.step(open, now)
	assert.Equal(t, open, state, "garbage alone does not close the door")
	used = 0.75
	_, state, _ = k.step(open, now)
	assert.Equal(t, closedToNew, state)
	used, garbage = 0.40, 0.30
	_, state, _ = k.step(state, now.Add(15*time.Second))
	assert.Equal(t, open, state, "a closed door does not wait for the runtime to collect")

	failing, state = true, closedToNew
	for range maxFailures - 1 {
		_, state, _ = k.step(state, now)
	}
	assert.Equal(t, closedToNew, state)
	_, state, _ = k.step(state, now)
	assert.Equal(t, open, state, "a proxy that cannot read its memory does not stay shut")
}

func TestReadMemory(t *testing.T) {
	const meminfo = "MemTotal: 1000 kB\nMemFree: 10 kB\nMemAvailable: 540 kB\n"
	for _, tt := range []struct {
		name  string
		files map[string]string
		want  memory
	}{
		{"no cgroup files", nil, memory{own: 0.5}},
		{"no limit", map[string]string{"memory.max": "max\n"}, memory{own: 0.5}},
		{"a limit above the host's memory", map[string]string{"memory.max": "1024000\n"}, memory{own: 0.5}},
		{"a container", map[string]string{
			"memory.max":     "100000\n",
			"memory.current": "80000\n",
			"memory.stat":    "anon 1\nfile 6\ninactive_file 5000\n",
		}, memory{own: 0.75, host: 0.46}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "meminfo"), []byte(meminfo), 0o644))
			for name, content := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
			}
			m, err := readMemory(dir, dir)
			require.NoError(t, err)
			assert.InDelta(t, tt.want.own, m.own, 1e-9)
			assert.InDelta(t, tt.want.host, m.host, 1e-9)
		})
	}
	_, err := readMemory(t.TempDir(), t.TempDir())
	assert.Error(t, err)
}
