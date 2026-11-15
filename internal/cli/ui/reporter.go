package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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

type Options struct {
	Stdout  io.Writer
	Stderr  io.Writer
	Format  string
	Quiet   bool
	NoColor bool
	// Terminal enables an animated window where supported. Windows consoles
	// without virtual-terminal support fall back to plain streaming output.
	Terminal    bool
	WindowLines int
}

type Reporter struct {
	options Options
	format  string
	tty     bool

	mu            sync.Mutex
	err           error
	closed        bool
	finished      bool
	finishErr     error
	renderedLines int
	spinner       int
	jobs          map[string]*jobView
	stop          chan struct{}
	done          chan struct{}
	stopOnce      sync.Once
	closeOnce     sync.Once
	restore       func() error
}

type jobView struct {
	identity engine.JobIdentity
	status   string
	lines    []string
	current  []byte
	failed   bool
	active   bool
	order    uint64
}

type streamWriter struct {
	reporter *Reporter
	job      *jobView
	escape   escapeState
}

type escapeState uint8

const (
	escapeNormal escapeState = iota
	escapeStart
	escapeCSI
	escapeOSC
	escapeOSCEscape
)

const (
	defaultWindowLines = 8
	maxWindowLines     = 100
	maxLineBytes       = 512
	writeChunkBytes    = 4096
)

// New constructs a reporter. Format may be "text" (the default) or "json".
func New(options Options) (*Reporter, error) {
	return newReporter(options, setupTerminal)
}

func newReporter(options Options, setup func(io.Writer) (bool, func() error, error)) (*Reporter, error) {
	format := strings.ToLower(strings.TrimSpace(options.Format))
	if format == "" {
		format = "text"
	}
	if format != "text" && format != "json" {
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
		options: options,
		format:  format,
		tty:     options.Terminal && format != "json" && !options.Quiet,
		jobs:    make(map[string]*jobView),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	if reporter.tty {
		supported, restore, err := setup(options.Stderr)
		if err != nil {
			return nil, fmt.Errorf("configure terminal: %w", err)
		}
		reporter.tty = supported
		reporter.restore = restore
	}
	if reporter.tty && !options.Quiet {
		go reporter.animate()
	} else {
		close(reporter.done)
	}
	return reporter, nil
}

// IsTerminal reports whether writer is a terminal file known to x/term.
func IsTerminal(writer io.Writer) bool {
	file, ok := writer.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(file.Fd()))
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
	if !reporter.tty {
		if reporter.options.Quiet {
			return nil
		}
		switch event.Type {
		case engine.EventJobStarted:
			return reporter.writeProgress(fmt.Sprintf("started %s", event.JobID))
		case engine.EventJobAttemptFinished:
			return reporter.writeProgress(fmt.Sprintf("%s %s (exit %d)", event.JobID, strings.ToLower(string(event.Status)), event.ExitCode))
		case engine.EventJobFinished:
			return reporter.writeProgress(fmt.Sprintf("finished %s: %s", event.JobID, strings.ToLower(string(event.Status))))
		case engine.EventRunFinished:
			return reporter.writeProgress(fmt.Sprintf("run %s", strings.ToLower(string(event.Outcome))))
		default:
			return nil
		}
	}

	switch event.Type {
	case engine.EventRunStarted:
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
		if !job.failed {
			delete(reporter.jobs, jobKey(job.identity))
		}
	case engine.EventJobFinished:
		job := reporter.ensureJob(engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt})
		job.status = strings.ToLower(string(event.Status))
		job.active = false
		job.failed = event.Status == engine.StatusFailed
		if !job.failed {
			delete(reporter.jobs, jobKey(job.identity))
		}
		reporter.pruneFailures()
	case engine.EventRunFinished:
		for _, job := range reporter.jobs {
			if job.identity.RunID == event.RunID {
				job.active = false
			}
		}
		reporter.pruneFailures()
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
	stdout := &streamWriter{reporter: reporter, job: job}
	stderr := &streamWriter{reporter: reporter, job: job}
	return engine.JobOutput{Stdout: stdout, Stderr: stderr}, nil
}

