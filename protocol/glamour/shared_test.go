package glamour

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/log"
	"github.com/stretchr/testify/require"

	lopt "github.com/getlantern/lantern-box/option"
)

// resolveDir resolves symlinks, through the nearest existing ancestor of a
// directory not made yet.
func TestResolveDir(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(real, link))
	for in, want := range map[string]string{
		link:                                real,
		filepath.Join(link, "a", "b"):       filepath.Join(real, "a", "b"),
		filepath.Join(link, "a", "..", "c"): filepath.Join(real, "c"),
	} {
		got, err := resolveDir(in)
		require.NoError(t, err)
		require.Equal(t, want, got, in)
	}
}

// A server acquired while the last user of the one before is closing it
// waits, then takes the directory's lock, rather than splicing until a
// retry.
func TestAcquireWhileClosing(t *testing.T) {
	o := inboundOptions(func(o *lopt.GlamourInboundOptions) { o.StateDir = t.TempDir() })
	prog, key, masq, err := validateInbound(o)
	require.NoError(t, err)
	id, err := newServerID(prog, key, o)
	require.NoError(t, err)
	cfg := glamour.StreamServerConfig{Env: glamour.Env{Key: key}, Masquerade: masq, StateDir: id.dir}
	logger := log.NewNOPFactory().NewLogger("test")
	acquire := func() *sharedServer {
		s, err := acquireServer(id, "a", prog, cfg, logger)
		require.NoError(t, err)
		return s
	}
	first := acquire()
	require.NotNil(t, first.server())

	got := make(chan *sharedServer, 1)
	var next *sharedServer
	testReleaseHook = func() {
		go func() { got <- acquire() }()
		select {
		case next = <-got:
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Cleanup(func() { testReleaseHook = nil })
	require.NoError(t, first.release())
	testReleaseHook = nil
	if next == nil {
		select {
		case next = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the next acquire never returned")
		}
	}
	require.NotSame(t, first, next)
	require.NotNil(t, next.server(), "the next server took the lock")
	require.NoError(t, next.release())
}
