package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/azinke/nodra/internal/termsafe"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"golang.org/x/term"
)

type Outcome struct {
	Version     int                   `json:"version"`
	Command     string                `json:"command"`
	ExitCode    int                   `json:"exit_code"`
	Data        any                   `json:"data,omitempty"`
	Diagnostics []workflow.Diagnostic `json:"diagnostics,omitempty"`
	Error       string                `json:"error,omitempty"`
}

type WarningMode string

const (
	WarningModeSummary WarningMode = "summary"
	WarningModeAll     WarningMode = "all"
)

type Options struct {
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
	Format      string
	Quiet       bool
	NoColor     bool
	Verbose     bool
	WarningMode WarningMode
	// FilterNotices applies the legacy notice filter when WarningMode is unset.
	FilterNotices bool
	// Terminal enables styling and, unless Verbose is set, an animated window.
	// Windows consoles without virtual-terminal support fall back to streaming.
	Terminal    bool
	WindowLines int
	Cancel      context.CancelFunc
}

type Reporter struct {
	options          Options
	format           string
	tty              bool
	color            bool
	graph            *runGraph
	stream           *streamWriter
	viewerStream     *viewerStreamState
	viewerJobStreams map[string]*viewerStreamState
	viewer           *logViewer
	viewing          bool
	runID            string

	mu              sync.Mutex
	lifecycle       sync.Mutex
	shellHandler    func(context.Context, engine.JobIdentity) error
	shellCancel     context.CancelFunc
	shellDone       chan struct{}
	shellErr        error
	failureShells   []failureShellRequest
	viewerJobTarget *graphJobKey
	err             error
	closed          bool
	finished        bool
	preparing       bool
	finishErr       error
	renderedLines   int
	windowFrame     []string
	windowWidth     int
	windowHeight    int
	viewerFrame     []string
	viewerWidth     int
	viewerRows      int
	viewerRevision  uint64
	viewerRendered  bool
	pendingRender   bool
	spinner         int
	jobs            map[string]*jobView
	jobLogs         map[string][]string
	savedLogs       map[string]bool
	stop            chan struct{}
	done            chan struct{}
	stopOnce        sync.Once
	closeOnce       sync.Once
	restore         func() error
}

// SetShellHandler enables F3 for the selected running job. The handler must
// return when the attempt exits or its context is canceled by Finish or Close.
// It runs without the reporter lock and temporarily owns terminal input/output.
func (reporter *Reporter) SetShellHandler(handler func(context.Context, engine.JobIdentity) error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if !reporter.closed && !reporter.finished {
		reporter.shellHandler = handler
		reporter.pendingRender = true
	}
}

type jobView struct {
	identity      engine.JobIdentity
	status        string
	lines         []string
	previewLines  []bool
	current       []byte
	linePreview   bool
	failed        bool
	active        bool
	order         uint64
	printed       bool
	truncated     bool
	lineTruncated bool
}

type streamWriter struct {
	reporter    *Reporter
	job         *jobView
	filter      termsafe.Filter
	lineStart   bool
	preview     bool
	viewerState *viewerStreamState
}

type viewerStreamState struct {
	lineStart bool
}

const (
	defaultWindowLines = 12
	jobTailLines       = 5
	maxWindowLines     = 100
	maxLineBytes       = 512
	writeChunkBytes    = 4096
)

// New constructs a reporter for text, a JSON result, or JSON Lines events.
func New(options Options) (*Reporter, error) {
	return newReporter(options, setupTerminal)
}

func newReporter(options Options, setup func(io.Writer) (bool, func() error, error)) (*Reporter, error) {
	format := strings.ToLower(strings.TrimSpace(options.Format))
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" && format != "jsonl" {
		return nil, fmt.Errorf("unsupported output format %q", options.Format)
	}
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if options.Stderr == nil {
		options.Stderr = io.Discard
	}
	if options.WindowLines <= 0 {
		options.WindowLines = defaultWindowLines
	}
	if options.WindowLines > maxWindowLines {
		options.WindowLines = maxWindowLines
	}
	reporter := &Reporter{
		options:   options,
		format:    format,
		tty:       options.Terminal && format == "text" && !options.Quiet,
		jobs:      make(map[string]*jobView),
		jobLogs:   make(map[string][]string),
		savedLogs: make(map[string]bool),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	if reporter.tty {
		supported, restore, err := setup(options.Stderr)
		if err != nil {
			return nil, fmt.Errorf("configure terminal: %w", err)
		}
		reporter.tty = supported && !options.Verbose
		reporter.color = supported && !options.NoColor
		reporter.restore = restore
	}
	if reporter.tty && !options.Quiet {
		var err error
		reporter.viewer, err = newLogViewer(options.Stdin)
		if err != nil {
			reporter.restoreTerminal()
			return nil, errors.Join(err, reporter.err)
		}
		if reporter.viewer != nil {
			reporter.viewer.color = reporter.color
		}
		go reporter.animate()
	} else {
		close(reporter.done)
	}
	return reporter, nil
}

// IsTerminal reports whether stream is a terminal file known to x/term.
func IsTerminal(stream any) bool {
	file, ok := stream.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(file.Fd()))
}

// StartPreparation reports the work before the engine starts the first run.
func (reporter *Reporter) StartPreparation() error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.options.Quiet || reporter.format != "text" || reporter.err != nil {
		return reporter.err
	}
	if !reporter.tty {
		return reporter.writeProgress("Preparing jobs")
	}
	reporter.preparing = true
	reporter.render()
	return reporter.err
}

