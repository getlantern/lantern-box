//go:build !windows

package outboundeval

import (
	"os"
	"path/filepath"
)

// replaceFile moves from over to, then syncs to's directory so the move
// survives a crash where the platform allows.
func replaceFile(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(to)); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return nil
}
