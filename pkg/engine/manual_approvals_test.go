package engine

import (
	"context"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestRunLiveManualApprovals(t *testing.T) {
	for _, action := range []string{"approve", "close", "cancel"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			events := make(channelEventSink, 32)
			runner := newTestEngine(t, &fakeBackend{}, Options{Events: events})
			graph := newWorkflow(t,
				workflow.Job{ID: "approval", Manual: true, Action: workflow.Command{Path: "approval"}},
				workflow.Job{ID: "independent", Action: workflow.Command{Path: "independent"}},
				workflow.Job{ID: "dependent", Action: workflow.Command{Path: "dependent"},
					Dependencies: []workflow.Dependency{{JobID: "approval", Condition: workflow.OnSuccess}}},
			)
			executionPlan := plan(t, runner, graph)
			approvals := make(chan string, 1)
			type completedRun struct {
				result RunResult
				err    error
			}
			done := make(chan completedRun, 1)
			go func() {
				result, err := runner.Run(ctx, executionPlan, RunOptions{ManualApprovals: approvals, Concurrency: 1})
				done <- completedRun{result, err}
			}()
			var waiting, independentFinished bool
			for !waiting || !independentFinished {
				select {
				case <-ctx.Done():
					t.Fatalf("waiting = %v, independent finished = %v", waiting, independentFinished)
				case run := <-done:
					t.Fatalf("run completed before a controller action: %v, error %v", run.result.Outcome, run.err)
				case event := <-events:
					waiting = waiting || event.Type == EventJobWaiting && event.JobID == "approval"
					independentFinished = independentFinished || event.Type == EventJobFinished && event.JobID == "independent"
					if event.Type == EventJobStarted && event.JobID == "dependent" {
						t.Fatal("dependent started before approval")
					}
				}
			}
			var wantOutcome RunOutcome
			var wantManual, wantDependent JobStatus
			switch action {
			case "approve":
				approvals <- "approval"
				wantOutcome, wantManual, wantDependent = OutcomeSuccess, StatusSuccess, StatusSuccess
			case "close":
				close(approvals)
				wantOutcome, wantManual, wantDependent = OutcomeIncomplete, StatusManual, StatusSkipped
			case "cancel":
				cancel()
				wantOutcome, wantManual, wantDependent = OutcomeCanceled, StatusCanceled, StatusCanceled
			}
			select {
			case run := <-done:
				if run.err != nil || run.result.Outcome != wantOutcome || run.result.Jobs[0].Status != wantManual || run.result.Jobs[2].Status != wantDependent {
					t.Fatalf("run = %+v, error %v", run.result, run.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("run did not complete after controller action")
			}
		})
	}
}

func TestOptionalManualJobsCanBePlayedWhileRunIsActive(t *testing.T) {
	for _, play := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		backend := &gatedBackend{started: make(chan struct{}), release: make(chan struct{})}
		events := make(channelEventSink, 32)
		runner := newTestEngine(t, backend, Options{Events: events})
		graph := newWorkflow(t,
			workflow.Job{ID: "manual", Manual: true, AllowFailure: true, Action: workflow.Command{Path: "true"}},
			workflow.Job{ID: "running", Action: workflow.Command{Path: "true"}},
		)
		executionPlan := plan(t, runner, graph)
		approvals := make(chan string, 1)
		done := make(chan RunResult, 1)
		go func() {
			result, _ := runner.Run(ctx, executionPlan, RunOptions{ManualApprovals: approvals, Concurrency: 2})
			done <- result
		}()
		if play {
			awaitStatus := func(wanted EventType) {
				t.Helper()
				for {
					select {
					case <-ctx.Done():
						t.Fatalf("did not receive %s from optional job", wanted)
					case event := <-events:
						if event.Type == wanted && event.JobID == "manual" {
							return
						}
					}
				}
			}
			awaitStatus(EventJobWaiting)
			approvals <- "manual"
			awaitStatus(EventJobStarted)
		}
		close(backend.release)
		select {
		case result := <-done:
			expected := StatusManual
			if play {
				expected = StatusSuccess
			}
			if result.Outcome != OutcomeSuccess || result.Jobs[0].Status != expected || (len(result.LiveApprovals) == 1) != play {
				t.Fatalf("play %v: %+v", play, result)
			}
		case <-ctx.Done():
			t.Fatal("optional job kept run active")
		}
		cancel()
	}
}
