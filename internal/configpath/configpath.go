// Package configpath selects between default YAML configuration filenames.
package configpath

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// DefaultYAML prefers path, falling back to its .yml counterpart only if path
// does not exist. If neither exists, path is returned for a future write.
func DefaultYAML(path string) (string, error) {
	alternate := strings.TrimSuffix(path, ".yaml") + ".yml"
	for _, candidate := range []string{path, alternate} {
		_, err := os.Lstat(candidate)
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect configuration %s: %w", candidate, err)
		}
	}
	return path, nil
}
