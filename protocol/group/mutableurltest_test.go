package group

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	sboxLog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lbAdapter "github.com/getlantern/lantern-box/adapter"
)

func TestURLTestGroup_CloseStopsCheckLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"test": nil}}, // mock or stub
		sboxLog.NewNOPFactory().Logger(),
		[]string{"test"},
		"https://example.com",
		nil,                 // no URL overrides
		10*time.Millisecond, // fast interval
		time.Minute,
		50,
	)

	// Pretend Start/PostStart succeeded
	g.started = true
	g.pauseMgr = &mockPauseManager{}
	g.lastActive.Store(time.Now())

	// Trigger checkLoop
	g.keepAlive()
	assert.Eventually(t, func() bool {
		g.access.Lock()
		defer g.access.Unlock()
		return g.isAlive
	}, time.Second, 200*time.Millisecond)

	// Now stop it
	cancel()
	assert.NoError(t, g.Close())

	// Assert it stops
	assert.Eventually(t, func() bool {
		g.access.Lock()
		defer g.access.Unlock()
		return !g.isAlive
	}, time.Second, 200*time.Millisecond)
}

func TestTestURLForTag_DefaultURL(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"out1": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1"},
		"https://default.example.com",
		nil, // no overrides
		time.Minute, time.Minute, 50,
	)

	assert.Equal(t, "https://default.example.com", g.testURLForTag("out1"))
	assert.Equal(t, "https://default.example.com", g.testURLForTag("unknown"))
}

func TestSetURLOverrides(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{
			"out1": nil, "out2": nil, "out3": nil,
		}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1", "out2", "out3"},
		"https://default.example.com",
		nil, // start with no overrides
		time.Minute, time.Minute, 50,
	)

	// Initially all tags use the default URL
	assert.Equal(t, "https://default.example.com", g.testURLForTag("out1"))

	// Set overrides
	g.SetURLOverrides(map[string]string{
		"out1": "https://new-override.example.com",
		"out3": "https://out3-override.example.com",
	})
	assert.Equal(t, "https://new-override.example.com", g.testURLForTag("out1"))
	assert.Equal(t, "https://default.example.com", g.testURLForTag("out2"))
	assert.Equal(t, "https://out3-override.example.com", g.testURLForTag("out3"))

	// Merge in different overrides
	g.SetURLOverrides(map[string]string{
		"out2": "https://out2-override.example.com",
		"out3": "https://out3-new.example.com",
	})
	assert.Equal(t, "https://new-override.example.com", g.testURLForTag("out1"))
	assert.Equal(t, "https://out2-override.example.com", g.testURLForTag("out2"))
	assert.Equal(t, "https://out3-new.example.com", g.testURLForTag("out3"))

	g.SetURLOverrides(nil)
	assert.Equal(t, "https://new-override.example.com", g.testURLForTag("out1"))
	assert.Equal(t, "https://out2-override.example.com", g.testURLForTag("out2"))
}

func TestURLTestGroupSkippedAttempts(t *testing.T) {
	for _, mode := range retryModes {
		t.Run(mode.method, func(t *testing.T) {
			ctx := lbAdapter.ContextWithProbe(t.Context())
			s, obs := newRetryRig(mode, ctx, map[string]uint16{"idle": 100, "other": 200}, "idle")
			obs["idle"].On(mode.method).Return(nil, lbAdapter.ErrProbeSkipped)
			obs["other"].On(mode.method).Return(nil, assert.AnError)
			_, err := mode.invoke(s, ctx)
			obs["other"].AssertNotCalled(t, mode.method)
			assert.ErrorIs(t, err, lbAdapter.ErrProbeSkipped)
			assert.NotErrorIs(t, err, ErrAllOutboundsFailed)

			s, obs = newRetryRig(mode, ctx, map[string]uint16{"failed": 10, "idle": 100}, "failed")
			obs["failed"].On(mode.method).Return(nil, assert.AnError)
			obs["idle"].On(mode.method).Return(nil, lbAdapter.ErrProbeSkipped)
			_, err = mode.invoke(s, ctx)
			assert.ErrorIs(t, err, ErrAllOutboundsFailed)
			assert.ErrorIs(t, err, assert.AnError)
			assert.NotErrorIs(t, err, lbAdapter.ErrProbeSkipped)

			s, obs = newRetryRig(mode, ctx, map[string]uint16{"failed": 10, "idle": 100, "good": 200}, "failed")
			obs["failed"].On(mode.method).Return(nil, assert.AnError).Once()
			obs["idle"].On(mode.method).Return(nil, lbAdapter.ErrProbeSkipped).Once()
			obs["good"].On(mode.method).Return(&net.IPConn{}, nil).Once()
			_, err = mode.invoke(s, ctx)
			require.NoError(t, err)
			obs["idle"].AssertExpectations(t)
			require.NotNil(t, s.group.history.LoadURLTestHistory("idle"))
		})
	}
}

