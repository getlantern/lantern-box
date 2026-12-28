package overload

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// errUnsupported is returned by a source that cannot measure memory on this
// platform. The manager stops sampling when it sees it.
var errUnsupported = errors.New("memory budget detection is not supported on this platform")

// sample is one reading of the process's memory budget.
type sample struct {
	// container is true when a cgroup limit binds the process, false when
	// the whole host's RAM does.
	container bool
	// used is memory that cannot be reclaimed without hurting the process:
	// cgroup usage less inactive file cache, or MemTotal less MemAvailable.
	used uint64
	// limit is the cgroup limit, or the host's MemTotal.
	limit uint64
	// sock and anon are the cgroup's socket buffer and anonymous memory;
	// zero in host mode.
	sock, anon uint64
}

// source reads the memory budget. It is used from one goroutine.
type source interface {
	read() (sample, error)
	close()
}

const (
	// redetectSamples is how many samples reuse one detected limit before
	// the cgroup hierarchy is walked again, so a limit changed on a running
	// container (docker update --memory) is picked up.
	redetectSamples = 30

	// unlimitedFloor is the smallest value treated as "no limit". cgroup v1
	// reports an unset limit as the page counter's maximum (just under 2^63).
	unlimitedFloor = 1 << 62

	initialReadBuffer = 8 << 10

	// bindingMargin is the share of its limit by which another cgroup has
	// to be fuller than the one last reported to take its place. Two
	// cgroups that are level would otherwise take turns, and with them the
	// budget that every sample is measured against.
	bindingMargin = 0.01
)

// fsSource reads the budget from a proc and a cgroup filesystem. The roots are
// parameters so tests can point it at fixture trees.
//
// Between detections it holds the files it samples open and reads them with
// pread into one reused buffer, so a sample allocates nothing.
type fsSource struct {
	procRoot   string
	cgroupRoot string

	detected    bool
	sinceDetect int

	// cgroups are the process's own cgroup and its ancestors that have a
	// limit which can bind, nearest first; none in host mode. Every one of
	// them is read on every sample, and the fullest is reported, unless
	// the one last reported is within bindingMargin of it: a limit applies
	// to the whole subtree under it, so which one the process runs into
	// first changes with what its siblings use. binding is the index of
	// the one last reported, -1 when there is none; bindingDir names it,
	// so that it keeps its place when the hierarchy is walked again.
	cgroups    []limitedCgroup
	v1         bool
	binding    int
	bindingDir string
	meminfo    *os.File

	buf []byte
}

// limitedCgroup is a cgroup with a memory limit that can bind.
type limitedCgroup struct {
	dir   string
	limit uint64
	usage *os.File // memory.current or memory.usage_in_bytes
	stat  *os.File // memory.stat
}

func newFSSource(procRoot, cgroupRoot string) *fsSource {
	return &fsSource{
		procRoot:   procRoot,
		cgroupRoot: cgroupRoot,
		buf:        make([]byte, initialReadBuffer),
	}
}

func (s *fsSource) read() (sample, error) {
	if !s.detected || s.sinceDetect >= redetectSamples {
		if err := s.detect(); err != nil {
			s.close()
			return sample{}, err
		}
	}
	s.sinceDetect++
	var (
		smp sample
		err error
	)
	if len(s.cgroups) > 0 {
		smp, err = s.readCgroups()
	} else {
		smp, err = s.readHost()
	}
	if err != nil {
		// The files may belong to a cgroup that no longer exists; start
		// over on the next sample.
		s.close()
		return sample{}, err
	}
	return smp, nil
}

func (s *fsSource) close() {
	for i := range s.cgroups {
		for _, f := range [...]*os.File{s.cgroups[i].usage, s.cgroups[i].stat} {
			if f != nil {
				f.Close()
			}
		}
	}
	s.cgroups = s.cgroups[:0]
	if s.meminfo != nil {
		s.meminfo.Close()
		s.meminfo = nil
	}
	s.detected = false
}

