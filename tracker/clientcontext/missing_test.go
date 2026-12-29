package clientcontext

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"

	lAdapter "github.com/getlantern/lantern-box/adapter"
)

func TestMissingReasonStream(t *testing.T) {
	timeout := scriptedRead{err: os.ErrDeadlineExceeded}
	tests := []struct {
		name  string
		reads []scriptedRead
		want  string
	}{
		{name: "no frame", reads: []scriptedRead{{data: testRequest}}, want: MissingNoFrame},
		{name: "empty info", reads: []scriptedRead{{data: clientInfoPrefix + "{}"}}, want: MissingEmpty},
		{name: "silent", reads: []scriptedRead{timeout}, want: MissingTimeout},
		{name: "partial marker", reads: []scriptedRead{{data: "CLIENT"}, timeout, timeout}, want: MissingTimeout},
		{name: "malformed", reads: []scriptedRead{{data: clientInfoPrefix + "{bad"}}, want: MissingOther},
		{name: "closed", want: MissingOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newScriptedReadConn(tt.reads...)
			_, _ = c.readInfo()
			assert.Equal(t, tt.want, MissingReason(lAdapter.NewTaggedConn(c, "wrapped")))
		})
	}
}

func TestMissingReasonPacket(t *testing.T) {
	tests := []struct {
		name    string
		packets []string
		want    string
	}{
		{name: "no frame", packets: []string{"datagram"}, want: MissingNoFrame},
		{name: "empty info", packets: []string{clientInfoPrefix + "{}"}, want: MissingEmpty},
		{name: "malformed", packets: []string{clientInfoPrefix + "{bad"}, want: MissingOther},
		{name: "closed", want: MissingOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &readPacketConn{PacketConn: &stubPacketConn{packets: tt.packets}}
			_, _ = c.readInfo()
			assert.Equal(t, tt.want, MissingReason(c))
		})
	}
}

func TestMissingReasonUntrackedConn(t *testing.T) {
	assert.Equal(t, MissingOther, MissingReason(&scriptedConn{}))
}

func TestOnLateFrameStream(t *testing.T) {
	timeout := scriptedRead{err: os.ErrDeadlineExceeded}
	tests := []struct {
		name  string
		reads []scriptedRead
		want  int
	}{
		{name: "late frame", reads: []scriptedRead{timeout, {data: clientInfoPrefix + testInfoJSON + testRequest}}, want: 1},
		{name: "late ordinary traffic", reads: []scriptedRead{timeout, {data: testRequest}}},
		{name: "no frame", reads: []scriptedRead{{data: testRequest}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newScriptedReadConn(tt.reads...)
			_, _ = c.readInfo()
			var calls int
			OnLateFrame(lAdapter.NewTaggedConn(c, "wrapped"), func() { calls++ })
			assert.Equal(t, testRequest, readRetryingTimeouts(t, c))
			assert.Equal(t, tt.want, calls)
		})
	}
}

func TestOnLateFramePacketCalledOncePerFlow(t *testing.T) {
	bursts := func() [][]string {
		frame := clientInfoPrefix + testInfoJSON
		return [][]string{{"first"}, {"a", frame, "b", frame}, {frame}, {"c"}}
	}
	want := []string{"first", "a", "b", "c"}

	t.Run("single", func(t *testing.T) {
		c := newRead(t, bursts())
		var calls int
		OnLateFrame(c, func() { calls++ })
		assert.Equal(t, want, readAllSingly(t, c))
		assert.Equal(t, 1, calls)
	})
	t.Run("batched", func(t *testing.T) {
		c := newRead(t, bursts())
		var calls int
		OnLateFrame(c, func() { calls++ })
		got, _ := readAllBatched(t, c)
		assert.Equal(t, want, got)
		assert.Equal(t, 1, calls)
	})
}
