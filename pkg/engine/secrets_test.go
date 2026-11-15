package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type testSecrets struct {
	calls []secret.Ref
	err   error
}

func (p *testSecrets) Resolve(_ context.Context, ref secret.Ref) (secret.Value, error) {
	p.calls = append(p.calls, ref)
	if p.err != nil {
		return secret.Value{}, p.err
	}
	return secret.NewValue([]byte(fmt.Sprintf("credential-%d", len(p.calls))))
}

type credentialBackend struct {
	t          *testing.T
	executions int
	fail       bool
}

var errCredentialBackend = errors.New("backend failed")

func (b *credentialBackend) Check(_ context.Context, job workflow.Job) ([]workflow.Diagnostic, error) {
	if _, exists := job.Action.Env["TOKEN"]; exists {
		b.t.Fatal("secret leaked into planning/recheck environment")
	}
	return nil, nil
}

func (b *credentialBackend) Execute(_ context.Context, invocation JobInvocation, output JobOutput) (JobResult, error) {
	b.executions++
	if invocation.Job.ID == "public" {
		if len(invocation.Secrets) != 0 {
			b.t.Fatal("unprivileged job received secrets")
		}
		return JobResult{}, nil
	}
	value := invocation.Secrets["TOKEN"]
	raw := value.Reveal()
	if len(raw) == 0 || len(invocation.Secrets) != 1 {
		b.t.Fatal("missing or excess approved secret bindings")
	}
	if _, err := output.Stdout.Write(raw[:4]); err != nil {
		return JobResult{}, err
	}
	if _, err := output.Stdout.Write(raw[4:]); err != nil {
		return JobResult{}, err
	}
	if _, err := io.WriteString(output.Stdout, " tail"); err != nil {
		return JobResult{}, err
	}
	if _, err := output.Stderr.Write(raw); err != nil {
		return JobResult{}, err
	}
	if b.fail {
		return JobResult{}, fmt.Errorf("%w with %s", errCredentialBackend, raw)
	}
	return JobResult{ExitCode: 1}, nil
}

func TestSecretsRequireGrantsAndResolveOnlyOnAttempts(t *testing.T) {
	provider := &testSecrets{}
	backend := &credentialBackend{t: t}
	var stdout, stderr bytes.Buffer
	runner, err := New(Options{
		Backends: map[string]Backend{"fake": backend}, Secrets: provider,
		Output: func(context.Context, JobIdentity) (JobOutput, error) {
			return JobOutput{Stdout: &stdout, Stderr: &stderr}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t,
		workflow.Job{ID: "private", Action: workflow.Command{Path: "test"}, Retries: 1, Secrets: map[string]string{"token": "TOKEN"}},
		workflow.Job{ID: "public", Action: workflow.Command{Path: "test"}},
	)
	request := PlanRequest{Workflow: graph, Backend: "fake"}
	unapproved, err := runner.Plan(context.Background(), request)
	if err != nil || unapproved.Plan != nil || len(unapproved.Diagnostics) == 0 {
		t.Fatalf("unapproved plan: %+v, %v", unapproved, err)
	}
	request.SecretGrants = []SecretGrant{{JobID: "private", Binding: "token", Ref: secret.Ref{Scope: "default", Name: "token"}}}
	planned, err := runner.Plan(context.Background(), request)
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %+v, %v", planned, err)
	}
	request.SecretGrants[0].Ref.Name = "changed"
	if len(provider.calls) != 0 {
		t.Fatal("planning accessed credentials")
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{Concurrency: 1})
	if err != nil || result.Outcome != OutcomeFailed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if len(provider.calls) != 2 || provider.calls[0].Name != "token" || backend.executions != 3 {
		t.Fatalf("resolution/selection mismatch: %v, %d", provider.calls, backend.executions)
	}
	if stdout.String() != "[REDACTED] tail[REDACTED] tail" || stderr.String() != "[REDACTED][REDACTED]" {
		t.Fatalf("streams not redacted/finalized: %q, %q", stdout.String(), stderr.String())
	}
	provider.calls = nil
	request.Jobs = []string{"public"}
	planned, err = runner.Plan(context.Background(), request)
	if err != nil || planned.Plan == nil {
		t.Fatalf("public plan: %+v, %v", planned, err)
	}
	if _, err := runner.Run(context.Background(), planned.Plan, RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(provider.calls) != 0 {
		t.Fatal("unselected job resolved credentials")
	}
}

func TestMissingSecretNeverStartsBackend(t *testing.T) {
	provider := &testSecrets{err: secret.ErrNotFound}
	backend := &credentialBackend{t: t}
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Secrets: provider})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "private", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake",
		SecretGrants: []SecretGrant{{JobID: "private", Binding: "token", Ref: secret.Ref{Scope: "default", Name: "token"}}},
	})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %+v, %v", planned, err)
	}
	_, err = runner.Run(context.Background(), planned.Plan, RunOptions{})
	if !errors.Is(err, secret.ErrNotFound) || backend.executions != 0 {
		t.Fatalf("missing credential: %v, executions=%d", err, backend.executions)
	}
}

