//go:build linux

package overload

func newSystemSource() source {
	return newFSSource("/proc", "/sys/fs/cgroup")
}
