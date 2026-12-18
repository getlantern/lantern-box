package glamour

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	dir string // absolute and clean
	// config hashes the spec, the key and the masquerade options.
	config string
	// key hashes the key alone, so neither is ever kept or logged.
	key string
}

func newServerID(prog *glamour.Program, key []byte, options option.GlamourInboundOptions) (serverID, error) {
	dir, err := filepath.Abs(options.StateDir)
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

	mu     sync.Mutex
	srv    *glamour.StreamServer // nil until NewStreamServer succeeds
	closed bool
	stop   chan struct{}
}

var servers struct {
	sync.Mutex
	byDir map[string]*sharedServer
}

// acquireServer returns the stream server for id, made from prog and cfg
// if no inbound holds one yet, and counts tag among its users.
func acquireServer(id serverID, tag string, prog *glamour.Program, cfg glamour.StreamServerConfig, logger log.ContextLogger) (*sharedServer, error) {
	servers.Lock()
	defer servers.Unlock()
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
	s := &sharedServer{id: id, owner: tag, refs: 1, prog: prog, cfg: cfg, log: logger, stop: make(chan struct{})}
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
// its state directory.
func (s *sharedServer) release() error {
	servers.Lock()
	s.refs--
	last := s.refs == 0
	if last {
		delete(servers.byDir, s.id.dir)
	}
	servers.Unlock()
	if !last {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	close(s.stop)
	if s.srv != nil {
		return s.srv.Close()
	}
	return nil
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