func TestSecretOutputFinalizedAndErrorSanitizedOnBackendFailure(t *testing.T) {
	provider := &testSecrets{}
	backend := &credentialBackend{t: t, fail: true}
	var output bytes.Buffer
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Secrets: provider,
		Output: func(context.Context, JobIdentity) (JobOutput, error) {
			return JobOutput{Stdout: &output}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "private", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake",
		SecretGrants: []SecretGrant{{JobID: "private", Binding: "token", Ref: secret.Ref{Scope: "default", Name: "token"}}},
	})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %+v, %v", planned, err)
	}
	_, err = runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err == nil || strings.Contains(err.Error(), "credential-1") || output.String() != "[REDACTED] tail" {
		t.Fatalf("failure leaked secret or lost final tail: err=%v output=%q", err, output.String())
	}
	if !errors.Is(err, errCredentialBackend) || errors.Unwrap(err) != nil {
		t.Fatal("sanitized error must preserve sentinel matching without exposing raw causes")
	}
}

func TestRedactionSplitOverlappingAndFinalTails(t *testing.T) {
	for _, parts := range [][]string{{"abc", "def", "ghi!"}, {"a", "b", "c", "d", "e", "f", "g", "h", "i!"}, {"abcdefghi!"}} {
		r := &redactions{}
		r.add([]byte("abcdefghi"))
		r.add([]byte("abc"))
		var output bytes.Buffer
		w := &redactingWriter{registry: r, writer: &output}
		for _, part := range parts {
			if _, err := io.WriteString(w, part); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.close(); err != nil {
			t.Fatal(err)
		}
		if output.String() != "[REDACTED]!" {
			t.Fatalf("%v => %q", parts, output.String())
		}
	}
	r := &redactions{}
	r.add([]byte("long-secret"))
	var output bytes.Buffer
	w := &redactingWriter{registry: r, writer: &output}
	if _, err := io.WriteString(w, "long-"); err != nil {
		t.Fatal(err)
	}
	if output.Len() != 0 {
		t.Fatal("possible secret prefix released early")
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if output.String() != "long-" {
		t.Fatalf("lost nonsecret tail: %q", output.String())
	}
}

func TestSecretBindingsAreImmutableAndRejectAmbiguity(t *testing.T) {
	original := map[string]string{"token": "TOKEN"}
	graph := newWorkflow(t, workflow.Job{ID: "private", Action: workflow.Command{Path: "test"}, Secrets: original})
	original["token"] = "CHANGED"
	jobs := graph.Jobs()
	jobs[0].Secrets["token"] = "CHANGED_AGAIN"
	if got := graph.Jobs()[0].Secrets; !reflect.DeepEqual(got, map[string]string{"token": "TOKEN"}) {
		t.Fatalf("mutable bindings: %v", got)
	}
	for _, bindings := range []map[string]string{{"a/b": "TOKEN"}, {"a": "BAD=NAME"}, {"a": "Token", "b": "TOKEN"}} {
		_, err := workflow.New([]workflow.Job{{ID: "x", Action: workflow.Command{Path: "test"}, Secrets: bindings}})
		if err == nil {
			t.Fatalf("accepted invalid bindings: %v", bindings)
		}
	}
	_, err := workflow.New([]workflow.Job{{ID: "x", Action: workflow.Command{Path: "test", Env: map[string]string{"token": "plain"}}, Secrets: map[string]string{"a": "TOKEN"}}})
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("accepted conflicting bindings: %v", err)
	}
}