// Finish writes the command result exactly once.
func (reporter *Reporter) Finish(outcome Outcome) error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.finished {
		return reporter.joinError(reporter.finishErr)
	}
	if reporter.closed {
		reporter.finishErr = reporter.currentError(errors.New("reporter is closed"))
		reporter.finished = true
		return reporter.finishErr
	}
	reporter.finished = true
	if reporter.format == "json" {
		encoded, err := json.Marshal(outcome)
		if err == nil {
			encoded = append(encoded, '\n')
			err = writeFull(reporter.options.Stdout, encoded)
		}
		reporter.finishErr = reporter.currentError(err)
		return reporter.finishErr
	}

	if reporter.tty {
		reporter.clearWindow()
	}
	for _, diagnostic := range outcome.Diagnostics {
		if err := reporter.writeStderr([]byte(formatDiagnostic(diagnostic))); err != nil {
			reporter.recordError(err)
		}
	}
	if outcome.Error != "" {
		if err := reporter.writeStderr([]byte("error: " + outcome.Error + "\n")); err != nil {
			reporter.recordError(err)
		}
	}
	if reporter.tty {
		reporter.render()
	}
	reporter.restoreTerminal()
	if err := reporter.writeTextData(outcome.Data); err != nil {
		reporter.recordError(err)
	}
	reporter.finishErr = reporter.err
	return reporter.finishErr
}

