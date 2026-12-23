package ui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type GraphContent struct {
	Version int                 `json:"version"`
	ID      string              `json:"id"`
	Plan    engine.PlanSnapshot `json:"plan"`
	Result  *engine.RunResult   `json:"result,omitempty"`
}

func NewGraphContent(snapshot engine.RunSnapshot) GraphContent {
	return GraphContent{
		Version: snapshot.Version, ID: snapshot.ID, Plan: snapshot.Plan, Result: snapshot.Result,
	}
}

func (reporter *Reporter) writeGraph(content GraphContent) error {
	graph := graphForPlan(content.Plan)
	if content.Result != nil {
		graph.finish(*content.Result)
	}
	lines := graph.lines(reporter, true)
	if graph.name != "" {
		lines = append([]string{"Workflow: " + safeInline(graph.name)}, lines...)
	}
	return writeFull(reporter.options.Stdout, []byte(strings.Join(lines, "\n")+"\n"))
}

type graphJob struct {
	id                 string
	description        string
	manualConfirmation string
	blockedReason      string
	skipReason         string
	reusedFrom         string
	attemptID          string
	dependencies       []workflow.Dependency
	allowFailure       bool
	ociImage           bool
	status             string
	attempt            int
	exitCode           int
	duration           time.Duration
	started            time.Time
	timedAttempt       int
	warnings           []string
	descendants        []nestedJob
	// run is the graph owning this job; child is a trigger job's child pipeline.
	run     *runGraph
	child   *runGraph
	trigger bool
}

type graphRow struct {
	prefix string
	// continuation draws the lanes still open below this row.
	continuation string
	job          *graphJob
	// nested marks a child-pipeline job row displayed under its trigger.
	nested *nestedJob
}

type runGraph struct {
	name     string
	width    int
	widthSet bool
	runID    string
	jobs     map[string]*graphJob
	rows     []graphRow
	compact  bool
	groups   []*graphGroup
	cursor   int
	top      int
	page     int
	browsing bool
}

const maxGraphLanes = 12

// SetPlan supplies display metadata without retaining commands or environment values.
func (reporter *Reporter) SetPlan(plan *engine.Plan) error {
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if reporter.closed || reporter.finished {
		return reporter.currentError(errors.New("cannot set plan on a finished reporter"))
	}
	if reporter.format != "text" {
		return reporter.err
	}
	reporter.graph = newRunGraph(plan)
	if reporter.viewer != nil {
		reporter.viewer.onKey = nil
		reporter.viewer.onOpen = nil
		reporter.viewer.jobSource = nil
		reporter.viewerJobTarget = nil
		reporter.viewer.onKey = reporter.graph.navigate
		reporter.viewer.onOpen = func() {
			job := reporter.graph.selectedJob()
			reporter.viewerJobTarget = nil
			if job != nil {
				reporter.viewerJobTarget = &graphJobKey{runID: job.run.runID, jobID: job.id}
			}
			if len(reporter.graph.groups) > 0 {
				if job == nil {
					reporter.viewer.jobSource = func() (string, string) { return "", "" }
					return
				}
				runID, name := job.run.runID, job.id
				var path []graphJobKey
				if runID == "" {
					path = reporter.graph.pathToJob(job)
				}
				reporter.viewer.jobSource = func() (string, string) {
					if runID == "" {
						if selected := reporter.graph.jobAtPath(path); selected != nil && selected.run.runID != "" {
							runID = selected.run.runID
							reporter.viewerJobTarget = &graphJobKey{runID: runID, jobID: name}
							reporter.viewer.revision++
						}
					}
					return logKey(runID, name), name
				}
			}
		}
	}
	return reporter.err
}

func (graph *runGraph) pathToJob(target *graphJob) []graphJobKey {
	for _, job := range graph.jobs {
		key := graphJobKey{runID: graph.runID, jobID: job.id}
		if job == target {
			return []graphJobKey{key}
		}
		if job.child != nil {
			if path := job.child.pathToJob(target); path != nil {
				return append([]graphJobKey{key}, path...)
			}
		}
	}
	return nil
}