func TestURLTestGroupSkippedSoleMemberRemainsDialable(t *testing.T) {
	mode := retryModes[0]
	child, members := newRetryRig(mode, t.Context(), map[string]uint16{"ub": 10}, "ub")
	out := members["ub"]
	out.dial = func(ctx context.Context) (net.Conn, error) {
		if lbAdapter.IsBackgroundProbe(ctx) {
			return nil, lbAdapter.ErrProbeSkipped
		}
		return &net.IPConn{}, nil
	}
	child.group.url = "http://probe.test/"
	child.group.outboundMgr = newSyncOutboundManager(out)
	child.group.updateSelected()
	parent, _ := newRetryRig(mode, t.Context(), map[string]uint16{child.Tag(): 10}, child.Tag())
	parent.group.outbounds.Store(child.Tag(), child)
	mode.setSelected(parent.group, child)

	child.group.CheckOutbounds(true)
	require.Equal(t, "ub", child.Now())
	require.Nil(t, child.group.history.LoadURLTestHistory("ub"))
	child.group.awaitingProbe.Store("ub", out)
	child.group.probeReplacement("ub", out, child.group.url)
	require.Equal(t, "ub", child.Now())
	conn, err := mode.invoke(parent, t.Context())
	require.NoError(t, err)
	require.NotNil(t, conn)

	out.dial = denyDial
	child.group.CheckOutbounds(true)
	require.Empty(t, child.Now())
}

func TestURLTestGroupSkippedProbeYieldsToMeasuredMember(t *testing.T) {
	out := &mockOutbound{tag: "ub", dial: func(ctx context.Context) (net.Conn, error) {
		assert.True(t, lbAdapter.IsBackgroundProbe(ctx))
		return nil, lbAdapter.ErrProbeSkipped
	}}
	other := &mockOutbound{tag: "other"}
	mgr := newSyncOutboundManager(out, other)
	g := newURLTestGroup(t.Context(), mgr, sboxLog.NewNOPFactory().Logger(), []string{"ub", "other"}, "http://probe.test/", nil, time.Minute, time.Minute, 50)
	require.NoError(t, g.Start())
	t.Cleanup(func() { assert.NoError(t, g.Close()) })
	g.history.StoreURLTestHistory("other", &adapter.URLTestHistory{Time: time.Now(), Delay: 200})
	g.history.StoreURLTestHistory("ub", &adapter.URLTestHistory{Time: time.Now().Add(-2 * time.Minute), Delay: 10})
	g.updateSelected()
	require.Same(t, out, g.selectedOutboundTCP.Load())
	g.CheckOutbounds(false)
	require.Same(t, other, g.selectedOutboundTCP.Load())
	g.awaitingProbe.Store("ub", out)
	g.probeReplacement("ub", out, g.url)
	require.False(t, g.isAwaitingProbe(out))
	require.Same(t, other, g.selectedOutboundTCP.Load())
}

func TestSetURLOverrides_ClearsHistoryOnlyForChangedURLs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"out1": nil, "out2": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1", "out2"},
		"https://default.example.com",
		map[string]string{"out1": "https://out1.example.com", "out2": "https://out2.example.com"},
		time.Minute, time.Minute, 50,
	)
	for _, tag := range []string{"out1", "out2"} {
		g.history.StoreURLTestHistory(tag, &adapter.URLTestHistory{Time: time.Now(), Delay: 100})
	}

	g.SetURLOverrides(map[string]string{
		"out1": "https://out1.example.com",
		"out2": "https://out2-new.example.com",
	})

	assert.NotNil(t, g.history.LoadURLTestHistory("out1"), "unchanged URL keeps its history")
	assert.Nil(t, g.history.LoadURLTestHistory("out2"), "changed URL clears its history")
}

func TestNewURLTestGroup_DoesNotMutateOptionsMap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := map[string]string{"out1": "https://out1.example.com"}
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"out1": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1"},
		"https://default.example.com",
		opts,
		time.Minute, time.Minute, 50,
	)

	g.SetURLOverrides(map[string]string{"out1": "https://new.example.com"})
	assert.Equal(t, "https://out1.example.com", opts["out1"])
}

func TestURLTestGroupRemove_DeletesURLOverride(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"out1": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1"},
		"https://default.example.com",
		map[string]string{"out1": "https://out1.example.com"},
		time.Minute, time.Minute, 50,
	)
	g.outbounds.Store("out1", &mockOutbound{tag: "out1"})

	n, err := g.Remove([]string{"out1"})
	assert.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "https://default.example.com", g.testURLForTag("out1"))
}

