package glamour

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// serverID names what a glamour inbound's stream server holds: its state
// directory and its key. A replay cache must see every opening a key's
// clients send, or one served on one inbound could be served again on
// another; and two servers can't share a state directory's lock. So each
// key, and each state directory, belongs to one inbound.
type serverID struct {
	dir string // absolute and clean, with symlinks resolved: see resolveDir
	key string // a hash of the key, so the key is never kept or logged
}

func newServerID(key []byte, stateDir string) serverID {
	h := sha256.Sum256(key)
	return serverID{dir: stateDirID(stateDir), key: hex.EncodeToString(h[:])}
}

// stateDirID names a state directory as every alias of it would: absolute,
// with symlinks resolved. One it can't resolve, as when a parent can't be
// searched, is named by its clean absolute path, and its stream server
// fails to start and is retried, splicing meanwhile.
func stateDirID(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	dir, err := resolveDir(abs, 0)
	if err != nil {
		return abs
	}
	return dir
}

// resolveDir resolves the symlinks in abs, through the nearest existing
// ancestor of a path not made yet, following a link whose target doesn't
// exist.
func resolveDir(abs string, depth int) (string, error) {
	if depth > 40 {
		return "", errors.New("too many links")
	}
	var rest []string
	for cur := abs; ; {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{r}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(cur)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			return resolveDir(filepath.Join(append([]string{target}, rest...)...), depth+1)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

// checkServerIDs refuses two inbounds with one key or one state
// directory. names labels each ID in the error.
func checkServerIDs(ids []serverID, names []string) error {
	byDir := map[string]int{}
	byKey := map[string]int{}
	for n, id := range ids {
		if o, ok := byDir[id.dir]; ok {
			return fmt.Errorf("%s and %s have the same state_dir %s: each glamour inbound needs its own", names[o], names[n], id.dir)
		}
		if o, ok := byKey[id.key]; ok {
			return fmt.Errorf("%s and %s have the same key: one glamour inbound serves a key, so one replay cache sees its openings", names[o], names[n])
		}
		byDir[id.dir] = n
		byKey[id.key] = n
	}
	return nil
}

// claims are the keys and state directories this process's glamour
// inbounds hold, each by one.
var claims struct {
	sync.Mutex
	byDir map[string]*Inbound
	byKey map[string]*Inbound
}

func claim(id serverID, owner *Inbound) error {
	claims.Lock()
	defer claims.Unlock()
	if o, ok := claims.byDir[id.dir]; ok {
		return fmt.Errorf("glamour inbound %s: state_dir %s belongs to glamour inbound %s", owner.Tag(), id.dir, o.Tag())
	}
	if o, ok := claims.byKey[id.key]; ok {
		return fmt.Errorf("glamour inbound %s: glamour inbound %s has the same key; one inbound serves a key, so one replay cache sees its openings", owner.Tag(), o.Tag())
	}
	if claims.byDir == nil {
		claims.byDir = map[string]*Inbound{}
		claims.byKey = map[string]*Inbound{}
	}
	claims.byDir[id.dir] = owner
	claims.byKey[id.key] = owner
	return nil
}

func unclaim(id serverID, owner *Inbound) {
	claims.Lock()
	defer claims.Unlock()
	if claims.byDir[id.dir] == owner {
		delete(claims.byDir, id.dir)
	}
	if claims.byKey[id.key] == owner {
		delete(claims.byKey, id.key)
	}
}
