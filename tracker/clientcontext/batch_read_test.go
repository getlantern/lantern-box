package clientcontext

import (
	"io"
	"testing"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queueConn is a packet conn whose reads come from bursts queued in
// advance: ReadPacket takes one packet, a batch read the rest of a burst.
type queueConn struct {
	N.PacketConn
	bursts [][]string
}

func (c *queueConn) pop() (string, bool) {
	for len(c.bursts) > 0 && len(c.bursts[0]) == 0 {
		c.bursts = c.bursts[1:]
	}
	if len(c.bursts) == 0 {
		return "", false
	}
	p := c.bursts[0][0]
	c.bursts[0] = c.bursts[0][1:]
	return p, true
}

func (c *queueConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	p, ok := c.pop()
	if !ok {
		return M.Socksaddr{}, io.EOF
	}
	_, err := buffer.WriteString(p)
	return M.ParseSocksaddr("1.2.3.4:443"), err
}

func (c *queueConn) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	return &queueReader{c}, true
}

type queueReader struct{ c *queueConn }

func (r *queueReader) InitializeReadWaiter(N.ReadWaitOptions) bool { return false }

func (r *queueReader) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	p, ok := r.c.pop()
	if !ok {
		return nil, nil, io.EOF
	}
	var bufs []*buf.Buffer
	var dests []M.Socksaddr
	for {
		b := buf.New()
		_, _ = b.WriteString(p)
		bufs = append(bufs, b)
		dests = append(dests, M.ParseSocksaddr("1.2.3.4:443"))
		if len(r.c.bursts[0]) == 0 {
			return bufs, dests, nil
		}
		p, _ = r.c.pop()
	}
}

func readAllBatched(t *testing.T, conn N.PacketReader) (packets []string, batches int) {
	t.Helper()
	r, ok := bufio.CreatePacketBatchReadWaiter(conn)
	require.True(t, ok, "batch reader not passed through")
	r.InitializeReadWaiter(N.ReadWaitOptions{})
	for {
		bufs, dests, err := r.WaitReadPackets()
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			return packets, batches
		}
		require.Len(t, dests, len(bufs))
		batches++
		for _, b := range bufs {
			packets = append(packets, string(b.Bytes()))
		}
		buf.ReleaseMulti(bufs)
	}
}

func readAllSingly(t *testing.T, conn N.PacketReader) (packets []string) {
	t.Helper()
	for {
		b := buf.New()
		_, err := conn.ReadPacket(b)
		if err != nil {
			b.Release()
			require.ErrorIs(t, err, io.EOF)
			return packets
		}
		packets = append(packets, string(b.Bytes()))
		b.Release()
	}
}

func newRead(t *testing.T, bursts [][]string) *readPacketConn {
	t.Helper()
	c := &readPacketConn{PacketConn: &queueConn{bursts: bursts}}
	info, err := c.readInfo()
	require.NoError(t, err)
	c.info = info
	return c
}

// A flow whose first datagram is client info is read in batches after it,
// the same packets as ReadPacket reads, with client-info datagrams that
// arrive later dropped from their batch.
func TestReadPacketConnBatchReadAfterInfo(t *testing.T) {
	bursts := func() [][]string {
		return [][]string{
			{clientInfoPrefix + `{"DeviceID":"d1"}`},
			{"a", "b", clientInfoPrefix + `{"DeviceID":"d2"}`, "c"},
			{legacyClientInfoPrefix + "{}"},
			{"d"},
		}
	}
	single := newRead(t, bursts())
	batched := newRead(t, bursts())
	info, ok := batched.ClientInfo()
	require.True(t, ok)
	assert.Equal(t, "d1", info.DeviceID)

	want := readAllSingly(t, single)
	got, batches := readAllBatched(t, batched)
	assert.Equal(t, []string{"a", "b", "c", "d"}, want)
	assert.Equal(t, want, got)
	assert.Equal(t, 2, batches, "a batch of nothing but client info was handed out")
}

// A flow without client info has its first datagram, read to look for it,
// returned first by a batch read, as ReadPacket returns it.
func TestReadPacketConnBatchReadReplaysFirstPacket(t *testing.T) {
	bursts := func() [][]string { return [][]string{{"first"}, {"a", "b"}, {"c"}} }
	single := newRead(t, bursts())
	batched := newRead(t, bursts())
	_, ok := batched.ClientInfo()
	require.False(t, ok)

	want := readAllSingly(t, single)
	got, batches := readAllBatched(t, batched)
	assert.Equal(t, []string{"first", "a", "b", "c"}, want)
	assert.Equal(t, want, got)
	assert.Equal(t, 3, batches)
}

// The replayed first datagram comes back with the headroom the copy loop
// asked for, front and rear, whether or not its cached buffer had room.
func TestReadPacketConnBatchReadReplayHeadroom(t *testing.T) {
	for _, options := range []N.ReadWaitOptions{
		{RearHeadroom: 16},
		{FrontHeadroom: 32, RearHeadroom: 16},
		{FrontHeadroom: 32, RearHeadroom: buf.BufferSize},
	} {
		c := newRead(t, [][]string{{"first"}, {"a"}})
		r, ok := bufio.CreatePacketBatchReadWaiter(c)
		require.True(t, ok)
		r.InitializeReadWaiter(options)
		bufs, _, err := r.WaitReadPackets()
		require.NoError(t, err)
		require.Len(t, bufs, 1)
		assert.Equal(t, "first", string(bufs[0].Bytes()))
		assert.GreaterOrEqual(t, bufs[0].Start(), options.FrontHeadroom)
		assert.GreaterOrEqual(t, bufs[0].FreeLen(), options.RearHeadroom)
		buf.ReleaseMulti(bufs)
	}
}

// Creating a batch reader takes nothing: a copy loop that creates one and
// then reads packet by packet still gets the first datagram first.
func TestReadPacketConnBatchReaderUnusedKeepsFirstPacket(t *testing.T) {
	c := newRead(t, [][]string{{"first"}, {"a"}})
	_, ok := bufio.CreatePacketBatchReadWaiter(c)
	require.True(t, ok)
	assert.Equal(t, []string{"first", "a"}, readAllSingly(t, c))
}

// Through sing's copy loop, a flow is relayed in batches, its first datagram
// first.
func TestReadPacketConnBatchReadThroughCopyLoop(t *testing.T) {
	c := newRead(t, [][]string{{"first"}, {"a", "b"}, {"c"}})
	dst := &recordingBatchConn{}
	_, err := bufio.CopyPacket(dst, c)
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, []string{"first", "a", "b", "c"}, dst.packets)
	assert.Equal(t, 3, dst.batches)
}

type recordingBatchConn struct {
	N.PacketConn
	packets []string
	batches int
}

func (c *recordingBatchConn) WritePacketBatch(buffers []*buf.Buffer, _ []M.Socksaddr) error {
	c.batches++
	for _, b := range buffers {
		c.packets = append(c.packets, string(b.Bytes()))
	}
	buf.ReleaseMulti(buffers)
	return nil
}
