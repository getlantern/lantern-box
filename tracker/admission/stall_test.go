package admission

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/route"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
	"github.com/getlantern/lantern-box/tracker/datacap"
)

// stalledAt leaves conn as a relay blocked on its destination has it: data
// read from the client at clock time since, and no read after it.
func (h *harness) stalledAt(since int64, conn net.Conn) {
	h.now.Store(since)
	_, err := conn.Read(make([]byte, 1))
	require.NoError(h.t, err)
}

// openStalled opens a stream flow for info that has been stalled since.
func (h *harness) openStalled(info clientcontext.ClientInfo, source string, since int64) *stubConn {
	under, conn := h.stream(info, from(source))
	h.stalledAt(since, conn)
	return under
}

// blockedRelay has the router relay a client's upload to a destination that
// does not read, at the harness's clock time, until nothing more goes. It
// returns the channel the router reports the relay's end on.
func (h *harness) blockedRelay(t *testing.T) <-chan error {
	_, _, ended := h.blockedRelayOf(t, func(inbound net.Conn) net.Conn { return inbound })
	return ended
}

// blockedRelayOf is blockedRelay with the inbound's connection as wrap
// returns it. It also returns the client's end and the destination's.
func (h *harness) blockedRelayOf(t *testing.T, wrap func(inbound net.Conn) net.Conn) (client, peer net.Conn, ended <-chan error) {
	destination := newStalledDestination(t)
	client, inbound := tcpPair(t)
	manager := route.NewConnectionManager(log.NewNOPFactory().Logger())
	ctx := context.Background()
	conn := h.RoutedConnection(ctx, wrap(inbound), from("203.0.113.9"), nil, nil)
	end := make(chan error, 1)
	manager.NewConnection(ctx, &recordingDialer{}, conn, destination.metadata(), func(err error) { end <- err })
	// Held until the test ends: left to the collector, the destination's
	// socket would be closed under the relay.
	peer = <-destination.accepted
	t.Cleanup(func() { peer.Close() })

	// Nothing more goes once two writes in a row have each waited their
	// time out without a byte taken: a relay that is only slow, on a busy
	// machine, takes some of a write that times out.
	chunk := make([]byte, 1<<16)
	for stuck := 0; stuck < 2; {
		_ = client.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		n, err := client.Write(chunk)
		if err != nil {
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		}
		if n == 0 {
			stuck++
		} else {
			stuck = 0
		}
	}
	require.Empty(t, end, "the relay is still up")
	return client, peer, end
}

// plainInbound is an inbound's connection that cannot be half-closed, as the
// one the client-info reader hands on is. It counts what is read from it.
type plainInbound struct {
	net.Conn
	read atomic.Int64
}

func (c *plainInbound) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.read.Add(int64(n))
	return n, err
}

// halfCloseAndLoseTheClient has the destination finish sending, on which
// the router closes the client's connection, which it cannot half-close,
// and leaves the destination's open. It returns once the client has seen
// its connection go.
func halfCloseAndLoseTheClient(t *testing.T, client, peer net.Conn) {
	require.NoError(t, peer.(*net.TCPConn).CloseWrite())
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := client.Read(make([]byte, 1))
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "the router closed the client's connection")
}

// The router lets a relay write on what it has in hand when the destination
// finishes sending first, and the registry leaves it to: the flow goes with
// its client's connection, and from then on the relay is the router's.
// However long the destination takes to read again, the registry closes
// nothing under the relay, and the destination gets all the relay had taken
// from the client.
func TestUploadInHandIsWrittenOnAfterTheDestinationHalfCloses(t *testing.T) {
	for name, enforce := range map[string]bool{"enforced": true, "not enforced": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Limits{Enforce: enforce, StallTimeoutSeconds: 30, IdleTimeoutSeconds: 60})
			h.now.Store(600)
			var inbound *plainInbound
			client, peer, ended := h.blockedRelayOf(t, func(conn net.Conn) net.Conn {
				inbound = &plainInbound{Conn: conn}
				return inbound
			})
			halfCloseAndLoseTheClient(t, client, peer)
			require.Zero(t, h.Flows())

			// The destination reads nothing for an hour.
			for _, later := range []int64{29, 30, 31, 59, 60, 61, 300, 3600} {
				h.now.Store(600 + later)
				h.sweepAll()
				require.Zero(t, h.Shed(1), "after %d s", later)
			}
			require.Empty(t, ended, "the relay is still writing to the destination")

			// Then it reads again, and is sent the rest in order, to the
			// relay's own end of the stream.
			received, err := io.Copy(io.Discard, peer)
			require.NoError(t, err, "the destination's connection was not cut")
			waitForEnd(t, ended)
			assert.Equal(t, inbound.read.Load(), received, "all that the relay had read from the client")
			for _, reason := range []string{"stalled", "shed", "idle"} {
				for _, enforced := range []bool{true, false} {
					assert.Zero(t, h.counted("proxy.admission.evictions", reason, enforced), "%s, enforced %v", reason, enforced)
				}
			}
		})
	}
}

