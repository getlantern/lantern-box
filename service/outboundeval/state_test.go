package outboundeval

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadToken returns what the state file at path holds for token: whether it is
// spent, and otherwise its progress, if any.
func loadToken(path, token string) (spent bool, saved *progress, err error) {
	current, err := readState(path)
	if err != nil {
		return false, nil, err
	}
	digest := tokenDigest(token)
	if slices.Contains(current.Spent, digest) {
		return true, nil, nil
	}
	if found, ok := current.Progress[digest]; ok {
		return false, &found, nil
	}
	return false, nil, nil
}

func tokenRecorded(path, token string) (bool, error) {
	spent, _, err := loadToken(path, token)
	return spent, err
}

func testProgress(expiresAt time.Time) progress {
	return progress{RequestKey: "request-key", ExpiresAt: expiresAt.UTC(), SpentBytes: 4096, Report: &Report{
		ReportToken:    "report-token",
		IdempotencyKey: "assignment-1",
		Windows:        []WindowReport{{AttestationToken: "attested", ObservedAt: expiresAt.UTC()}},
	}}
}

func TestRecordToken(t *testing.T) {
	t.Run("records a digest, never the token", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, recordToken(path, "secret-token"))

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "secret-token")
		recorded, err := tokenRecorded(path, "secret-token")
		require.NoError(t, err)
		assert.True(t, recorded)
	})
	t.Run("a missing file records none", func(t *testing.T) {
		spent, pending, err := loadToken(filepath.Join(t.TempDir(), "state"), "token")
		require.NoError(t, err)
		assert.False(t, spent)
		assert.Nil(t, pending)
	})
	t.Run("keeps earlier tokens", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, recordToken(path, "token-a"))
		require.NoError(t, recordToken(path, "token-b"))
		require.NoError(t, recordToken(path, "token-a"))

		for _, token := range []string{"token-a", "token-b"} {
			recorded, err := tokenRecorded(path, token)
			require.NoError(t, err)
			assert.True(t, recorded, token)
		}
		current, err := readState(path)
		require.NoError(t, err)
		assert.Len(t, current.Spent, 2, "a token is recorded once")
	})
	t.Run("keeps the most recent tokens", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		for i := range maxRecordedTokens + 1 {
			require.NoError(t, recordToken(path, fmt.Sprintf("token-%d", i)))
		}

		current, err := readState(path)
		require.NoError(t, err)
		assert.Len(t, current.Spent, maxRecordedTokens)
		oldest, err := tokenRecorded(path, "token-0")
		require.NoError(t, err)
		assert.False(t, oldest)
		newest, err := tokenRecorded(path, fmt.Sprintf("token-%d", maxRecordedTokens))
		require.NoError(t, err)
		assert.True(t, newest)
	})
	t.Run("another program's file is left alone", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		config := []byte(`{"outbounds":[{"type":"direct"}]}`)
		require.NoError(t, os.WriteFile(path, config, 0o600))

		_, err := tokenRecorded(path, "token")
		assert.Error(t, err)
		assert.Error(t, recordToken(path, "token"))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, config, data)
	})
	t.Run("a state followed by more data is left alone", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		contents := []byte(`{"spent":["digest"]} {"other":"record"}`)
		require.NoError(t, os.WriteFile(path, contents, 0o600))

		assert.Error(t, recordToken(path, "token"))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, contents, data)
	})
	t.Run("an unreadable file is left alone", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, os.Mkdir(path, 0o700))

		_, err := tokenRecorded(path, "token")
		assert.Error(t, err)
		assert.Error(t, recordToken(path, "token"))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})
}

// age dates token's saved progress past progressRetention.
func age(t *testing.T, path, token string) {
	t.Helper()
	current, err := readState(path)
	require.NoError(t, err)
	aged := current.Progress[tokenDigest(token)]
	aged.SavedAt = time.Now().Add(-progressRetention - time.Minute)
	current.Progress[tokenDigest(token)] = aged
	data, err := json.Marshal(current)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestRemoveStaleTemps(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	require.NoError(t, saveProgress(path, "token", testProgress(time.Now().Add(time.Hour))))
	temp, err := os.CreateTemp(dir, tempPrefix(path)+"*")
	require.NoError(t, err)
	stale := temp.Name()
	require.NoError(t, temp.Close())
	others := []string{"state.json", "state.b", "state.tmp-b", "other.tmp-123456"}
	for _, name := range others {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}

	removeStaleTemps(path)

	assert.NoFileExists(t, stale)
	assert.FileExists(t, path)
	for _, name := range others {
		assert.FileExists(t, filepath.Join(dir, name))
	}
}

func TestSaveProgress(t *testing.T) {
	t.Run("keeps progress for its token alone", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		saved := testProgress(time.Now().Add(time.Hour))
		require.NoError(t, saveProgress(path, "token-a", saved))

		spent, kept, err := loadToken(path, "token-a")
		require.NoError(t, err)
		assert.False(t, spent)
		require.NotNil(t, kept)
		saved.SavedAt = kept.SavedAt
		assert.Equal(t, saved, *kept)
		_, other, err := loadToken(path, "token-b")
		require.NoError(t, err)
		assert.Nil(t, other)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "token-a")
		// Windows reports no Unix permissions; the directory's access governs.
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the file holds report credentials")
		}
	})
	t.Run("recording the token drops its progress", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(path, "token", testProgress(time.Now().Add(time.Hour))))
		require.NoError(t, recordToken(path, "token"))

		spent, _, err := loadToken(path, "token")
		require.NoError(t, err)
		assert.True(t, spent)
		current, err := readState(path)
		require.NoError(t, err)
		assert.Empty(t, current.Progress, "the report's credential leaves the disk")
	})
	t.Run("progress left unsaved long spends its token", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(path, "stale", testProgress(time.Now().Add(time.Hour))))
		age(t, path, "stale")
		require.NoError(t, saveProgress(path, "recent", testProgress(time.Now().Add(time.Hour))))

		stale, _, err := loadToken(path, "stale")
		require.NoError(t, err)
		assert.True(t, stale)
		recent, saved, err := loadToken(path, "recent")
		require.NoError(t, err)
		assert.False(t, recent)
		assert.NotNil(t, saved)
	})
	t.Run("an expiry long past by the device clock alone is kept", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(path, "token", testProgress(time.Now().Add(-2*progressRetention))))
		require.NoError(t, recordToken(path, "other"))

		spent, saved, err := loadToken(path, "token")
		require.NoError(t, err)
		assert.False(t, spent, "the device clock may run ahead of the server's")
		assert.NotNil(t, saved)
	})
	t.Run("progress that never acquired an assignment is dropped once old", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(path, "stale", progress{RequestKey: "stale-key"}))
		age(t, path, "stale")

		require.NoError(t, recordToken(path, "other"))

		spent, saved, err := loadToken(path, "stale")
		require.NoError(t, err)
		assert.False(t, spent, "a token that never held an assignment spent nothing")
		assert.Nil(t, saved)
	})
}
