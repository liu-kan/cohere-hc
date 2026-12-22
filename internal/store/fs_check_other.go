//go:build !linux

package store

import (
	"os"
	"path/filepath"
)

func rejectNetworkFS(dbPath string) error {
	dir := filepath.Dir(dbPath)
	return os.MkdirAll(dir, 0o700)
}
