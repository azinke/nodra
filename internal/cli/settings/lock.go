package settings

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/azinke/nodra/internal/filelock"
)

const lockName = ".nod-config.lock"

func lockUserConfig(path string) (func() error, error) {
	if filepath.Base(path) == lockName {
		return nil, invalidf("user configuration cannot use reserved filename %s", lockName)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create user configuration directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("inspect user configuration directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("user configuration directory must be a directory, not a symlink")
	}
	unlock, err := filelock.Acquire(dir, lockName)
	if err != nil {
		return nil, fmt.Errorf("lock user configuration directory %s: %w", dir, err)
	}
	return unlock, nil
}