// keptOpen is a client's connection that goes on giving what its client
// sent after it is closed, as a stream of a multiplexed session does, whose
// close ends only what it sends, and as a connection does that holds the
// first of its client's data in a buffer of its own.
type keptOpen struct {
	*stubConn
	sent *bytes.Reader
}

func (c *keptOpen) Read(b []byte) (int, error) { return c.sent.Read(b) }

// The router starts the two halves of its relay each on its own. A
// destination that finishes sending at once can have the client's connection
// closed before the other half has read anything of the client's. What the
// client sent is still relayed: the wrapper keeps nothing back after its
// close.
func TestClientDataIsRelayedAfterAnEarlyClose(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true})
	sent := bytes.Repeat([]byte("what the client sent "), 10_000)
	client := &keptOpen{stubConn: &stubConn{info: device("device-a")}, sent: bytes.NewReader(sent)}
	conn := h.RoutedConnection(context.Background(), client, from("203.0.113.1"), nil, nil)
	require.NoError(t, N.ReportConnHandshakeSuccess(conn, &stubConn{}))

	require.NoError(t, conn.Close())
	require.Zero(t, h.Flows())

	var received bytes.Buffer
	_, err := bufio.Copy(&received, conn)
	require.NoError(t, err)
	assert.Equal(t, sent, received.Bytes())
}

// What staging met: relays blocked writing to a destination that stopped
// reading hold the memory, and were the last flows a shed reached. Such a
// relay goes first, ahead of flows that have been idle for minutes.
func TestRelayBlockedOnItsDestinationIsShedAndReplacedFirst(t *testing.T) {
	none := clientcontext.ClientInfo{}
	for name, giveUpOne := range map[string]func(h *harness){
		"shed": func(h *harness) {
			require.Equal(t, 1, h.Shed(1))
			assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "shed", true))
		},
		"replaced by another client's flow": func(h *harness) {
			h.SetAdmitMode(AdmitByReplacement)
			newcomer, _ := h.stream(device("device-new"), from("203.0.113.1"))
			assert.False(t, newcomer.closed())
			assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "replaced", true))
		},
		"replaced by its own client's flow": func(h *harness) {
			h.SetAdmitMode(AdmitNone)
			another, _ := h.stream(none, from("203.0.113.9"))
			assert.False(t, another.closed())
			assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "replaced", true))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Limits{})
			idle := []*stubConn{
				h.openAt(none, from("198.51.100.1"), 0),
				h.openAt(none, from("203.0.113.9"), 0),
				h.openAt(device("device-idle"), from("203.0.113.1"), 0),
			}
			// Ten minutes later the upload starts, and is stuck at once.
			h.now.Store(600)
			ended := h.blockedRelay(t)
			h.now.Store(599 + stalledAge)
			h.sweepAll()
			require.Zero(t, h.Stats().StalledFlows, "not yet")
			h.now.Store(600 + stalledAge)
			h.sweepAll()
			require.Equal(t, 1, h.Stats().StalledFlows)

			giveUpOne(h)
			waitForEnd(t, ended)
			assert.Equal(t, []bool{false, false, false}, closedOf(idle...), "the flows idle for ten minutes are still open")
		})
	}
}

// feed is a client's connection that delivers what the test gives it, and
// tells the test of each read as it begins. It ends with the test.
type feed struct {
	*stubConn
	reading chan struct{}
	data    chan []byte
	over    chan struct{}
}

func newFeed(t *testing.T, info clientcontext.ClientInfo) *feed {
	c := &feed{stubConn: &stubConn{info: info}, reading: make(chan struct{}), data: make(chan []byte), over: make(chan struct{})}
	t.Cleanup(func() { close(c.over) })
	return c
}

func (c *feed) Read(b []byte) (int, error) {
	select {
	case c.reading <- struct{}{}:
	case <-c.over:
		return 0, io.EOF
	}
	select {
	case data, ok := <-c.data:
		if !ok {
			return 0, io.EOF
		}
		return copy(b, data), nil
	case <-c.over:
		return 0, io.EOF
	}
}

// gate is a peer that takes a write only when the test lets it through, and
// tells the test of each write as it begins.
type gate struct {
	writing chan struct{}
	pass    chan struct{}
}

