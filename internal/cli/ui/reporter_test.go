package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestFormatDiagnosticSourceLocation(t *testing.T) {
	tests := []struct {
		diagnostic workflow.Diagnostic
		want       string
	}{
		{workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "job", Message: "warn"}, "[run.warning] (job): warn\n"},
		{workflow.Diagnostic{Severity: workflow.SeverityWarning, JobID: "job", Source: "ci.yml", Line: 4, Message: "warn"}, "(job) ci.yml:4: warn\n"},
		{workflow.Diagnostic{Severity: workflow.SeverityError, Code: "invalid", Message: "bad"}, "error [invalid]: bad\n"},
		{workflow.Diagnostic{Severity: workflow.SeverityError, Code: "invalid", JobID: "job", Message: "bad", Source: "ci.yml", Line: 4, Column: 3}, "error [invalid] (job) ci.yml:4:3: bad\n"},
		{workflow.Diagnostic{Severity: workflow.SeverityError, Message: "bad", Source: "ci.yml", Line: 4}, "error ci.yml:4: bad\n"},
		{workflow.Diagnostic{Severity: workflow.SeverityError, Message: "bad", Source: "ci.yml"}, "error ci.yml: bad\n"},
	}
	for _, test := range tests {
		if got := formatDiagnostic(test.diagnostic); got != test.want {
			t.Errorf("formatDiagnostic(%+v) = %q, want %q", test.diagnostic, got, test.want)
		}
	}
}

func TestTextSeverityMarkers(t *testing.T) {
	tests := []struct {
		name     string
		terminal bool
		noColor  bool
		warning  string
		err      string
	}{
		{"terminal", true, false, "\x1b[1;38;5;214m!\x1b[0m", "\x1b[31m●\x1b[0m"},
		{"no color", true, true, "!", "●"},
		{"redirected", false, false, "!", "●"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stderr bytes.Buffer
			reporter, err := newReporter(Options{
				Stderr: &stderr, Terminal: test.terminal, NoColor: test.noColor, Verbose: true,
			}, func(io.Writer) (bool, func() error, error) {
				return true, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			err = reporter.Finish(Outcome{
				Diagnostics: []workflow.Diagnostic{
					{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: "limit reached\x1b[31m"},
					{Severity: workflow.SeverityError, Message: "invalid"},
				},
				Error: "failed",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := reporter.Close(); err != nil {
				t.Fatal(err)
			}
			want := test.warning + " [run.warning] (build): limit reached\n" +
				test.err + " error: invalid\n" + test.err + " error: failed\n"
			if got := stderr.String(); got != want {
				t.Fatalf("stderr = %q, want %q", got, want)
			}
		})
	}
}

func TestCommandPreviewColor(t *testing.T) {
	tests := []struct {
		name    string
		noColor bool
	}{
		{name: "terminal"},
		{name: "no color", noColor: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stderr bytes.Buffer
			reporter, err := newReporter(Options{
				Stderr: &stderr, Terminal: true, Verbose: true, NoColor: test.noColor,
			}, func(io.Writer) (bool, func() error, error) {
				return true, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			output, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: "build", Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Preview, "$ echo first\n$ echo second\n"); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Finish(Outcome{Version: 1, Command: "run"}); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Close(); err != nil {
				t.Fatal(err)
			}
			got := stderr.String()
			for _, line := range []string{"$ echo first", "$ echo second"} {
				if !strings.Contains(got, line) {
					t.Fatalf("stderr = %q, missing preview %q", got, line)
				}
			}
			if strings.Contains(got, "\x1b[36m") == test.noColor {
				t.Fatalf("stderr color state does not match noColor=%t: %q", test.noColor, got)
			}
		})
	}
}

func TestJSONOutputIsOneDocumentAndKeepsJobBytesOffStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr, Format: "json", Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	output, err := reporter.Output(context.Background(), engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, "job output\n"); err != nil {
		t.Fatal(err)
	}
	_ = reporter.Emit(context.Background(), engine.Event{Type: engine.EventRunStarted})
	_ = reporter.Emit(context.Background(), engine.Event{Type: engine.EventJobFinished, JobID: "build", Status: engine.StatusFailed})
	outcome := Outcome{
		Version: 1, Command: "run", ExitCode: 1,
		Data:        map[string]string{"status": "failed"},
		Diagnostics: []workflow.Diagnostic{{Severity: workflow.SeverityError, Code: "run.failed", Message: "job failed"}},
		Error:       "execution failed",
	}
	if err := reporter.Finish(outcome); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String(), "job output") || strings.Contains(stdout.String(), "\x1b") {
		t.Fatalf("stdout contains stream output or terminal escapes: %q", stdout.String())
	}
	if strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("expected exactly one JSON document, got %q", stdout.String())
	}
	var decoded Outcome
	if err := jsonUnmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid result document: %v", err)
	}
	if decoded.Version != 1 || decoded.ExitCode != 1 || decoded.Error != outcome.Error {
		t.Fatalf("unexpected result: %#v", decoded)
	}
	if !strings.Contains(stderr.String(), "job output") {
		t.Fatalf("job output was not routed to stderr: %q", stderr.String())
	}
	if strings.Contains(stderr.String(), "\x1b") {
		t.Fatalf("JSON mode emitted terminal control sequences: %q", stderr.String())
	}
}

