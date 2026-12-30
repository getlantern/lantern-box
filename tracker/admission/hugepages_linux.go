package admission

import "golang.org/x/sys/unix"

// disableHugePages stops the kernel from backing this process with transparent
// huge pages, from now on. With them, memory the Go runtime releases stays in
// partly used huge pages and the host does not get it back: a proxy whose
// clients have left still measures full, and its door stays closed.
func disableHugePages() error {
	return unix.Prctl(unix.PR_SET_THP_DISABLE, 1, 0, 0, 0)
}
