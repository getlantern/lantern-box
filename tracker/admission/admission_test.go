package admission

import (
	"context"
	"errors"
	"hash/maphash"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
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
	last, ok := admit("here", "192.0.2.1", time.Now().Add(59*time.Minute))
	require.True(t, ok, "it is still on the proxy a while after its last flow")
	last()
	tr.forgetGone(time.Now().Add(61 * time.Minute))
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

// An idle client only checks now and then whether the proxy is reachable,
// without client info.
func TestAnIdleClientStaysOnTheProxy(t *testing.T) {
	tr, now := testTracker(open), time.Now()
	admit := func(device string, at time.Time) (func(), bool) {
		return tr.admit(context.Background(), deviceConn{device: device}, from("192.0.2.1"), at)
	}
	release, ok := admit("idle", now)
	require.True(t, ok)
	release()
	tr.door.Store(int32(closedToNew))
	tr.clients[maphash.String(tr.seed, "device:idle")].left = now.Add(-2 * time.Hour)
	check, ok := admit("", now)
	require.True(t, ok)
	check()
	_, ok = admit("idle", now)
	assert.True(t, ok)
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
	assert.False(t, Refused(admitted))
	assert.True(t, Refused(refused))
	_, err = refused.Read(make([]byte, 1))
	assert.ErrorIs(t, err, net.ErrClosed)
	_, err = client.Read(make([]byte, 1))
	assert.Error(t, err, "the client is told")

	_ = refused.Close()
	_ = admitted.Close()
	_ = admitted.Close()
	tr.forgetGone(time.Now().Add(stayFor + time.Minute))
	assert.Empty(t, tr.clients, "counted out, once")
}

type packetConn struct {
	N.PacketConn
	device string
	closed chan struct{}
}

func (c *packetConn) ClientInfo() (clientcontext.ClientInfo, bool) {
	return clientcontext.ClientInfo{DeviceID: c.device}, true
}

func (c *packetConn) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return nil
}

func TestRoutedPacketConnection(t *testing.T) {
	tr := testTracker(open)
	route := func(device, ip string) (*packetConn, N.PacketConn) {
		c := &packetConn{device: device, closed: make(chan struct{})}
		return c, tr.RoutedPacketConnection(context.Background(), c, from(ip), nil, nil)
	}
	_, admitted := route("here", "192.0.2.1")
	tr.door.Store(int32(closedToNew))
	beneath, refused := route("new", "192.0.2.2")
	assert.False(t, Refused(admitted))
	assert.True(t, Refused(refused))
	_, err := refused.ReadPacket(nil)
	assert.ErrorIs(t, err, net.ErrClosed)
	select {
	case <-beneath.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the refused connection was not closed")
	}
	_ = admitted.Close()
	_ = admitted.Close()
	tr.forgetGone(time.Now().Add(stayFor + time.Minute))
	assert.Empty(t, tr.clients, "counted out, once")
}

func TestSourceName(t *testing.T) {
	name := func(ip string) string { return sourceName(netip.MustParseAddr(ip)) }
	assert.Equal(t, name("192.0.2.1"), name("::ffff:192.0.2.1"))
	assert.Equal(t, name("2001:db8::1"), name("2001:db8::ffff:2"), "one client's /64")
	assert.NotEqual(t, name("2001:db8::1"), name("2001:db8:0:1::1"))
}

func TestCrowdOfNamesIsForgotten(t *testing.T) {
	tr := testTracker(open)
	now := time.Now()
	for i := range maxClients + 1 {
		release, _ := tr.admit(context.Background(), deviceConn{device: strconv.Itoa(i)}, from("192.0.2.1"), now)
		if i > 0 {
			release()
		}
	}
	tr.forgetGone(now)
	assert.Len(t, tr.clients, 2, "the one with a flow open, and its address")
}

