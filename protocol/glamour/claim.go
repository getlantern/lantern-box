package glamour

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// unresolvedPrefix marks the claim key of a state directory whose path
// couldn't be resolved: it names no directory, only the spelling.
const unresolvedPrefix = "unresolved:"

// serverID names what a glamour inbound's stream server holds: its state
// directory and its key. A replay cache must see every opening a key's
// clients send, or one served on one inbound could be served again on
// another; and two servers can't share a state directory's lock. So each
// key, and each state directory, belongs to one inbound.
type serverID struct {
	// dir is the directory, absolute with symlinks resolved; or, until it
	// resolves, unresolvedPrefix and raw, which no server is made on.
	dir string
	raw string // the absolute spelling, uncleaned, resolved again on retry
	key string // a hash of the key, so the key is never kept or logged
}

func newServerID(key []byte, stateDir string) serverID {
	h := sha256.Sum256(key)
	id := serverID{raw: rawAbs(stateDir), key: hex.EncodeToString(h[:])}
	id.dir = unresolvedPrefix + id.raw
	id.resolve()
	return id
}

// resolved reports whether dir names a directory.
func (id serverID) resolved() bool { return !strings.HasPrefix(id.dir, unresolvedPrefix) }

// resolve resolves raw into dir, if it hasn't been, and reports whether it
// is. A path that can't be resolved, as when a parent can't be searched,
// stays unresolved: its true directory may lie anywhere its links lead.
func (id *serverID) resolve() bool {
	if id.resolved() {
		return true
	}
	dir, err := resolveDir(id.raw, 0)
	if err != nil {
		return false
	}
	id.dir = dir
	return true
}

// rawAbs makes p absolute by joining it onto the working directory, without
// cleaning it, so a ".." is applied only after the links before it.
func rawAbs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	wd, err := os.Getwd()
	if err != nil {
		return p
	}
	return wd + string(filepath.Separator) + p
}

// tidySeps collapses repeated separators and trims trailing ones, keeping
// the root and every ".." where it is, so Lstat and Readlink see a link
// written "link/" or "a//link" as the link itself.
func tidySeps(p string) string {
	sep := string(filepath.Separator)
	for strings.Contains(p, sep+sep) {
		p = strings.ReplaceAll(p, sep+sep, sep)
	}
	if t := strings.TrimRight(p, sep); t != "" {
		return t
	}
	return p
}

// splitRaw splits the tidy path p at its last separator without cleaning
// it.
func splitRaw(p string) (dir, base string) {
	k := strings.LastIndexByte(p, filepath.Separator)
	if k < 0 {
		return "", p
	}
	if k == 0 {
		return string(filepath.Separator), p[1:]
	}
	return p[:k], p[k+1:]
}

// errDotDotUnresolved: a ".." lies below the nearest existing ancestor,
// where no symlink before it can be resolved yet, so the directory the
// path will name once those exist can't be known.
var errDotDotUnresolved = errors.New(`".." below a directory that doesn't exist yet`)

// resolveDir resolves the symlinks in the absolute, uncleaned path raw,
// through the nearest existing ancestor of a path not made yet, following
// a link whose target doesn't exist. A ".." below that ancestor leaves the
// path unresolved.
func resolveDir(raw string, depth int) (string, error) {
	if depth > 40 {
		return "", errors.New("too many links")
	}
	var rest []string
	for cur := tidySeps(raw); ; {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if slices.Contains(rest, "..") {
				return "", errDotDotUnresolved
			}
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
			if slices.Contains(rest, "..") {
				return "", errDotDotUnresolved
			}
			return filepath.Clean(raw), nil
		}
		rest = append([]string{base}, rest...)
		cur = parent
	}
}

// sameDir reports whether the claim keys a and b name one directory: the
// same path; or the same file, as on a case-insensitive volume two
// spellings are; or, for directories not made yet, the same existing
// ancestor and the same rest, compared as that ancestor's volume does. An
// unresolved key matches only itself.
func sameDir(a, b string) bool {
	if a == b {
		return true
	}
	if strings.HasPrefix(a, unresolvedPrefix) || strings.HasPrefix(b, unresolvedPrefix) {
		return false
	}
	ancA, restA, ok := existingAncestor(a)
	if !ok {
		return false
	}
	ancB, restB, ok := existingAncestor(b)
	if !ok {
		return false
	}
	fa, err := os.Stat(ancA)
	if err != nil {
		return false
	}
	fb, err := os.Stat(ancB)
	if err != nil || !os.SameFile(fa, fb) {
		return false
	}
	if caseInsensitive(ancA, fa) {
		return strings.EqualFold(restA, restB)
	}
	return restA == restB
}

// existingAncestor returns the nearest existing ancestor of the clean
// absolute path p, p itself included, and the rest of p below it.
func existingAncestor(p string) (anc, rest string, ok bool) {
	for cur := p; ; {
		if _, err := os.Stat(cur); err == nil {
			r, err := filepath.Rel(cur, p)
			return cur, r, err == nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", false
		}
		cur = parent
	}
}

// caseInsensitive reports whether dir's volume ignores case: whether a
// case-flipped spelling of the first component, from dir up, that has
// letters is the same file. That probes the volume holding the component
// it flips, which at a mount point is the parent volume: a case-sensitive
// volume mounted under a case-insensitive one, as on macOS, can be
// misjudged. Not handled.
func caseInsensitive(dir string, fi os.FileInfo) bool {
	for cur := dir; ; {
		base := filepath.Base(cur)
		if flipped := flipCase(base); flipped != base {
			alt, err := os.Stat(filepath.Join(filepath.Dir(cur), flipped))
			if err != nil {
				return false
			}
			this, err := os.Stat(cur)
			return err == nil && os.SameFile(this, alt)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func flipCase(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, s)
}

// checkServerIDs refuses two inbounds with one key or one state
// directory. names labels each ID in the error.
func checkServerIDs(ids []serverID, names []string) error {
	for n, id := range ids {
		for o := range n {
			if sameDir(ids[o].dir, id.dir) {
				return fmt.Errorf("%s and %s have the same state_dir %s: each glamour inbound needs its own", names[o], names[n], id.raw)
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

func dirTakenLocked(dir string, owner *Inbound) *Inbound {
	for d, o := range claims.byDir {
		if o != owner && sameDir(d, dir) {
			return o
		}
	}
	return nil
}

func claim(id serverID, owner *Inbound) error {
	claims.Lock()
	defer claims.Unlock()
	if o := dirTakenLocked(id.dir, owner); o != nil {
		return fmt.Errorf("glamour inbound %s: state_dir %s belongs to glamour inbound %s", owner.Tag(), id.raw, o.Tag())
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

// reclaimDir moves owner's directory claim from old, unresolved, to dir,
// now resolved, unless another inbound holds dir.
func reclaimDir(old, dir string, owner *Inbound) error {
	claims.Lock()
	defer claims.Unlock()
	if o := dirTakenLocked(dir, owner); o != nil {
		return fmt.Errorf("glamour inbound %s: state_dir %s belongs to glamour inbound %s", owner.Tag(), dir, o.Tag())
	}
	if claims.byDir[old] == owner {
		delete(claims.byDir, old)
	}
	claims.byDir[dir] = owner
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