func TestSetURLOverrides_DoesNotMutateCallerMap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"out1": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1"},
		"https://default.example.com",
		nil,
		time.Minute, time.Minute, 50,
	)

	callerMap := map[string]string{"out1": "https://original.example.com"}
	g.SetURLOverrides(callerMap)

	// Mutating the caller's map after SetURLOverrides should not affect the group
	callerMap["out1"] = "https://mutated.example.com"
	assert.Equal(t, "https://original.example.com", g.testURLForTag("out1"))
}

func TestTestURLForTag_ConcurrentWithSetURLOverrides(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"out1": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1"},
		"https://default.example.com",
		nil,
		time.Minute, time.Minute, 50,
	)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 1000 {
			g.SetURLOverrides(map[string]string{fmt.Sprintf("out%d", i): "https://override.example.com"})
		}
	}()
	for range 1000 {
		g.testURLForTag("out1")
	}
	<-done
}

func TestTestURLForTag_WithOverrides(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	overrides := map[string]string{
		"out1": "https://override1.example.com",
		"out2": "https://override2.example.com",
	}
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{
			"out1": nil, "out2": nil, "out3": nil,
		}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"out1", "out2", "out3"},
		"https://default.example.com",
		overrides,
		time.Minute, time.Minute, 50,
	)

	// Tags with overrides use their override URL
	assert.Equal(t, "https://override1.example.com", g.testURLForTag("out1"))
	assert.Equal(t, "https://override2.example.com", g.testURLForTag("out2"))
	// Tags without overrides fall back to the default URL
	assert.Equal(t, "https://default.example.com", g.testURLForTag("out3"))
	// Unknown tags also fall back to the default
	assert.Equal(t, "https://default.example.com", g.testURLForTag("unknown"))
}

func TestKeepAlive_ConcurrentCallsNoPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"test": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"test"},
		"https://example.com",
		nil,
		10*time.Millisecond,
		time.Minute,
		50,
	)
	g.started = true
	g.pauseMgr = &mockPauseManager{}
	g.lastActive.Store(time.Now())

	// Call keepAlive rapidly from multiple goroutines. Before the fix, the
	// second call could see isAlive=true with a nil idleTimer and panic.
	done := make(chan struct{})
	for i := 0; i < 20; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			g.keepAlive()
		}()
	}
	for i := 0; i < 20; i++ {
		<-done
	}

	// Verify invariant: isAlive implies idleTimer != nil
	g.access.Lock()
	if g.isAlive {
		assert.NotNil(t, g.idleTimer, "idleTimer must be non-nil when isAlive is true")
	}
	g.access.Unlock()
}

func TestOnInterfaceUpdated_RestartsDeadCheckLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"test": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"test"},
		"https://example.com",
		nil,
		10*time.Millisecond, // fast interval
		50*time.Millisecond, // short idle timeout
		50,
	)

	g.started = true
	g.pauseMgr = &mockPauseManager{}
	g.lastActive.Store(time.Now())

	// Start the check loop
	g.keepAlive()
	assert.Eventually(t, func() bool {
		g.access.Lock()
		defer g.access.Unlock()
		return g.isAlive
	}, time.Second, 5*time.Millisecond)

	// Wait for the idle timer to kill the check loop
	assert.Eventually(t, func() bool {
		g.access.Lock()
		defer g.access.Unlock()
		return !g.isAlive
	}, time.Second, 10*time.Millisecond, "check loop should have stopped after idle timeout")

	// Simulate a network interface change (e.g. wake from sleep)
	g.onInterfaceUpdated()

	// The check loop should be alive again
	assert.Eventually(t, func() bool {
		g.access.Lock()
		defer g.access.Unlock()
		return g.isAlive
	}, time.Second, 5*time.Millisecond, "onInterfaceUpdated should restart the check loop")
}

func TestOnInterfaceUpdated_NoopWhenClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{"test": nil}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{"test"},
		"https://example.com",
		nil,
		time.Minute, time.Minute, 50,
	)
	g.started = true
	g.pauseMgr = &mockPauseManager{}

	// Close the group
	cancel()
	_ = g.Close()

	// Should not panic or start a check loop
	g.onInterfaceUpdated()

	g.access.Lock()
	alive := g.isAlive
	g.access.Unlock()
	assert.False(t, alive, "onInterfaceUpdated should not start check loop on closed group")
}

