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

const (
	maxServiceLogBytes      = 1 << 20
	maxTotalServiceLogBytes = 8 << 20
	serviceLogReadTimeout   = 500 * time.Millisecond
	totalServiceLogLimit    = "8 MiB total service log limit"
)

type serviceLogBudget struct {
	mu        sync.Mutex
	remaining int
}

type serviceLog struct {
	name        string
	label       string
	environment []string
	collector   *serviceLogCollector
	fallback    *serviceLogCollector
	exited      bool
}

// The local runner owns process-tree cleanup and reaping. Its goroutine writes
// only to this buffer, so a slow runtime cannot block an output writer.
type serviceLogCollector struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	truncated string
	sealed    bool
	err       error
	cancel    context.CancelFunc
	done      chan struct{}
	budget    *serviceLogBudget
}

func startServiceLogs(ctx context.Context, runtimePath string, environment []string, name string, follow bool, budget *serviceLogBudget) *serviceLogCollector {
	ctx, cancel := context.WithCancel(ctx)
	collector := &serviceLogCollector{cancel: cancel, done: make(chan struct{}), budget: budget}
	args := []string{"logs"}
	if follow {
		args = append(args, "--follow")
	}
	args = append(args, "--tail", "10000", name)
	go func() {
		defer close(collector.done)
		variables := make(map[string]string, len(environment))
		for _, entry := range environment {
			key, value, ok := strings.Cut(entry, "=")
			if ok {
				variables[key] = value
			}
		}
		// OCI clients inherit the invocation's working directory.
		runner, err := local.New(local.Options{Environment: variables, GracePeriod: 10 * time.Millisecond})
		var result engine.JobResult
		if err == nil {
			collectorOutput := engine.JobOutput{Stdout: collector, Stderr: collector}
			result, err = runner.Execute(ctx, engine.JobInvocation{Job: workflow.Job{Action: workflow.Command{Path: runtimePath, Args: args}}}, collectorOutput)
		}
		collector.mu.Lock()
		defer collector.mu.Unlock()
		if ctx.Err() == nil {
			if err != nil {
				collector.err = err
			} else if result.ExitCode != 0 {
				collector.err = fmt.Errorf("runtime exited with status %d", result.ExitCode)
			}
		}
	}()
	return collector
}

func (collector *serviceLogCollector) Write(data []byte) (int, error) {
	collector.mu.Lock()
	size := len(data)
	if collector.sealed {
		collector.mu.Unlock()
		return size, nil
	}
	remaining := maxServiceLogBytes - collector.buffer.Len()
	limit := "1 MiB per service limit"
	if collector.budget != nil {
		collector.budget.mu.Lock()
		if collector.budget.remaining < remaining {
			remaining = collector.budget.remaining
			limit = totalServiceLogLimit
		}
		collector.budget.remaining -= min(size, remaining)
		collector.budget.mu.Unlock()
	}
	if size > remaining {
		data = data[:remaining]
		collector.truncated = limit
		collector.sealed = true
	}
	_, _ = collector.buffer.Write(data)
	collector.mu.Unlock()
	if size > remaining {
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
	for _, log := range resources.logs {
		log.collector.stop()
		if log.fallback != nil {
			log.fallback.stop()
		}
	}
}

func (collector *serviceLogCollector) stop() {
	collector.mu.Lock()
	collector.sealed = true
	collector.mu.Unlock()
	collector.cancel()
}

// Retry empty captures while the containers still exist, keeping the followers
// active through cleanup. When there is an attempt deadline, final reads run
// alongside cleanup so they cannot spend time reserved for artifact publication.
func readMissingServiceLogs(ctx context.Context, runtimePath string, resources serviceResources, failed bool) context.CancelFunc {
	if len(resources.logs) == 0 || ctx.Err() != nil {
		return nil
	}
	_, hasDeadline := ctx.Deadline()
	ctx, cancel := context.WithTimeout(ctx, serviceLogReadTimeout)
	// Fallbacks must not consume the live followers' capture budget. Only
	// selected fallback output later counts against the retained byte limit.
	budget := &serviceLogBudget{remaining: maxTotalServiceLogBytes}
	var pending []*serviceLogCollector
	for index := range resources.logs {
		log := &resources.logs[index]
		if !failed && !log.exited {
			continue
		}
		follower := log.collector
		follower.mu.Lock()
		empty := follower.buffer.Len() == 0 && !follower.sealed
		follower.mu.Unlock()
		if empty {
			log.fallback = startServiceLogs(ctx, runtimePath, log.environment, log.name, false, budget)
			pending = append(pending, log.fallback)
		}
	}
	if len(pending) == 0 {
		cancel()
		return nil
	}
	if hasDeadline {
		return cancel
	}
	defer cancel()
	for _, collector := range pending {
		select {
		case <-collector.done:
		case <-ctx.Done():
			collector.mu.Lock()
			collector.sealed = true
			collector.err = fmt.Errorf("final read: %w", ctx.Err())
			collector.mu.Unlock()
		}
	}
	return nil
}

func writeServiceLogs(resources serviceResources, output io.Writer) {
	if output == nil {
		return
	}
	remaining := maxTotalServiceLogBytes
	if resources.logBudget != nil {
		resources.logBudget.mu.Lock()
		remaining = resources.logBudget.remaining
		resources.logBudget.mu.Unlock()
	}
	for index, log := range resources.logs {
		data, truncated, err := log.collector.snapshot()
		if len(data) == 0 && truncated == "" && log.fallback != nil {
			if fallbackData, fallbackLimit, fallbackErr := log.fallback.snapshot(); fallbackErr == nil {
				if len(fallbackData) > remaining {
					fallbackData, fallbackLimit = fallbackData[:remaining], totalServiceLogLimit
				}
				if len(fallbackData) != 0 || fallbackLimit != "" {
					data, err, truncated = fallbackData, nil, fallbackLimit
					remaining -= len(data)
				}
			} else if err == nil {
				err = fallbackErr
			}
		}
		fmt.Fprintf(output, "\n--- service %d logs (%s) ---\n", index+1, log.label)
		_, _ = output.Write(data)
		if err != nil {
			fmt.Fprintf(output, "\nservice %d logs unavailable: %v\n", index+1, err)
		}
		if truncated != "" {
			fmt.Fprintf(output, "\n[service log truncated: %s]\n", truncated)
		}
	}
}

func (collector *serviceLogCollector) snapshot() (data []byte, truncated string, err error) {
	collector.mu.Lock()
	defer collector.mu.Unlock()
	return bytes.Clone(collector.buffer.Bytes()), collector.truncated, collector.err
}