func (graph *runGraph) jobAtPath(path []graphJobKey) *graphJob {
	for i := range path {
		if path[i].runID != "" && path[i].runID != graph.runID {
			return nil
		}
		if path[i].runID == "" {
			path[i].runID = graph.runID
		}
		job := graph.jobs[path[i].jobID]
		if job == nil {
			return nil
		}
		if i == len(path)-1 {
			return job
		}
		graph = job.child
		if graph == nil {
			return nil
		}
	}
	return nil
}

func newRunGraph(plan *engine.Plan) *runGraph {
	return graphForPlan(engine.NewPlanSnapshot(plan))
}

func graphForPlan(plan engine.PlanSnapshot) *runGraph {
	graph := graphForPlanTree(plan)
	graph.cacheDescendants()
	return graph
}

func graphForPlanTree(plan engine.PlanSnapshot) *runGraph {
	jobs := make([]workflow.Job, 0, len(plan.Jobs))
	for _, job := range plan.Jobs {
		jobs = append(jobs, workflow.Job{
			ID: job.ID, Description: job.Description, Dependencies: job.Dependencies,
			AllowFailure: job.AllowFailure, Manual: job.Manual, ManualConfirmation: job.ManualConfirmation, Group: job.Group,
		})
	}
	graph := graphForJobs(jobs)
	graph.name = plan.Name
	for _, job := range plan.Jobs {
		if graph.jobs[job.ID] != nil {
			graph.jobs[job.ID].trigger = job.Child != nil || job.Deferred
			graph.jobs[job.ID].ociImage = job.Image != "" || strings.HasPrefix(job.Backend, "oci/")
		}
		if job.BlockedReason != "" && graph.jobs[job.ID] != nil {
			graph.jobs[job.ID].status = string(engine.StatusBlocked)
			graph.jobs[job.ID].blockedReason = job.BlockedReason
		}
		if job.SkipReason != "" && graph.jobs[job.ID] != nil {
			graph.jobs[job.ID].status = string(engine.StatusSkipped)
			graph.jobs[job.ID].skipReason = job.SkipReason
		}
		if job.Child != nil && graph.jobs[job.ID] != nil {
			graph.jobs[job.ID].child = graphForPlanTree(*job.Child)
		}
	}
	return graph
}

func (graph *runGraph) cacheDescendants() {
	for _, job := range graph.jobs {
		if job.child != nil {
			job.child.cacheDescendants()
		}
	}
	for _, job := range graph.jobs {
		job.descendants = collectDescendants(job)
	}
	graph.width = graph.calculateNameWidth()
	graph.widthSet = true
}

