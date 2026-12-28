package overload

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixtureSource(name string) *fsSource {
	return newFSSource(filepath.Join("testdata", name, "proc"), filepath.Join("testdata", name, "cgroup"))
}

func TestFSSourceRead(t *testing.T) {
	tests := []struct {
		fixture string
		want    sample
	}{
		{
			// The process's own cgroup carries the limit.
			fixture: "v2",
			want: sample{
				container: true,
				limit:     1073741824,
				used:      524288000 - 100000000,
				sock:      50000000,
				anon:      300000000,
			},
		},
		{
			// Own cgroup is "max"; the parent's limit and the parent's
			// usage are what count.
			fixture: "v2-ancestor",
			want: sample{
				container: true,
				limit:     2147483648,
				used:      900000000 - 200000000,
				sock:      40000000,
				anon:      600000000,
			},
		},
		{
			// In a cgroup namespace the mount root is the container's cgroup.
			fixture: "v2-namespaced",
			want: sample{
				container: true,
				limit:     536870912,
				used:      200000000 - 20000000,
				sock:      7000000,
				anon:      150000000,
			},
		},
		{
			// v1 uses the hierarchical total_ fields, not the cgroup-local
			// ones of the same name.
			fixture: "v1",
			want: sample{
				container: true,
				limit:     1073741824,
				used:      700000000 - 250000000,
				anon:      380000000,
			},
		},
		{
			// No finite limit: MemTotal - MemAvailable, in bytes.
			fixture: "host",
			want: sample{
				limit: 1000000 << 10,
				used:  (1000000 - 250000) << 10,
			},
		},
		{
			// A cgroup limit above physical RAM never binds.
			fixture: "v2-loose",
			want: sample{
				limit: 1000000 << 10,
				used:  (1000000 - 400000) << 10,
			},
		},
		{
			// Own cgroup limited to 4 GiB and 21% full, its parent to
			// 1 GiB and 93% full: the parent is what kills, and its limit,
			// usage and statistics are what count.
			fixture: "v2-parent-binds",
			want: sample{
				container: true,
				limit:     1073741824,
				used:      1016147200 - 20000000,
				sock:      30000000,
				anon:      900000000,
			},
		},
		{
			// Own cgroup limited to 1 GiB and 83% full, its parent to
			// 2 GiB and 54% full: the process's own.
			fixture: "v2-child-binds",
			want: sample{
				container: true,
				limit:     1073741824,
				used:      900000000 - 10000000,
				sock:      25000000,
				anon:      850000000,
			},
		},
		{
			// The same nesting as v2-parent-binds in the v1 hierarchy.
			fixture: "v1-parent-binds",
			want: sample{
				container: true,
				limit:     1073741824,
				used:      1016147200 - 20000000,
				anon:      900000000,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			src := fixtureSource(tt.fixture)
			defer src.close()
			got, err := src.read()
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFSSourceMissingProc(t *testing.T) {
	src := newFSSource(filepath.Join(t.TempDir(), "proc"), t.TempDir())
	_, err := src.read()
	require.Error(t, err)
	assert.NotErrorIs(t, err, errUnsupported, "a transient failure must not make the manager idle for good")
}

// copyFixture copies a fixture tree to a temp dir so a test can rewrite it.
func copyFixture(t *testing.T, name string) (procRoot, cgroupRoot string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join("testdata", name))))
	return filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup")
}

// A limit that cannot be read is not the same as no limit: taking it for one
// would swap a container's budget for the host's, several times its size, and
// let the ladder drop its level under pressure.
func TestFSSourceFailedRedetectionIsAnError(t *testing.T) {
	breaks := map[string]func(t *testing.T, limitFile string) (restore func()){
		"a limit that is not one": func(t *testing.T, limitFile string) func() {
			require.NoError(t, os.WriteFile(limitFile, []byte("1073741824 bytes\n"), 0o644))
			return func() { require.NoError(t, os.WriteFile(limitFile, []byte("1073741824\n"), 0o644)) }
		},
		"an empty limit file": func(t *testing.T, limitFile string) func() {
			require.NoError(t, os.WriteFile(limitFile, nil, 0o644))
			return func() { require.NoError(t, os.WriteFile(limitFile, []byte("1073741824\n"), 0o644)) }
		},
		"a limit file that cannot be read": func(t *testing.T, limitFile string) func() {
			if os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			require.NoError(t, os.Chmod(limitFile, 0))
			return func() { require.NoError(t, os.Chmod(limitFile, 0o644)) }
		},
	}
	for name, breakIt := range breaks {
		t.Run(name, func(t *testing.T) {
			procRoot, cgroupRoot := copyFixture(t, "v2")
			limitFile := filepath.Join(cgroupRoot, "system.slice", "docker-abc.scope", "memory.max")
			src := newFSSource(procRoot, cgroupRoot)
			defer src.close()

			good, err := src.read()
			require.NoError(t, err)
			require.True(t, good.container)

			// The samples up to the next detection do not look at the limit.
			restore := breakIt(t, limitFile)
			for range redetectSamples - 1 {
				got, err := src.read()
				require.NoError(t, err)
				require.Equal(t, good, got)
			}
			for range 3 {
				got, err := src.read()
				require.Error(t, err, "not the host's budget: %+v", got)
				assert.NotErrorIs(t, err, errUnsupported)
			}

			restore()
			got, err := src.read()
			require.NoError(t, err)
			assert.Equal(t, good, got)
		})
	}

	t.Run("a cgroup directory that is not there is still no limit", func(t *testing.T) {
		procRoot, cgroupRoot := copyFixture(t, "v2")
		require.NoError(t, os.RemoveAll(filepath.Join(cgroupRoot, "system.slice")))
		src := newFSSource(procRoot, cgroupRoot)
		defer src.close()
		got, err := src.read()
		require.NoError(t, err)
		assert.False(t, got.container)
	})
}

// Which of two limited cgroups binds is decided on every sample, not at
// detection: a child can fill to its limit, or a sibling fill the parent,
// long before the hierarchy is walked again.
func TestFSSourceReportsTheFullestCgroupOnEverySample(t *testing.T) {
	const childLimit, parentLimit = 1 << 30, 2 << 30
	procRoot, cgroupRoot := copyFixture(t, "v2-child-binds")
	parent := filepath.Join(cgroupRoot, "pods.slice")
	child := filepath.Join(parent, "proxy.scope")
	src := newFSSource(procRoot, cgroupRoot)
	defer src.close()

	// fill sets what each cgroup has in use, as a share of its limit; the
	// fixture's inactive file cache (10 and 50 MB) comes on top.
	fill := func(childShare, parentShare float64) {
		write := func(dir string, used float64, inactive uint64) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.current"), fmt.Appendf(nil, "%d\n", uint64(used)+inactive), 0o644))
		}
		write(child, childShare*childLimit, 10_000_000)
		write(parent, parentShare*parentLimit, 50_000_000)
	}
	read := func() sample {
		got, err := src.read()
		require.NoError(t, err)
		return got
	}
	share := func(s sample) float64 { return float64(s.used) / float64(s.limit) }

	fill(0.60, 0.65)
	got := read()
	require.Equal(t, uint64(parentLimit), got.limit, "the parent is the fuller")
	require.InDelta(t, 0.65, share(got), 1e-6)

	// The child fills to its limit while the parent reads 75%: the very
	// next sample says so, 28 samples before the next detection.
	fill(0.99, 0.75)
	got = read()
	assert.Equal(t, uint64(childLimit), got.limit)
	assert.InDelta(t, 0.99, share(got), 1e-6)
	assert.Equal(t, uint64(25000000), got.sock, "with the child's own statistics")

	// And back, when a sibling fills the parent.
	fill(0.60, 0.97)
	got = read()
	assert.Equal(t, uint64(parentLimit), got.limit)
	assert.Equal(t, uint64(30000000), got.sock)

	// Two that are level do not take turns: the other has to be fuller by
	// more than a hundredth.
	fill(0.975, 0.97)
	assert.Equal(t, uint64(parentLimit), read().limit)
	fill(0.985, 0.97)
	assert.Equal(t, uint64(childLimit), read().limit)
	fill(0.985, 0.99)
	assert.Equal(t, uint64(childLimit), read().limit)
	require.Less(t, src.sinceDetect, redetectSamples, "all of it without another detection")

	// Walking the hierarchy again does not let the other one in either.
	for range 2*redetectSamples + 5 {
		require.Equal(t, uint64(childLimit), read().limit)
	}
	fill(0.985, 0.999)
	assert.Equal(t, uint64(parentLimit), read().limit, "a hundredth and a bit")
}