func newGate(t *testing.T) *gate {
	g := &gate{writing: make(chan struct{}), pass: make(chan struct{})}
	// A write still held when the test ends is let go.
	t.Cleanup(func() { close(g.pass) })
	return g
}

func (g *gate) Write(b []byte) (int, error) {
	select {
	case g.writing <- struct{}{}:
	case <-g.pass:
		return len(b), nil
	}
	<-g.pass
	return len(b), nil
}

// stuckClient is a client's connection whose writes go through a gate: a
// client that reads only when the test lets it.
type stuckClient struct {
	*stubConn
	*gate
}

func (c stuckClient) Write(b []byte) (int, error) { return c.gate.Write(b) }

// The client's data is on its way from the read that delivered it until the
// relay has written it to the destination. sing's copy loop reads a flow's
// connection through the waiter the wrapper gives it; a loop that reaches
// the wrapper under another reader reads it plainly.
func TestUploadIsStalledWhileTheDestinationHasNotTakenWhatWasRead(t *testing.T) {
	for name, reader := range map[string]func(conn net.Conn) io.Reader{
		"waiter path": func(conn net.Conn) io.Reader { return conn },
		"plain path":  func(conn net.Conn) io.Reader { return struct{ io.Reader }{conn} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Limits{})
			client, destination := newFeed(t, device("device-a")), newGate(t)
			conn := h.RoutedConnection(context.Background(), client, from("203.0.113.1"), nil, nil)
			f := &conn.(*flowConn).flow
			source := reader(conn)
			_, waits := bufio.CreateReadWaiter(source)
			require.Equal(t, name == "waiter path", waits)

			copied := make(chan error, 1)
			go func() {
				_, err := bufio.Copy(destination, source)
				copied <- err
			}()
			<-client.reading
			assert.EqualValues(t, notStalled, f.stalledSince(), "a relay waiting for its client has nothing waiting")

			h.now.Store(10)
			client.data <- []byte("upload")
			<-destination.writing
			assert.EqualValues(t, 10, f.stalledSince(), "read, and not written on")
			h.now.Store(10 + stalledAge)
			assert.True(t, f.standing(h.now.Load()).stalled)

			destination.pass <- struct{}{}
			<-client.reading
			assert.EqualValues(t, notStalled, f.stalledSince(), "written on: the relay reads again")
			assert.False(t, f.standing(h.now.Load()).stalled)

			// The next piece starts a stall of its own.
			h.now.Store(40)
			client.data <- []byte("more")
			<-destination.writing
			assert.EqualValues(t, 40, f.stalledSince())
			destination.pass <- struct{}{}
			<-client.reading
			close(client.data)
			require.NoError(t, <-copied)
			assert.EqualValues(t, notStalled, f.stalledSince())
		})
	}
}

func TestDownloadIsStalledWhileAWriteToTheClientHasNotReturned(t *testing.T) {
	h := newHarness(t, Limits{})
	client := stuckClient{&stubConn{info: device("device-a")}, newGate(t)}
	conn := h.RoutedConnection(context.Background(), client, from("203.0.113.1"), nil, nil)
	f := &conn.(*flowConn).flow
	destination := newFeed(t, clientcontext.ClientInfo{})

	copied := make(chan error, 1)
	go func() {
		_, err := bufio.Copy(conn, destination)
		copied <- err
	}()
	<-destination.reading
	assert.EqualValues(t, notStalled, f.stalledSince())

	h.now.Store(10)
	destination.data <- []byte("download")
	<-client.writing
	assert.EqualValues(t, 10, f.stalledSince(), "a write to the client that has not returned")
	h.now.Store(10 + stalledAge)
	assert.True(t, f.standing(h.now.Load()).stalled)

	client.pass <- struct{}{}
	<-destination.reading
	assert.EqualValues(t, notStalled, f.stalledSince(), "the client took it")
	close(destination.data)
	require.NoError(t, <-copied)
}

// trickler is a peer that takes each write after a wait, during which the
// clock runs and the sweep does its rounds.
type trickler struct {
	h      *harness
	wait   int64
	writes int
}

func (p *trickler) Write(b []byte) (int, error) {
	for range p.wait {
		p.h.now.Add(1)
		p.h.sweepAll()
	}
	p.writes++
	return len(b), nil
}

type tricklingClient struct {
	*stubConn
	*trickler
}

func (c tricklingClient) Write(b []byte) (int, error) { return c.trickler.Write(b) }

