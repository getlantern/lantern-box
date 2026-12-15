package clientcontext

import (
	"testing"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type batchConn struct {
	N.PacketConn
	batches int
}

func (c *batchConn) WritePacketBatch(buffers []*buf.Buffer, _ []M.Socksaddr) error {
	c.batches++
	buf.ReleaseMulti(buffers)
	return nil
}

// The connection only inspects reads, so batch writes pass through it to
// the conn beneath.
func TestReadPacketConnPassesBatchWrites(t *testing.T) {
	under := &batchConn{}
	w, ok := bufio.CreatePacketBatchWriter(&readPacketConn{PacketConn: under})
	require.True(t, ok, "batch writer not passed through")
	b := buf.New()
	_, err := b.Write([]byte("payload"))
	require.NoError(t, err)
	require.NoError(t, w.WritePacketBatch([]*buf.Buffer{b}, []M.Socksaddr{{}}))
	assert.Equal(t, 1, under.batches)
}
