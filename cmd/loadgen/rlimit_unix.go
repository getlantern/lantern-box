//go:build linux || darwin

package main

import "golang.org/x/sys/unix"

// raiseFileLimit raises the soft RLIMIT_NOFILE to the hard limit and returns
// the limit now in effect.
func raiseFileLimit() (uint64, error) {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		return 0, err
	}
	want := fileLimitCeiling(limit.Max)
	if limit.Cur >= want {
		return limit.Cur, nil
	}
	limit.Cur = want
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		return 0, err
	}
	return limit.Cur, nil
}
