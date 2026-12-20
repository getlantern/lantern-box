package glamour

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getlantern/glamour"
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
	prog, err := glamour.CompileJSON([]byte(testStreamSpec), glamour.CompileOptions{})
	require.NoError(t, err)
	id, err := newServerID(prog, []byte("k"), p)
	require.NoError(t, err)
	require.False(t, id.resolved())
	require.Equal(t, unresolvedPrefix+p, id.dir)

	require.NoError(t, os.Mkdir(filepath.Join(base, "new"), 0o700))
	require.Equal(t, filepath.Join(real, "cache"), stateDirID(p))
	require.True(t, id.resolve())
	require.Equal(t, filepath.Join(real, "cache"), id.dir)
}

func isWinSep(c uint8) bool { return c == '\\' || c == '/' }

// tidyAfter and splitAfter keep a volume and its root, written as on
// Windows, and the Unix root; the Windows forms run here through the
// helpers, and through tidySeps and splitRaw on Windows.
func TestPathHelpersKeepVolumeAndRoot(t *testing.T) {
	win := []struct {
		in, tidy, dir, base string
	}{
		{`C:\`, `C:\`, `C:\`, ``},
		{`C:\\`, `C:\`, `C:\`, ``},
		{`C:\state\`, `C:\state`, `C:\`, `state`},
		{`C:\a\\b\`, `C:\a\b`, `C:\a`, `b`},
		{`C:`, `C:`, `C:`, ``},
		{`C:state`, `C:state`, `C:`, `state`},
		{`\\server\share\state`, `\\server\share\state`, `\\server\share\`, `state`},
		{`\\server\share\a\\..\\state\`, `\\server\share\a\..\state`, `\\server\share\a\..`, `state`},
		{`\\server\share\`, `\\server\share\`, `\\server\share\`, ``},
		{`C:/a//b/`, `C:\a\b`, `C:\a`, `b`},
	}
	vol := func(p string) int {
		if len(p) >= 2 && p[1] == ':' {
			return 2
		}
		if strings.HasPrefix(p, `\\`) {
			n, k := 0, 2
			for ; k < len(p); k++ {
				if p[k] == '\\' {
					if n++; n == 2 {
						break
					}
				}
			}
			return k
		}
		return 0
	}
	for _, c := range win {
		tidy := tidyAfter(c.in, vol(c.in), isWinSep, '\\')
		require.Equal(t, c.tidy, tidy, c.in)
		dir, base := splitAfter(tidy, vol(tidy), isWinSep)
		require.Equal(t, [2]string{c.dir, c.base}, [2]string{dir, base}, c.in)
		if runtime.GOOS == "windows" {
			require.Equal(t, c.tidy, tidySeps(c.in), c.in)
			dir, base := splitRaw(tidySeps(c.in))
			require.Equal(t, [2]string{c.dir, c.base}, [2]string{dir, base}, c.in)
		}
	}
	// Made absolute against the working directory C:\cwd: a path rooted
	// with no drive goes to the drive's root, and ".." stays.
	for _, c := range []struct{ in, abs string }{
		{`\state`, `C:\state`},
		{`/state`, `C:/state`},
		{`\a\..\state`, `C:\a\..\state`},
		{`state`, `C:\cwd\state`},
		{`..\state`, `C:\cwd\..\state`},
	} {
		require.Equal(t, c.abs, joinWD(c.in, `C:\cwd`, `C:`, isWinSep, '\\'), c.in)
	}
	require.Equal(t, `\\server\share\state`, joinWD(`\state`, `\\server\share\cwd`, `\\server\share`, isWinSep, '\\'))
	if runtime.GOOS == "windows" {
		wd, err := os.Getwd()
		require.NoError(t, err)
		require.Equal(t, filepath.VolumeName(wd)+`\state`, rawAbs(`\state`))
		return
	}
	for _, c := range []struct{ in, tidy, dir, base string }{
		{`/`, `/`, `/`, ``},
		{`//`, `/`, `/`, ``},
		{`///x//`, `/x`, `/`, `x`},
		{`/a//../b/`, `/a/../b`, `/a/..`, `b`},
		{`rel//x`, `rel/x`, `rel`, `x`},
		{`rel`, `rel`, ``, `rel`},
	} {
		require.Equal(t, c.tidy, tidySeps(c.in), c.in)
		dir, base := splitRaw(c.tidy)
		require.Equal(t, [2]string{c.dir, c.base}, [2]string{dir, base}, c.in)
	}
}

// Two spellings of a directory missing right under the volume's root, where
// no component has letters to probe, are one directory exactly when the
// platform's default ignores case.
func TestSameDirAtRootUsesDefault(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	root := filepath.VolumeName(wd) + string(filepath.Separator)
	name := fmt.Sprintf("glamour-missing-%d", time.Now().UnixNano())
	a, b := root+"State-"+name, root+"STATE-"+strings.ToUpper(name)
	_, err = os.Stat(a)
	require.ErrorIs(t, err, os.ErrNotExist)
	old := caseFoldDefault
	t.Cleanup(func() { caseFoldDefault = old })
	for _, fold := range []bool{true, false} {
		caseFoldDefault = fold
		require.Equal(t, fold, sameDir(a, b), "default %v", fold)
	}
}
