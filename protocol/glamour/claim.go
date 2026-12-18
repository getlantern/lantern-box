package glamour

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// serverID names what a glamour inbound's stream server holds: its state
// directory and its key. A replay cache must see every opening a key's
// clients send, or one served on one inbound could be served again on
// another; and two servers can't share a state directory's lock. So each
// key, and each state directory, belongs to one inbound.
type serverID struct {
	dir string // absolute, with symlinks resolved: see stateDirID
	key string // a hash of the key, so the key is never kept or logged
}

func newServerID(key []byte, stateDir string) serverID {
	h := sha256.Sum256(key)
	return serverID{dir: stateDirID(stateDir), key: hex.EncodeToString(h[:])}
}

// stateDirID names a state directory as every alias of it would: absolute,
// with symlinks resolved before any ".." is applied. One it can't resolve,
// as when a parent can't be searched, is named by its clean absolute path,
// and its stream server fails to start and is retried, splicing meanwhile.
func stateDirID(p string) string {
	raw := p
	if !filepath.IsAbs(raw) {
		wd, err := os.Getwd()
		if err != nil {
			return filepath.Clean(p)
		}
		raw = wd + string(filepath.Separator) + p
	}
	dir, err := resolveDir(raw, 0)
	if err != nil {
		return filepath.Clean(raw)
	}
	return dir
}

// splitRaw splits p at its last separator without cleaning it, so a ".."
// stays for EvalSymlinks to apply after the links before it.
func splitRaw(p string) (dir, base string) {
	p = strings.TrimRight(p, string(filepath.Separator))
	k := strings.LastIndexByte(p, filepath.Separator)
	if k < 0 {
		return "", p
	}
	if k == 0 {
		return string(filepath.Separator), p[1:]
	}
	return p[:k], p[k+1:]
}

// resolveDir resolves the symlinks in the absolute, uncleaned path raw,
// through the nearest existing ancestor of a path not made yet, following
// a link whose target doesn't exist.
func resolveDir(raw string, depth int) (string, error) {
	if depth > 40 {
		return "", errors.New("too many links")
	}
	var rest []string
	for cur := raw; ; {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{r}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent, base := splitRaw(cur)
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(cur)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				target = parent + string(filepath.Separator) + target
			}
			return resolveDir(strings.Join(append([]string{target}, rest...), string(filepath.Separator)), depth+1)
		}
		if parent == "" || parent == cur {
			return filepath.Clean(raw), nil
		}
		rest = append([]string{base}, rest...)
		cur = parent
	}
}

// sameDir reports whether a and b name one directory: the same path, or,
// for directories that exist, the same file, as on a case-insensitive
// volume two spellings are.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// checkServerIDs refuses two inbounds with one key or one state
// directory. names labels each ID in the error.
func checkServerIDs(ids []serverID, names []string) error {
	for n, id := range ids {
		for o := range n {
			if sameDir(ids[o].dir, id.dir) {
				return fmt.Errorf("%s and %s have the same state_dir %s: each glamour inbound needs its own", names[o], names[n], id.dir)
			}
			if ids[o].key == id.key {
				return fmt.Errorf("%s and %s have the same key: one glamour inbound serves a key, so one replay cache sees its openings", names[o], names[n])
			}
		}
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
	for dir, o := range claims.byDir {
		if sameDir(dir, id.dir) {
			return fmt.Errorf("glamour inbound %s: state_dir %s belongs to glamour inbound %s", owner.Tag(), id.dir, o.Tag())
		}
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