// A transfer that moves is not stalled, however slowly: each write that
// returns ends the stall the write began.
func TestSlowTransferThatKeepsMovingIsNeverStalled(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, StallTimeoutSeconds: 30})
	src := from("203.0.113.1")
	// A small write every two seconds, for five minutes, each way.
	uploader := &finiteConn{stubConn: &stubConn{info: device("device-up")}, left: 150}
	upload := h.RoutedConnection(context.Background(), uploader, src, nil, nil)
	destination := &trickler{h: h, wait: 2}
	n, err := bufio.Copy(destination, byteAtATime{upload})
	require.NoError(t, err)
	require.EqualValues(t, 150, n)
	require.Equal(t, 150, destination.writes)
	require.EqualValues(t, 300, h.now.Load())

	downloader := tricklingClient{&stubConn{info: device("device-down")}, &trickler{h: h, wait: 2}}
	download := h.RoutedConnection(context.Background(), downloader, src, nil, nil)
	n, err = bufio.Copy(download, byteAtATime{&finiteConn{stubConn: &stubConn{}, left: 150}})
	require.NoError(t, err)
	require.EqualValues(t, 150, n)
	require.Equal(t, 150, downloader.writes)
	require.EqualValues(t, 600, h.now.Load())

	assert.False(t, uploader.closed())
	assert.False(t, downloader.closed())
	assert.Zero(t, h.counted("proxy.admission.evictions", "stalled", true))
	assert.Zero(t, h.Stats().StalledFlows)

	// A write that takes as long as the timeout is another matter.
	downloader.wait = 30
	_, err = download.Write([]byte{0})
	require.NoError(t, err, "the stub's write returns; the client's connection was closed under it")
	assert.True(t, downloader.closed())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "stalled", true))
}

// byteAtATime reads its reader one byte a call.
type byteAtATime struct{ io.Reader }

func (r byteAtATime) Read(b []byte) (int, error) { return r.Reader.Read(b[:1]) }

// The stall timeout ends the flows whose data has nowhere to go, in either
// direction, and no quiet one: that is what sets it apart from the idle
// timeout.
func TestSweepEndsFlowsStalledForTheTimeoutAndNoQuietOne(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		t.Run(fmt.Sprintf("enforce=%v", enforce), func(t *testing.T) {
			h := newHarness(t, Limits{Enforce: enforce, StallTimeoutSeconds: 30})
			src, ctx := from("203.0.113.1"), context.Background()
			// Open for ten minutes, with no data either way.
			quiet := h.openAt(device("device-quiet"), src, 0)

			h.now.Store(600)
			// A destination that does not take what the client sent.
			uploader, destination := newFeed(t, device("device-up")), newGate(t)
			go bufio.Copy(destination, h.RoutedConnection(ctx, uploader, src, nil, nil))
			<-uploader.reading
			uploader.data <- []byte("upload")
			<-destination.writing
			// A client that does not take what the destination sent.
			downloader := stuckClient{&stubConn{info: device("device-down")}, newGate(t)}
			origin := newFeed(t, clientcontext.ClientInfo{})
			go bufio.Copy(h.RoutedConnection(ctx, downloader, src, nil, nil), origin)
			<-origin.reading
			origin.data <- []byte("download")
			<-downloader.writing

			h.now.Store(629)
			h.sweepAll()
			assert.Equal(t, []bool{false, false, false}, []bool{uploader.closed(), downloader.closed(), quiet.closed()})
			assert.Equal(t, 2, h.Stats().StalledFlows)
			assert.Zero(t, h.counted("proxy.admission.evictions", "stalled", enforce))

			for range 3 {
				h.now.Add(1)
				h.sweepAll()
			}
			assert.Equal(t, []bool{enforce, enforce}, []bool{uploader.closed(), downloader.closed()})
			assert.False(t, quiet.closed(), "ten and a half minutes without data is not a stall")
			assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "stalled", enforce), "each flow once")
			assert.Zero(t, h.counted("proxy.admission.evictions", "stalled", !enforce))
			assert.Zero(t, h.counted("proxy.admission.evictions", "idle", enforce))
			if enforce {
				assert.Zero(t, h.Stats().StalledFlows)
				assert.Equal(t, 1, h.Flows())
			} else {
				assert.Equal(t, 2, h.Stats().StalledFlows)
				assert.Equal(t, 3, h.Flows())
			}
		})
	}
}

func TestValidateHoldsTheStallTimeoutToItsMinimum(t *testing.T) {
	require.NoError(t, Limits{StallTimeoutSeconds: 30}.Validate())
	require.Error(t, Limits{StallTimeoutSeconds: 29}.Validate())
	require.Error(t, Limits{StallTimeoutSeconds: -1}.Validate())
}