func TestRunDiagnosticVisibility(t *testing.T) {
	notices := []string{
		"gitlab.artifacts.ignored", "gitlab.environment.ignored", "gitlab.image.ignored", "gitlab.keyword.unavailable",
		"gitlab.pages.ignored", "gitlab.retry.ignored", "gitlab.services.ignored",
	}
	var diagnostics []workflow.Diagnostic
	for _, code := range notices {
		diagnostics = append(diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: code, JobID: "build", Message: "notice",
		})
	}
	diagnostics = append(diagnostics,
		workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "plan.runner.no_match", Message: "no matching runner"},
		workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "run.warning", Message: "runtime warning"},
		workflow.Diagnostic{Severity: workflow.SeverityError, Code: "gitlab.keyword.unsupported", Message: "invalid keyword"},
		workflow.Diagnostic{Severity: workflow.SeverityError, Code: "gitlab.retry.ignored", Message: "error with notice code"},
	)
	tests := []struct {
		name      string
		runReport bool
		verbose   bool
		format    string
		wantAll   bool
	}{
		{name: "run", runReport: true},
		{name: "verbose run", runReport: true, verbose: true, wantAll: true},
		{name: "validation", wantAll: true},
		{name: "json run", runReport: true, format: "json", wantAll: true},
		{name: "jsonl run", runReport: true, format: "jsonl", wantAll: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			reporter, err := New(Options{
				Stdout: &stdout, Stderr: &stderr, FilterNotices: test.runReport,
				Verbose: test.verbose, Format: test.format,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			outcome := Outcome{Diagnostics: diagnostics}
			if test.runReport {
				reason := "no configured runner matches the job tags"
				reporter.graph = graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{
					ID: "build", BlockedReason: reason,
				}}})
				outcome.Data = engine.RunResult{
					ID: "run", Outcome: engine.OutcomeIncomplete,
					Jobs: []engine.JobRunResult{{JobID: "build", Status: engine.StatusBlocked, BlockedReason: reason}},
				}
			}
			if err := reporter.Finish(outcome); err != nil {
				t.Fatal(err)
			}
			if test.format != "" {
				var decoded Outcome
				if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(decoded.Diagnostics, diagnostics) || stderr.Len() != 0 {
					t.Fatalf("structured diagnostics changed: %#v, stderr=%q", decoded, stderr.String())
				}
			} else {
				if test.runReport && !strings.Contains(stdout.String(), "Blocked · no configured runner matches the job tags") {
					t.Fatalf("blocked-job reason missing from summary: %q", stdout.String())
				}
				for _, diagnostic := range diagnostics {
					want := test.wantAll || diagnostic.Severity == workflow.SeverityError ||
						diagnostic.Code == "run.warning" || diagnostic.Code == "plan.runner.no_match"
					if got := strings.Contains(stderr.String(), formatDiagnostic(diagnostic)); got != want {
						t.Errorf("diagnostic %q visible=%t, want %t: %q", diagnostic.Message, got, want, stderr.String())
					}
				}
			}
		})
	}
}

