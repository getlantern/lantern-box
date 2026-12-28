package main

import "golang.org/x/sys/unix"

// fileLimitCeiling caps hard at kern.maxfilesperproc: macOS reports an
// unlimited hard limit and rejects a soft limit above that sysctl.
func fileLimitCeiling(hard uint64) uint64 {
	perProc, err := unix.SysctlUint32("kern.maxfilesperproc")
	if err != nil || uint64(perProc) >= hard {
		return hard
	}
	return uint64(perProc)
}