func graphForJobs(jobs []workflow.Job) *runGraph {
	graph := &runGraph{jobs: make(map[string]*graphJob)}
	var pending []*graphJob
	remaining := make(map[string]int)
	for _, job := range jobs {
		view := &graphJob{
			id: job.ID, description: job.Description, dependencies: job.Dependencies,
			manualConfirmation: job.ManualConfirmation,
			allowFailure:       job.AllowFailure, status: string(engine.StatusPending), run: graph,
		}
		graph.jobs[job.ID] = view
		pending = append(pending, view)
	}
	if graph.setGroups(jobs) {
		return graph
	}
	for _, job := range pending {
		for _, dependency := range job.dependencies {
			if graph.jobs[dependency.JobID] != nil {
				remaining[dependency.JobID]++
			}
		}
	}

	// Each lane holds a predecessor until its last outgoing edge is drawn.
	var lanes []string
	// Engine plans are already topologically ordered.
	for _, job := range pending {
		incoming := make(map[int]bool)
		target := -1
		for _, dependency := range job.dependencies {
			if graph.jobs[dependency.JobID] == nil {
				continue
			}
			remaining[dependency.JobID]--
			for column, id := range lanes {
				if id == dependency.JobID {
					incoming[column] = true
					if remaining[id] == 0 && (target < 0 || column < target) {
						target = column
					}
					break
				}
			}
		}
		if target < 0 {
			for column, id := range lanes {
				if id == "" {
					target = column
					break
				}
			}
		}
		if target < 0 {
			if len(lanes) == maxGraphLanes {
				graph.compact = true
				graph.rows = nil
				for _, job := range pending {
					graph.rows = append(graph.rows, graphRow{prefix: "●  ", job: job})
				}
				return graph
			}
			target = len(lanes)
			lanes = append(lanes, "")
		}
		if len(incoming) > 0 {
			graph.rows = append(graph.rows, graphRow{prefix: graphConnector(lanes, incoming, remaining, target)})
		}
		for column := range incoming {
			if remaining[lanes[column]] == 0 {
				lanes[column] = ""
			}
		}
		lanes[target] = job.id
		for len(lanes) > 0 && lanes[len(lanes)-1] == "" {
			lanes = lanes[:len(lanes)-1]
		}
		var prefix, continuation strings.Builder
		for column, id := range lanes {
			switch {
			case column == target:
				prefix.WriteString("●  ")
			case id != "":
				prefix.WriteString("│  ")
			default:
				prefix.WriteString("   ")
			}
			if id != "" && (column != target || remaining[job.id] > 0) {
				continuation.WriteString("│  ")
			} else {
				continuation.WriteString("   ")
			}
		}
		trail := continuation.String()
		for strings.HasSuffix(trail, "   ") {
			trail = strings.TrimSuffix(trail, "   ")
		}
		// Nested child rows are indented past every lane that stays open.
		graph.rows = append(graph.rows, graphRow{
			prefix:       prefix.String(),
			continuation: trail,
			job:          job,
		})
		if remaining[job.id] == 0 {
			lanes[target] = ""
		}
	}
	return graph
}

const (
	north = 1 << iota
	east
	south
	west
)

func graphConnector(lanes []string, incoming map[int]bool, remaining map[string]int, target int) string {
	left, right := target*3, target*3
	for column := range incoming {
		left = min(left, column*3)
		right = max(right, column*3)
	}
	cells := make([]int, len(lanes)*3)
	for column, id := range lanes {
		if id == "" {
			continue
		}
		cells[column*3] |= north
		if !incoming[column] || remaining[id] > 0 {
			cells[column*3] |= south
		}
	}
	cells[target*3] |= south
	for cell := left; cell < right; cell++ {
		cells[cell] |= east
		cells[cell+1] |= west
	}
	var line strings.Builder
	for index, cell := range cells {
		switch cell {
		case north, south, north | south:
			line.WriteRune('│')
		case east | west:
			line.WriteRune('─')
		case east | south:
			line.WriteRune('╭')
		case south | west:
			line.WriteRune('╮')
		case north | east:
			line.WriteRune('╰')
		case north | west:
			line.WriteRune('╯')
		case north | east | south:
			line.WriteRune('├')
		case north | south | west:
			line.WriteRune('┤')
		case east | south | west:
			line.WriteRune('┬')
		case north | east | west:
			line.WriteRune('┴')
		case north | east | south | west:
			if index%3 == 0 && !incoming[index/3] && index/3 != target {
				line.WriteRune('┊')
			} else {
				line.WriteRune('┼')
			}
		default:
			line.WriteRune(' ')
		}
	}
	return strings.TrimRight(line.String(), " ")
}