func TestFSSourceTracksLiveValues(t *testing.T) {
	procRoot, cgroupRoot := copyFixture(t, "v2")
	scope := filepath.Join(cgroupRoot, "system.slice", "docker-abc.scope")
	src := newFSSource(procRoot, cgroupRoot)
	defer src.close()

	first, err := src.read()
	require.NoError(t, err)
	require.Equal(t, uint64(424288000), first.used)

	// Usage is read fresh on every sample, including a shorter value than
	// the one before it.
	require.NoError(t, os.WriteFile(filepath.Join(scope, "memory.current"), []byte("100000042\n"), 0o644))
	// A raised limit (docker update --memory) is picked up within
	// redetectSamples samples.
	require.NoError(t, os.WriteFile(filepath.Join(scope, "memory.max"), []byte("2147483648\n"), 0o644))

	var got sample
	for range redetectSamples {
		got, err = src.read()
		require.NoError(t, err)
		require.Equal(t, uint64(42), got.used)
	}
	assert.Equal(t, uint64(2147483648), got.limit)

	// Removing the limit moves the process to the host's budget.
	require.NoError(t, os.WriteFile(filepath.Join(scope, "memory.max"), []byte("max\n"), 0o644))
	for range redetectSamples {
		got, err = src.read()
		require.NoError(t, err)
	}
	assert.Equal(t, sample{limit: 8388608 << 10, used: (8388608 - 4194304) << 10}, got)
}

