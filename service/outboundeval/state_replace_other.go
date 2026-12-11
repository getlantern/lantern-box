//go:build !windows

package outboundeval

import (
	"errors"
	"os"
	"path/filepath"
)

// replaceFile moves from over to, then syncs to's directory so the move
// survives a crash.
func replaceFile(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