// update applies a run event. Child-run events are routed to the child graph
// of their trigger job; a new child run (e.g. a retried trigger) resets it.
func (graph *runGraph) update(event engine.Event) {
	target := graph.route(event)
	if target == nil {
		return
	}
	job := target.jobs[event.JobID]
	if job == nil {
		return
	}
	if event.Attempt > 0 {
		job.attemptID = (engine.JobIdentity{RunID: event.RunID, JobID: event.JobID, Attempt: event.Attempt}).AttemptID()
	}
	switch event.Type {
	case engine.EventJobWaiting:
		job.status = string(engine.StatusManual)
	case engine.EventJobStarted:
		job.status = string(engine.StatusRunning)
		job.attempt = event.Attempt
		job.started = time.Now()
		job.warnings = nil
	case engine.EventWarning:
		if event.Attempt > 0 && event.Attempt == job.attempt {
			job.warnings = append(job.warnings, event.Message)
		}
	case engine.EventJobAttemptFinished, engine.EventJobFinished:
		job.status = strings.ToLower(string(event.Status))
		job.attempt = event.Attempt
		job.exitCode = event.ExitCode
		if event.Type == engine.EventJobFinished {
			job.allowFailure = event.AllowedFailure
			job.blockedReason = event.Message
			job.reusedFrom = event.ReusedFrom
		}
		if event.Type == engine.EventJobAttemptFinished && event.Attempt > job.timedAttempt {
			job.duration += event.Duration
			job.timedAttempt = event.Attempt
		}
		job.started = time.Time{}
	}
}

func (graph *runGraph) route(event engine.Event) *runGraph {
	if event.ParentRunID == "" {
		if graph.runID == "" {
			graph.runID = event.RunID
		}
		if graph.runID == event.RunID {
			return graph
		}
		return nil
	}
	parent := graph.find(event.ParentRunID)
	if parent == nil {
		return nil
	}
	trigger := parent.jobs[event.ParentJobID]
	if trigger == nil {
		return nil
	}
	if event.Type == engine.EventRunStarted && event.Plan != nil {
		trigger.child = graphForPlanTree(*event.Plan)
		graph.cacheDescendants()
	}
	if trigger.child == nil {
		return nil
	}
	if trigger.child.runID != event.RunID {
		trigger.child.reset(event.RunID)
	}
	return trigger.child
}

// find returns the graph bound to runID, searching child pipelines.
func (graph *runGraph) find(runID string) *runGraph {
	if graph.runID == runID {
		return graph
	}
	for _, job := range graph.jobs {
		if job.child == nil {
			continue
		}
		if found := job.child.find(runID); found != nil {
			return found
		}
	}
	return nil
}

func (graph *runGraph) reset(runID string) {
	graph.runID = runID
	for _, job := range graph.jobs {
		job.status = string(engine.StatusPending)
		if job.blockedReason != "" {
			job.status = string(engine.StatusBlocked)
		}
		if job.skipReason != "" {
			job.status = string(engine.StatusSkipped)
		}
		job.attemptID, job.attempt, job.exitCode = "", 0, 0
		job.duration, job.started, job.timedAttempt = 0, time.Time{}, 0
		job.warnings = nil
		if job.child != nil {
			job.child.reset("")
		}
	}
}

func (graph *runGraph) finish(run engine.RunResult) {
	graph.finishRun(run)
	graph.cacheDescendants()
}

func (graph *runGraph) finishRun(run engine.RunResult) {
	graph.runID = run.ID
	for _, child := range run.Children {
		trigger := graph.jobs[child.ParentJobID]
		if trigger == nil {
			continue
		}
		if trigger.child == nil {
			trigger.child = graphForResult(child)
		}
		if trigger.child.runID != child.ID {
			trigger.child.reset(child.ID)
		}
		trigger.child.finishRun(child)
	}
	for _, result := range run.Jobs {
		job := graph.jobs[result.JobID]
		if job == nil {
			continue
		}
		job.status = string(result.Status)
		job.allowFailure = result.AllowedFailure
		job.blockedReason = result.BlockedReason
		job.reusedFrom = result.ReusedFrom
		job.duration = 0
		job.started = time.Time{}
		for _, attempt := range result.Attempts {
			job.duration += attempt.Duration
		}
		if len(result.Attempts) > 0 {
			last := result.Attempts[len(result.Attempts)-1]
			job.attempt, job.exitCode = last.Number, last.ExitCode
			job.attemptID = last.ID
		}
	}
}

