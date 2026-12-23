//go:build unix

package main

import (
	"os/signal"
	"syscall"
)

// ignoreSIGPIPE makes a write to a closed stdout fail with EPIPE, which
// the command reports and exits 3 on, instead of killing it by signal.
func ignoreSIGPIPE() { signal.Ignore(syscall.SIGPIPE) }
