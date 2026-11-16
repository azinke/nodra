package engine

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

func BenchmarkRunPolicyFreeGraph(b *testing.B) {
	runWorkflowBenchmark(b, 512, false, false, false)
}

func BenchmarkRunRetryGraph(b *testing.B) {
	runWorkflowBenchmark(b, 128, true, false, false)
}

func BenchmarkRunDelayedGraph(b *testing.B) {
	runWorkflowBenchmark(b, 128, false, true, false)
}

func BenchmarkRunResourceContentionGraph(b *testing.B) {
	runWorkflowBenchmark(b, 128, false, false, true)
}

func BenchmarkRunParallelPolicyFreeGraphs(b *testing.B) {
	jobs := make([]workflow.Job, 128)
	for index := range jobs {
		jobs[index] = workflow.Job{ID: fmt.Sprintf("job-%04d", index), Action: workflow.Command{Path: "test"}}
	}
	graph, err := workflow.New(jobs)
	if err != nil {
		b.Fatal(err)
	}
	runner, err := New(Options{Backends: map[string]Backend{"test": resultBackend{run: func(context.Context, JobInvocation) (JobResult, error) {
		return JobResult{}, nil
	}}}})
	if err != nil {
		b.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "test"})
	if err != nil || planned.Plan == nil {
		b.Fatalf("plan = %#v, %v", planned, err)
	}

	b.ReportAllocs()
	b.SetParallelism(2)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			result, err := runner.Run(context.Background(), planned.Plan, RunOptions{Concurrency: 8})
			if err != nil || result.Outcome != OutcomeSuccess {
				b.Errorf("run outcome = %s, %v", result.Outcome, err)
			}
		}
	})
}

func runWorkflowBenchmark(b *testing.B, jobCount int, retries, delayed, resourceContention bool) {
	jobs := make([]workflow.Job, jobCount)
	for index := range jobs {
		job := workflow.Job{ID: fmt.Sprintf("job-%04d", index), Action: workflow.Command{Path: "test"}}
		if retries {
			job.Retries = 1
			job.RetryPolicy = &workflow.RetryPolicy{When: []workflow.FailureKind{workflow.FailureScript}}
		}
		if delayed {
			job.Delay = time.Hour
		}
		if resourceContention {
			job.ResourceGroup = "benchmark"
		}
		jobs[index] = job
	}
	graph, err := workflow.New(jobs)
	if err != nil {
		b.Fatal(err)
	}
	backend := resultBackend{run: func(_ context.Context, invocation JobInvocation) (JobResult, error) {
		if retries && invocation.Attempt == 1 {
			return JobResult{ExitCode: 1}, nil
		}
		return JobResult{}, nil
	}}
	runner, err := New(Options{Backends: map[string]Backend{"test": backend}})
	if err != nil {
		b.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "test"})
	if err != nil || planned.Plan == nil {
		b.Fatalf("plan = %#v, %v", planned, err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		options := RunOptions{Concurrency: 8}
		if delayed {
			options.Clock = newBenchmarkClock()
		}
		result, err := runner.Run(context.Background(), planned.Plan, options)
		if err != nil || result.Outcome != OutcomeSuccess {
			b.Fatalf("run outcome = %s, %v", result.Outcome, err)
		}
	}
}

type benchmarkClock struct {
	mu  sync.Mutex
	now time.Time
}

func newBenchmarkClock() *benchmarkClock {
	return &benchmarkClock{now: time.Unix(100, 0)}
}

func (clock *benchmarkClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *benchmarkClock) NewTimer(delay time.Duration) Timer {
	clock.mu.Lock()
	clock.now = clock.now.Add(delay)
	now := clock.now
	clock.mu.Unlock()
	channel := make(chan time.Time, 1)
	channel <- now
	return benchmarkTimer{channel: channel}
}

type benchmarkTimer struct {
	channel chan time.Time
}

func (timer benchmarkTimer) C() <-chan time.Time { return timer.channel }
func (benchmarkTimer) Stop() bool                { return false }
func (benchmarkTimer) Reset(time.Duration) bool  { return false }
