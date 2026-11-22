package oci

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

const maxServiceLogBytes = 1 << 20
const maxTotalServiceLogBytes = 8 << 20

type serviceLogBudget struct {
	mu        sync.Mutex
	remaining int
}

// Collect while the service and job run. After command completion, cancel
// without waiting for a daemon response: optional logs must not consume the
// attempt timeout or prevent artifact publication. The local runner owns
// process-tree cleanup and reaping. Its goroutine writes only to this buffer.
type serviceLogCollector struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	truncated bool
	err       error
	cancel    context.CancelFunc
	done      chan struct{}
	budget    *serviceLogBudget
}

func startServiceLogs(ctx context.Context, runtimePath string, environment []string, name string, budgets ...*serviceLogBudget) *serviceLogCollector {
	ctx, cancel := context.WithCancel(ctx)
	collector := &serviceLogCollector{cancel: cancel, done: make(chan struct{})}
	collector.budget = &serviceLogBudget{remaining: maxTotalServiceLogBytes}
	if len(budgets) > 0 && budgets[0] != nil {
		collector.budget = budgets[0]
	}
	variables := make(map[string]string, len(environment))
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			variables[key] = value
		}
	}
	// OCI runtime clients inherit the invoking process's working directory.
	// Followers use that same context, independent of disposable workspaces.
	runner, err := local.New(local.Options{Environment: variables, GracePeriod: 10 * time.Millisecond})
	if err != nil {
		collector.err = err
		cancel()
		close(collector.done)
		return collector
	}
	go func() {
		defer close(collector.done)
		result, err := runner.Execute(ctx, engine.JobInvocation{Job: workflow.Job{Action: workflow.Command{Path: runtimePath, Args: []string{"logs", "--follow", "--tail", "10000", name}}}}, engine.JobOutput{Stdout: collector, Stderr: collector})
		collector.mu.Lock()
		if ctx.Err() == nil {
			if err != nil {
				collector.err = err
			} else if result.ExitCode != 0 {
				collector.err = fmt.Errorf("runtime exited with status %d", result.ExitCode)
			}
		}
		collector.mu.Unlock()
	}()
	return collector
}

func (collector *serviceLogCollector) Write(data []byte) (int, error) {
	collector.mu.Lock()
	size := len(data)
	remaining := maxServiceLogBytes - collector.buffer.Len()
	if collector.budget != nil {
		collector.budget.mu.Lock()
		remaining = min(remaining, collector.budget.remaining)
		collector.budget.remaining -= min(size, remaining)
		collector.budget.mu.Unlock()
	}
	if size > remaining {
		data = data[:remaining]
		collector.truncated = true
	}
	_, _ = collector.buffer.Write(data)
	truncated := collector.truncated
	collector.mu.Unlock()
	if truncated {
		collector.cancel()
	}
	return size, nil
}

func diagnosticOutput(output engine.JobOutput) io.Writer {
	if output.Diagnostics != nil {
		return output.Diagnostics
	}
	return output.Stderr
}

func stopServiceLogs(resources serviceResources) {
	for _, collector := range resources.logs {
		collector.cancel()
	}
}

// Snapshot after required container cleanup to give startup and short-job
// output a chance to drain without extending the job's lifetime.
func writeServiceLogs(resources serviceResources, output io.Writer) {
	if output == nil {
		return
	}
	for index, collector := range resources.logs {
		collector.mu.Lock()
		data := bytes.Clone(collector.buffer.Bytes())
		err, truncated := collector.err, collector.truncated
		collector.mu.Unlock()
		fmt.Fprintf(output, "\n--- service %d logs ---\n", index+1)
		_, _ = output.Write(data)
		if err != nil {
			fmt.Fprintf(output, "\nservice %d logs unavailable: %v\n", index+1, err)
		}
		if truncated {
			fmt.Fprintln(output, "\n[service log truncated at 1 MiB]")
		}
	}
}