// A flow that is both stalled and idle for its timeout is ended as stalled:
// that is the more telling of the two.
func TestFlowBothStalledAndIdleIsEndedAsStalled(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, IdleTimeoutSeconds: 60, StallTimeoutSeconds: 60})
	stalled := h.openStalled(device("device-a"), "203.0.113.1", 0)
	idle := h.openAt(device("device-b"), from("203.0.113.1"), 0)
	h.now.Store(60)
	h.sweepAll()
	assert.Equal(t, []bool{true, true}, closedOf(stalled, idle))
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "stalled", true))
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "idle", true))
}

func TestShedTakesStalledFlowsFirstLongestStalledFirst(t *testing.T) {
	h := newHarness(t, Limits{})
	none := clientcontext.ClientInfo{}
	// One device holds all the stalled flows.
	idleForLong := h.openAt(none, from("198.51.100.1"), 0)
	stalled := []*stubConn{
		h.openStalled(device("device-a"), "203.0.113.1", 80),
		h.openStalled(device("device-a"), "203.0.113.1", 60),
		h.openStalled(device("device-a"), "203.0.113.1", 94),
		h.openStalled(device("device-a"), "203.0.113.1", 70),
	}
	notYet := h.openStalled(device("device-a"), "203.0.113.1", 96)
	inUse := h.openAt(device("device-b"), from("203.0.113.1"), 100)
	h.now.Store(100)

	require.Equal(t, 1, h.Shed(1))
	assert.Equal(t, []bool{false, true, false, false}, closedOf(stalled...), "the longest stalled")
	require.Equal(t, 2, h.Shed(2))
	assert.Equal(t, []bool{true, true, false, true}, closedOf(stalled...))
	assert.False(t, idleForLong.closed(), "a flow idle for a hundred seconds waits for the stalled ones")
	require.Equal(t, 2, h.Shed(2))
	assert.Equal(t, []bool{true, true, true, true}, closedOf(stalled...), "all of one device's, with no half kept")
	assert.True(t, idleForLong.closed(), "then the idle ones")
	assert.Equal(t, []bool{false, false}, closedOf(notYet, inUse), "a flow stalled for four seconds is not yet one")
}

func TestReplacementOffersStalledFlowsBeforeIdleOnes(t *testing.T) {
	h := newHarness(t, Limits{})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")
	idleUnidentified := h.openAt(none, from("198.51.100.1"), 0)
	idleIdentified := h.openAt(device("device-idle"), src, 0)
	stalledLater := h.openStalled(device("device-a"), "203.0.113.1", 590)
	stalledFirst := h.openStalled(device("device-b"), "203.0.113.1", 580)
	// Stalled one way while data moves the other: in use, and yet a flow
	// whose data has nowhere to go.
	stalledInUse, conn := h.stream(none, from("198.51.100.2"))
	h.stalledAt(585, conn)
	h.activeAt(600, conn)
	h.now.Store(600)
	h.SetAdmitMode(AdmitByReplacement)

	closed := func() []bool {
		return closedOf(stalledFirst, stalledInUse, stalledLater, idleUnidentified, idleIdentified)
	}
	for i, want := range [][]bool{
		{true, false, false, false, false},
		{true, true, false, false, false},
		{true, true, true, false, false},
		{true, true, true, true, false},
		{true, true, true, true, true},
	} {
		newcomer, _ := h.stream(device(fmt.Sprintf("device-new-%d", i)), src)
		require.False(t, newcomer.closed())
		require.Equal(t, want, closed(), "newcomer %d", i)
	}
	assert.EqualValues(t, 5, h.counted("proxy.admission.evictions", "replaced", true))
}

// A flow that was stalled when the registry was scanned and has moved since
// is not given up as a stalled one.
func TestReplacementSkipsAQueuedFlowThatIsNoLongerStalled(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	under, moving := h.stream(device("device-a"), src)
	h.stalledAt(590, moving)
	stalled := h.openStalled(device("device-b"), "203.0.113.1", 595)
	h.now.Store(600)
	h.SetAdmitMode(AdmitByReplacement)
	// The scan queues both, the longer stalled first, which then comes
	// unstuck: its relay reads again.
	h.victims.fill(h.Registry, 600)
	_, err := moving.Read(make([]byte, 1))
	require.NoError(t, err)

	newcomer, _ := h.stream(device("device-new"), src)
	assert.False(t, newcomer.closed())
	assert.Equal(t, []bool{false, true}, closedOf(under, stalled))
}