// Emit reports a workflow engine event.
func (reporter *Reporter) Emit(_ context.Context, event engine.Event) error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.closed {
		return reporter.currentError(errors.New("reporter is closed"))
	}
	if reporter.finished {
		return reporter.currentError(errors.New("reporter is finished"))
	}
	if reporter.err != nil {
		return reporter.err
	}
	if reporter.format == "json" {
		return nil
	}
	if reporter.format == "jsonl" {
		return reporter.writeRunEvent(event)
	}
	if reporter.runID == "" && event.RunID != "" {
		reporter.runID = event.RunID
	}
	if reporter.graph != nil {
		reporter.graph.update(event)
	}
	if event.Type == engine.EventRunStarted && reporter.viewer != nil &&
		reporter.viewer.Active() && reporter.viewer.jobSource != nil {
		reporter.viewer.jobSource()
	}
	if event.Type == engine.EventWarning {
		// Warnings are also run diagnostics, reported once when finishing.
		return nil
	}
	if !reporter.tty {
		if reporter.options.Quiet {
			return nil
		}
		switch event.Type {
		case engine.EventJobStarted:
			return reporter.writeProgress(fmt.Sprintf("started %s (attempt %d)", safeInline(event.JobID), event.Attempt))
		case engine.EventJobAttemptFinished:
			return reporter.writeProgress(fmt.Sprintf("%s %s (exit %d)", safeInline(event.JobID), strings.ToLower(string(event.Status)), event.ExitCode))
		case engine.EventJobFinished:
			status := strings.ToLower(string(event.Status))
			if event.AllowedFailure {
				status += " (allowed failure)"
			}
			return reporter.writeProgress(fmt.Sprintf("finished %s: %s", safeInline(event.JobID), status))
		case engine.EventRunFinished:
			return reporter.writeProgress(fmt.Sprintf("run %s", strings.ToLower(string(event.Outcome))))
		default:
			return nil
		}
	}

	switch event.Type {
	case engine.EventRunStarted:
		reporter.preparing = false
		reporter.spinner = 0
	case engine.EventJobStarted:
		for key, existing := range reporter.jobs {
			if existing.identity.RunID == event.RunID && existing.identity.JobID == event.JobID &&
				existing.identity.Attempt != event.Attempt {
				delete(reporter.jobs, key)
			}
		}
		job := reporter.ensureJob(engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt})
		job.status = "running"
		job.active = true
		job.order = event.Sequence
	case engine.EventJobAttemptFinished:
		job := reporter.ensureJob(engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt})
		job.status = strings.ToLower(string(event.Status))
		job.active = false
		job.failed = event.Status == engine.StatusFailed
		if reporter.graph == nil && job.failed {
			reporter.persistTail(job, event.ExitCode)
		}
		if !job.failed {
			delete(reporter.jobs, jobKey(job.identity))
		}
	case engine.EventJobFinished:
		job := reporter.ensureJob(engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt})
		job.status = strings.ToLower(string(event.Status))
		job.active = false
		job.failed = event.Status == engine.StatusFailed
		if reporter.graph == nil && job.failed {
			reporter.persistTail(job, event.ExitCode)
		}
		if !job.failed {
			delete(reporter.jobs, jobKey(job.identity))
		}
	case engine.EventRunFinished:
		for _, job := range reporter.jobs {
			if job.identity.RunID == event.RunID {
				job.active = false
			}
		}
	}
	if reporter.tty && (!reporter.options.Quiet || event.Type == engine.EventRunFinished || event.Type == engine.EventJobFinished) {
		reporter.render()
	}
	return reporter.err
}

// Output returns synchronized, bounded writers for a job's stdout and stderr.
func (reporter *Reporter) Output(_ context.Context, identity engine.JobIdentity) (engine.JobOutput, error) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.closed {
		return engine.JobOutput{}, reporter.currentError(errors.New("reporter is closed"))
	}
	if reporter.finished {
		return engine.JobOutput{}, reporter.currentError(errors.New("reporter is finished"))
	}
	if reporter.err != nil {
		return engine.JobOutput{}, reporter.err
	}
	job := &jobView{identity: identity}
	if reporter.tty {
		job = reporter.ensureJob(identity)
	}
	stdout := &streamWriter{reporter: reporter, job: job, lineStart: true, viewerState: &viewerStreamState{lineStart: true}}
	stderr := &streamWriter{reporter: reporter, job: job, lineStart: true, viewerState: &viewerStreamState{lineStart: true}}
	preview := &streamWriter{reporter: reporter, job: job, lineStart: true, preview: true, viewerState: &viewerStreamState{lineStart: true}}
	return engine.JobOutput{Stdout: stdout, Stderr: stderr, Preview: preview}, nil
}

// Finish writes the command result exactly once.
func (reporter *Reporter) Finish(outcome Outcome) error {
	reporter.lifecycle.Lock()
	defer reporter.lifecycle.Unlock()
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.finished {
		return reporter.joinError(reporter.finishErr)
	}
	if reporter.closed {
		reporter.finishErr = reporter.currentError(errors.New("reporter is closed"))
		reporter.finished = true
		reporter.closeViewer()
		return reporter.finishErr
	}
	reporter.finished = true
	reporter.waitShell()
	reporter.closeViewer()
	reporter.reportShellError()
	if log, ok := outcome.Data.(LogContent); ok {
		reporter.finishErr = reporter.writeLog(outcome, log)
		reporter.restoreTerminal()
		return reporter.currentError(reporter.finishErr)
	}
	if reporter.format != "text" {
		err := reporter.writeJSON(reporter.resultDocument(outcome))
		reporter.finishErr = reporter.currentError(err)
		return reporter.finishErr
	}

	if reporter.tty {
		reporter.clearWindow()
	}
	reporter.breakVerboseLine()
	skip := make([]bool, len(outcome.Diagnostics))
	if reporter.options.WarningMode == WarningModeSummary {
		if err := reporter.writeWarningSummary(outcome.Diagnostics); err != nil {
			reporter.recordError(err)
		}
	} else {
		displayed := reporter.summaryWarnings(outcome.Data)
		// Match from the end so identical warnings from earlier attempts remain visible.
		for i := len(outcome.Diagnostics) - 1; i >= 0; i-- {
			diagnostic := outcome.Diagnostics[i]
			if displayed[diagnostic] > 0 {
				displayed[diagnostic]--
				skip[i] = true
			}
		}
	}
	for i, diagnostic := range outcome.Diagnostics {
		if skip[i] || !reporter.showDiagnostic(diagnostic) {
			continue
		}
		if err := reporter.writeSeverity(diagnostic.Severity, formatDiagnostic(diagnostic)); err != nil {
			reporter.recordError(err)
		}
	}
	if outcome.Error != "" {
		if err := reporter.writeSeverity(workflow.SeverityError, "error: "+outcome.Error+"\n"); err != nil {
			reporter.recordError(err)
		}
	}
	if err := reporter.writeTextData(outcome.Data); err != nil {
		reporter.recordError(err)
	}
	reporter.restoreTerminal()
	reporter.finishErr = reporter.err
	return reporter.finishErr
}