func TestWarningSummaryGroupsByJobAndCode(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := New(Options{Stderr: &stderr, WarningMode: WarningModeSummary})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	err = reporter.Finish(Outcome{Diagnostics: []workflow.Diagnostic{
		{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: "first"},
		{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: "second"},
		{Severity: workflow.SeverityWarning, Code: "plan.runner.no_match", JobID: "test", Message: "third"},
		{Severity: workflow.SeverityError, Code: "invalid", Message: "failure"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := stderr.String()
	for _, expected := range []string{
		"3 warnings in 2 groups (details hidden; use --warnings=all)",
		"build / run.warning: 2",
		"test / plan.runner.no_match: 1",
		"error [invalid]: failure",
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("summary %q does not contain %q", got, expected)
		}
	}
	for _, hidden := range []string{"first", "second", "third"} {
		if strings.Contains(got, hidden) {
			t.Errorf("summary exposed warning detail %q: %q", hidden, got)
		}
	}
}

func TestAllWarningsShowsFullDetails(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := New(Options{Stderr: &stderr, WarningMode: WarningModeAll})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.Finish(Outcome{Diagnostics: []workflow.Diagnostic{
		{Severity: workflow.SeverityWarning, Code: "gitlab.keyword.unavailable", JobID: "build", Message: "ignored keyword"},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); !strings.Contains(got, "[gitlab.keyword.unavailable] (build): ignored keyword") {
		t.Fatalf("all-warning output = %q", got)
	}
}

func TestJSONRunWarningsRemainInDiagnostics(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	diagnostic := workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: "warning"}
	outcome := Outcome{
		Data:        engine.RunResult{ID: "run", Diagnostics: []workflow.Diagnostic{diagnostic}},
		Diagnostics: []workflow.Diagnostic{diagnostic},
	}
	if err := reporter.Finish(outcome); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Data        engine.RunResult      `json:"data"`
		Diagnostics []workflow.Diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Diagnostics) != 1 || decoded.Diagnostics[0] != diagnostic ||
		len(decoded.Data.Diagnostics) != 1 || decoded.Data.Diagnostics[0] != diagnostic {
		t.Fatalf("JSON diagnostics changed: %#v", decoded)
	}
}

func TestQuietNonTTYStreamsOutputButSuppressesProgress(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr, Quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = reporter.Emit(context.Background(), engine.Event{Type: engine.EventRunStarted})
	_ = reporter.Emit(context.Background(), engine.Event{Type: engine.EventJobStarted, JobID: "build", Attempt: 1})
	output, err := reporter.Output(context.Background(), engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stderr, "\x1b[31mimportant\x07\b failure\x1b[0m\n"); err != nil {
		t.Fatal(err)
	}
	_ = reporter.Emit(context.Background(), engine.Event{Type: engine.EventJobFinished, JobID: "build", Status: engine.StatusFailed})
	if err := reporter.Finish(Outcome{Version: 1, Command: "run", Error: "failed"}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); !strings.Contains(got, "important failure") || strings.Contains(got, "\x1b") || strings.Contains(got, "started build") {
		t.Fatalf("unexpected quiet stderr: %q", got)
	}
	if !strings.Contains(stderr.String(), "error: failed") {
		t.Fatalf("quiet mode hid the command error: %q", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("quiet mode unexpectedly rendered output data: %q", stdout.String())
	}
}

func TestQuietTTYStreamsSuccessfulAndFailedOutput(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := New(Options{Stderr: &stderr, Quiet: true, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, job := range []struct {
		name   string
		status engine.JobStatus
	}{
		{"success", engine.StatusSuccess},
		{"failure", engine.StatusFailed},
	} {
		identity := engine.JobIdentity{RunID: "r", JobID: job.name, Attempt: 1}
		output, err := reporter.Output(ctx, identity)
		if err != nil {
			t.Fatal(err)
		}
		if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: "r", JobID: job.name, Attempt: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(output.Stdout, "\x1b[31m"+job.name+" output\x1b[0m\n"); err != nil {
			t.Fatal(err)
		}
		if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobFinished, RunID: "r", JobID: job.name, Attempt: 1, Status: job.status}); err != nil {
			t.Fatal(err)
		}
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := stderr.String(), "success output\nfailure output\n"; got != want {
		t.Fatalf("quiet TTY stderr = %q, want %q", got, want)
	}
}

func TestTextRunResultUsesTypedDomainFields(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	run := engine.RunResult{
		ID:      "run-123",
		Outcome: engine.OutcomeFailed,
		Jobs: []engine.JobRunResult{{
			JobID:  "lint",
			Status: engine.StatusSuccess,
			Attempts: []engine.AttemptResult{{
				ID: "1234567890abcdef", Number: 1,
			}},
		}, {
			JobID:              "build",
			Status:             engine.StatusFailed,
			ManualConfirmation: "Confirm the deployment",
			Attempts: []engine.AttemptResult{{
				Number: 2, ExitCode: 7,
			}},
		}},
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run", Data: &run}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"Run run-123: failed", "lint: success (attempt 1, exit 0) · id 12345678",
		"build: failed · confirmation: Confirm the deployment (attempt 2, exit 7)",
	} {
		if !strings.Contains(stdout.String(), expected) {
			t.Errorf("text result %q does not include %q", stdout.String(), expected)
		}
	}
}

func TestTextRunResultMarksAllowedFailureAsWarning(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	run := engine.RunResult{
		ID:      "run-123",
		Outcome: engine.OutcomeSuccess,
		Jobs: []engine.JobRunResult{{
			JobID:          "lint",
			Status:         engine.StatusFailed,
			AllowedFailure: true,
		}},
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run", Data: &run}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stdout.String(), "Run run-123: warning\n") {
		t.Fatalf("run summary = %q, want warning", stdout.String())
	}
	if run.Outcome != engine.OutcomeSuccess {
		t.Fatalf("run outcome = %q, want success", run.Outcome)
	}
}

func TestTextRunWarningDoesNotOverrideOtherOutcomes(t *testing.T) {
	for _, test := range []struct {
		name    string
		outcome engine.RunOutcome
		status  engine.JobStatus
	}{
		{"recovered retry", engine.OutcomeSuccess, engine.StatusSuccess},
		{"blocking failure", engine.OutcomeFailed, engine.StatusFailed},
		{"canceled", engine.OutcomeCanceled, engine.StatusFailed},
		{"incomplete", engine.OutcomeIncomplete, engine.StatusFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			reporter, err := New(Options{Stdout: &stdout})
			if err != nil {
				t.Fatal(err)
			}
			run := engine.RunResult{
				ID: "run-123", Outcome: test.outcome,
				Jobs: []engine.JobRunResult{{
					JobID: "lint", Status: test.status, AllowedFailure: true,
					Attempts: []engine.AttemptResult{{Number: 1, ExitCode: 1}},
				}},
			}
			if err := reporter.Finish(Outcome{Version: 1, Command: "run", Data: &run}); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Close(); err != nil {
				t.Fatal(err)
			}
			want := "Run run-123: " + string(test.outcome) + "\n"
			if !strings.HasPrefix(stdout.String(), want) {
				t.Fatalf("run summary = %q, want prefix %q", stdout.String(), want)
			}
		})
	}
}

func TestHelpTextIsRenderedWithoutJSONEncoding(t *testing.T) {
	const help = "Usage:\n  nodra [flags]\n\nFlags:\n  --help  show help\n"
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "help", Data: map[string]string{"help": help}}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != help {
		t.Fatalf("help output = %q, want %q", got, help)
	}
}

func TestHelpJSONRetainsEnvelope(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "help", Data: map[string]string{"help": "Usage:\n  nodra\n"}}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	var document struct {
		Version int               `json:"version"`
		Command string            `json:"command"`
		Data    map[string]string `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document.Version != 1 || document.Command != "help" || document.Data["help"] != "Usage:\n  nodra\n" {
		t.Fatalf("unexpected help envelope: %#v", document)
	}
}

func TestJSONRunResultUsesTaggedDomainFields(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	run := engine.RunResult{
		ID: "run-123", Outcome: engine.OutcomeSuccess,
		Jobs: []engine.JobRunResult{{JobID: "build", Status: engine.StatusSuccess}},
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run", Data: run}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	data, ok := document["data"].(map[string]any)
	if !ok || data["id"] != "run-123" || data["outcome"] != "success" {
		t.Fatalf("run result is missing lower_snake_case fields: %#v", document["data"])
	}
	jobs, ok := data["jobs"].([]any)
	if !ok || len(jobs) != 1 {
		t.Fatalf("run jobs are missing lower_snake_case fields: %#v", data["jobs"])
	}
	job, ok := jobs[0].(map[string]any)
	if !ok || job["job_id"] != "build" {
		t.Fatalf("run job is missing the job_id field: %#v", jobs[0])
	}
}

func TestTTYWindowAndFailureTailAreBoundedAndSanitized(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr, Terminal: true, NoColor: true, WindowLines: 3})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventRunStarted, RunID: "r"}); err != nil {
		t.Fatal(err)
	}
	identity := engine.JobIdentity{RunID: "r", JobID: "compile", Attempt: 1}
	output, err := reporter.Output(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	longLine := strings.Repeat("x", 10000)
	if _, err := io.WriteString(output.Stdout, "\x1b[31msafe\x1b[0m\n"+longLine); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: "r", JobID: "compile", Attempt: 1, Sequence: 1}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobFinished, RunID: "r", JobID: "compile", Attempt: 1, Status: engine.StatusFailed, Sequence: 2}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventRunFinished, RunID: "r", Outcome: engine.OutcomeFailed}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	job := reporter.jobs[jobKey(identity)]
	if job == nil || len(job.current) > maxLineBytes || len(job.lines) > maxWindowLines {
		t.Fatalf("unbounded job output retained: %#v", job)
	}
	if !strings.Contains(stderr.String(), "safe") || strings.Contains(stderr.String(), "\x1b[31m") {
		t.Fatalf("failed-job tail was missing or unsafe: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "\x1b[1A\r\x1b[2K") {
		t.Fatalf("TTY window was not cleared between renders: %q", stderr.String())
	}
}

func TestTTYCoalescesOutputAndUpdatesOnlyChangedRows(t *testing.T) {
	var stderr bytes.Buffer
	reporter := &Reporter{
		options: Options{Stderr: &stderr, WindowLines: 12},
		tty:     true,
		jobs:    make(map[string]*jobView),
	}
	ctx := context.Background()
	id := engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: id.RunID, JobID: id.JobID, Attempt: id.Attempt}); err != nil {
		t.Fatal(err)
	}
	output, err := reporter.Output(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	for i := 0; i < 100; i++ {
		if _, err := io.WriteString(output.Stdout, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if stderr.Len() != 0 || !reporter.pendingRender {
		t.Fatalf("writes were not coalesced: %q", stderr.String())
	}
	reporter.render()
	if !strings.Contains(stderr.String(), "  "+strings.Repeat("x", 74)+"...") {
		t.Fatalf("coalesced output missing: %q", stderr.String())
	}
	stderr.Reset()
	if _, err := io.WriteString(output.Stdout, "\nshort"); err != nil {
		t.Fatal(err)
	}
	reporter.render()
	stderr.Reset()
	if _, err := io.WriteString(output.Stdout, "er"); err != nil {
		t.Fatal(err)
	}
	reporter.render()
	if got := stderr.String(); !strings.Contains(got, "shorter\x1b[K") || strings.Contains(got, "\x1b[2K") || strings.Contains(got, "build") {
		t.Fatalf("changed row was not updated in place: %q", got)
	}
	stderr.Reset()
	reporter.render()
	if stderr.Len() != 0 {
		t.Fatalf("unchanged frame was redrawn: %q", stderr.String())
	}
	reporter.jobs[jobKey(id)].current = []byte("short")
	reporter.render()
	if got := stderr.String(); !strings.Contains(got, "short\x1b[K") {
		t.Fatalf("shorter row did not clear its previous suffix: %q", got)
	}
}

func TestTTYCoalescedOutputReachesTerminalOnTick(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := newReporter(Options{Stderr: &stderr, Terminal: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
		return true, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reporter.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := context.Background()
	id := engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: id.RunID, JobID: id.JobID, Attempt: id.Attempt}); err != nil {
		t.Fatal(err)
	}
	output, err := reporter.Output(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, "live output"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		reporter.mu.Lock()
		visible := strings.Contains(stderr.String(), "live output")
		reporter.mu.Unlock()
		if visible {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("coalesced output was not rendered by the animation tick")
}

func TestConcurrentWritesAndCloseLifecycle(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := New(Options{Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 8
	var group sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		output, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: "job", Attempt: worker + 1})
		if err != nil {
			t.Fatal(err)
		}
		group.Add(1)
		go func(output engine.JobOutput, index int) {
			defer group.Done()
			for line := 0; line < 20; line++ {
				if _, err := io.WriteString(output.Stdout, strings.Repeat("x", 64)+string(rune('A'+index))+"\n"); err != nil {
					t.Errorf("write failed: %v", err)
					return
				}
			}
		}(output, worker)
	}
	group.Wait()
	if err := reporter.Finish(Outcome{Version: 1, Command: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(stderr.String(), "\n"); got != workers*20 {
		t.Fatalf("expected all serialized writes, got %d lines", got)
	}
}

func TestOutputAndLifecyclePropagateWriterFailures(t *testing.T) {
	failure := errors.New("writer broke")
	reporter, err := New(Options{Stderr: errorWriter{err: failure}})
	if err != nil {
		t.Fatal(err)
	}
	output, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: "build"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, "output"); !errors.Is(err, failure) {
		t.Fatalf("Write error = %v, want %v", err, failure)
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run"}); !errors.Is(err, failure) {
		t.Fatalf("Finish error = %v, want %v", err, failure)
	}
	if err := reporter.Close(); !errors.Is(err, failure) {
		t.Fatalf("Close error = %v, want %v", err, failure)
	}
}

func TestRunnerListTextDoesNotAmplifyLongFields(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	runners := make([]RunnerSummary, 100)
	for i := range runners {
		runners[i] = RunnerSummary{Name: "runner-" + strconv.Itoa(i), Executor: "shell", Concurrency: 1}
	}
	long := strings.Repeat("x", 4096)
	runners[0].Name = long
	runners[1].Tags = []string{long}
	if err := reporter.Finish(Outcome{Data: RunnerList{Runners: runners}}); err != nil {
		t.Fatal(err)
	}
	text := stdout.String()
	if stdout.Len() > 32768 || strings.Count(text, "...") != 2 || strings.Contains(text, long) {
		t.Fatalf("long runner fields were not bounded in text output: size=%d", stdout.Len())
	}
}

type errorWriter struct {
	err error
}

func (writer errorWriter) Write([]byte) (int, error) {
	return 0, writer.err
}

func jsonUnmarshal(data []byte, target any) error {
	return json.Unmarshal(data, target)
}