func TestOwnStalledFlowIsGivenUpForANewOneLikeAnIdleOne(t *testing.T) {
	for _, mode := range []AdmitMode{AdmitByReplacement, AdmitNone} {
		h := newHarness(t, Limits{})
		none, src := clientcontext.ClientInfo{}, from("203.0.113.1")
		// The device's flows are all in use, and one of them is stalled
		// the other way. Another device's flow has been stalled for longer.
		others := h.openStalled(device("device-b"), "203.0.113.1", 500)
		inUse := h.openAt(device("device-a"), src, 600)
		ownStalled, conn := h.stream(device("device-a"), src)
		h.stalledAt(594, conn)
		h.activeAt(600, conn)
		sourceStalled, sourceConn := h.stream(none, from("198.51.100.1"))
		h.stalledAt(594, sourceConn)
		h.activeAt(600, sourceConn)
		// A third device's only flow has been stalled for three seconds.
		briefly := h.openStalled(device("device-c"), "203.0.113.1", 597)
		h.now.Store(600)
		h.SetAdmitMode(mode)

		more, _ := h.stream(device("device-a"), src)
		assert.False(t, more.closed(), "mode %d", mode)
		assert.True(t, ownStalled.closed(), "mode %d: the device's own stalled flow", mode)
		moreFromSource, _ := h.stream(none, from("198.51.100.1"))
		assert.False(t, moreFromSource.closed(), "mode %d", mode)
		assert.True(t, sourceStalled.closed(), "mode %d: a source's likewise", mode)
		assert.Equal(t, []bool{false, false}, closedOf(others, inUse), "mode %d", mode)
		assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "replaced", true), "mode %d", mode)

		// A flow stalled for less than five seconds is not given up: its
		// device is refused, or under AdmitByReplacement admitted for the
		// other device's stalled flow.
		third, _ := h.stream(device("device-c"), src)
		assert.False(t, briefly.closed(), "mode %d", mode)
		assert.Equal(t, mode == AdmitNone, third.closed(), "mode %d", mode)
		assert.Equal(t, mode == AdmitByReplacement, others.closed(), "mode %d", mode)
	}
}

// The step that takes a flow in use from a device or source holding many
// takes its stalled flow, if it has one, before any that moves.
func TestReplacementFromTheHeaviestPrefersItsStalledFlow(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	heavy := h.busyDevice("device-heavy", 40, 100)
	stuck, conn := h.stream(device("device-heavy"), src)
	h.activeAt(100, conn)
	h.SetAdmitMode(AdmitByReplacement)
	// The tick's scan finds nothing stalled or idle, and the device gives
	// its least recently active flow.
	first, _ := h.stream(device("device-new-0"), src)
	require.False(t, first.closed())
	require.Equal(t, 1, closedCount(heavy))
	require.False(t, stuck.closed())

	// One of the device's flows turns out to be stuck, in the same tick, so
	// no scan sees it.
	h.stalledAt(90, conn)
	h.activeAt(100, conn)
	second, _ := h.stream(device("device-new-1"), src)
	assert.False(t, second.closed())
	assert.True(t, stuck.closed(), "the stalled flow, though it is the most recently active")
	assert.Equal(t, 1, closedCount(heavy), "and none that moves")
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "replaced_heaviest", true))
}

// A cap ends a flow of its device, source or address for a new one. One
// that is stalled is of no use to its client, and goes before the least
// recently active.
func TestCapsEndAStalledFlowBeforeTheLeastRecentlyActive(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 3, MaxFlowsPerSource: 3})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")
	open := func(info clientcontext.ClientInfo, source string) (old, stalled, recent *stubConn) {
		old = h.openAt(info, from(source), 10)
		var conn net.Conn
		stalled, conn = h.stream(info, from(source))
		h.stalledAt(90, conn)
		h.activeAt(100, conn)
		recent = h.openAt(info, from(source), 99)
		return old, stalled, recent
	}
	deviceOld, deviceStalled, deviceRecent := open(device("device-a"), "203.0.113.1")
	sourceOld, sourceStalled, sourceRecent := open(none, "198.51.100.1")
	h.now.Store(100)

	h.stream(device("device-a"), src)
	assert.Equal(t, []bool{false, true, false}, closedOf(deviceOld, deviceStalled, deviceRecent))
	h.stream(none, from("198.51.100.1"))
	assert.Equal(t, []bool{false, true, false}, closedOf(sourceOld, sourceStalled, sourceRecent))

	// With none stalled it is the least recently active, as before.
	h.stream(device("device-a"), src)
	assert.Equal(t, []bool{true, false}, closedOf(deviceOld, deviceRecent))
}

// blockingPacketConn is a client's packet connection whose writes go through
// a gate.
type blockingPacketConn struct {
	*stubPacketConn
	*gate
}

