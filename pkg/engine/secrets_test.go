package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/secretfiles"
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
	return secret.NewValue(fmt.Appendf(nil, "credential-%d", len(p.calls)))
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
			return JobOutput{Stdout: &stdout, Stderr: &stderr, Preview: io.Discard}, nil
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

func TestAllJobSecretGrantsAndSpecificPrecedence(t *testing.T) {
	provider := &testSecrets{}
	runner, err := New(Options{Backends: map[string]Backend{"fake": &fakeBackend{}}, Secrets: provider})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t,
		workflow.Job{ID: "one", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}},
		workflow.Job{ID: "two", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}},
		workflow.Job{ID: "public", Action: workflow.Command{Path: "test"}},
	)
	shared := SecretGrant{JobID: AllJobsSecretGrant, Binding: "token", Ref: secret.Ref{Scope: "default", Name: "shared"}}
	specific := SecretGrant{JobID: "two", Binding: "token", Ref: secret.Ref{Scope: "default", Name: "specific"}}
	unused := SecretGrant{JobID: AllJobsSecretGrant, Binding: "unused", Ref: secret.Ref{Scope: "default", Name: "unused"}}
	var plan *Plan
	for _, grants := range [][]SecretGrant{{shared, specific, unused}, {specific, unused, shared}} {
		result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake", SecretGrants: grants})
		if err != nil || result.Plan == nil {
			t.Fatalf("plan=%+v err=%v", result, err)
		}
		plan = result.Plan
		for _, job := range result.Plan.Jobs() {
			switch job.Job().ID {
			case "one":
				if job.grants["token"] != shared.Ref {
					t.Fatalf("all-job grant missing: %#v", job.grants)
				}
			case "two":
				if job.grants["token"] != specific.Ref {
					t.Fatalf("specific grant did not override: %#v", job.grants)
				}
			case "public":
				if job.grants["token"] != shared.Ref || job.job.Secrets["token"] != "token" {
					t.Fatalf("automatic grant missing: %#v", job.grants)
				}
			}
		}
	}
	if len(provider.calls) != 0 {
		t.Fatal("planning resolved secrets")
	}
	result, err := runner.Run(context.Background(), plan, RunOptions{Concurrency: 1})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("run=%+v err=%v", result, err)
	}
	resolved := make(map[secret.Ref]int)
	for _, ref := range provider.calls {
		resolved[ref]++
	}
	if len(provider.calls) != 6 || resolved[shared.Ref] != 2 || resolved[specific.Ref] != 1 || resolved[unused.Ref] != 3 {
		t.Fatalf("wrong secrets resolved: %#v", provider.calls)
	}
}

type staticRuntimeVariables map[string]RuntimeVariable

func (variables staticRuntimeVariables) Variables(context.Context, VariableRequest) (map[string]RuntimeVariable, error) {
	return variables, nil
}

func TestAutomaticGrantPreservesRuntimeVariableWithoutResolvingSecret(t *testing.T) {
	value, err := secret.NewValue([]byte("existing"))
	if err != nil {
		t.Fatal(err)
	}
	provider := &testSecrets{err: errors.New("must not resolve overridden grant")}
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		if got := string(invocation.Secrets["TOKEN"].Reveal()); got != "existing" {
			t.Errorf("runtime variable = %q", got)
		}
		return JobResult{}, nil
	}}
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Secrets: provider,
		Variables: staticRuntimeVariables{"TOKEN": {Value: value}}})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "test"}})
	plan, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake",
		SecretGrants: []SecretGrant{{JobID: "*", Binding: "TOKEN", Ref: secret.Ref{Scope: "default", Name: "token"}}}})
	if err != nil || plan.Plan == nil {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	result, err := runner.Run(context.Background(), plan.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess || len(provider.calls) != 0 {
		t.Fatalf("run=%+v err=%v calls=%v", result, err, provider.calls)
	}
}

func TestAutomaticGrantWithUnrelatedRuntimeVariable(t *testing.T) {
	value, err := secret.NewValue([]byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	provider := &testSecrets{}
	backend := extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		if string(invocation.Secrets["TOKEN"].Reveal()) != "credential-1" ||
			string(invocation.Secrets["OTHER"].Reveal()) != "other" {
			t.Error("automatic grant or unrelated runtime variable missing")
		}
		return JobResult{}, nil
	}}
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Secrets: provider,
		Variables: staticRuntimeVariables{"OTHER": {Value: value}}})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "test"}})
	plan, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake",
		SecretGrants: []SecretGrant{{JobID: "*", Binding: "TOKEN", Ref: secret.Ref{Scope: "default", Name: "token"}}}})
	if err != nil || plan.Plan == nil {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	result, err := runner.Run(context.Background(), plan.Plan, RunOptions{})
	if err != nil || result.Outcome != OutcomeSuccess || len(provider.calls) != 1 {
		t.Fatalf("run=%+v err=%v calls=%v", result, err, provider.calls)
	}
}