// Close stops the animation timer and returns any output error retained by the reporter.
func (reporter *Reporter) Close() error {
	reporter.closeOnce.Do(func() {
		reporter.stopOnce.Do(func() { close(reporter.stop) })
		<-reporter.done
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		if reporter.closed {
			return
		}
		reporter.closed = true
		if reporter.tty && !reporter.finished {
			reporter.clearWindow()
		}
		reporter.restoreTerminal()
	})
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	return reporter.err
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
			if !reporter.closed && !reporter.finished && reporter.hasActiveJobs() {
				reporter.spinner = (reporter.spinner + 1) % len(spinnerFrames)
				reporter.render()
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
	if err := reporter.writeStderr([]byte(text + "\n")); err != nil {
		reporter.recordError(err)
	}
	return reporter.err
}

func (reporter *Reporter) writeStderr(data []byte) error {
	if reporter.tty {
		reporter.clearWindow()
	}
	data = cleanBytes(data)
	if err := writeFull(reporter.options.Stderr, data); err != nil {
		reporter.recordError(err)
	}
	return reporter.err
}

func (reporter *Reporter) writeTextData(data any) error {
	if data == nil {
		return nil
	}
	if help, ok := data.(map[string]string); ok && len(help) == 1 {
		if text, exists := help["help"]; exists {
			return writeFull(reporter.options.Stdout, []byte(text))
		}
	}
	if run, ok := runResult(data); ok {
		var output strings.Builder
		fmt.Fprintf(&output, "Run %s: %s\n", run.ID, strings.ToLower(string(run.Outcome)))
		for _, job := range run.Jobs {
			fmt.Fprintf(&output, "  %s: %s", job.JobID, strings.ToLower(string(job.Status)))
			if len(job.Attempts) > 0 {
				last := job.Attempts[len(job.Attempts)-1]
				fmt.Fprintf(&output, " (attempt %d, exit %d)", last.Number, last.ExitCode)
			}
			output.WriteByte('\n')
		}
		return writeFull(reporter.options.Stdout, []byte(output.String()))
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("render command result: %w", err)
	}
	encoded = append(encoded, '\n')
	return writeFull(reporter.options.Stdout, encoded)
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

func formatDiagnostic(diagnostic workflow.Diagnostic) string {
	severity := "warning"
	if diagnostic.Severity == workflow.SeverityError {
		severity = "error"
	}
	prefix := severity
	if diagnostic.Code != "" {
		prefix += " [" + diagnostic.Code + "]"
	}
	if diagnostic.JobID != "" {
		prefix += " (" + diagnostic.JobID + ")"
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

func (reporter *Reporter) pruneFailures() {
	var failed []*jobView
	for _, job := range reporter.jobs {
		if job.failed {
			failed = append(failed, job)
		}
	}
	sort.Slice(failed, func(i, j int) bool { return failed[i].order < failed[j].order })
	for len(failed) > reporter.options.WindowLines {
		delete(reporter.jobs, jobKey(failed[0].identity))
		failed = failed[1:]
	}
}

func (reporter *Reporter) render() {
	if reporter.err != nil {
		return
	}
	lines := reporter.displayLines()
	limit := reporter.windowLines()
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	reporter.clearWindow()
	for _, line := range lines {
		line = truncateLine(line, reporter.terminalWidth()-1)
		if err := writeFull(reporter.options.Stderr, []byte(line+"\n")); err != nil {
			reporter.recordError(err)
			return
		}
		reporter.renderedLines++
	}
}

func (reporter *Reporter) clearWindow() {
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
}

func (reporter *Reporter) displayLines() []string {
	type orderedJob struct {
		key string
		job *jobView
	}
	jobs := make([]orderedJob, 0, len(reporter.jobs))
	for key, job := range reporter.jobs {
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
	lines := make([]string, 0, len(jobs)*2)
	for _, item := range jobs {
		job := item.job
		prefix := " "
		if job.active {
			prefix = spinnerFrames[reporter.spinner]
		} else if job.failed {
			prefix = "!"
		}
		lines = append(lines, prefix+" "+safeInline(job.identity.JobID)+": "+job.status)
		if job.active {
			if len(job.current) != 0 {
				lines = append(lines, "  "+string(job.current))
			} else if len(job.lines) > 0 {
				lines = append(lines, "  "+job.lines[len(job.lines)-1])
			}
		} else if job.failed {
			start := len(job.lines) - reporter.options.WindowLines + 1
			if start < 0 {
				start = 0
			}
			for _, line := range job.lines[start:] {
				lines = append(lines, "  "+line)
			}
			if len(job.current) > 0 {
				lines = append(lines, "  "+string(job.current))
			}
		}
	}
	return lines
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

func truncateLine(line string, maxBytes int) string {
	if maxBytes < 1 {
		return ""
	}
	line = strings.ToValidUTF8(line, "�")
	if len(line) <= maxBytes {
		return line
	}
	if maxBytes <= 3 {
		return strings.Repeat(".", maxBytes)
	}
	end := maxBytes - 3
	for end > 0 && !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end] + "..."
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
	if reporter.tty && reporter.windowLines() == 0 {
		reporter.clearWindow()
		if reporter.err != nil {
			return 0, reporter.err
		}
		if err := writer.writeSanitized(data, true); err != nil {
			reporter.recordError(err)
			return 0, reporter.err
		}
	} else if reporter.tty {
		for _, value := range data {
			writer.consume(value)
		}
		if reporter.err == nil && !reporter.options.Quiet {
			reporter.render()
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
		if retainTail {
			writer.consumeSafe(safe)
		}
		chunk = append(chunk, safe)
		if len(chunk) == cap(chunk) {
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
}

func (writer *streamWriter) sanitize(value byte) (byte, bool) {
	return sanitizeByte(&writer.escape, value)
}

func sanitizeByte(state *escapeState, value byte) (byte, bool) {
	switch *state {
	case escapeStart:
		switch value {
		case '[':
			*state = escapeCSI
		case ']':
			*state = escapeOSC
		default:
			*state = escapeNormal
		}
		return 0, false
	case escapeCSI:
		if value >= 0x40 && value <= 0x7e {
			*state = escapeNormal
		}
		return 0, false
	case escapeOSC:
		if value == 0x07 {
			*state = escapeNormal
		} else if value == 0x1b {
			*state = escapeOSCEscape
		}
		return 0, false
	case escapeOSCEscape:
		if value == '\\' {
			*state = escapeNormal
		} else {
			*state = escapeOSC
		}
		return 0, false
	}
	if value == 0x1b {
		*state = escapeStart
		return 0, false
	}
	return value, true
}

func cleanBytes(data []byte) []byte {
	clean := make([]byte, 0, len(data))
	var state escapeState
	for _, value := range data {
		safe, ok := sanitizeByte(&state, value)
		if !ok {
			continue
		}
		if safe == '\r' {
			safe = '\n'
		}
		if safe < 0x20 && safe != '\n' && safe != '\t' || safe == 0x7f {
			continue
		}
		clean = append(clean, safe)
	}
	return clean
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
	}
}

func (job *jobView) appendLine() {
	line := string(bytes.Clone(job.current))
	job.lines = append(job.lines, line)
	if len(job.lines) > maxWindowLines {
		job.lines = job.lines[len(job.lines)-maxWindowLines:]
	}
	job.current = job.current[:0]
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
