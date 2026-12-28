//go:build linux

package thp

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// The flag belongs to the process, so this changes the test binary and
// nothing else.
func TestDisableSetsTheProcessFlag(t *testing.T) {
	before, err := unix.PrctlRetInt(unix.PR_GET_THP_DISABLE, 0, 0, 0, 0)
	if errors.Is(err, unix.EINVAL) {
		t.Skip("this kernel has no per-process switch for transparent huge pages")
	}
	if err != nil {
		t.Fatalf("PR_GET_THP_DISABLE: %v", err)
	}
	if before == 1 {
		t.Log("transparent huge pages were already off for this process")
	}

	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	after, err := unix.PrctlRetInt(unix.PR_GET_THP_DISABLE, 0, 0, 0, 0)
	if err != nil {
		t.Fatalf("PR_GET_THP_DISABLE: %v", err)
	}
	if after != 1 {
		t.Fatalf("PR_GET_THP_DISABLE = %d after Disable, want 1", after)
	}
}
