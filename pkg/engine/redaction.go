package engine

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sort"
	"sync"
	"unicode"
	"unicode/utf8"
)

type redactions struct {
	mu      sync.Mutex
	values  [][]byte
	known   map[string]struct{}
	buckets *[256][][]byte
}

type redactedError struct {
	cause   error
	message string
}

func (e *redactedError) Error() string        { return e.message }
func (e *redactedError) Is(target error) bool { return errors.Is(e.cause, target) }

func (r *redactions) sanitize(err error) error {
	if err == nil {
		return nil
	}
	message := r.text(err.Error())
	if message == err.Error() {
		return err
	}
	return &redactedError{cause: err, message: message}
}

func (r *redactions) text(value string) string {
	filtered, _ := r.filter([]byte(value), true)
	return string(filtered)
}

// textPrefix trims and retains at most limit bytes of redacted text. The
// registry owns immutable copies of the values, so matching only needs a copy
// of the slice while registrations and output streams continue independently.
func (r *redactions) textPrefix(value string, limit int) string {
	r.mu.Lock()
	values := slices.Clone(r.values)
	r.mu.Unlock()

	data := []byte(value)
	leading := len(data) - len(bytes.TrimLeftFunc(data, unicode.IsSpace))
	if leading > 0 {
		// A secret can itself include whitespace being trimmed.
		start, _ := firstSecret(data, values, leading)
		// A binary secret may start inside a rune. Its unmatched bytes
		// participate in the retained byte limit before UTF-8 repair.
		for start > 0 && start < len(data) && !utf8.RuneStart(data[start]) {
			start--
		}
		data = data[start:]
	}
	output := make([]byte, 0, min(len(data), limit))
	for len(data) > 0 && len(output) < limit {
		end := min(len(data), limit-len(output))
		// Keep the last rune whole until trailing whitespace is classified.
		for end < len(data) && !utf8.RuneStart(data[end]) {
			end++
		}
		start, width := firstSecret(data, values, end)
		output = append(output, data[:start]...)
		data = data[start:]
		if width != 0 {
			output = append(output, "[REDACTED]"...)
			data = data[width:]
		}
	}
	trimmed := bytes.TrimRightFunc(output, unicode.IsSpace)
	if len(trimmed) < len(output) && len(bytes.TrimSpace(data)) == 0 {
		// Trailing whitespace is retained if a later match would emit a
		// marker. Determine that without building the remaining output.
		if _, width := firstSecret(data, values, len(data)); width == 0 {
			output = trimmed
		}
	}
	return string(output[:min(len(output), limit)])
}

// firstSecret searches starts before end and looks beyond it only far enough
// to decide complete matches. Values are ordered longest first.
func firstSecret(data []byte, values [][]byte, end int) (start, width int) {
	start = end
	for _, value := range values {
		if start == 0 {
			break
		}
		lookahead := min(len(data)-start, len(value)-1)
		if index := bytes.Index(data[:start+lookahead], value); index >= 0 {
			start, width = index, len(value)
		}
	}
	return start, width
}

func (r *redactions) add(value []byte) {
	r.addMany([][]byte{value})
}

func (r *redactions) addMany(values [][]byte) {
	if len(values) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = make(map[string]struct{}, len(values))
	}
	start := len(r.values)
	for _, value := range values {
		if len(value) == 0 {
			continue
		}
		if _, exists := r.known[string(value)]; exists {
			continue
		}
		r.values = append(r.values, bytes.Clone(value))
		r.known[string(value)] = struct{}{}
	}
	if len(r.values) != start {
		sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
		if len(r.values) > 16 {
			buckets := new([256][][]byte)
			for _, value := range r.values {
				buckets[value[0]] = append(buckets[value[0]], value)
			}
			r.buckets = buckets
		}
	}
}

// Keep possible secret prefixes until another write or finalization disambiguates them.
func (r *redactions) filter(data []byte, final bool) (output, pending []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.values) == 0 {
		return data, nil
	}
	for len(data) > 0 {
		matched := 0
		values := r.values
		if r.buckets != nil {
			values = r.buckets[data[0]]
		}
		for _, value := range values {
			if !final && len(data) < len(value) && bytes.HasPrefix(value, data) {
				return output, bytes.Clone(data)
			}
			if bytes.HasPrefix(data, value) {
				matched = len(value)
				break
			}
		}
		if matched > 0 {
			output = append(output, "[REDACTED]"...)
			data = data[matched:]
		} else {
			output = append(output, data[0])
			data = data[1:]
		}
	}
	return output, nil
}

type redactingWriter struct {
	mu       sync.Mutex
	registry *redactions
	writer   io.Writer
	pending  []byte
}

func (w *redactingWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	output, pending := w.registry.filter(append(w.pending, data...), false)
	w.pending = pending
	if err := writeRedacted(w.writer, output); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (w *redactingWriter) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	output, _ := w.registry.filter(w.pending, true)
	w.pending = nil
	return writeRedacted(w.writer, output)
}

func writeRedacted(writer io.Writer, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	n, err := writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

func (r *redactions) wrap(output JobOutput) (JobOutput, func() error) {
	stdout := &redactingWriter{registry: r, writer: output.Stdout}
	stderr := &redactingWriter{registry: r, writer: output.Stderr}
	diagnosticDestination := output.Diagnostics
	if diagnosticDestination == nil {
		diagnosticDestination = output.Stderr
	}
	diagnostics := &redactingWriter{registry: r, writer: diagnosticDestination}
	previewDestination := output.Preview
	if previewDestination == nil {
		previewDestination = output.Stderr
	}
	preview := &redactingWriter{registry: r, writer: previewDestination}
	return JobOutput{Stdout: stdout, Stderr: stderr, Diagnostics: diagnostics, Preview: preview}, func() error {
		return errors.Join(stdout.close(), stderr.close(), diagnostics.close(), preview.close())
	}
}
