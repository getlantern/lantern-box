package glamour

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// stateDirID names a state directory as every alias of it would, or ""
// when it can't be resolved.
func stateDirID(p string) string {
	dir, err := resolveDir(rawAbs(p), 0)
	if err != nil {
		return ""
	}
	return dir
}

// stateDirID resolves symlinks, through the nearest existing ancestor of
// a directory not made yet, and through a link whose target doesn't exist.
func TestStateDirID(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	links := t.TempDir()
	link := filepath.Join(links, "link")
	require.NoError(t, os.Symlink(real, link))
	dangling := filepath.Join(links, "dangling")
	require.NoError(t, os.Symlink(filepath.Join(real, "later"), dangling))
	relative := filepath.Join(links, "relative")
	require.NoError(t, os.Symlink("link/rel", relative))
	// "current/.." is the parent of the link's target, not of the link:
	// literal strings, which filepath.Join would clean.
	srv := filepath.Join(real, "srv")
	v1 := filepath.Join(real, "mnt", "data", "v1")
	require.NoError(t, os.MkdirAll(srv, 0o700))
	require.NoError(t, os.MkdirAll(v1, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(real, "mnt", "data", "cache"), 0o700))
	require.NoError(t, os.Symlink(v1, filepath.Join(srv, "current")))
	for in, want := range map[string]string{
		srv + "/current/../cache":       filepath.Join(real, "mnt", "data", "cache"),
		srv + "/current/../cache/state": filepath.Join(real, "mnt", "data", "cache", "state"),
		srv + "/current/../new/state":   filepath.Join(real, "mnt", "data", "new", "state"),
	} {
		require.Equal(t, want, stateDirID(in), in)
	}
	for in, want := range map[string]string{
		link:                                real,
		filepath.Join(link, "a", "b"):       filepath.Join(real, "a", "b"),
		filepath.Join(link, "a", "..", "c"): filepath.Join(real, "c"),
		dangling:                            filepath.Join(real, "later"),
		filepath.Join(dangling, "x"):        filepath.Join(real, "later", "x"),
		relative:                            filepath.Join(real, "rel"),
		dangling + "/":                      filepath.Join(real, "later"),
		dangling + "//":                     filepath.Join(real, "later"),
		links + "//dangling//x":             filepath.Join(real, "later", "x"),
		dangling + "///x/":                  filepath.Join(real, "later", "x"),
	} {
		require.Equal(t, want, stateDirID(in), in)
	}
}

// A ".." below the nearest existing ancestor stays unresolved, since the
// links before it can't be resolved yet, until that part exists.
func TestStateDirDotDotUnresolved(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	real := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(filepath.Join(real, "v1"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(real, "v1"), filepath.Join(base, "current")))
	p := base + "/new/../current/../cache"
	require.Equal(t, "", stateDirID(p), "resolved past a missing directory")
	id := newServerID([]byte("k"), p)
	require.False(t, id.resolved())
	require.Equal(t, unresolvedPrefix+p, id.dir)

	require.NoError(t, os.Mkdir(filepath.Join(base, "new"), 0o700))
	require.Equal(t, filepath.Join(real, "cache"), stateDirID(p))
	require.True(t, id.resolve())
	require.Equal(t, filepath.Join(real, "cache"), id.dir)
}