func (reporter *Reporter) showDiagnostic(diagnostic workflow.Diagnostic) bool {
	if diagnostic.Severity == workflow.SeverityWarning {
		switch reporter.options.WarningMode {
		case WarningModeSummary:
			return false
		case WarningModeAll:
			return true
		}
	}
	if !reporter.options.FilterNotices || reporter.options.Verbose || diagnostic.Severity != workflow.SeverityWarning {
		return true
	}
	switch diagnostic.Code {
	case "gitlab.artifacts.ignored", "gitlab.keyword.unavailable", "gitlab.pages.ignored", "gitlab.retry.ignored":
		return false
	default:
		return true
	}
}

func (reporter *Reporter) writeWarningSummary(diagnostics []workflow.Diagnostic) error {
	type warningGroup struct {
		jobID string
		code  string
	}
	groups := make(map[warningGroup]int)
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == workflow.SeverityWarning {
			groups[warningGroup{jobID: diagnostic.JobID, code: diagnostic.Code}]++
		}
	}
	if len(groups) == 0 {
		return nil
	}
	ordered := make([]warningGroup, 0, len(groups))
	total := 0
	for group, count := range groups {
		ordered = append(ordered, group)
		total += count
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].jobID != ordered[j].jobID {
			return ordered[i].jobID < ordered[j].jobID
		}
		return ordered[i].code < ordered[j].code
	})
	var summary strings.Builder
	fmt.Fprintf(&summary, "%d warning", total)
	if total != 1 {
		summary.WriteByte('s')
	}
	fmt.Fprintf(&summary, " in %d group", len(ordered))
	if len(ordered) != 1 {
		summary.WriteByte('s')
	}
	summary.WriteString(" (details hidden; use --warnings=all):\n")
	for _, group := range ordered {
		jobID, code := group.jobID, group.code
		if jobID == "" {
			jobID = "run"
		}
		if code == "" {
			code = "uncategorized"
		}
		fmt.Fprintf(&summary, "  %s / %s: %d\n", jobID, code, groups[group])
	}
	return reporter.writeSeverity(workflow.SeverityWarning, summary.String())
}

// summaryWarnings counts root-run diagnostics that the final job summary displays.
func (reporter *Reporter) summaryWarnings(data any) map[workflow.Diagnostic]int {
	displayed := make(map[workflow.Diagnostic]int)
	run, ok := runResult(data)
	if !ok || reporter.graph == nil || reporter.graph.runID != run.ID {
		return displayed
	}
	for _, result := range run.Jobs {
		job := reporter.graph.jobs[result.JobID]
		if job == nil || result.Status != engine.StatusFailed || len(result.Attempts) == 0 ||
			job.attempt != result.Attempts[len(result.Attempts)-1].Number {
			continue
		}
		for _, warning := range job.warnings {
			displayed[workflow.Diagnostic{
				Severity: workflow.SeverityWarning, Code: "run.warning",
				JobID: job.id, Message: warning,
			}]++
		}
	}
	return displayed
}

// Close stops the animation timer and returns any output error retained by the reporter.
func (reporter *Reporter) Close() error {
	reporter.lifecycle.Lock()
	defer reporter.lifecycle.Unlock()
	reporter.closeOnce.Do(func() {
		reporter.stopOnce.Do(func() { close(reporter.stop) })
		reporter.mu.Lock()
		reporter.closed = true
		reporter.waitShell()
		reporter.mu.Unlock()
		<-reporter.done
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		reporter.closeViewer()
		reporter.reportShellError()
		if reporter.tty && !reporter.finished {
			reporter.clearWindow()
		}
		reporter.restoreTerminal()
	})
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	return reporter.err
}

// waitShell is called with mu held and returns with it held.
func (reporter *Reporter) waitShell() {
	if reporter.shellDone == nil {
		return
	}
	done := reporter.shellDone
	reporter.shellCancel()
	reporter.mu.Unlock()
	<-done
	reporter.mu.Lock()
}

func (reporter *Reporter) reportShellError() {
	if reporter.shellErr != nil {
		err := reporter.shellErr
		reporter.shellErr = nil
		if reporter.viewer != nil && reporter.viewer.Active() {
			reporter.viewer.notice = "Shell error: " + err.Error()
			reporter.viewer.revision++
			return
		}
		reporter.recordError(reporter.writeSeverity(workflow.SeverityError, "shell: "+err.Error()+"\n"))
	}
}

type failureShellRequest struct {
	ctx      context.Context
	identity engine.JobIdentity
}

// OpenFailureShell hands over the run terminal for a paused failure. The
// backend owns the deadline; stale requests are discarded before handoff.
func (reporter *Reporter) OpenFailureShell(ctx context.Context, identity engine.JobIdentity) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.viewer == nil || reporter.shellHandler == nil || reporter.finished || reporter.closed {
		return
	}
	reporter.failureShells = append(reporter.failureShells, failureShellRequest{ctx, identity})
	reporter.openNextFailureShell()
}

func (reporter *Reporter) openNextFailureShell() {
	for reporter.shellDone == nil && len(reporter.failureShells) > 0 {
		request := reporter.failureShells[0]
		reporter.failureShells[0] = failureShellRequest{}
		reporter.failureShells = reporter.failureShells[1:]
		if request.ctx.Err() == nil {
			reporter.startShellFor(request.ctx, request.identity)
		}
	}
}

