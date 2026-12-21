//go:build with_low_memory

package samizdat

import "testing"

func TestReceiveBufferPerConnLowMemory(t *testing.T) {
	if got := maxReceiveBufferPerConn(); got != 4<<20 {
		t.Errorf("maxReceiveBufferPerConn() = %d, want %d", got, 4<<20)
	}
}
