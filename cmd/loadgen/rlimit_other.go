//go:build !linux && !darwin

package main

// raiseFileLimit reports 0: this platform has no RLIMIT_NOFILE to raise.
func raiseFileLimit() (uint64, error) { return 0, nil }
