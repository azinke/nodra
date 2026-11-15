package local

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

// cleanupBound limits each post-signal wait so Execute always returns.
func cleanupBound(grace time.Duration) time.Duration {
	if grace < time.Second {
		return time.Second
	}
	return grace
}

func exitCodeFromWait(waitErr error) (int, error) {
	if waitErr == nil {
		return 0, nil
	}
	var exitError *exec.ExitError
	if errors.As(waitErr, &exitError) {
		return exitError.ExitCode(), nil
	}
	return 0, waitErr
}

type outputPipes struct {
	stdoutWriter, stderrWriter *os.File
	readers                    []*os.File
	writers                    []io.Writer
	failed                     chan error
	done                       chan error
	closeOnce                  sync.Once
	forced                     chan struct{}
}

func newOutputPipes(output engine.JobOutput) (*outputPipes, error) {
	pipes := &outputPipes{forced: make(chan struct{})}
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	pipes.stdoutWriter, pipes.stderrWriter = stdoutWriter, stdoutWriter
	pipes.readers = []*os.File{stdoutReader}
	pipes.writers = []io.Writer{output.Stdout}
	// Like os/exec, share one pipe when both streams use the same writer so
	// the writer is never called concurrently by this backend.
	if !sameWriter(output.Stdout, output.Stderr) {
		stderrReader, stderrWriter, err := os.Pipe()
		if err != nil {
			stdoutReader.Close()
			stdoutWriter.Close()
			return nil, err
		}
		pipes.stderrWriter = stderrWriter
		pipes.readers = append(pipes.readers, stderrReader)
		pipes.writers = append(pipes.writers, output.Stderr)
	}
	pipes.failed = make(chan error, len(pipes.readers))
	pipes.done = make(chan error, len(pipes.readers))
	return pipes, nil
}

func sameWriter(a, b io.Writer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

func (pipes *outputPipes) closeWriters() {
	pipes.stdoutWriter.Close()
	if pipes.stderrWriter != pipes.stdoutWriter {
		pipes.stderrWriter.Close()
	}
}

func (pipes *outputPipes) closeReaders() {
	for _, reader := range pipes.readers {
		reader.Close()
	}
}

// outputChunkSize bounds each Write handed to a caller writer.
const outputChunkSize = 32 * 1024

// startCopying pumps every pipe to its writer. Each Write, at most one in
// flight per pipe, must return within writeBound; otherwise the pump reports a
// failure (which triggers group cleanup) and abandons the stuck Write.
func (pipes *outputPipes) startCopying(writeBound time.Duration) {
	for i, reader := range pipes.readers {
		go func(reader *os.File, writer io.Writer) {
			err := copyWithWriteBound(writer, reader, writeBound)
			select {
			case <-pipes.forced:
				// Reads fail after drain closes the pipe; that is reported there.
				if errors.Is(err, os.ErrClosed) {
					err = nil
				}
			default:
			}
			if err != nil {
				err = fmt.Errorf("copy command output: %w", err)
				pipes.failed <- err
				reader.Close()
			}
			pipes.done <- err
		}(reader, pipes.writers[i])
	}
}

type writeResult struct {
	n   int
	err error
}

func copyWithWriteBound(writer io.Writer, reader io.Reader, bound time.Duration) error {
	timer := time.NewTimer(bound)
	timer.Stop()
	defer timer.Stop()
	for {
		// A fresh buffer per chunk: an abandoned Write may still hold the
		// previous one.
		buffer := make([]byte, outputChunkSize)
		n, readErr := reader.Read(buffer)
		if n > 0 {
			results := make(chan writeResult, 1)
			go func(chunk []byte) {
				written, err := writer.Write(chunk)
				results <- writeResult{written, err}
			}(buffer[:n])
			timer.Reset(bound)
			select {
			case result := <-results:
				timer.Stop()
				if result.err != nil {
					return result.err
				}
				if result.n != n {
					return io.ErrShortWrite
				}
			case <-timer.C:
				return fmt.Errorf("output writer blocked for more than %s", bound)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// drain waits for every output pipe to reach EOF. Pipes still held open after
// the process group is gone belong to processes that escaped the group; they
// are closed and reported with exec.ErrWaitDelay rather than waited on.
func (pipes *outputPipes) drain(bound time.Duration) error {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	var errs []error
	for remaining := len(pipes.readers); remaining > 0; remaining-- {
		select {
		case err := <-pipes.done:
			errs = append(errs, err)
		case <-timer.C:
			pipes.closeOnce.Do(func() { close(pipes.forced) })
			pipes.closeReaders()
			errs = append(errs, fmt.Errorf("command output still open %s after the process group exited: %w", bound, exec.ErrWaitDelay))
			// A Write already in progress cannot be interrupted; a copy
			// goroutine stuck in one is abandoned rather than waited on.
			abandon := time.NewTimer(bound)
			defer abandon.Stop()
			for ; remaining > 0; remaining-- {
				select {
				case err := <-pipes.done:
					errs = append(errs, err)
				case <-abandon.C:
					errs = append(errs, errors.New("output writer did not return; abandoning output copy"))
					return errors.Join(errs...)
				}
			}
			return errors.Join(errs...)
		}
	}
	pipes.closeReaders()
	return errors.Join(errs...)
}