// graphForResult supplies a flat display plan for child runs saved before their
// display plans were retained.
func graphForResult(result engine.RunResult) *runGraph {
	jobs := make([]workflow.Job, 0, len(result.Jobs))
	for _, job := range result.Jobs {
		jobs = append(jobs, workflow.Job{ID: job.JobID})
	}
	return graphForJobs(jobs)
}

func (graph *runGraph) allowed(identity engine.JobIdentity) bool {
	target := graph.find(identity.RunID)
	if target == nil {
		return false
	}
	job := target.jobs[identity.JobID]
	return job != nil && job.allowFailure
}

// nestedJob is a child-pipeline job displayed beneath its trigger job.
type nestedJob struct {
	prefix string
	job    *graphJob
}

// orderedJobs returns jobs in display order.
func (graph *runGraph) orderedJobs() []*graphJob {
	var jobs []*graphJob
	if len(graph.groups) > 0 {
		for _, group := range graph.groups {
			jobs = append(jobs, group.jobs...)
		}
		return jobs
	}
	for _, row := range graph.rows {
		if row.job != nil {
			jobs = append(jobs, row.job)
		}
	}
	return jobs
}

// descendants lists a trigger job's child pipeline jobs depth-first, with tree prefixes.
func collectDescendants(job *graphJob) []nestedJob {
	if job.child == nil {
		return nil
	}
	var nested []nestedJob
	jobs := job.child.orderedJobs()
	for index, child := range jobs {
		branch := "├─ "
		if index == len(jobs)-1 {
			branch = "╰─ "
		}
		nested = append(nested, nestedJob{prefix: branch, job: child})
		continuation := "│  "
		if index == len(jobs)-1 {
			continuation = "   "
		}
		for _, descendant := range child.descendants {
			descendant.prefix = continuation + descendant.prefix
			nested = append(nested, descendant)
		}
	}
	return nested
}

// nestedLine renders a child-pipeline job; dependencies are shown unless output is set.
func (graph *runGraph) nestedLine(reporter *Reporter, nested nestedJob, final, output bool) string {
	job := nested.job
	state := job.run.jobState(job)
	if !final && output && len(graph.groups) > 0 {
		state = reporter.withPullProgress(job, state)
	}
	line := reporter.dim(nested.prefix) + reporter.jobIcon(job.status, job.allowFailure) + " " +
		fmt.Sprintf("%-*s  %s", job.run.nameWidth(), safeInline(job.id), state)
	if job.description != "" {
		line += " · " + safeInline(job.description)
	}
	if !output && len(job.dependencies) > 0 {
		line += " · needs " + strings.Join(dependencyLabels(job.dependencies, final), ", ")
	}
	return line
}

// expectsSuccess reports whether condition is one of the default success
// conditions, which graphs do not annotate.
func expectsSuccess(condition workflow.Condition) bool {
	return condition == "" || condition == workflow.OnSuccess || condition == workflow.OnSuccessOrSkipped
}

func dependencyLabels(dependencies []workflow.Dependency, final bool) []string {
	var needs []string
	for _, dependency := range dependencies {
		label := safeInline(dependency.JobID)
		if !expectsSuccess(dependency.Condition) {
			label += " on " + string(dependency.Condition)
		}
		needs = append(needs, label)
		if !final && len(needs) == 4 && len(dependencies) > 4 {
			needs = append(needs, fmt.Sprintf("+%d more", len(dependencies)-4))
			break
		}
	}
	return needs
}

