package readwait

import (
	"bytes"
	"io"
	"testing"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

// recordSource is a connection wrapper as the trackers have them: a reader
// with no read waiter of its own that returns a Waiter from CreateReadWaiter.
// Each Read returns what is left of the current record, as a record-oriented
// stream does, and notes the size of the buffer it was given.
type recordSource struct {
	records [][]byte
	offered []int
}

func (s *recordSource) Read(b []byte) (int, error) {
	s.offered = append(s.offered, len(b))
	if len(s.records) == 0 {
		return 0, io.EOF
	}
	n := copy(b, s.records[0])
	if s.records[0] = s.records[0][n:]; len(s.records[0]) == 0 {
		s.records = s.records[1:]
	}
	return n, nil
}

func (s *recordSource) CreateReadWaiter() (N.ReadWaiter, bool) {
	return New(s), true
}

// framingWriter is a destination that frames each buffer in place, as the
// proxy protocols' writers do, so it needs the headroom it declares.
type framingWriter struct {
	front, rear int
	payload     bytes.Buffer
	writes      int
}

func (w *framingWriter) Write(b []byte) (int, error) { return w.payload.Write(b) }
func (w *framingWriter) FrontHeadroom() int          { return w.front }
func (w *framingWriter) RearHeadroom() int           { return w.rear }

func (w *framingWriter) WriteBuffer(buffer *buf.Buffer) error {
	defer buffer.Release()
	w.writes++
	w.payload.Write(buffer.Bytes())
	// Both panic when the buffer lacks the room.
	buffer.ExtendHeader(w.front)
	buffer.Extend(w.rear)
	return nil
}

func record(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = seed + byte(i)
	}
	return b
}

// relay copies records through sing's copy loop to destination, checks that
// they arrive whole, and returns the buffer size each read was offered.
func relay(t *testing.T, destination *framingWriter, records ...[]byte) (offered []int) {
	t.Helper()
	source := &recordSource{}
	var want []byte
	for _, r := range records {
		source.records = append(source.records, bytes.Clone(r))
		want = append(want, r...)
	}
	n, err := bufio.Copy(destination, source)
	require.NoError(t, err)
	require.Equal(t, int64(len(want)), n)
	require.Equal(t, want, destination.payload.Bytes())
	return source.offered
}

// The buffer a read blocks with is a quiet one after the connection's small
// opening and after two small reads in a row, and the relay loop's own after
// anything else, with or without headroom for the destination's framing.
func TestQuietBufferFollowsSmallReads(t *testing.T) {
	for _, headroom := range []struct{ front, rear int }{{0, 0}, {24, 16}} {
		destination := &framingWriter{front: headroom.front, rear: headroom.rear}
		offered := relay(t, destination,
			record(1, 1),      // the opening byte: quiet after it
			record(10_000, 2), // fills the quiet buffer; the rest takes a second read
			record(100, 3),    // one small read after a large one: not quiet yet
			record(3, 4),      // the second: quiet
		)

		quiet := quietSize - headroom.front - headroom.rear
		full := func(size int) bool { return size > quietSize }
		// One read per record, a second for the record that did not fit, and
		// the read that ends the stream.
		require.Len(t, offered, 6, "reads: %v", offered)
		require.True(t, full(offered[0]), "first read: %v", offered)
		require.Equal(t, quiet, offered[1], "after a small opening: %v", offered)
		require.True(t, full(offered[2]), "after a read filled the quiet buffer: %v", offered)
		require.True(t, full(offered[3]), "after a large read: %v", offered)
		require.True(t, full(offered[4]), "after one small read: %v", offered)
		require.Equal(t, quiet, offered[5], "after two small reads: %v", offered)
	}
}

// Messages larger than a quiet buffer that follow quiet traffic cost one
// extra write to the destination for the first of them, not one for each.
func TestMessagesAfterQuietAreNotSplit(t *testing.T) {
	for _, size := range []int{quietSize + 1, 5000, 2 * quietSize, 16384} {
		records := [][]byte{record(1, 1)}
		for i := range 100 {
			records = append(records, record(size, byte(i)))
		}
		destination := &framingWriter{}
		relay(t, destination, records...)
		require.Equal(t, len(records)+1, destination.writes, "messages of %d bytes", size)
	}
}

// A tunnel that carries TLS delivers each full inner record as a 16,384-byte
// record and a 22-byte one. Each reaches the destination in one write.
func TestSmallTrailingRecordsDoNotSplitLargeOnes(t *testing.T) {
	var records [][]byte
	for i := range 100 {
		records = append(records, record(16384, byte(i)), record(22, byte(i)))
	}
	destination := &framingWriter{}
	relay(t, destination, records...)
	require.Equal(t, len(records), destination.writes)
}