// startShell resolves the selection while holding mu, before relinquishing input.
func (reporter *Reporter) startShell() {
	if reporter.shellHandler == nil || reporter.graph == nil || reporter.shellDone != nil {
		return
	}
	var job *graphJob
	if reporter.viewer != nil && reporter.viewer.Active() {
		if target := reporter.viewerJobTarget; target != nil {
			if run := reporter.graph.find(target.runID); run != nil {
				job = run.jobs[target.jobID]
			}
		}
	} else {
		job = reporter.graph.selectedJob()
	}
	if job == nil || job.trigger || job.child != nil || job.status != string(engine.StatusRunning) ||
		job.attempt <= 0 || job.run.runID == "" {
		return
	}
	identity := engine.JobIdentity{RunID: job.run.runID, JobID: job.id, Attempt: job.attempt}
	reporter.startShellFor(context.Background(), identity)
}

// startShellFor is called with reporter.mu held.
func (reporter *Reporter) startShellFor(parent context.Context, identity engine.JobIdentity) {
	v := reporter.viewer
	reporter.clearWindow()
	if reporter.viewing {
		reporter.recordError(writeFull(reporter.options.Stderr, []byte("\x1b[?1049l")))
		reporter.viewing = false
	}
	if reporter.err != nil {
		return
	}
	if err := v.suspend(); err != nil {
		reporter.recordError(err)
		return
	}
	if v.notice != "" {
		v.notice = ""
		v.revision++
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	reporter.shellCancel, reporter.shellDone = cancel, done
	handler := reporter.shellHandler
	go func() {
		// Wait for the initiating poll to release the lock before the callback.
		reporter.mu.Lock()
		reporter.mu.Unlock()
		err := ctx.Err()
		if err == nil {
			err = handler(ctx, identity)
		}
		reporter.mu.Lock()
		if err != nil && err != ctx.Err() {
			reporter.shellErr = err
		}
		cancel()
		reporter.shellDone, reporter.shellCancel = nil, nil
		if !reporter.finished && !reporter.closed {
			reporter.recordError(v.resume())
			reporter.reportShellError()
			reporter.windowFrame = nil
			reporter.viewerRendered = false
			reporter.openNextFailureShell()
			if reporter.shellDone == nil {
				reporter.render()
			}
		}
		close(done)
		reporter.mu.Unlock()
	}()
}

func (reporter *Reporter) restoreTerminal() {
	if reporter.restore == nil {
		return
	}
	restore := reporter.restore
	reporter.restore = nil
	if err := restore(); err != nil {
		reporter.recordError(fmt.Errorf("restore terminal: %w", err))
	}
}

func (reporter *Reporter) animate() {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	defer close(reporter.done)
	for {
		select {
		case <-reporter.stop:
			return
		case <-ticker.C:
			reporter.mu.Lock()
			if !reporter.closed && !reporter.finished && reporter.shellDone == nil {
				if reporter.viewer != nil {
					if err := reporter.viewer.Poll(); err != nil {
						reporter.recordError(err)
					}
					if reporter.viewer.shellKey {
						reporter.viewer.shellKey = false
						reporter.startShell()
					}
					if reporter.viewer.Interrupted() && reporter.options.Cancel != nil {
						reporter.options.Cancel()
					}
				}
				reporter.spinner = (reporter.spinner + 1) % len(spinnerFrames)
				if reporter.preparing || reporter.pendingRender || reporter.hasActiveJobs() || reporter.viewer != nil {
					reporter.render()
				}
			}
			reporter.mu.Unlock()
		}
	}
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (reporter *Reporter) ensureJob(identity engine.JobIdentity) *jobView {
	key := jobKey(identity)
	if job, exists := reporter.jobs[key]; exists {
		return job
	}
	job := &jobView{identity: identity, status: "running"}
	reporter.jobs[key] = job
	return job
}

func jobKey(identity engine.JobIdentity) string {
	return fmt.Sprintf("%s\x00%s\x00%d", identity.RunID, identity.JobID, identity.Attempt)
}

func (reporter *Reporter) currentError(fallback error) error {
	if reporter.err != nil {
		return reporter.err
	}
	if fallback != nil {
		reporter.recordError(fallback)
	}
	return reporter.err
}

func (reporter *Reporter) joinError(err error) error {
	return errors.Join(reporter.err, err)
}

func (reporter *Reporter) recordError(err error) {
	if err != nil {
		reporter.err = errors.Join(reporter.err, err)
	}
}

func (reporter *Reporter) writeProgress(text string) error {
	reporter.breakVerboseLine()
	if err := reporter.writeStderr([]byte(text + "\n")); err != nil {
		reporter.recordError(err)
	}
	return reporter.err
}

func (reporter *Reporter) breakVerboseLine() {
	if reporter.stream == nil {
		return
	}
	reporter.stream.lineStart = true
	reporter.stream = nil
	if err := writeFull(reporter.options.Stderr, []byte("\n")); err != nil {
		reporter.recordError(err)
	}
}

func (reporter *Reporter) writeStderr(data []byte) error {
	return reporter.writeStderrClean(cleanBytes(data))
}

func (reporter *Reporter) writeSeverity(severity workflow.Severity, message string) error {
	return reporter.writeStderrClean(append([]byte(reporter.severityIcon(severity)+" "), cleanBytes([]byte(message))...))
}

func (reporter *Reporter) severityIcon(severity workflow.Severity) string {
	icon, color := "!", "1;38;5;214"
	if severity == workflow.SeverityError {
		icon, color = "●", "31"
	}
	if reporter.color {
		icon = "\x1b[" + color + "m" + icon + "\x1b[0m"
	}
	return icon
}

func (reporter *Reporter) writeStderrClean(data []byte) error {
	if reporter.tty {
		reporter.clearWindow()
	}
	if err := writeFull(reporter.options.Stderr, data); err != nil {
		reporter.recordError(err)
	}
	return reporter.err
}

func (reporter *Reporter) writeTextData(data any) error {
	if result, ok := data.(TextResult); ok {
		return result.Write(reporter.options.Stdout)
	}
	if data == nil {
		return nil
	}
	if handled, err := reporter.writeResultText(data); handled {
		return err
	}
	if text, ok := data.(string); ok {
		return writeFull(reporter.options.Stdout, []byte(text))
	}
	if config, ok := data.(engine.MergedConfiguration); ok {
		return writeFull(reporter.options.Stdout, []byte(config.Content))
	}
	if graph, ok := data.(GraphContent); ok {
		return reporter.writeGraph(graph)
	}
	if inspection, ok := data.(InspectContent); ok {
		return reporter.writeInspect(inspection)
	}
	if extraction, ok := data.(ArtifactExtraction); ok {
		return reporter.writeArtifactExtraction(extraction)
	}
	if list, ok := data.(ArtifactList); ok {
		return reporter.writeArtifactList(list)
	}
	if extraction, ok := data.(CacheExtraction); ok {
		return reporter.writeCacheExtraction(extraction)
	}
	if stats, ok := data.(StorageStats); ok {
		return reporter.writeStorageStats(stats)
	}
	if prune, ok := data.(StoragePrune); ok {
		return reporter.writeStoragePrune(prune)
	}
	if list, ok := data.(PagesList); ok {
		return reporter.writePagesList(list)
	}
	if list, ok := data.(RunnerList); ok {
		return reporter.writeRunnerList(list)
	}
	if removal, ok := data.(PagesRemoval); ok {
		return reporter.writePagesRemoval(removal)
	}
	if _, ok := data.(PagesServe); ok {
		return nil
	}
	if _, ok := data.(RegistryServe); ok {
		return nil
	}
	if help, ok := data.(map[string]string); ok && len(help) == 1 {
		if text, exists := help["help"]; exists {
			return writeFull(reporter.options.Stdout, []byte(text))
		}
	}
	if run, ok := runResult(data); ok {
		var output strings.Builder
		if run.WorkflowName != "" {
			fmt.Fprintf(&output, "Workflow: %s\n", safeInline(run.WorkflowName))
		}
		outcome := strings.ToLower(string(run.Outcome))
		if run.Outcome == engine.OutcomeSuccess && hasAllowedFailure(run.Jobs) {
			outcome = "warning"
		}
		kind := "Run"
		if run.Simulated {
			kind = "Simulation"
		}
		fmt.Fprintf(&output, "%s %s: %s\n", kind, run.ID, outcome)
		if reporter.graph != nil {
			reporter.graph.finish(run)
			for _, line := range reporter.graph.runLines(reporter, true) {
				output.WriteString("  ")
				output.WriteString(line)
				output.WriteString("\n")
			}
			writeTestSummaries(&output, run)
			return writeFull(reporter.options.Stdout, []byte(output.String()))
		}
		for _, job := range run.Jobs {
			fmt.Fprintf(&output, "  %s: %s", job.JobID, strings.ToLower(string(job.Status)))
			if job.ReusedFrom != "" {
				fmt.Fprintf(&output, " from %s", safeInline(shortID(job.ReusedFrom)))
			}
			if job.AllowedFailure {
				output.WriteString(" · allow failure")
			}
			if job.ManualConfirmation != "" {
				fmt.Fprintf(&output, " · confirmation: %s", safeInline(job.ManualConfirmation))
			}
			if len(job.Attempts) > 0 {
				last := job.Attempts[len(job.Attempts)-1]
				fmt.Fprintf(&output, " (attempt %d, exit %d)", last.Number, last.ExitCode)
				if last.ID != "" {
					fmt.Fprintf(&output, " · id %s", safeInline(shortID(last.ID)))
				}
			}
			output.WriteByte('\n')
		}
		writeTestSummaries(&output, run)
		return writeFull(reporter.options.Stdout, []byte(output.String()))
	}
	return fmt.Errorf("unsupported text result type %T", data)
}

func runResult(data any) (engine.RunResult, bool) {
	switch run := data.(type) {
	case engine.RunResult:
		return run, true
	case *engine.RunResult:
		if run != nil {
			return *run, true
		}
	}
	return engine.RunResult{}, false
}

func hasAllowedFailure(jobs []engine.JobRunResult) bool {
	for _, job := range jobs {
		if job.Status == engine.StatusFailed && job.AllowedFailure {
			return true
		}
	}
	return false
}

func formatDiagnostic(diagnostic workflow.Diagnostic) string {
	prefix := ""
	if diagnostic.Severity == workflow.SeverityError {
		prefix = "error"
	}
	if diagnostic.Code != "" {
		if prefix != "" {
			prefix += " "
		}
		prefix += "[" + diagnostic.Code + "]"
	}
	if diagnostic.JobID != "" {
		if prefix != "" {
			prefix += " "
		}
		prefix += "(" + diagnostic.JobID + ")"
	}
	if diagnostic.Source != "" {
		if prefix != "" {
			prefix += " "
		}
		prefix += diagnostic.Source
		if diagnostic.Line > 0 {
			prefix += fmt.Sprintf(":%d", diagnostic.Line)
			if diagnostic.Column > 0 {
				prefix += fmt.Sprintf(":%d", diagnostic.Column)
			}
		}
	}
	if prefix == "" {
		return diagnostic.Message + "\n"
	}
	return prefix + ": " + diagnostic.Message + "\n"
}

func (reporter *Reporter) hasActiveJobs() bool {
	for _, job := range reporter.jobs {
		if job.active {
			return true
		}
	}
	return false
}

func (reporter *Reporter) render() {
	if reporter.err != nil || reporter.shellDone != nil {
		return
	}
	reporter.pendingRender = false
	if reporter.viewer != nil {
		active := reporter.viewer.Active()
		if active != reporter.viewing {
			reporter.clearWindow()
			control := "\x1b[?1049h"
			if !active {
				control = "\x1b[?1049l"
			}
			reporter.recordError(writeFull(reporter.options.Stderr, []byte(control)))
			reporter.viewing = active
			reporter.viewerRendered = false
		}
		if active {
			width, height := reporter.terminalWidth()-1, reporter.viewerHeight()
			if reporter.viewerRendered && reporter.viewerRevision == reporter.viewer.revision &&
				reporter.viewerWidth == width && reporter.viewerRows == height {
				return
			}
			lines, err := reporter.viewer.Lines(width, height)
			reporter.recordError(err)
			if err == nil {
				var output strings.Builder
				if !reporter.viewerRendered || reporter.viewerWidth != width || reporter.viewerRows != height {
					output.WriteString("\x1b[H\x1b[2J")
					output.WriteString(strings.Join(lines, "\r\n"))
				} else {
					for i := 0; i < max(len(lines), len(reporter.viewerFrame)); i++ {
						if i < len(lines) && i < len(reporter.viewerFrame) && lines[i] == reporter.viewerFrame[i] {
							continue
						}
						fmt.Fprintf(&output, "\x1b[%d;1H", i+1)
						if i < len(lines) {
							output.WriteString(lines[i])
						}
						output.WriteString("\x1b[K")
					}
				}
				if output.Len() > 0 {
					reporter.recordError(writeFull(reporter.options.Stderr, []byte(output.String())))
				}
				if reporter.err == nil {
					reporter.viewerFrame = lines
					reporter.viewerWidth, reporter.viewerRows = width, height
					reporter.viewerRevision = reporter.viewer.revision
					reporter.viewerRendered = true
				}
			}
			return
		}
	}
	lines := reporter.displayLines()
	limit := reporter.windowLines()
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	width := reporter.terminalWidth()
	for i := range lines {
		lines[i] = truncateLine(lines[i], width-1)
	}
	if len(lines) != reporter.renderedLines || reporter.windowWidth != width || reporter.windowHeight != limit {
		reporter.clearWindow()
		if reporter.err != nil {
			return
		}
		var output strings.Builder
		for _, line := range lines {
			output.WriteString(line)
			output.WriteByte('\n')
		}
		if output.Len() > 0 {
			reporter.recordError(writeFull(reporter.options.Stderr, []byte(output.String())))
		}
	} else {
		var output strings.Builder
		for i, line := range lines {
			if line == reporter.windowFrame[i] {
				continue
			}
			distance := len(lines) - i
			fmt.Fprintf(&output, "\x1b[%dA\r%s\x1b[K\x1b[%dB\r", distance, line, distance)
		}
		if output.Len() > 0 {
			reporter.recordError(writeFull(reporter.options.Stderr, []byte(output.String())))
		}
	}
	if reporter.err == nil {
		reporter.renderedLines = len(lines)
		reporter.windowFrame = lines
		reporter.windowWidth, reporter.windowHeight = width, limit
	}
}

func (reporter *Reporter) closeViewer() {
	if reporter.viewing {
		reporter.recordError(writeFull(reporter.options.Stderr, []byte("\x1b[?1049l")))
		reporter.viewing = false
	}
	if reporter.viewer != nil {
		reporter.recordError(reporter.viewer.Close())
		reporter.viewer = nil
	}
}

func (reporter *Reporter) clearWindow() {
	if reporter.viewing {
		reporter.viewerRendered = false
	}
	if !reporter.tty || reporter.renderedLines == 0 {
		return
	}
	var clear strings.Builder
	count := reporter.renderedLines
	if limit := reporter.windowLines(); count > limit {
		count = limit
	}
	for i := 0; i < count; i++ {
		clear.WriteString("\x1b[1A\r\x1b[2K")
	}
	if err := writeFull(reporter.options.Stderr, []byte(clear.String())); err != nil {
		reporter.recordError(err)
	}
	reporter.renderedLines = 0
	reporter.windowFrame = nil
}

func (reporter *Reporter) displayLines() []string {
	if reporter.preparing && !reporter.finished {
		return []string{spinnerFrames[reporter.spinner] + " Preparing jobs"}
	}
	if reporter.graph != nil && !reporter.finished {
		var lines []string
		if reporter.runID != "" {
			lines = append(lines, "Run "+shortID(reporter.runID))
		}
		lines = append(lines, reporter.graph.runLines(reporter, false)...)
		if reporter.viewer != nil {
			if len(reporter.graph.groups) > 0 {
				lines = append(lines, "F2  Selected job output")
			} else {
				lines = append(lines, "F2  Full output")
			}
			if reporter.shellHandler != nil {
				lines[len(lines)-1] += " · F3  Shell"
			}
		}
		return lines
	}
	type orderedJob struct {
		key string
		job *jobView
	}
	jobs := make([]orderedJob, 0, len(reporter.jobs))
	for key, job := range reporter.jobs {
		if job.printed {
			continue
		}
		if reporter.options.Quiet && !job.failed {
			continue
		}
		if !job.active && !job.failed {
			continue
		}
		jobs = append(jobs, orderedJob{key: key, job: job})
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].job.order == jobs[j].job.order {
			return jobs[i].key < jobs[j].key
		}
		return jobs[i].job.order < jobs[j].job.order
	})
	var lines []string
	for _, item := range jobs {
		job := item.job
		allowed := reporter.graph != nil && reporter.graph.allowed(job.identity)
		lines = append(lines, reporter.jobIcon(job.status, allowed)+" "+safeInline(job.identity.JobID)+": "+shortID(job.identity.AttemptID()))
		var tail []string
		tail = append(tail, job.lines...)
		if len(job.current) != 0 {
			tail = append(tail, job.currentLine())
		}
		start := max(0, len(tail)-jobTailLines)
		for index, line := range tail[start:] {
			previewLine := start+index < len(job.previewLines) && job.previewLines[start+index]
			if start+index == len(job.lines) {
				previewLine = job.linePreview
			}
			line = "  " + line
			if previewLine {
				line = reporter.colorCommandPreview(line)
			}
			lines = append(lines, line)
		}
	}
	return lines
}

