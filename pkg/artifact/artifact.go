// Package artifact provides bounded, provider-neutral job artifact contracts.
// Artifact contents and manifests use the shared storage.Store blob mechanism.
// PublishWorkspace captures files from a producer workspace and Materialize
// writes a stored attempt into a consumer workspace.
package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// Hard ceilings for any stored artifact. Publication is bounded by Limits,
// which may only lower them, so stored artifacts stay readable when the
// configured limits change.
const (
	MaxFiles      = 50_000
	MaxFileBytes  = 1 << 30
	MaxTotalBytes = 4 << 30
)

// Limits bounds the files one attempt may publish.
type Limits struct {
	Files      int
	FileBytes  int64
	TotalBytes int64
}

// DefaultLimits returns the publication limits used when none are configured.
func DefaultLimits() Limits {
	return Limits{Files: 10_000, FileBytes: MaxFileBytes, TotalBytes: 1 << 30}
}

// CeilingLimits returns the hard ceilings as Limits.
func CeilingLimits() Limits {
	return Limits{Files: MaxFiles, FileBytes: MaxFileBytes, TotalBytes: MaxTotalBytes}
}

// Validate reports limits outside 1 and the hard ceilings.
func (limits Limits) Validate() error {
	switch {
	case limits.Files < 1 || limits.Files > MaxFiles:
		return fmt.Errorf("artifact file limit must be between 1 and %d", MaxFiles)
	case limits.FileBytes < 1 || limits.FileBytes > MaxFileBytes:
		return fmt.Errorf("artifact file size limit must be between 1 and %d bytes", int64(MaxFileBytes))
	case limits.TotalBytes < 1 || limits.TotalBytes > MaxTotalBytes:
		return fmt.Errorf("artifact total size limit must be between 1 and %d bytes", int64(MaxTotalBytes))
	}
	return nil
}

// ErrLimit reports an artifact exceeding its publication limits.
var ErrLimit = errors.New("artifact limit exceeded")

// LimitKind names a publication limit.
type LimitKind string

const (
	LimitFiles      LimitKind = "files"
	LimitFileBytes  LimitKind = "file_bytes"
	LimitTotalBytes LimitKind = "total_bytes"
)

// LimitError reports the publication limit an artifact exceeded. It matches
// ErrLimit.
type LimitError struct {
	Kind   LimitKind
	Limit  int64
	Detail string
}

func (e *LimitError) Error() string        { return ErrLimit.Error() + ": " + e.Detail }
func (e *LimitError) Is(target error) bool { return target == ErrLimit }

type When string

const (
	OnSuccess When = "on_success"
	OnFailure When = "on_failure"
	Always    When = "always"
)

// Output describes exact, workspace-relative files and symbolic links to snapshot.
// Patterns and directory expansion are deliberately not part of this contract.
// Capture does not evaluate the output condition.
type Output struct {
	paths      []string
	when       When
	metadata   Metadata
	expireIn   *time.Duration
	reportOnly map[string]bool
}

func NewOutput(paths []string, when When) (Output, error) {
	if when == "" {
		when = OnSuccess
	}
	if when != OnSuccess && when != OnFailure && when != Always {
		return Output{}, fmt.Errorf("unsupported artifact output condition %q", when)
	}
	if len(paths) == 0 || len(paths) > MaxFiles {
		return Output{}, fmt.Errorf("artifact output must contain between 1 and %d paths", MaxFiles)
	}
	cloned := append([]string(nil), paths...)
	seen := make(map[string]struct{}, len(cloned))
	for _, file := range cloned {
		if err := validatePath(file); err != nil {
			return Output{}, err
		}
		if _, ok := seen[file]; ok {
			return Output{}, fmt.Errorf("duplicate artifact path %q", file)
		}
		seen[file] = struct{}{}
	}
	return Output{paths: cloned, when: when}, nil
}

func (output Output) Paths() []string { return append([]string(nil), output.paths...) }
func (output Output) When() When      { return output.when }

// Input lists producer jobs; runtime input selection is not implemented.
type Input struct {
	producers []string
}

func NewInput(producers []string) (Input, error) {
	if len(producers) > 50 {
		return Input{}, errors.New("artifact input must contain no more than 50 producers")
	}
	cloned := append([]string(nil), producers...)
	seen := make(map[string]struct{}, len(cloned))
	for _, producer := range cloned {
		if producer == "" || len(producer) > 255 || !utf8.ValidString(producer) || strings.ContainsRune(producer, 0) {
			return Input{}, errors.New("artifact producer ID must be non-empty, valid UTF-8, NUL-free, and at most 255 bytes")
		}
		if _, ok := seen[producer]; ok {
			return Input{}, fmt.Errorf("duplicate artifact producer %q", producer)
		}
		seen[producer] = struct{}{}
	}
	return Input{producers: cloned}, nil
}

func (input Input) Producers() []string { return append([]string(nil), input.producers...) }

type Identity struct {
	RunID   string
	JobID   string
	Attempt int
}

func (identity Identity) validate() error {
	if identity.RunID == "" || identity.JobID == "" || len(identity.RunID) > 255 || len(identity.JobID) > 255 ||
		!utf8.ValidString(identity.RunID) || !utf8.ValidString(identity.JobID) ||
		strings.ContainsRune(identity.RunID, 0) || strings.ContainsRune(identity.JobID, 0) || identity.Attempt < 1 {
		return errors.New("invalid artifact snapshot identity")
	}
	return nil
}

func copyBounded(ctx context.Context, destination io.Writer, source io.Reader, limit int64) (int64, error) {
	if ctx == nil || destination == nil || source == nil {
		return 0, errors.New("artifact copy requires context, source, and destination")
	}
	buffer := make([]byte, 32<<10)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, readErr := source.Read(buffer)
		if n > 0 {
			written += int64(n)
			if written > limit {
				return written, errors.New("artifact exceeded its declared size")
			}
			if err := ctx.Err(); err != nil {
				return written, err
			}
			count, writeErr := destination.Write(buffer[:n])
			if writeErr != nil {
				return written, writeErr
			}
			if count != n {
				return written, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return written, nil
			}
			return written, readErr
		}
		if n == 0 {
			return written, io.ErrNoProgress
		}
	}
}

func validatePath(name string) error {
	if name == "" || len(name) > 4096 || !utf8.ValidString(name) || strings.ContainsRune(name, 0) ||
		strings.ContainsAny(name, `\*?[]{}:`) || strings.HasPrefix(name, "/") || path.Clean(name) != name {
		return fmt.Errorf("invalid artifact path %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid artifact path %q", name)
		}
	}
	return nil
}