func TestAutomaticGrantRequiresUnambiguousEnvironmentName(t *testing.T) {
	runner, err := New(Options{Backends: map[string]Backend{"fake": &fakeBackend{}}, Secrets: &testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "job", Action: workflow.Command{Path: "test"}})
	ref := secret.Ref{Scope: "default", Name: "token"}
	for _, grants := range [][]SecretGrant{
		{{JobID: "*", Binding: "not-an-env-name", Ref: ref}},
		{{JobID: "*", Binding: "TOKEN", Ref: ref}, {JobID: "*", Binding: "token", Ref: ref}},
	} {
		result, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake", SecretGrants: grants})
		if err != nil || result.Plan != nil {
			t.Fatalf("plan=%+v err=%v", result, err)
		}
		found := false
		for _, diagnostic := range result.Diagnostics {
			found = found || diagnostic.Code == "plan.secret.environment"
		}
		if !found {
			t.Fatalf("missing environment diagnostic: %+v", result.Diagnostics)
		}
	}
}

func TestAutomaticGrantPreservesStepEnvironment(t *testing.T) {
	value, err := secret.NewValue([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	backend := stepsBackend{automatic: map[string]bool{"TOKEN": true}, Backend: extensionBackend{execute: func(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
		calls++
		if calls == 1 {
			if _, exists := invocation.Secrets["TOKEN"]; exists || invocation.Job.Action.Env["TOKEN"] != "step-value" {
				t.Error("step variable did not override automatic grant")
			}
		} else if string(invocation.Secrets["TOKEN"].Reveal()) != "secret" {
			t.Error("automatic grant was not restored for the next step")
		}
		return JobResult{}, nil
	}}}
	invocation := JobInvocation{
		Job: workflow.Job{Action: workflow.Command{Path: "test"}, Steps: []workflow.Step{
			{Command: workflow.Command{Path: "first", Env: map[string]string{"TOKEN": "step-value"}}},
			{Command: workflow.Command{Path: "second"}},
		}},
		Secrets: map[string]secret.Value{"TOKEN": value},
	}
	if _, err := backend.Execute(context.Background(), invocation, JobOutput{Preview: io.Discard}); err != nil || calls != 2 {
		t.Fatalf("execute: calls=%d err=%v", calls, err)
	}
}

func TestAllJobGrantsRequireSeparateChildAuthorization(t *testing.T) {
	child := newWorkflow(t,
		workflow.Job{ID: "one", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}},
		workflow.Job{ID: "two", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}},
	)
	parent := newWorkflow(t,
		workflow.Job{ID: "root", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}},
		workflow.Job{ID: "bridge", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}},
	)
	runner, err := New(Options{Backends: map[string]Backend{"fake": &fakeBackend{}}, Secrets: &testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	rootRef := secret.Ref{Scope: "default", Name: "root"}
	childRef := secret.Ref{Scope: "default", Name: "child"}
	specificRef := secret.Ref{Scope: "default", Name: "specific"}
	request := PlanRequest{Workflow: parent, Backend: "fake",
		SecretGrants: []SecretGrant{{JobID: "*", Binding: "token", Ref: rootRef}}}
	result, err := runner.Plan(context.Background(), request)
	if err != nil || result.Plan != nil {
		t.Fatalf("root wildcard authorized child: %+v %v", result, err)
	}
	request.ChildSecretGrants = map[string][]SecretGrant{"bridge": {
		{JobID: "*", Binding: "token", Ref: childRef},
		{JobID: "two", Binding: "token", Ref: specificRef},
	}}
	result, err = runner.Plan(context.Background(), request)
	if err != nil || result.Plan == nil {
		t.Fatalf("child wildcard plan: %+v %v", result, err)
	}
	for _, job := range result.Plan.Jobs() {
		if job.Job().ID != "bridge" {
			continue
		}
		if job.Child() == nil {
			t.Fatal("missing child plan")
		}
		for _, childJob := range job.Child().Jobs() {
			want := childRef
			if childJob.Job().ID == "two" {
				want = specificRef
			}
			if childJob.grants["token"] != want {
				t.Fatalf("child grant = %#v, want %#v", childJob.grants, want)
			}
		}
		return
	}
	t.Fatal("missing bridge job")
}

func TestAllJobSecretGrantsRejectAmbiguityAndInvalidInput(t *testing.T) {
	runner, err := New(Options{Backends: map[string]Backend{"fake": &fakeBackend{}}, Secrets: &testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	ref := secret.Ref{Scope: "default", Name: "token"}
	normal := newWorkflow(t, workflow.Job{ID: "one", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}})
	star := newWorkflow(t, workflow.Job{ID: "*", Action: workflow.Command{Path: "test"}, Secrets: map[string]string{"token": "TOKEN"}})
	tests := []struct {
		name   string
		graph  workflow.Workflow
		grants []SecretGrant
		code   string
	}{
		{"duplicate", normal, []SecretGrant{{JobID: "*", Binding: "token", Ref: ref}, {JobID: "*", Binding: "token", Ref: ref}}, "plan.secret.duplicate"},
		{"invalid binding", normal, []SecretGrant{{JobID: "*", Binding: "", Ref: ref}}, "plan.secret.binding"},
		{"invalid reference", normal, []SecretGrant{{JobID: "*", Binding: "unused"}}, "plan.secret.reference"},
		{"literal star job", star, []SecretGrant{{JobID: "*", Binding: "token", Ref: ref}}, "plan.secret.ambiguous"},
		{"unknown exact job", normal, []SecretGrant{{JobID: "missing", Binding: "token", Ref: ref}}, "plan.secret.unknown"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := runner.Plan(context.Background(), PlanRequest{Workflow: test.graph, Backend: "fake", SecretGrants: test.grants})
			if err != nil || result.Plan != nil {
				t.Fatalf("plan=%+v err=%v", result, err)
			}
			for _, diagnostic := range result.Diagnostics {
				if diagnostic.Code == test.code {
					return
				}
			}
			t.Fatalf("missing %s: %#v", test.code, result.Diagnostics)
		})
	}
}

type fileSecretBackend struct {
	path string
}

func (*fileSecretBackend) SupportsSecretFiles() bool { return true }

func (*fileSecretBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *fileSecretBackend) Execute(_ context.Context, invocation JobInvocation, output JobOutput) (JobResult, error) {
	if len(invocation.Secrets) != 0 {
		return JobResult{}, errors.New("file secret was passed as an environment value")
	}
	backend.path = invocation.SecretFilePaths["TOKEN"]
	content, err := os.ReadFile(backend.path)
	if err != nil {
		return JobResult{}, err
	}
	if _, err := output.Stdout.Write(content); err != nil {
		return JobResult{}, err
	}
	return JobResult{}, nil
}

func TestFileSecretsAreGrantedRedactedAndRemovedAfterAttempt(t *testing.T) {
	provider := &testSecrets{}
	backend := &fileSecretBackend{}
	var stdout bytes.Buffer
	runner, err := New(Options{
		Backends: map[string]Backend{"files": backend}, Secrets: provider,
		Output: func(context.Context, JobIdentity) (JobOutput, error) {
			return JobOutput{Stdout: &stdout}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := workflow.New([]workflow.Job{{
		ID: "file-secret", Action: workflow.Command{Path: "read-secret"},
		Secrets: map[string]string{"credential": "TOKEN"}, SecretFiles: []string{"TOKEN"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), PlanRequest{
		Workflow: graph, Backend: "files",
		SecretGrants: []SecretGrant{{JobID: "file-secret", Binding: "credential", Ref: secret.Ref{Scope: "default", Name: "credential"}}},
	})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %+v, %v", planned.Diagnostics, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{Concurrency: 1})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if stdout.String() != "[REDACTED]" {
		t.Fatalf("file secret output = %q", stdout.String())
	}
	if _, err := os.Stat(backend.path); !os.IsNotExist(err) {
		t.Fatalf("secret file still exists after attempt: %v", err)
	}
}

type retryFileSecretBackend struct {
	paths    []string
	contents []string
}

func (*retryFileSecretBackend) SupportsSecretFiles() bool { return true }

func (*retryFileSecretBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (backend *retryFileSecretBackend) Execute(_ context.Context, invocation JobInvocation, _ JobOutput) (JobResult, error) {
	if len(backend.paths) > 0 {
		if _, err := os.Stat(backend.paths[len(backend.paths)-1]); !os.IsNotExist(err) {
			return JobResult{}, errors.New("previous attempt secret file was not removed")
		}
	}
	path := invocation.SecretFilePaths["TOKEN"]
	content, err := os.ReadFile(path)
	if err != nil {
		return JobResult{}, err
	}
	backend.paths = append(backend.paths, path)
	backend.contents = append(backend.contents, string(content))
	if invocation.Attempt == 1 {
		return JobResult{ExitCode: 17}, nil
	}
	return JobResult{}, nil
}

func TestFileSecretsAreRecreatedAndCleanedAcrossRetries(t *testing.T) {
	provider := &testSecrets{}
	backend := &retryFileSecretBackend{}
	runner, err := New(Options{Backends: map[string]Backend{"files": backend}, Secrets: provider})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := workflow.New([]workflow.Job{{
		ID: "file-secret", Action: workflow.Command{Path: "read-secret"}, Retries: 1,
		Secrets: map[string]string{"credential": "TOKEN"}, SecretFiles: []string{"TOKEN"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), PlanRequest{
		Workflow: graph, Backend: "files",
		SecretGrants: []SecretGrant{{JobID: "file-secret", Binding: "credential", Ref: secret.Ref{Scope: "default", Name: "credential"}}},
	})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %+v, %v", planned.Diagnostics, err)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{Concurrency: 1})
	if err != nil || result.Outcome != OutcomeSuccess {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if len(result.Jobs) != 1 || len(result.Jobs[0].Attempts) != 2 || len(backend.paths) != 2 ||
		backend.paths[0] == backend.paths[1] ||
		!reflect.DeepEqual(backend.contents, []string{"credential-1", "credential-2"}) ||
		len(provider.calls) != 2 {
		t.Fatalf("retry file lifecycle: result=%+v paths=%v contents=%v provider calls=%d",
			result, backend.paths, backend.contents, len(provider.calls))
	}
	for _, path := range backend.paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("secret file remains after its attempt: %q, %v", path, err)
		}
	}
}

func TestFileSecretsRequireBackendCapability(t *testing.T) {
	backend := &credentialBackend{t: t}
	runner, err := New(Options{
		Backends: map[string]Backend{"plain": backend}, Secrets: &testSecrets{},
	})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := workflow.New([]workflow.Job{{
		ID: "file-secret", Action: workflow.Command{Path: "read-secret"},
		Secrets: map[string]string{"credential": "TOKEN"}, SecretFiles: []string{"TOKEN"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), PlanRequest{
		Workflow: graph, Backend: "plain",
		SecretGrants: []SecretGrant{{JobID: "file-secret", Binding: "credential", Ref: secret.Ref{Scope: "default", Name: "credential"}}},
	})
	expectedCode := "plan.secret_files.unsupported"
	if !secretfiles.PlatformSupported() {
		expectedCode = "plan.secret_files.unsupported_platform"
	}
	if err != nil || planned.Plan != nil || len(planned.Diagnostics) == 0 ||
		planned.Diagnostics[0].Code != expectedCode {
		t.Fatalf("unsupported backend plan: %+v, %v", planned, err)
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