// detect finds the limits that can bind the process and opens the files a
// sample reads.
func (s *fsSource) detect() error {
	s.close()

	meminfo, err := os.Open(filepath.Join(s.procRoot, "meminfo"))
	if err != nil {
		return err
	}
	s.meminfo = meminfo
	memTotal, _, err := s.readMeminfo()
	if err != nil {
		return err
	}

	h, err := s.findLimitedCgroups(memTotal)
	if err != nil {
		return err
	}
	for i := range s.cgroups {
		c := &s.cgroups[i]
		if c.usage, err = os.Open(filepath.Join(c.dir, h.usage)); err != nil {
			return err
		}
		if c.stat, err = os.Open(filepath.Join(c.dir, "memory.stat")); err != nil {
			return err
		}
	}
	s.v1, s.binding = h.v1, -1
	for i := range s.cgroups {
		if s.cgroups[i].dir == s.bindingDir {
			s.binding = i
		}
	}
	s.detected = true
	s.sinceDetect = 0
	return nil
}

// hierarchy names the memory controller's files in one cgroup version.
type hierarchy struct {
	v1                         bool
	limit, usage, inactiveFile string
}

var (
	cgroupV2 = hierarchy{limit: "memory.max", usage: "memory.current", inactiveFile: "inactive_file"}
	cgroupV1 = hierarchy{v1: true, limit: "memory.limit_in_bytes", usage: "memory.usage_in_bytes", inactiveFile: "total_inactive_file"}
)

// findLimitedCgroups fills s.cgroups with the process's own cgroup and every
// ancestor that has a limit below memTotal (one at or above physical RAM
// never binds; the host does), and returns the hierarchy they are in. It
// tries the v2 hierarchy first and the v1 memory controller when v2 has no
// such limit, and leaves s.cgroups empty when no cgroup limits the process.
//
// Only a missing file or directory counts as "no limit here". Anything else
// that keeps a limit from being read is an error, so that a failure does not
// pass for a process that is free to use the whole host.
func (s *fsSource) findLimitedCgroups(memTotal uint64) (hierarchy, error) {
	data, err := os.ReadFile(filepath.Join(s.procRoot, "self", "cgroup"))
	if errors.Is(err, fs.ErrNotExist) {
		return hierarchy{}, nil
	}
	if err != nil {
		return hierarchy{}, err
	}
	var v2Path, v1Path string
	var hasV2, hasV1 bool
	for line := range strings.Lines(string(data)) {
		// hierarchy-ID:controller-list:cgroup-path
		parts := strings.SplitN(strings.TrimRight(line, "\n"), ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			v2Path, hasV2 = parts[2], true
		case hasController(parts[1], "memory"):
			v1Path, hasV1 = parts[2], true
		}
	}
	if hasV2 {
		s.cgroups, err = limitedCgroups(s.cgroups, s.cgroupRoot, v2Path, cgroupV2.limit, memTotal)
		if err != nil || len(s.cgroups) > 0 {
			return cgroupV2, err
		}
	}
	if hasV1 {
		s.cgroups, err = limitedCgroups(s.cgroups, filepath.Join(s.cgroupRoot, "memory"), v1Path, cgroupV1.limit, memTotal)
		return cgroupV1, err
	}
	return hierarchy{}, nil
}

func hasController(list, name string) bool {
	for c := range strings.SplitSeq(list, ",") {
		if c == name {
			return true
		}
	}
	return false
}

// limitedCgroups appends to limited the cgroups with a limit below memTotal
// in file, from the cgroup rel under base up to base, nearest first.
// Directories that do not exist are skipped: in a container without a cgroup
// namespace the path from /proc/self/cgroup is the host's, while the mount
// shows only the container's own subtree; and the root cgroup has no limit
// file.
func limitedCgroups(limited []limitedCgroup, base, rel, file string, memTotal uint64) ([]limitedCgroup, error) {
	rel = path.Clean("/" + rel)
	for {
		dir := filepath.Join(base, filepath.FromSlash(rel))
		name := filepath.Join(dir, file)
		data, err := os.ReadFile(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			limit, finite, err := parseLimit(data)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if finite && limit < memTotal {
				limited = append(limited, limitedCgroup{dir: dir, limit: limit})
			}
		}
		if rel == "/" {
			return limited, nil
		}
		rel = path.Dir(rel)
	}
}

// parseLimit reads a cgroup memory limit. It is not finite when it says "max"
// (v2) or holds the page counter's maximum (v1); anything that is neither
// that nor a number is an error.
func parseLimit(data []byte) (limit uint64, finite bool, err error) {
	text := string(bytes.TrimSpace(data))
	if text == "max" {
		return 0, false, nil
	}
	limit, err = strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("not a memory limit: %q", text)
	}
	return limit, limit < unlimitedFloor, nil
}

