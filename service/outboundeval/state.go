package outboundeval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxRecordedTokens bounds the spent tokens a state file keeps. Older digests
// are dropped first; a token that old is assumed to have left the config.
const maxRecordedTokens = 32

// progressRetention is how long a token's progress outlives its last save. Past
// it, the token is recorded as spent, or, with no assignment acquired, the
// progress is dropped. It relies on the server issuing no assignment that lives
// as long. Counting from the last save by the device's own clock keeps it clear
// of that clock's offset from the server's.
const progressRetention = 24 * time.Hour

// stateMu serializes updates of a state file that services share.
var stateMu sync.Mutex

// state is a state file's content. Tokens appear only as digests.
type state struct {
	// Spent lists the digests of tokens that are done, oldest first.
	Spent []string `json:"spent,omitempty"`
	// Progress holds, by token digest, how far a token that is not yet done
	// got with its assignment.
	Progress map[string]progress `json:"progress,omitempty"`
}

// progress is how far a service got with its token's assignment. It holds the
// report's credentials once the assignment is measured.
type progress struct {
	// RequestKey is the acquisition's idempotency key: the server hands the
	// same assignment back for it until the assignment is reported or expires.
	RequestKey string `json:"request_key"`
	// ExpiresAt is zero until an assignment is acquired.
	ExpiresAt  time.Time `json:"expires_at"`
	SpentBytes int64     `json:"spent_bytes,omitempty"`
	Report     *Report   `json:"report,omitempty"`
	// SavedAt dates the progress for its retention.
	SavedAt time.Time `json:"saved_at"`
}

// resumeToken returns what the state file at path holds for token once
// progressRetention is applied: whether it is spent, and otherwise its
// progress, nil when it had none and fresh was stored in its place. The file
// is rewritten in every case, so one that cannot take progress fails before
// anything is spent.
func resumeToken(path, token string, fresh progress) (spent bool, saved *progress, err error) {
	digest := tokenDigest(token)
	err = updateState(path, func(current *state) {
		current.retire()
		if slices.Contains(current.Spent, digest) {
			spent = true
		} else if found, ok := current.Progress[digest]; ok {
			saved = &found
		} else {
			current.save(digest, fresh)
		}
	})
	return spent, saved, err
}

// saveProgress keeps saved as token's progress in the state file at path,
// setting its SavedAt to the current time.
func saveProgress(path, token string, saved progress) error {
	return updateState(path, func(current *state) { current.save(tokenDigest(token), saved) })
}

// recordToken records token as spent in the state file at path, dropping its
// progress.
func recordToken(path, token string) error {
	return updateState(path, func(current *state) { current.spend(tokenDigest(token)) })
}

func (s *state) save(digest string, saved progress) {
	if s.Progress == nil {
		s.Progress = make(map[string]progress)
	}
	saved.SavedAt = time.Now()
	s.Progress[digest] = saved
}

func (s *state) spend(digest string) {
	delete(s.Progress, digest)
	if !slices.Contains(s.Spent, digest) {
		s.Spent = append(s.Spent, digest)
	}
}

// updateState applies update to the state file at path, replacing the file
// atomically. It also retires progress per progressRetention and keeps only the
// most recent spent tokens. A file it cannot read is left alone.
func updateState(path string, update func(*state)) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	current, err := readState(path)
	if err != nil {
		return err
	}
	update(&current)
	current.retire()
	data, err := json.Marshal(current)
	if err != nil {
		return err
	}

	// On Unix, CreateTemp's 0600 keeps the reports' credentials to the
	// service's user.
	temp, err := os.CreateTemp(filepath.Dir(path), tempPrefix(path)+"*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// retire applies progressRetention and keeps only the most recent spent tokens.
func (s *state) retire() {
	for digest, saved := range s.Progress {
		switch {
		case time.Since(saved.SavedAt) <= progressRetention:
		case saved.ExpiresAt.IsZero():
			delete(s.Progress, digest)
		default:
			s.spend(digest)
		}
	}
	s.Spent = s.Spent[max(0, len(s.Spent)-maxRecordedTokens):]
}

// syncDir makes a rename in dir durable where the platform allows; Windows
// cannot sync a directory.
func syncDir(dir string) {
	if handle, err := os.Open(dir); err == nil {
		_ = handle.Sync()
		handle.Close()
	}
}

func tempPrefix(path string) string {
	return filepath.Base(path) + ".tmp-"
}

// removeStaleTemps removes the temporary files of updates a crash cut short,
// which may hold report credentials. It removes only names with the decimal
// suffix CreateTemp currently generates, so another file sharing the prefix
// survives.
func removeStaleTemps(path string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return
	}
	for _, entry := range entries {
		suffix, found := strings.CutPrefix(entry.Name(), tempPrefix(path))
		if found && entry.Type().IsRegular() && isDecimal(suffix) {
			_ = os.Remove(filepath.Join(filepath.Dir(path), entry.Name()))
		}
	}
}

func isDecimal(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func readState(path string) (state, error) {
	var current state
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return current, nil
	}
	if err != nil {
		return current, err
	}
	// Fields it does not know mean a file another program, or a newer version
	// of this one, owns, which an update would destroy.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&current); err != nil {
		return current, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return current, errors.New("state file holds more than its state")
	}
	return current, nil
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