func (c blockingPacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	defer buffer.Release()
	_, err := c.gate.Write(nil)
	return err
}

// A packet flow that the relay reads and writes through the wrapper is seen
// as stalled like a stream. The router's relay does so where it keeps a
// wrapper of its own above the registry's.
func TestPacketFlowRelayedThroughTheWrapperCanBeStalled(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, StallTimeoutSeconds: 30})
	src, ctx := from("203.0.113.1"), context.Background()
	quiet, _ := h.packet(device("device-quiet"), src)

	// A packet read from the client and not sent on.
	uploader, upload := h.packet(device("device-up"), src)
	h.now.Store(600)
	buffer := buf.New()
	defer buffer.Release()
	_, err := upload.ReadPacket(buffer)
	require.NoError(t, err)
	// A packet the client's connection does not take.
	downloader := blockingPacketConn{&stubPacketConn{info: device("device-down")}, newGate(t)}
	download := h.RoutedPacketConnection(ctx, downloader, src, nil, nil)
	go download.WritePacket(buf.As([]byte{0}), M.Socksaddr{})
	<-downloader.writing
	// A packet the client's connection took.
	delivered, deliver := h.packet(device("device-delivered"), src)
	require.NoError(t, deliver.WritePacket(buf.As([]byte{0}), M.Socksaddr{}))

	h.now.Store(630)
	h.sweepAll()
	assert.Equal(t, []bool{true, true, false, false}, []bool{uploader.closed(), downloader.closed(), delivered.closed(), quiet.closed()})
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "stalled", true))

	// A loop that reaches the wrapper itself relays through the connection
	// beneath, where the wrapper sees no read deliver and no write begin.
	under, _ := N.UnwrapCountPacketReader(upload, nil)
	assert.Same(t, uploader, under)
}

// A batch paced by the datacap throttle takes long, and reports each packet
// it sends: a write that is moving.
func TestPacedPacketBatchIsNotStalledWhileItReportsItsPackets(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, StallTimeoutSeconds: 30})
	under := &pacedBatchConn{stubPacketConn: &stubPacketConn{info: device("device-a")}, clock: &h.now, step: 20, failAt: -1}
	w, ok := bufio.CreatePacketBatchWriter(h.RoutedPacketConnection(context.Background(), under, from("203.0.113.1"), nil, nil))
	require.True(t, ok)
	buffers := make([]*buf.Buffer, 10)
	for i := range buffers {
		buffers[i] = buf.As([]byte{byte(i)})
	}
	// Ten packets twenty seconds apart, the sweep going round after each.
	require.NoError(t, N.WritePacketBatchProgress(w, buffers, make([]M.Socksaddr, len(buffers)), h.sweepAll))
	require.EqualValues(t, 200, h.now.Load())
	h.sweepAll()
	assert.False(t, under.closed())
	assert.Zero(t, h.counted("proxy.admission.evictions", "stalled", true))
}

// heldByThrottle reports whether a write to f's client is waiting on the
// datacap throttle.
func heldByThrottle(f *flow) bool {
	return f.download.Load() < 0
}

// cappedConn wraps under as the datacap tracker wraps the connection of a
// device over its data cap, on the device's throttle.
func cappedConn(under net.Conn, info clientcontext.ClientInfo, throttler *datacap.Throttler) net.Conn {
	return datacap.NewConn(datacap.ConnConfig{
		Conn:           under,
		Logger:         log.NewNOPFactory().Logger(),
		ClientInfo:     info,
		Throttler:      throttler,
		ReportInterval: time.Hour,
	})
}