// readCgroups samples every limited cgroup and returns the reading of the one
// with the largest share of its limit in use. The one reported last keeps its
// place unless another is fuller by more than bindingMargin.
func (s *fsSource) readCgroups() (sample, error) {
	var (
		fullest, held           sample
		fullestShare, heldShare float64
		fullestIndex            = -1
	)
	for i := range s.cgroups {
		smp, err := s.readCgroup(&s.cgroups[i])
		if err != nil {
			return sample{}, err
		}
		share := float64(smp.used) / float64(smp.limit)
		if fullestIndex < 0 || share > fullestShare {
			fullest, fullestShare, fullestIndex = smp, share, i
		}
		if i == s.binding {
			held, heldShare = smp, share
		}
	}
	if s.binding >= 0 && fullestShare <= heldShare+bindingMargin {
		return held, nil
	}
	s.binding, s.bindingDir = fullestIndex, s.cgroups[fullestIndex].dir
	return fullest, nil
}

func (s *fsSource) readCgroup(c *limitedCgroup) (sample, error) {
	data, err := s.readAll(c.usage)
	if err != nil {
		return sample{}, err
	}
	usage, ok := parseUint(data)
	if !ok {
		return sample{}, fmt.Errorf("%s: no value", c.usage.Name())
	}
	if data, err = s.readAll(c.stat); err != nil {
		return sample{}, err
	}
	smp := sample{container: true, limit: c.limit}
	var inactiveFile uint64
	if s.v1 {
		// The total_ fields include child cgroups, as usage_in_bytes does.
		// v1 does not account socket buffers separately.
		inactiveFile, _ = statField(data, cgroupV1.inactiveFile)
		smp.anon, _ = statField(data, "total_rss")
	} else {
		inactiveFile, _ = statField(data, cgroupV2.inactiveFile)
		smp.anon, _ = statField(data, "anon")
		smp.sock, _ = statField(data, "sock")
	}
	if inactiveFile < usage {
		smp.used = usage - inactiveFile
	}
	return smp, nil
}

func (s *fsSource) readHost() (sample, error) {
	total, available, err := s.readMeminfo()
	if err != nil {
		return sample{}, err
	}
	smp := sample{limit: total}
	if available < total {
		smp.used = total - available
	}
	return smp, nil
}

// readMeminfo returns MemTotal and MemAvailable in bytes.
func (s *fsSource) readMeminfo() (total, available uint64, err error) {
	data, err := s.readAll(s.meminfo)
	if err != nil {
		return 0, 0, err
	}
	total, okTotal := statField(data, "MemTotal")
	available, okAvailable := statField(data, "MemAvailable")
	if !okTotal || !okAvailable || total == 0 || total > math.MaxUint64>>10 {
		return 0, 0, fmt.Errorf("%s: MemTotal or MemAvailable missing", s.meminfo.Name())
	}
	// meminfo reports kB.
	return total << 10, min(available, total) << 10, nil
}

// readAll reads the whole of f from offset zero into the reused buffer. The
// returned slice is valid until the next call.
func (s *fsSource) readAll(f *os.File) ([]byte, error) {
	for {
		n := 0
		for n < len(s.buf) {
			k, err := f.ReadAt(s.buf[n:], int64(n))
			n += k
			if err == io.EOF {
				return s.buf[:n], nil
			}
			if err != nil {
				return nil, err
			}
		}
		// The file may be longer than the buffer.
		s.buf = make([]byte, 2*len(s.buf))
	}
}

// statField returns the number that follows key at the start of a line, in
// the "key value" form of memory.stat or the "key:   value kB" form of
// meminfo. It does not allocate.
func statField(data []byte, key string) (uint64, bool) {
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		if len(line) > len(key) && string(line[:len(key)]) == key {
			if c := line[len(key)]; c == ' ' || c == ':' || c == '\t' {
				return parseUint(line[len(key)+1:])
			}
		}
	}
	return 0, false
}

// parseUint parses the decimal number at the start of data, after any blanks.
// It reports false when there is none ("max") or it overflows.
func parseUint(data []byte) (uint64, bool) {
	i := 0
	for i < len(data) && (data[i] == ' ' || data[i] == '\t') {
		i++
	}
	start := i
	var v uint64
	for ; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		d := uint64(data[i] - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, i > start
}
