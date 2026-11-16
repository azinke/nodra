package artifact

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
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