func TestOnInterfaceUpdated_NoopWhenNoTags(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newURLTestGroup(
		ctx,
		&mockOutboundManager{outbounds: map[string]adapter.Outbound{}},
		sboxLog.NewNOPFactory().Logger(),
		[]string{}, // no tags
		"https://example.com",
		nil,
		time.Minute, time.Minute, 50,
	)
	g.started = true
	g.pauseMgr = &mockPauseManager{}

	g.onInterfaceUpdated()

	g.access.Lock()
	alive := g.isAlive
	g.access.Unlock()
	assert.False(t, alive, "onInterfaceUpdated should not start check loop with no tags")
}

type mockPauseManager struct{}

func (m *mockPauseManager) DevicePause() {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) DeviceWake() {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) NetworkPause() {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) NetworkWake() {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) IsDevicePaused() bool {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) IsNetworkPaused() bool {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) IsPaused() bool {
	return false
}

func (m *mockPauseManager) WaitActive() {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) WaitActiveContext(ctx context.Context) {
	panic("not implemented") // TODO: Implement
}

func (m *mockPauseManager) RegisterCallback(callback pause.Callback) *list.Element[pause.Callback] {
	return nil
}

func (m *mockPauseManager) UnregisterCallback(element *list.Element[pause.Callback]) {
}

func TestAppendClientDelay(t *testing.T) {
	tests := []struct {
		name     string
		rawURL   string
		delay    time.Duration
		wantCD   string
		wantPath string
	}{
		{
			name:   "URL with existing query params",
			rawURL: "https://example.com/callback?token=abc",
			delay:  150 * time.Millisecond,
			wantCD: "150",
		},
		{
			name:   "URL without query params",
			rawURL: "https://example.com/callback",
			delay:  42 * time.Millisecond,
			wantCD: "42",
		},
		{
			name:   "URL with multiple params",
			rawURL: "https://example.com/cb?a=1&b=2",
			delay:  300 * time.Millisecond,
			wantCD: "300",
		},
		{
			name:   "sub-millisecond delay rounds to zero",
			rawURL: "https://example.com/cb?x=1",
			delay:  500 * time.Microsecond,
			wantCD: "0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := appendClientDelay(tt.rawURL, tt.delay)
			u, err := url.Parse(result)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantCD, u.Query().Get("cd"))
			// Original path preserved
			orig, _ := url.Parse(tt.rawURL)
			assert.Equal(t, orig.Path, u.Path)
			assert.Equal(t, orig.Host, u.Host)
		})
	}
}

func TestAppendClientDelay_InvalidURL(t *testing.T) {
	// Invalid URLs are returned unchanged
	bad := "://not-a-url"
	assert.Equal(t, bad, appendClientDelay(bad, 100*time.Millisecond))
}

// The first check, started by PostStart, runs while members are removed and
// listed. Run with -race: the check must not read the member list unlocked.
func TestURLTestGroup_RemoveDuringFirstCheck(t *testing.T) {
	for range 10 {
		ctx, cancel := context.WithCancel(context.Background())
		link, dial := probeServer(t)
		a := &mockOutbound{tag: "a", dial: dial}
		b := &mockOutbound{tag: "b", dial: dial}
		u := newTestURLTest(t, ctx, newSyncOutboundManager(a, b), link, "a", "b")
		require.NoError(t, u.PostStart())

		listed := make(chan []string)
		go func() { listed <- u.All() }()
		n, err := u.Remove("b")
		require.NoError(t, err)
		require.Equal(t, 1, n)
		<-listed

		require.Eventually(t, func() bool { return !u.group.checking.Load() }, 5*time.Second, time.Millisecond)
		assert.Equal(t, []string{"a"}, u.All())
		cancel()
	}
}

// A deterministic form of TestURLTestGroup_RemoveDuringFirstCheck: the readers
// run after Remove, ordered only by a sleep, which the race detector does not
// count as synchronization.
func TestURLTestGroup_ReadMembersAfterRemove(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	link, dial := probeServer(t)
	a := &mockOutbound{tag: "a", dial: dial}
	b := &mockOutbound{tag: "b", dial: dial}
	u := newTestURLTest(t, ctx, newSyncOutboundManager(a, b), link, "a", "b")

	done := make(chan []string)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = u.URLTest(ctx)
		done <- u.All()
	}()
	_, err := u.Remove("b")
	require.NoError(t, err)
	<-done
	assert.Equal(t, []string{"a"}, u.All())
}

func TestMutableURLTest_AllReturnsCopy(t *testing.T) {
	a := &mockOutbound{tag: "a"}
	b := &mockOutbound{tag: "b"}
	u := newTestURLTest(t, context.Background(), newSyncOutboundManager(a, b), "", "a", "b")
	all := u.All()
	_, err := u.Remove("a")
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, all, "a removal must not rewrite a slice already returned")
}
