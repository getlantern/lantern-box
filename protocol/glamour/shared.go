package glamour

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/log"

	"github.com/getlantern/lantern-box/option"
)

// serverRetry is how often a stream server that failed to start tries
// again, its inbounds splicing every connection meanwhile.
var serverRetry = 30 * time.Second

// serverID says which stream server an inbound needs. A replay cache must
// span every listener that accepts a key's openings, or an opening served
// on one could be served again on another: so inbounds on one state
// directory share its server, and must agree on what it serves, and a key
// is served from one state directory only.
type serverID struct {
	dir string // absolute, clean, with symlinks resolved: see resolveDir
	// config hashes the spec, the key and the masquerade options.
	config string
	// key hashes the key alone, so neither is ever kept or logged.
	key string
}

// resolveDir makes p absolute and resolves its symlinks, so every alias of
// a directory names it alike, as the lock on it does. A directory that
// doesn't exist yet resolves through its nearest existing ancestor.
func resolveDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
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
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

func newServerID(prog *glamour.Program, key []byte, options option.GlamourInboundOptions) (serverID, error) {
	dir, err := resolveDir(options.StateDir)
	if err != nil {
		return serverID{}, fmt.Errorf("state_dir: %w", err)
	}
	masq, err := json.Marshal(options.Masquerade)
	if err != nil {
		return serverID{}, err
	}
	keyHash := sha256.Sum256(key)
	h := sha256.New()
	spec := prog.Hash()
	h.Write(spec[:])
	h.Write(keyHash[:])
	h.Write(masq)
	return serverID{dir: dir, config: hex.EncodeToString(h.Sum(nil)), key: hex.EncodeToString(keyHash[:])}, nil
}

// checkServerIDs refuses inbounds that disagree: on one state directory
// with another spec, key or masquerade, or with one key on two state
// directories. names labels each ID in the error.
func checkServerIDs(ids []serverID, names []string) error {
	byDir := map[string]int{}
	byKey := map[string]int{}
	for n, id := range ids {
		if o, ok := byDir[id.dir]; ok && ids[o].config != id.config {
			return fmt.Errorf("%s and %s share state_dir %s with different spec, key or masquerade", names[o], names[n], id.dir)
		}
		if o, ok := byKey[id.key]; ok && ids[o].dir != id.dir {
			return fmt.Errorf("%s and %s have the same key on different state_dirs, so neither's replay cache would see the other's openings", names[o], names[n])
		}
		byDir[id.dir] = n
		byKey[id.key] = n
	}
	return nil
}

// sharedServer is the stream server for a state directory, shared by
// every inbound on it.
type sharedServer struct {
	id    serverID
	owner string // the inbound that made it, for errors
	refs  int
	prog  *glamour.Program
	cfg   glamour.StreamServerConfig
	log   log.ContextLogger

	// closing is set, under servers' lock, once the last user has let go;
	// done closes once the server is closed and the entry gone, so the
	// next on the directory can take its lock.
	closing bool
	done    chan struct{}

	mu     sync.Mutex
	srv    *glamour.StreamServer // nil until NewStreamServer succeeds
	closed bool
	stop   chan struct{}
}

// masquerade is where the server's inbounds splice, with the server or
// without one: the first inbound's, which every other on the directory
// matches.
func (s *sharedServer) masquerade() glamour.StreamMasquerade { return s.cfg.Masquerade }

// testReleaseHook, if set, runs as the last user lets go of a server,
// before it is closed.
var testReleaseHook func()

var servers struct {
	sync.Mutex
	byDir map[string]*sharedServer
}

// acquireServer returns the stream server for id, made from prog and cfg
// if no inbound holds one yet, and counts tag among its users. A server
// still closing is waited for, so its replacement can take the lock.
func acquireServer(id serverID, tag string, prog *glamour.Program, cfg glamour.StreamServerConfig, logger log.ContextLogger) (*sharedServer, error) {
	servers.Lock()
	defer servers.Unlock()
	for {
		s, ok := servers.byDir[id.dir]
		if !ok || !s.closing {
			break
		}
		servers.Unlock()
		<-s.done
		servers.Lock()
	}
	if s, ok := servers.byDir[id.dir]; ok {
		if s.id.config != id.config {
			return nil, fmt.Errorf("glamour inbound %s: state_dir %s is in use by glamour inbound %s with a different spec, key or masquerade", tag, id.dir, s.owner)
		}
		s.refs++
		return s, nil
	}
	for _, s := range servers.byDir {
		if s.id.key == id.key {
			return nil, fmt.Errorf("glamour inbound %s: has the same key as glamour inbound %s on state_dir %s; one key needs one state_dir, so one replay cache", tag, s.owner, s.id.dir)
		}
	}
	s := &sharedServer{id: id, owner: tag, refs: 1, prog: prog, cfg: cfg, log: logger, stop: make(chan struct{}), done: make(chan struct{})}
	if !s.start() {
		go s.retry()
	}
	if servers.byDir == nil {
		servers.byDir = map[string]*sharedServer{}
	}
	servers.byDir[id.dir] = s
	return s, nil
}

// release drops one user, and closes the server with the last, releasing
// its state directory. The entry stays, closing, until then.
func (s *sharedServer) release() error {
	servers.Lock()
	s.refs--
	last := s.refs == 0
	if last {
		s.closing = true
	}
	servers.Unlock()
	if !last {
		return nil
	}
	if testReleaseHook != nil {
		testReleaseHook()
	}
	s.mu.Lock()
	s.closed = true
	close(s.stop)
	var err error
	if s.srv != nil {
		err = s.srv.Close()
	}
	s.mu.Unlock()
	servers.Lock()
	if servers.byDir[s.id.dir] == s {
		delete(servers.byDir, s.id.dir)
	}
	close(s.done)
	servers.Unlock()
	return err
}

// start tries to make the stream server and reports whether one is
// running, or none is wanted any more.
func (s *sharedServer) start() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.srv != nil {
		return true
	}
	srv, err := s.prog.NewStreamServer(s.cfg)
	if err != nil {
		s.log.Error("glamour inbound ", s.owner, ": the stream server failed to start, so every connection goes to the masquerade: ", err)
		return false
	}
	s.srv = srv
	return true
}

func (s *sharedServer) retry() {
	t := time.NewTicker(serverRetry)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if s.start() {
				return
			}
		}
	}
}

func (s *sharedServer) server() *glamour.StreamServer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srv
}