func (reporter *Reporter) persistTail(job *jobView, exitCode int) {
	if job.printed || len(job.lines) == 0 && len(job.current) == 0 || reporter.windowLines() == 0 {
		return
	}
	reporter.clearWindow()
	allowed := reporter.graph != nil && reporter.graph.allowed(job.identity)
	id := job.identity.AttemptID()
	header := reporter.jobIcon(job.status, allowed) + " " + safeInline(job.identity.JobID) +
		": " + shortID(id) + fmt.Sprintf("\n    %s (exit %d)", job.status, exitCode)
	if job.identity.Attempt > 1 {
		header += fmt.Sprintf(" · attempt %d", job.identity.Attempt)
	}
	if allowed {
		header += " · allow failure"
	}
	header += "\n"
	if err := writeFull(reporter.options.Stderr, []byte(header)); err != nil {
		reporter.recordError(err)
		return
	}
	lines := append([]string(nil), job.lines...)
	previewLines := append([]bool(nil), job.previewLines...)
	if len(job.current) > 0 {
		lines = append(lines, job.currentLine())
		previewLines = append(previewLines, job.linePreview)
	}
	if len(lines) > jobTailLines || job.truncated {
		hint := "… output truncated; use --verbose for full output"
		if reporter.savedLogs[id] {
			hint = "… earlier output saved in the log"
		}
		lines = append([]string{hint}, lines[max(0, len(lines)-jobTailLines):]...)
		previewLines = append([]bool{false}, previewLines[max(0, len(previewLines)-jobTailLines):]...)
	}
	for index, line := range lines {
		if index < len(previewLines) && previewLines[index] {
			line = reporter.colorCommandPreview(line)
		}
		if err := writeFull(reporter.options.Stderr, []byte("  "+strings.ToValidUTF8(line, "�")+"\n")); err != nil {
			reporter.recordError(err)
			return
		}
	}
	if reporter.savedLogs[id] {
		if err := writeFull(reporter.options.Stderr, []byte("    log: nod log show "+shortID(id)+"\n")); err != nil {
			reporter.recordError(err)
		}
	}
	job.printed = true
}

