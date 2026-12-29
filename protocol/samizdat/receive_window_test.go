//go:build !with_low_memory

package samizdat

import "testing"

func TestReceiveBufferPerConnDefault(t *testing.T) {
	if got := maxReceiveBufferPerConn(); got != 0 {
		t.Errorf("maxReceiveBufferPerConn() = %d, want 0 (samizdat's default)", got)
	}
}