func (graph *runGraph) lines(reporter *Reporter, final bool) []string {
	if len(graph.groups) > 0 {
		return graph.groupedLines(reporter, final, false)
	}
	rows := graph.expandedRows()
	hidden := 0
	if !final {
		limit := max(1, (reporter.windowLines()-3)/2)
		if len(rows) > limit {
			start := 0
			for index, row := range rows {
				if row.job != nil && row.job.status == string(engine.StatusRunning) {
					start = max(0, index-min(1, limit-1))
					break
				}
			}
			start = min(start, len(rows)-limit)
			hidden = len(rows) - limit
			rows = rows[start : start+limit]
		}
	}
	width := graph.nameWidth()
	lines := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		if row.nested != nil {
			lines = append(lines, reporter.dim(row.prefix)+graph.nestedLine(reporter, *row.nested, final, false))
			continue
		}
		line := reporter.dim(row.prefix)
		if row.job != nil {
			job := row.job
			line = reporter.graphPrefix(row.prefix, job)
			line += fmt.Sprintf("%-*s  %s", width, safeInline(job.id), graph.jobState(job))
			if job.description != "" {
				line += " · " + safeInline(job.description)
			}
			var policies []string
			for _, dependency := range job.dependencies {
				if graph.compact || !expectsSuccess(dependency.Condition) {
					label := safeInline(dependency.JobID)
					if !expectsSuccess(dependency.Condition) {
						label += " on " + string(dependency.Condition)
					}
					policies = append(policies, label)
					if !final && len(policies) == 4 && len(job.dependencies) > 4 {
						policies = append(policies, fmt.Sprintf("+%d more", len(job.dependencies)-4))
						break
					}
				}
			}
			if len(policies) > 0 {
				label := " · "
				if graph.compact {
					label += "needs "
				}
				line += label + strings.Join(policies, ", ")
			}
		}
		lines = append(lines, line)
	}
	if hidden > 0 {
		lines = append(lines, fmt.Sprintf("… %d graph rows hidden; full graph follows", hidden))
	}
	return lines
}

// expandedRows inserts child-pipeline rows beneath their trigger job rows.
func (graph *runGraph) expandedRows() []graphRow {
	rows := make([]graphRow, 0, len(graph.rows))
	for _, row := range graph.rows {
		rows = append(rows, row)
		if row.job == nil {
			continue
		}
		for _, nested := range row.job.descendants {
			rows = append(rows, graphRow{prefix: row.continuation, job: nested.job, nested: &nested})
		}
	}
	return rows
}

func (reporter *Reporter) dim(text string) string {
	if reporter.color {
		return "\x1b[90m" + text + "\x1b[0m"
	}
	return text
}

func (reporter *Reporter) graphPrefix(prefix string, job *graphJob) string {
	before, after, found := strings.Cut(prefix, "●")
	if !found {
		return reporter.dim(prefix)
	}
	return reporter.dim(before) + reporter.jobIcon(job.status, job.allowFailure) + reporter.dim(after)
}

func (graph *runGraph) nameWidth() int {
	if graph.widthSet {
		return graph.width
	}
	return graph.calculateNameWidth()
}

func (graph *runGraph) calculateNameWidth() int {
	width := 0
	for _, job := range graph.jobs {
		width = max(width, len([]rune(safeInline(job.id))))
	}
	return width
}

func (graph *runGraph) jobState(job *graphJob) string {
	var label string
	switch engine.JobStatus(job.status) {
	case engine.StatusSuccess:
		label = "Done"
	case engine.StatusReused:
		label = "Reused"
		if job.reusedFrom != "" {
			label += " from " + safeInline(shortID(job.reusedFrom))
		}
	case engine.StatusRunning:
		label = "Running"
	case engine.StatusPending:
		label = "Waiting"
	case engine.StatusSkipped:
		label = "Skipped"
		if job.skipReason != "" {
			label += " · " + safeInline(job.skipReason)
			break
		}
		var blockers []string
		for _, dependency := range job.dependencies {
			upstream := graph.jobs[dependency.JobID]
			if upstream == nil || !expectsSuccess(dependency.Condition) {
				continue
			}
			condition := dependency.Condition
			if condition == "" {
				condition = workflow.OnSuccess
			}
			if engine.JobStatus(upstream.status).Terminal() &&
				!engine.DependencySatisfied(condition, engine.JobStatus(upstream.status), upstream.allowFailure) {
				blockers = append(blockers, safeInline(upstream.id))
			}
		}
		if len(blockers) > 0 {
			label = "Blocked by " + strings.Join(blockers, ", ")
		}
	case engine.StatusFailed:
		label = "Failed"
		if job.attempt > 0 && job.exitCode != 0 {
			label += fmt.Sprintf(" · exit %d", job.exitCode)
		}
	case engine.StatusManual:
		label = "Manual"
	case engine.StatusBlocked:
		label = "Blocked"
		if job.blockedReason != "" {
			label += " · " + safeInline(job.blockedReason)
		}
	case engine.StatusCanceled:
		label = "Canceled"
	default:
		label = safeInline(job.status)
	}
	duration := job.duration
	if !job.started.IsZero() {
		duration += time.Since(job.started)
	}
	if duration > 0 {
		label += fmt.Sprintf(" · %.1fs", duration.Seconds())
	}
	if job.attempt > 1 {
		label += fmt.Sprintf(" · attempt %d", job.attempt)
	}
	if job.allowFailure {
		label += " · allow failure"
	}
	if job.manualConfirmation != "" {
		label += " · confirmation: " + safeInline(job.manualConfirmation)
	}
	if job.attemptID != "" {
		label += " · id " + safeInline(shortID(job.attemptID))
	}
	if job.child != nil && job.child.runID != "" {
		label += " · child run " + safeInline(shortID(job.child.runID))
	}
	return label
}