// LogReady is called only after a job attempt's log is durably published.
func (reporter *Reporter) LogReady(identity engine.JobIdentity) {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	id := identity.AttemptID()
	if !reporter.savedLogs[id] {
		reporter.savedLogs[id] = true
		key := logKey(identity.RunID, identity.JobID)
		reporter.jobLogs[key] = append(reporter.jobLogs[key], id)
	}
}

func (reporter *Reporter) terminalWidth() int {
	width := 80
	if file, ok := reporter.options.Stderr.(interface{ Fd() uintptr }); ok {
		if terminalWidth, _, err := term.GetSize(int(file.Fd())); err == nil && terminalWidth > 0 {
			width = terminalWidth
		}
	}
	if width > maxLineBytes {
		width = maxLineBytes
	}
	return width
}

func (reporter *Reporter) windowLines() int {
	limit := reporter.options.WindowLines
	if file, ok := reporter.options.Stderr.(interface{ Fd() uintptr }); ok {
		if _, height, err := term.GetSize(int(file.Fd())); err == nil && height-1 < limit {
			limit = max(0, height-1)
		}
	}
	return limit
}

func (reporter *Reporter) viewerHeight() int {
	if file, ok := reporter.options.Stderr.(interface{ Fd() uintptr }); ok {
		if _, height, err := term.GetSize(int(file.Fd())); err == nil && height > 0 {
			return height
		}
	}
	return reporter.windowLines()
}

