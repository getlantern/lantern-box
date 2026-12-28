//go:build linux

// Package thp turns transparent huge pages off for the process.
//
// A proxy's heap grows and shrinks with its flows. With huge pages on, the
// memory the Go runtime releases after a burst stays in partially mapped
// huge pages that the kernel frees only under reclaim, and khugepaged later
// collapses released ranges back into huge pages. Either way the host's
// available memory does not rise when the heap falls, so a proxy that shed
// load still looks full.
package thp

import "golang.org/x/sys/unix"

// Disable stops the kernel from backing this process's memory with huge
// pages, for mappings faulted in from now on. Call it before the heap grows.
func Disable() error {
	return unix.Prctl(unix.PR_SET_THP_DISABLE, 1, 0, 0, 0)
}
