package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/pathglob"
)

const (
	MaxDotenvBytes     = 5 << 10
	MaxDotenvVariables = 150
)

// ParseDotenv parses a bounded UTF-8 dotenv report without evaluating values.
// Duplicate names and control characters are rejected.
func ParseDotenv(source io.Reader) (map[string]string, error) {
	if source == nil {
		return nil, errors.New("dotenv report requires a reader")
	}
	data, err := io.ReadAll(io.LimitReader(source, MaxDotenvBytes))
	if err != nil {
		return nil, fmt.Errorf("read dotenv report: %w", err)
	}
	if len(data) >= MaxDotenvBytes {
		return nil, fmt.Errorf("dotenv report must be smaller than %d bytes", MaxDotenvBytes)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("dotenv report must be UTF-8")
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	result := make(map[string]string)
	if text == "" {
		return result, nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		name, value, ok := strings.Cut(line, "=")
		for _, character := range name {
			if unicode.IsControl(character) {
				return nil, fmt.Errorf("invalid dotenv assignment on line %d", i+1)
			}
		}
		name = strings.Trim(name, " \t\r\n\v\f")
		if !ok || !validDotenvName(name) {
			return nil, fmt.Errorf("invalid dotenv assignment on line %d", i+1)
		}
		for _, character := range value {
			if unicode.IsControl(character) {
				return nil, fmt.Errorf("invalid dotenv value on line %d", i+1)
			}
		}
		value = strings.Trim(value, " \t\r\n\v\f")
		if _, exists := result[name]; exists {
			return nil, fmt.Errorf("duplicate dotenv name on line %d", i+1)
		}
		if len(result) == MaxDotenvVariables {
			return nil, fmt.Errorf("dotenv report exceeds %d variables", MaxDotenvVariables)
		}
		result[name] = value
	}
	return result, nil
}

// ReadDotenvReports selects and parses dotenv files from a workspace.
func ReadDotenvReports(ctx context.Context, root string, patterns []string) (map[string]string, error) {
	result := make(map[string]string)
	if len(patterns) == 0 {
		return result, nil
	}
	var files []string
	seen := make(map[string]bool)
	for _, pattern := range patterns {
		matches, err := pathglob.Select(ctx, root, []string{pattern}, nil, MaxFiles)
		if err != nil {
			return nil, fmt.Errorf("select dotenv reports: %w", err)
		}
		for _, name := range matches {
			if seen[name] {
				continue
			}
			if len(files) == MaxFiles {
				return nil, fmt.Errorf("dotenv reports exceed %d files", MaxFiles)
			}
			files = append(files, name)
			seen[name] = true
		}
	}
	if len(files) == 0 {
		return result, nil
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open workspace for dotenv reports: %w", err)
	}
	defer rootFS.Close()
	for _, name := range files {
		source, err := rootFS.Open(name)
		if err != nil {
			return nil, fmt.Errorf("open dotenv report %q: %w", name, err)
		}
		variables, parseErr := ParseDotenv(source)
		closeErr := source.Close()
		if parseErr != nil || closeErr != nil {
			return nil, fmt.Errorf("read dotenv report %q: %w", name, errors.Join(parseErr, closeErr))
		}
		for key, value := range variables {
			result[key] = value
		}
	}
	return result, nil
}

func validDotenvName(name string) bool {
	if name == "" {
		return false
	}
	for _, character := range name {
		if (character < 'A' || character > 'Z') &&
			(character < 'a' || character > 'z') &&
			(character < '0' || character > '9') && character != '_' {
			return false
		}
	}
	return true
}