func (graph *runGraph) runLines(reporter *Reporter, final bool) []string {
	if len(graph.groups) > 0 {
		return graph.groupedLines(reporter, final, true)
	}
	tails := make(map[graphJobKey]*jobView, len(reporter.jobs))
	for _, view := range reporter.jobs {
		key := graphJobKey{view.identity.RunID, view.identity.JobID}
		if tail := tails[key]; tail == nil || view.identity.Attempt > tail.identity.Attempt {
			tails[key] = view
		}
	}
	tailFor := func(job *graphJob) *jobView {
		return tails[graphJobKey{job.run.runID, job.id}]
	}

	start, end := 0, int(^uint(0)>>1)
	if !final {
		total, active, selected, index, jobs := 0, -1, -1, 0, 0
		graph.eachRunRow(func(job *graphJob, _ *nestedJob) bool {
			if active < 0 && job.status == string(engine.StatusRunning) {
				active = total
				if !graph.browsing {
					graph.cursor = index
				}
			}
			if index == graph.cursor {
				selected = total
			}
			total += 1 + jobTailCount(tailFor(job))
			index++
			jobs++
			return true
		})
		limit := max(1, reporter.windowLines()-2)
		graph.page = limit
		if jobs > 0 && graph.cursor >= jobs {
			graph.cursor = jobs - 1
		}
		if total > limit {
			start = min(max(0, active), total-limit)
			if reporter.shellHandler != nil && graph.browsing && selected >= 0 {
				start = min(selected, total-limit)
			}
			end = start + limit
		}
	}

	width := graph.nameWidth()
	var lines []string
	position := 0
	jobIndex := 0
	graph.eachRunRow(func(job *graphJob, nested *nestedJob) bool {
		tail := tailFor(job)
		count := 1
		if !final {
			count += jobTailCount(tail)
		}
		if !final && position+count <= start {
			position += count
			jobIndex++
			return true
		}
		if position >= start && position < end {
			marker := ""
			if !final && reporter.viewer != nil && reporter.shellHandler != nil {
				marker = "  "
				if jobIndex == graph.cursor {
					marker = "> "
				}
			}
			if nested != nil {
				lines = append(lines, marker+graph.nestedLine(reporter, *nested, final, true))
			} else {
				line := marker + reporter.jobIcon(job.status, job.allowFailure) + "  " +
					fmt.Sprintf("%-*s  %s", width, safeInline(job.id), graph.jobState(job))
				if job.description != "" {
					line += " · " + safeInline(job.description)
				}
				lines = append(lines, line)
			}
		}
		jobIndex++
		position++
		if position < end {
			indent := ""
			if nested != nil {
				indent = strings.Repeat(" ", len([]rune(nested.prefix)))
			}
			for _, text := range graph.jobOutputWithTail(reporter, job, final, tail) {
				if position >= start && position < end {
					lines = append(lines, indent+text)
				}
				position++
			}
		}
		return position < end
	})
	return lines
}