func TestFSSourceGrowsBuffer(t *testing.T) {
	procRoot, cgroupRoot := copyFixture(t, "v2-namespaced")
	stat := make([]byte, 0, 3*initialReadBuffer)
	for len(stat) < 2*initialReadBuffer+100 {
		stat = append(stat, "workingset_refault_anon 0\n"...)
	}
	stat = append(stat, "inactive_file 5000000\nsock 123\n"...)
	require.NoError(t, os.WriteFile(filepath.Join(cgroupRoot, "memory.stat"), stat, 0o644))

	src := newFSSource(procRoot, cgroupRoot)
	defer src.close()
	got, err := src.read()
	require.NoError(t, err)
	assert.Equal(t, uint64(195000000), got.used)
	assert.Equal(t, uint64(123), got.sock)
}

func TestFSSourceSampleDoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates")
	}
	for _, fixture := range []string{"v2", "v1", "host", "v2-parent-binds"} {
		src := fixtureSource(fixture)
		_, err := src.read()
		require.NoError(t, err)
		// Fewer runs than redetectSamples, so no detection falls inside.
		allocs := testing.AllocsPerRun(redetectSamples/2, func() {
			if _, err := src.read(); err != nil {
				t.Fatal(err)
			}
		})
		src.close()
		assert.Zero(t, allocs, fixture)
	}
}

func TestParseUint(t *testing.T) {
	tests := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"1073741824\n", 1073741824, true},
		{"   16384 kB", 16384, true},
		{"0\n", 0, true},
		{"18446744073709551615", 18446744073709551615, true},
		{"18446744073709551616", 0, false},
		{"max\n", 0, false},
		{"", 0, false},
	}
	for _, tt := range tests {
		got, ok := parseUint([]byte(tt.in))
		assert.Equal(t, tt.ok, ok, tt.in)
		assert.Equal(t, tt.want, got, tt.in)
	}
}

func TestStatFieldMatchesWholeKey(t *testing.T) {
	data := []byte("inactive_file_extra 1\ntotal_inactive_file 2\ninactive_file 3\n")
	got, ok := statField(data, "inactive_file")
	require.True(t, ok)
	assert.Equal(t, uint64(3), got)
	_, ok = statField(data, "sock")
	assert.False(t, ok)
}
