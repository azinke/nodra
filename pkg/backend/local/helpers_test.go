package local

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type errorWriter struct{ err error }

func (writer errorWriter) Write([]byte) (int, error) { return 0, writer.err }

type cancelOnOutputWriter struct {
	mu        sync.Mutex
	buffer    []byte
	cancel    context.CancelFunc
	triggered chan outputSignal
	once      sync.Once
}

func (writer *cancelOnOutputWriter) Write(data []byte) (int, error) {
	writer.mu.Lock()
	writer.buffer = append(writer.buffer, data...)
	if strings.Contains(string(writer.buffer), "\n") {
		writer.once.Do(func() {
			signal := outputSignal{text: string(append([]byte(nil), writer.buffer...)), at: time.Now()}
			writer.cancel()
			writer.triggered <- signal
		})
	}
	writer.mu.Unlock()
	return len(data), nil
}

type outputSignal struct {
	text string
	at   time.Time
}

func waitUntil(t *testing.T, timeout time.Duration, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func executeWithin(t *testing.T, limit time.Duration, backend *Backend, job workflow.Job, output engine.JobOutput) (engine.JobResult, error) {
	t.Helper()
	type outcome struct {
		result engine.JobResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, output)
		done <- outcome{result, err}
	}()
	select {
	case got := <-done:
		return got.result, got.err
	case <-time.After(limit):
		t.Fatalf("Execute did not return within %s", limit)
		return engine.JobResult{}, nil
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
