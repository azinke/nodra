package engine

import (
	"bytes"
	"errors"
	"io"
	"sort"
	"sync"
)

type redactions struct {
	mu     sync.Mutex
	values [][]byte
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
	message, _ := r.filter([]byte(err.Error()), true)
	if string(message) == err.Error() {
		return err
	}
	return &redactedError{cause: err, message: string(message)}
}

func (r *redactions) add(value []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.values {
		if bytes.Equal(existing, value) {
			return
		}
	}
	r.values = append(r.values, bytes.Clone(value))
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

// Keep possible secret prefixes until another write or finalization disambiguates them.
func (r *redactions) filter(data []byte, final bool) (output, pending []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(data) > 0 {
		matched := 0
		for _, value := range r.values {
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
	return JobOutput{Stdout: stdout, Stderr: stderr, Diagnostics: diagnostics}, func() error {
		return errors.Join(stdout.close(), stderr.close(), diagnostics.close())
	}
}
