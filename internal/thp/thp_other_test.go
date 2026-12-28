//go:build !linux

package thp

import "testing"

func TestDisableIsNotAnErrorWithoutHugePages(t *testing.T) {
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
}