func truncateLine(line string, maxBytes int) string {
	if maxBytes < 1 {
		return ""
	}
	line = strings.ToValidUTF8(line, "�")
	if len(cleanBytes([]byte(line))) <= maxBytes {
		return line
	}
	if maxBytes <= 3 {
		return strings.Repeat(".", maxBytes)
	}
	var output strings.Builder
	visible := 0
	colored := false
	for len(line) > 0 {
		if strings.HasPrefix(line, "\x1b[") {
			end := strings.IndexByte(line, 'm')
			if end >= 0 {
				output.WriteString(line[:end+1])
				line = line[end+1:]
				colored = true
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(line)
		if visible+size > maxBytes-3 {
			break
		}
		output.WriteString(line[:size])
		line = line[size:]
		visible += size
	}
	output.WriteString("...")
	if colored {
		output.WriteString("\x1b[0m")
	}
	return output.String()
}

func (writer *streamWriter) Write(data []byte) (int, error) {
	reporter := writer.reporter
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.closed {
		return 0, reporter.currentError(errors.New("reporter is closed"))
	}
	if reporter.finished {
		return 0, reporter.currentError(errors.New("reporter is finished"))
	}
	if reporter.err != nil {
		return 0, reporter.err
	}
	direct := reporter.tty && reporter.windowLines() == 0 && reporter.shellDone == nil
	if direct {
		reporter.clearWindow()
		if reporter.err != nil {
			return 0, reporter.err
		}
	}
	if direct && reporter.viewer == nil {
		if err := writer.writeSanitized(data, true); err != nil {
			reporter.recordError(err)
			return 0, reporter.err
		}
	} else if reporter.tty {
		var full strings.Builder
		chunk := make([]byte, 0, writeChunkBytes)
		flush := func() error {
			err := writeFull(reporter.options.Stderr, chunk)
			chunk = chunk[:0]
			return err
		}
		grouped := reporter.graph != nil && len(reporter.graph.groups) > 0
		key := logKey(writer.job.identity.RunID, writer.job.identity.JobID)
		previous := reporter.viewerStream
		if grouped {
			previous = reporter.viewerJobStreams[key]
		}
		flushViewer := func() error {
			if full.Len() == 0 {
				return nil
			}
			var err error
			if grouped {
				if reporter.viewerJobStreams == nil {
					reporter.viewerJobStreams = make(map[string]*viewerStreamState)
				}
				reporter.viewerJobStreams[key] = previous
				if writer.preview {
					err = reporter.viewer.writeJobPreview(key, []byte(full.String()))
				} else {
					err = reporter.viewer.writeJob(key, []byte(full.String()))
				}
			} else {
				reporter.viewerStream = previous
				if writer.preview {
					_, err = reporter.viewer.writePreview([]byte(full.String()))
				} else {
					_, err = reporter.viewer.Write([]byte(full.String()))
				}
			}
			full.Reset()
			return err
		}
		for _, value := range data {
			safe, ok := writer.sanitize(value)
			if !ok {
				continue
			}
			if safe == '\r' {
				safe = '\n'
			}
			writer.consumeSafe(safe)
			if direct && (safe >= 0x20 && safe != 0x7f || safe == '\n' || safe == '\t') {
				writer.lineStart = safe == '\n'
				chunk = append(chunk, safe)
				if len(chunk) >= writeChunkBytes {
					if err := flush(); err != nil {
						reporter.recordError(err)
						return 0, reporter.err
					}
				}
			}
			if reporter.viewer != nil && (safe >= 0x20 && safe != 0x7f || safe == '\n' || safe == '\t') {
				if previous != nil && previous != writer.viewerState && !previous.lineStart {
					full.WriteByte('\n')
					previous.lineStart = true
				}
				previous = writer.viewerState
				if writer.viewerState.lineStart {
					fmt.Fprintf(&full, "[%s · attempt %d] ", safeInline(writer.job.identity.JobID), writer.job.identity.Attempt)
				}
				full.WriteByte(safe)
				writer.viewerState.lineStart = safe == '\n'
				if full.Len() >= writeChunkBytes {
					if err := flushViewer(); err != nil {
						reporter.recordError(err)
						return 0, reporter.err
					}
				}
			}
		}
		if direct && len(chunk) > 0 {
			if err := flush(); err != nil {
				reporter.recordError(err)
				return 0, reporter.err
			}
		}
		if reporter.viewer != nil {
			err := flushViewer()
			reporter.recordError(err)
		}
		if !direct && reporter.err == nil && !reporter.options.Quiet {
			reporter.pendingRender = true
		}
	} else {
		if err := writer.writeSanitized(data, false); err != nil {
			reporter.recordError(err)
			return 0, reporter.err
		}
	}
	if reporter.err != nil {
		return 0, reporter.err
	}
	return len(data), nil
}

func (writer *streamWriter) writeSanitized(data []byte, retainTail bool) error {
	reporter := writer.reporter
	chunk := make([]byte, 0, writeChunkBytes)
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		err := writeFull(reporter.options.Stderr, chunk)
		chunk = chunk[:0]
		return err
	}
	for _, value := range data {
		safe, ok := writer.sanitize(value)
		if !ok {
			continue
		}
		if safe == '\r' {
			safe = '\n'
		}
		if safe < 0x20 && safe != '\n' && safe != '\t' || safe == 0x7f {
			continue
		}
		if reporter.options.Verbose && reporter.format == "text" {
			if reporter.stream != nil && reporter.stream != writer {
				chunk = append(chunk, '\n')
				reporter.stream.lineStart = true
				reporter.stream = nil
			}
			if writer.lineStart {
				chunk = append(chunk,
					fmt.Appendf(nil, "[%s · attempt %d] ",
						safeInline(writer.job.identity.JobID),
						writer.job.identity.Attempt)...)
			}
			reporter.stream = writer
			if safe == '\n' {
				reporter.stream = nil
			}
		}
		if writer.preview && reporter.color && writer.lineStart {
			chunk = append(chunk, "\x1b[36m"...)
		}
		if writer.preview && reporter.color && safe == '\n' {
			chunk = append(chunk, "\x1b[0m"...)
		}
		writer.lineStart = safe == '\n'
		if retainTail {
			writer.consumeSafe(safe)
		}
		chunk = append(chunk, safe)
		if len(chunk) >= writeChunkBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func (writer *streamWriter) consume(value byte) {
	safe, ok := writer.sanitize(value)
	if !ok {
		return
	}
	if safe == '\r' {
		safe = '\n'
	}
	writer.consumeSafe(safe)
}

func (writer *streamWriter) consumeSafe(safe byte) {
	if safe == '\n' {
		writer.job.appendLine()
		return
	}
	if safe == '\t' {
		safe = ' '
	}
	if safe < 0x20 && safe != '\t' || safe == 0x7f {
		return
	}
	writer.job.appendByte(safe)
	if writer.preview {
		writer.job.linePreview = true
	}
}

func (writer *streamWriter) sanitize(value byte) (byte, bool) {
	return writer.filter.Next(value)
}

func cleanBytes(data []byte) []byte {
	return termsafe.Clean(data)
}

func safeInline(value string) string {
	clean := cleanBytes([]byte(value))
	for i, char := range clean {
		if char == '\n' || char == '\t' {
			clean[i] = ' '
		}
	}
	return string(clean)
}

func (job *jobView) appendByte(value byte) {
	if len(job.current) < maxLineBytes {
		job.current = append(job.current, value)
	} else {
		job.truncated = true
		job.lineTruncated = true
	}
}

func (job *jobView) currentLine() string {
	line := string(bytes.Clone(job.current))
	if job.lineTruncated {
		line += "…"
	}
	return line
}

func (job *jobView) appendLine() {
	job.lines = append(job.lines, job.currentLine())
	job.previewLines = append(job.previewLines, job.linePreview)
	if len(job.lines) > maxWindowLines {
		job.lines = job.lines[len(job.lines)-maxWindowLines:]
		job.previewLines = job.previewLines[len(job.previewLines)-maxWindowLines:]
	}
	job.current = job.current[:0]
	job.lineTruncated = false
	job.linePreview = false
}

func (reporter *Reporter) colorCommandPreview(line string) string {
	if !reporter.color {
		return line
	}
	return "\x1b[36m" + line + "\x1b[0m"
}

func writeFull(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