type graphJobKey struct {
	runID string
	jobID string
}

// eachRunRow visits jobs in the same order as expandedRows without allocating it.
func (graph *runGraph) eachRunRow(visit func(*graphJob, *nestedJob) bool) {
	for _, row := range graph.rows {
		if row.job == nil {
			continue
		}
		if !visit(row.job, nil) {
			return
		}
		for i := range row.job.descendants {
			nested := &row.job.descendants[i]
			if !visit(nested.job, nested) {
				return
			}
		}
	}
}

func jobTailCount(tail *jobView) int {
	if tail == nil {
		return 0
	}
	count := len(tail.lines)
	if len(tail.current) > 0 {
		count++
	}
	return min(count, jobTailLines)
}

func (graph *runGraph) jobOutput(reporter *Reporter, job *graphJob, final bool) []string {
	var tail *jobView
	if !final || job.status == string(engine.StatusFailed) {
		for _, view := range reporter.jobs {
			if view.identity.RunID == job.run.runID && view.identity.JobID == job.id &&
				(tail == nil || view.identity.Attempt > tail.identity.Attempt) {
				tail = view
			}
		}
	}
	return graph.jobOutputWithTail(reporter, job, final, tail)
}

func (graph *runGraph) jobOutputWithTail(reporter *Reporter, job *graphJob, final bool, tail *jobView) []string {
	var lines []string
	if tail != nil && (!final || job.status == string(engine.StatusFailed)) {
		count := jobTailCount(tail)
		hasCurrent := len(tail.current) > 0
		if hasCurrent {
			count--
		}
		start := len(tail.lines) - count
		for index, text := range tail.lines[start:] {
			line := "   " + text
			if start+index < len(tail.previewLines) && tail.previewLines[start+index] {
				line = reporter.colorCommandPreview(line)
			}
			lines = append(lines, line)
		}
		if hasCurrent {
			line := "   " + tail.currentLine()
			if tail.linePreview {
				line = reporter.colorCommandPreview(line)
			}
			lines = append(lines, line)
		}
	}
	if final && job.status == string(engine.StatusFailed) && reporter.options.WarningMode != WarningModeSummary {
		for _, warning := range job.warnings {
			lines = append(lines, "   "+reporter.severityIcon(workflow.SeverityWarning)+" warning: "+safeInline(warning))
		}
	}
	if final && job.status != string(engine.StatusSuccess) {
		for _, id := range reporter.jobLogs[logKey(job.run.runID, job.id)] {
			lines = append(lines, "   log: nod log show "+shortID(id))
		}
	}
	return lines
}

func statusIcon(status string) string {
	switch engine.JobStatus(status) {
	case engine.StatusRunning:
		return spinnerFrames[0]
	case engine.StatusPending, engine.StatusManual, engine.StatusSkipped, engine.StatusBlocked:
		return "○"
	default:
		return "●"
	}
}

func (reporter *Reporter) jobIcon(status string, allowed bool) string {
	icon := statusIcon(status)
	if status == string(engine.StatusRunning) {
		icon = spinnerFrames[reporter.spinner]
	}
	if !reporter.color {
		return icon
	}
	color := "90"
	switch engine.JobStatus(status) {
	case engine.StatusSuccess, engine.StatusReused:
		color = "32"
	case engine.StatusFailed:
		color = "31"
	case engine.StatusRunning:
		color = "36"
	case engine.StatusBlocked:
		color = "38;5;141"
	}
	if allowed && (status == string(engine.StatusFailed) || status == string(engine.StatusManual)) {
		color = "38;5;214"
	}
	return "\x1b[" + color + "m" + icon + "\x1b[0m"
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// logKey identifies a job within a run, since child pipelines may reuse job names.
func logKey(runID, jobID string) string {
	return runID + "\x00" + jobID
}
