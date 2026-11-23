package logs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

type events struct{}

func (events) Emit(context.Context, engine.Event) error { return nil }

func TestInterleavedStreamsHaveIndependentTerminalSanitizers(t *testing.T) {
	store, err := storelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identity := engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}
	ready := false
	recorder := New(store, events{}, func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
		return engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard}, nil
	}, func(got engine.JobIdentity) { ready = got == identity })
	defer recorder.Close()
	output, err := recorder.Output(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	for _, write := range []struct {
		output io.Writer
		text   string
	}{
		{output.Stdout, "\x1b]0;title"}, {output.Stderr, "fatal error\r"}, {output.Stdout, "\x07"}, {output.Stderr, "\n"},
	} {
		if _, err := io.WriteString(write.output, write.text); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.Emit(context.Background(), engine.Event{
		Type: engine.EventJobAttemptFinished, RunID: "r", JobID: "build", Attempt: 1, Status: engine.StatusFailed,
		ExitCode: 1, FailureKind: workflow.FailureScript,
	}); err != nil {
		t.Fatal(err)
	}
	record, err := store.Lookup("logs", identity.AttemptID()[:8], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var persisted bytes.Buffer
	if err := store.Read(record, &persisted); err != nil {
		t.Fatal(err)
	}
	if !ready || persisted.String() != "fatal error\n" {
		t.Fatalf("stderr swallowed by stdout control sequence: ready=%v content=%q", ready, persisted.String())
	}
	var metadata Metadata
	if err := json.Unmarshal(record.Metadata, &metadata); err != nil || metadata.FailureKind != workflow.FailureScript {
		t.Fatalf("persisted failure metadata = %#v, %v", metadata, err)
	}
}

type eventFunc func(context.Context, engine.Event) error

func (emit eventFunc) Emit(ctx context.Context, event engine.Event) error { return emit(ctx, event) }

type snapshotBackend struct{ exitCode int }

func (snapshotBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend snapshotBackend) Execute(context.Context, engine.JobInvocation, engine.JobOutput) (engine.JobResult, error) {
	return engine.JobResult{ExitCode: backend.exitCode}, nil
}

type snapshotSecrets struct{}

func (snapshotSecrets) Resolve(context.Context, secret.Ref) (secret.Value, error) {
	return secret.NewValue([]byte("sensitive-secret-value"))
}

func readSnapshot(t *testing.T, store storage.Store, id string) (storage.Record, engine.RunSnapshot, string) {
	t.Helper()
	record, err := store.Lookup("runs", id, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err := store.Read(record, &data); err != nil {
		t.Fatal(err)
	}
	var snapshot engine.RunSnapshot
	if err := json.Unmarshal(data.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	return record, snapshot, data.String()
}

func TestChildEventsKeepRootSnapshotAndStripNestedDiagnostics(t *testing.T) {
	const rootID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const childID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	store, err := storelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recorder := New(store, events{}, func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
		return engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard}, nil
	}, func(engine.JobIdentity) {})
	defer recorder.Close()
	recorder.plan = &engine.PlanSnapshot{}
	for _, id := range []string{rootID, childID} {
		if err := recorder.Emit(context.Background(), engine.Event{Type: engine.EventRunStarted, RunID: id}); err != nil {
			t.Fatal(err)
		}
		identity := engine.JobIdentity{RunID: id, JobID: "same", Attempt: 1}
		output, err := recorder.Output(context.Background(), identity)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(output.Stdout, id); err != nil {
			t.Fatal(err)
		}
		if err := recorder.Emit(context.Background(), engine.Event{
			Type: engine.EventJobAttemptFinished, RunID: id, JobID: "same", Attempt: 1, Status: engine.StatusSuccess,
		}); err != nil {
			t.Fatal(err)
		}
		record, err := store.Lookup("logs", identity.AttemptID(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var data bytes.Buffer
		if err := store.Read(record, &data); err != nil || data.String() != id {
			t.Fatalf("log = %q, err=%v", data.String(), err)
		}
	}
	diagnostics := []workflow.Diagnostic{{Message: "sensitive-diagnostic"}}
	result := engine.RunResult{ID: rootID, Diagnostics: diagnostics, Children: []engine.RunResult{
		{ID: childID, Diagnostics: diagnostics, Children: []engine.RunResult{{ID: "grandchild", Diagnostics: diagnostics}}},
	}}
	notice := workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "cli.environment.timer.manual", Message: "Manual cleanup required"}
	if err := recorder.SaveRun(result, notice); err != nil {
		t.Fatal(err)
	}
	_, snapshot, data := readSnapshot(t, store, rootID)
	if strings.Contains(data, "sensitive-diagnostic") || snapshot.ID != rootID || snapshot.Result.Children[0].ID != childID {
		t.Fatalf("snapshot = %s", data)
	}
	if got := snapshot.Result.Diagnostics; len(got) != 1 || got[0].Code != notice.Code || got[0].Message != notice.Message {
		t.Fatalf("retained diagnostics = %+v, want %+v", got, notice)
	}
	if len(result.Diagnostics) != 1 || len(result.Children[0].Diagnostics) != 1 {
		t.Fatal("saving mutated the caller's diagnostics")
	}
}

func TestRunSnapshotPersistsInitialGraphAndTerminalResultsWithoutSecrets(t *testing.T) {
	for _, mode := range []string{"success", "failure", "canceled", "event-error"} {
		t.Run(mode, func(t *testing.T) {
			store, err := storelocal.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var initialRecord storage.Record
			sink := eventFunc(func(_ context.Context, event engine.Event) error {
				if event.Type == engine.EventRunStarted {
					record, snapshot, _ := readSnapshot(t, store, event.RunID)
					initialRecord = record
					if snapshot.ID != event.RunID || snapshot.Result != nil || len(snapshot.Plan.Jobs) != 2 ||
						snapshot.Plan.Name != "Release" || len(snapshot.Plan.Variables) != 1 ||
						snapshot.Plan.Variables[0].Name != "TARGET" || snapshot.Plan.Variables[0].Expand == nil ||
						*snapshot.Plan.Variables[0].Expand || snapshot.Plan.Jobs[0].Image != "alpine:3.20" {
						t.Fatalf("initial plan missing before run: %+v", snapshot)
					}
					if group := snapshot.Plan.Jobs[1].Group; group == nil || *group != (workflow.Group{Name: "Deploy:Blue", Order: 3}) {
						t.Fatalf("initial plan stage group = %#v", group)
					}
					if mode == "canceled" {
						cancel()
					}
					if mode == "event-error" {
						return errors.New("event delivery failed")
					}
				}
				return nil
			})
			recorder := New(store, sink, func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
				return engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard}, nil
			}, func(engine.JobIdentity) {})
			defer recorder.Close()
			backend := snapshotBackend{}
			if mode == "failure" {
				backend.exitCode = 1
			}
			runner, err := engine.New(engine.Options{
				Backends: map[string]engine.Backend{"primary": backend, "secondary": backend},
				Events:   recorder, Output: recorder.Output, Secrets: snapshotSecrets{},
			})
			if err != nil {
				t.Fatal(err)
			}
			graph, err := workflow.NewWithPolicies([]workflow.Job{
				{
					ID: "build", Description: "Compile the application", Action: workflow.Command{
						Path: "sensitive-command", Args: []string{"sensitive-argument"},
						Dir: "sensitive-directory", Env: map[string]string{"SENSITIVE_ENV": "sensitive-env-value"},
						Image: "alpine:3.20",
					},
					Secrets: map[string]string{"sensitive-binding": "SENSITIVE_TOKEN"},
				},
				{
					ID: "deploy", Action: workflow.Command{Path: "sensitive-deploy"},
					Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}},
					Group:        &workflow.Group{Name: "Deploy:Blue", Order: 3},
					Manual:       true, AllowFailure: true, ManualConfirmation: "Confirm deployment",
					Retries: 1, RetryPolicy: &workflow.RetryPolicy{ExitCodes: []int{17}},
					Interruptible: true, ResourceGroup: "sensitive-resource-key",
				},
			}, "Release", []workflow.VariableDefinition{{
				Name: "TARGET", Description: "Deployment destination", Options: []string{"staging"}, Expand: boolPointer(false),
			}}, workflow.Policies{AutoCancel: workflow.AutoCancelPolicy{OnNewCommit: workflow.AutoCancelNone}})
			if err != nil {
				t.Fatal(err)
			}
			planned, err := runner.Plan(ctx, engine.PlanRequest{
				Workflow: graph, Backend: "primary", BackendOverrides: map[string]string{"deploy": "secondary"},
				SecretGrants: []engine.SecretGrant{{
					JobID: "build", Binding: "sensitive-binding",
					Ref: secret.Ref{Scope: "sensitive-scope", Name: "sensitive-ref"},
				}},
			})
			if err != nil || planned.Plan == nil {
				t.Fatalf("plan failed: %+v, %v", planned.Diagnostics, err)
			}
			recorder.SetPlan(planned.Plan)
			result, runErr := runner.Run(ctx, planned.Plan, engine.RunOptions{Concurrency: 1})
			if (mode == "event-error") != (runErr != nil) {
				t.Fatalf("unexpected run error for %s: %v", mode, runErr)
			}
			_, initial, _ := readSnapshot(t, store, result.ID)
			if initial.Result != nil {
				t.Fatal("terminal result was saved before SaveRun")
			}
			result.Diagnostics = []workflow.Diagnostic{{Message: "sensitive-diagnostic"}}
			if err := recorder.SaveRun(result); err != nil {
				t.Fatal(err)
			}
			record, snapshot, raw := readSnapshot(t, store, result.ID[:2])
			if snapshot.Result == nil {
				t.Fatal("terminal result missing")
			}
			if snapshot.Result.WorkflowName != "Release" || len(snapshot.Result.Variables) != 1 ||
				snapshot.Result.Variables[0].Name != "TARGET" || snapshot.Result.Jobs[0].Description != "Compile the application" ||
				snapshot.Result.Jobs[1].ManualConfirmation != "Confirm deployment" {
				t.Fatalf("terminal result metadata missing: %+v", snapshot.Result)
			}
			want := result
			want.Diagnostics = nil
			if !reflect.DeepEqual(*snapshot.Result, want) {
				t.Fatalf("terminal result changed: got=%+v want=%+v", *snapshot.Result, want)
			}
			if !record.Created.Equal(initialRecord.Created) || !record.Expires.Equal(initialRecord.Expires) {
				t.Fatal("terminal update changed retention")
			}
			deploy := snapshot.Plan.Jobs[1]
			if deploy.ID != "deploy" || !deploy.AllowFailure || !deploy.Manual || deploy.Backend != "secondary" ||
				len(deploy.Dependencies) != 1 || deploy.Dependencies[0].JobID != "build" ||
				deploy.Group == nil || *deploy.Group != (workflow.Group{Name: "Deploy:Blue", Order: 3}) ||
				deploy.ManualConfirmation != "Confirm deployment" || deploy.Retries != 1 ||
				deploy.RetryPolicy == nil || deploy.RetryPolicy.ExitCodes[0] != 17 || !deploy.Interruptible ||
				snapshot.Plan.Policies == nil || snapshot.Plan.Policies.AutoCancel.OnNewCommit != workflow.AutoCancelNone {
				t.Fatalf("resolved display fields missing: %+v", deploy)
			}
			if snapshot.Plan.Jobs[0].Group != nil || snapshot.Plan.Jobs[0].Image != "alpine:3.20" || deploy.Image != "" {
				t.Fatalf("unexpected group or image metadata: %+v, %+v", snapshot.Plan.Jobs[0], deploy)
			}
			for _, sensitive := range []string{"sensitive-", "SENSITIVE_", `"command"`, `"env"`, `"secrets"`, `"diagnostics"`} {
				if strings.Contains(raw, sensitive) {
					t.Fatalf("snapshot leaked %q: %s", sensitive, raw)
				}
			}
			if err := recorder.SaveRun(engine.RunResult{ID: strings.Repeat("b", 32)}); err == nil {
				t.Fatal("accepted a result for another run")
			}
		})
	}
}

func boolPointer(value bool) *bool { return &value }

func TestFailedPublicationNeverAdvertisesLog(t *testing.T) {
	store, err := storelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identity := engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}
	_, err = storage.Publish(store, storage.Record{
		Version: 1, Kind: "logs", ID: identity.AttemptID(), Created: time.Now(), Expires: time.Now().Add(time.Hour),
	}, bytes.NewBufferString("already present"))
	if err != nil {
		t.Fatal(err)
	}
	ready := false
	recorder := New(store, events{}, func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
		return engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard}, nil
	}, func(engine.JobIdentity) { ready = true })
	defer recorder.Close()
	if _, err := recorder.Output(context.Background(), identity); err != nil {
		t.Fatal(err)
	}
	err = recorder.Emit(context.Background(), engine.Event{
		Type: engine.EventJobAttemptFinished, RunID: "r", JobID: "build", Attempt: 1, Status: engine.StatusSuccess,
	})
	if err == nil || ready {
		t.Fatalf("failed publication was advertised: ready=%v error=%v", ready, err)
	}
}
