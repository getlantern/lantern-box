package glamour

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/getlantern/glamour"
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
	// key is glamour's StreamKeyID: equal for any two configurations whose
	// stream openings check out under the same tag key, whatever kdf and
	// secret derive it, and one-way, so the key is never kept or logged.
	// It doesn't depend on classify.epoch_s, so two inbounds that differ
	// only there are duplicates too.
	key string
}

// newServerID names the server for the stream key prog derives from key,
// on stateDir.
func newServerID(prog *glamour.Program, key []byte, stateDir string) (serverID, error) {
	keyID, err := prog.StreamKeyID(glamour.Env{Key: key})
	if err != nil {
		return serverID{}, err
	}
	id := serverID{raw: rawAbs(stateDir), key: hex.EncodeToString(keyID)}
	id.dir = unresolvedPrefix + id.raw
	id.resolve()
	return id, nil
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
	if filepath.VolumeName(p) != "" {
		// Relative to a drive's own working directory (Windows "C:x"):
		// only Abs knows it, at the cost of cleaning.
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	wd, err := os.Getwd()
	if err != nil {
		return p
	}
	return joinWD(p, wd, filepath.VolumeName(wd), os.IsPathSeparator, filepath.Separator)
}

// joinWD makes the relative path p absolute against the working directory
// wd, whose volume is wdVol, without cleaning it. A path rooted with no
// volume (Windows "\state") is on the working directory's volume, at its
// root, not under wd.
func joinWD(p, wd, wdVol string, isSep func(uint8) bool, sep byte) string {
	if p != "" && isSep(p[0]) {
		return wdVol + p
	}
	return wd + string(sep) + p
}

// tidySeps collapses repeated separators and trims trailing ones, keeping
// the volume (a drive or UNC share on Windows), the root and every ".."
// where it is, so Lstat and Readlink see a link written "link/" or
// "a//link" as the link itself.
func tidySeps(p string) string {
	return tidyAfter(p, len(filepath.VolumeName(p)), os.IsPathSeparator, filepath.Separator)
}

// tidyAfter is tidySeps for a path whose volume is its first vol bytes,
// with isSep telling separators and sep the one to write.
func tidyAfter(p string, vol int, isSep func(uint8) bool, sep byte) string {
	var b strings.Builder
	b.WriteString(p[:vol])
	rest := p[vol:]
	if rest != "" && isSep(rest[0]) {
		b.WriteByte(sep) // the root
	}
	first := true
	for _, part := range strings.FieldsFunc(rest, func(r rune) bool { return r < 0x80 && isSep(uint8(r)) }) {
		if !first {
			b.WriteByte(sep)
		}
		b.WriteString(part)
		first = false
	}
	return b.String()
}

// splitRaw splits the tidy path p at its last separator without cleaning
// it, keeping the volume and root with the directory.
func splitRaw(p string) (dir, base string) {
	return splitAfter(p, len(filepath.VolumeName(p)), os.IsPathSeparator)
}

// splitAfter is splitRaw for a path whose volume is its first vol bytes.
func splitAfter(p string, vol int, isSep func(uint8) bool) (dir, base string) {
	k := len(p) - 1
	for k >= vol && !isSep(p[k]) {
		k--
	}
	switch {
	case k < vol:
		return p[:vol], p[vol:] // no separator: "" or a drive-relative volume
	case k == vol:
		return p[:vol+1], p[vol+1:] // the root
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
				// Relative to the link's directory, or, rooted with no
				// volume, to its volume's root.
				target = joinWD(target, parent, filepath.VolumeName(parent), os.IsPathSeparator, filepath.Separator)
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
// misjudged. Not handled. When no component up to the volume's root has
// letters to flip, as for a directory missing right under C:\ or /, it
// falls back to the platform's default, caseFoldDefault: case-insensitive
// on Windows and macOS, case-sensitive elsewhere.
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
			return caseFoldDefault
		}
		cur = parent
	}
}

// caseFoldDefault is whether a volume with nothing to probe is taken to
// ignore case.
var caseFoldDefault = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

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