func TestDoorStates(t *testing.T) {
	for _, tt := range []struct {
		cur  doors
		m    memory
		want doorState
	}{
		{doors{}, memory{own: 0.69}, open},
		{doors{}, memory{own: 0.70}, closedToNew},
		{doors{own: closedToNew}, memory{own: 0.63}, closedToNew},
		{doors{own: closedToNew}, memory{own: 0.61}, open},
		{doors{own: closedToNew}, memory{own: 0.90}, closedToAll},
		{doors{own: closedToAll}, memory{own: 0.86}, closedToAll},
		{doors{own: closedToAll}, memory{own: 0.84}, closedToNew},
		{doors{own: closedToAll}, memory{own: 0.10}, open},
		{doors{}, memory{own: 0.10, host: 0.85}, closedToNew},
		{doors{host: closedToNew}, memory{own: 0.10, host: 0.81}, closedToNew},
		{doors{host: closedToNew}, memory{own: 0.65, host: 0.70}, open},
		{doors{}, memory{own: 0.10, host: 0.99}, closedToNew},
	} {
		assert.Equal(t, tt.want, tt.cur.next(tt.m).state(), "%v at %+v", tt.cur, tt.m)
	}
}

func TestSample(t *testing.T) {
	on := true
	tr := testTracker(open)
	tr.enforce.Store(false)
	tr.enabled = func() bool { return on }
	var m memory
	var err error
	now := time.Now()
	k := &keeper{read: func() (memory, error) { return m, err }, release: func() {}, started: now}
	sample := func(after time.Duration) (admits, reports doorState) {
		tr.sample(k, now.Add(after))
		return doorState(tr.door.Load()), doorState(tr.reported.Load())
	}

	m = memory{own: 0.05, host: 0.96}
	admits, reports := sample(time.Minute)
	assert.Equal(t, open, admits, "a restarted proxy lets its clients back in on a full host")
	assert.Equal(t, closedToNew, reports, "and is sent nobody new")
	assert.True(t, tr.enforce.Load())
	m.own = 0.95
	admits, _ = sample(2 * time.Minute)
	assert.Equal(t, closedToAll, admits, "but not when it is full itself")
	err = errors.New("unreadable")
	admits, _ = sample(3 * time.Minute)
	assert.Equal(t, closedToAll, admits, "a failed reading changes nothing")
	err = nil
	m.own = 0.05
	admits, _ = sample(returnWindow)
	assert.Equal(t, closedToNew, admits, "the clients had their time")

	on = false
	admits, reports = sample(returnWindow + time.Second)
	assert.Equal(t, open, admits)
	assert.Equal(t, open, reports)
	assert.False(t, tr.enforce.Load())
}

func TestKeeper(t *testing.T) {
	used, garbage, failing := 0.95, 0.10, false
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
	step := func(on bool, at time.Time) doorState {
		_, _ = k.step(on, at)
		return k.doors.state()
	}
	assert.Equal(t, open, step(false, now), "a door that is not on stays open")
	assert.NotZero(t, garbage, "and forces no collection")
	used = 0.65
	assert.Equal(t, open, step(true, now), "garbage alone does not close the door")
	used = 0.75
	assert.Equal(t, closedToNew, step(true, now))
	used, garbage = 0.40, 0.30
	assert.Equal(t, open, step(true, now.Add(15*time.Second)), "a closed door does not wait for the runtime to collect")

	k.doors.own, failing = closedToNew, true
	for range maxFailures - 1 {
		assert.Equal(t, closedToNew, step(true, now))
	}
	assert.Equal(t, open, step(true, now), "a proxy that cannot read its memory does not stay shut")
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
		{"a container whose limit is above the host's memory", map[string]string{
			"memory.max":     "10240000\n",
			"memory.current": "102400\n",
			"memory.stat":    "inactive_file 0\n",
		}, memory{own: 0.01, host: 0.46}},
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
	dir := t.TempDir()
	_, err := readMemory(dir, dir)
	assert.Error(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meminfo"), []byte("MemTotal: 1000 kB\n"), 0o644))
	_, err = readMemory(dir, dir)
	assert.Error(t, err, "not a full host")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meminfo"), []byte("MemTotal: 1000 kB\nMemAvailable: 0 kB\n"), 0o644))
	m, err := readMemory(dir, dir)
	require.NoError(t, err)
	assert.Greater(t, m.own, ownThresholds.closeAt, "a full host")
}