// A device over its data cap has its writes held back by the datacap
// tracker, for as long as its rate makes them wait: with eight downloads on
// 16 KiB a second, half a minute for a relay buffer each. Those writes wait
// for the proxy, not for a client that does not read.
func TestWritesHeldByTheDatacapThrottleAreNotStalled(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, StallTimeoutSeconds: 30})
	src, ctx := from("203.0.113.1"), context.Background()
	info := device("device-capped")
	throttler := datacap.NewThrottler(16 << 10)
	idleDevice := h.openAt(device("device-idle"), src, 0)
	idleSource := h.openAt(clientcontext.ClientInfo{}, from("198.51.100.1"), 0)

	h.now.Store(600)
	var (
		downloads []*stubConn
		flows     []*flow
	)
	for range 8 {
		under := &stubConn{info: info}
		conn := h.RoutedConnection(ctx, cappedConn(under, info, throttler), src, nil, nil)
		t.Cleanup(func() { conn.Close() })
		downloads, flows = append(downloads, under), append(flows, &conn.(*flowConn).flow)
		go conn.Write(make([]byte, 64<<10))
	}
	require.Equal(t, 2, h.Stats().Devices, "the eight are one device's")
	require.Eventually(t, func() bool {
		for _, f := range flows {
			if !heldByThrottle(f) {
				return false
			}
		}
		return true
	}, 5*time.Second, time.Millisecond, "every write is held by the throttle")

	// However long they are held, with the sweep going round.
	for range 12 {
		h.now.Add(5)
		h.sweepAll()
		for _, f := range flows {
			require.EqualValues(t, notStalled, f.stalledSince())
		}
	}
	assert.Zero(t, closedCount(downloads), "none is ended at the stall timeout")
	assert.Zero(t, h.Stats().StalledFlows)
	assert.Zero(t, h.counted("proxy.admission.evictions", "stalled", true))

	// Nor are they given up before a flow that is idle.
	require.Equal(t, 1, h.Shed(1))
	assert.True(t, idleSource.closed())
	h.SetAdmitMode(AdmitByReplacement)
	newcomer, _ := h.stream(device("device-new"), src)
	assert.False(t, newcomer.closed())
	assert.True(t, idleDevice.closed())
	assert.Zero(t, closedCount(downloads))
}

// The client of a throttled device that stops reading is still found: its
// write does not reach the throttle.
func TestClientOfAThrottledDeviceThatStopsReadingIsStalled(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, StallTimeoutSeconds: 30})
	info := device("device-capped")
	throttler := datacap.NewThrottler(1) // one byte a second
	client := stuckClient{&stubConn{info: info}, newGate(t)}
	conn := h.RoutedConnection(context.Background(), cappedConn(client, info, throttler), from("203.0.113.1"), nil, nil)
	t.Cleanup(func() { conn.Close() })
	f := &conn.(*flowConn).flow

	// A write the client takes, and the throttle then holds.
	h.now.Store(600)
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write(make([]byte, 64<<10))
		written <- err
	}()
	<-client.writing
	client.pass <- struct{}{}
	require.Eventually(t, func() bool { return heldByThrottle(f) }, 5*time.Second, time.Millisecond)
	h.now.Store(640)
	h.sweepAll()
	require.EqualValues(t, notStalled, f.stalledSince())
	require.False(t, client.closed())

	// The throttle lets the write through, and the device stays on it.
	throttler.Disable()
	require.NoError(t, <-written)
	throttler.Enable(1 << 20)

	// The next write finds a client that does not read.
	h.now.Store(650)
	go conn.Write(make([]byte, 1024))
	<-client.writing
	assert.EqualValues(t, 650, f.stalledSince())
	h.now.Store(650 + stalledAge)
	assert.True(t, f.standing(h.now.Load()).stalled)
	h.now.Store(679)
	h.sweepAll()
	assert.False(t, client.closed())
	h.now.Store(680)
	h.sweepAll()
	assert.True(t, client.closed())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "stalled", true))
}

// A packet waits on the throttle before it is written. What it waited there
// is not time its client did not read: the stall begins when the throttle
// lets the packet go.
func TestPacketHeldByTheThrottleIsStalledOnlyFromWhenItIsLetGo(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, StallTimeoutSeconds: 30})
	info := device("device-capped")
	throttler := datacap.NewThrottler(1)
	client := blockingPacketConn{&stubPacketConn{info: info}, newGate(t)}
	capped := datacap.NewPacketConn(datacap.PacketConnConfig{
		Conn:           client,
		Logger:         log.NewNOPFactory().Logger(),
		ClientInfo:     info,
		Throttler:      throttler,
		ReportInterval: time.Hour,
	})
	conn := h.RoutedPacketConnection(context.Background(), capped, from("203.0.113.1"), nil, nil)
	t.Cleanup(func() { conn.Close() })
	f := &conn.(*flowPacketConn).flow

	h.now.Store(600)
	go conn.WritePacket(buf.As(make([]byte, 1200)), M.Socksaddr{})
	require.Eventually(t, func() bool { return heldByThrottle(f) }, 5*time.Second, time.Millisecond)
	h.now.Store(700)
	h.sweepAll()
	require.EqualValues(t, notStalled, f.stalledSince(), "a hundred seconds on the throttle")
	require.False(t, client.closed())

	// Let go, the packet meets a client that does not take it.
	throttler.Disable()
	<-client.writing
	assert.EqualValues(t, 700, f.stalledSince(), "from when the throttle let it go, not from when the write began")
	h.now.Store(729)
	h.sweepAll()
	assert.False(t, client.closed())
	h.now.Store(730)
	h.sweepAll()
	assert.True(t, client.closed())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "stalled", true))
}
