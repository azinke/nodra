package ui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type graphGroup struct {
	label     *workflow.Group
	jobs      []*graphJob
	collapsed bool
}

func (graph *runGraph) setGroups(jobs []workflow.Job) bool {
	byName := make(map[string]*graphGroup)
	var ungrouped []*graphJob
	for _, job := range jobs {
		if job.Group == nil {
			ungrouped = append(ungrouped, graph.jobs[job.ID])
			continue
		}
		group := byName[job.Group.Name]
		if group == nil {
			label := *job.Group
			group = &graphGroup{label: &label}
			byName[label.Name] = group
			graph.groups = append(graph.groups, group)
		}
		group.jobs = append(group.jobs, graph.jobs[job.ID])
	}
	if len(graph.groups) == 0 {
		return false
	}
	sort.SliceStable(graph.groups, func(i, j int) bool {
		return graph.groups[i].label.Order < graph.groups[j].label.Order
	})
	if len(ungrouped) > 0 {
		graph.groups = append(graph.groups, &graphGroup{jobs: ungrouped})
	}
	return true
}

func (group *graphGroup) summary(reporter *Reporter) string {
	counts := make(map[engine.JobStatus]int)
	warnings := 0
	for _, job := range group.jobs {
		if job.status == string(engine.StatusFailed) && job.allowFailure {
			warnings++
			continue
		}
		counts[engine.JobStatus(job.status)]++
	}
	status := engine.StatusSuccess
	for _, candidate := range []engine.JobStatus{
		engine.StatusSkipped, engine.StatusCanceled, engine.StatusManual,
		engine.StatusBlocked, engine.StatusPending, engine.StatusFailed, engine.StatusRunning,
	} {
		if counts[candidate] > 0 || candidate == engine.StatusFailed && warnings > 0 {
			status = candidate
		}
	}
	parts := []string{fmt.Sprintf("%d/%d passed", counts[engine.StatusSuccess]+counts[engine.StatusReused], len(group.jobs))}
	if counts[engine.StatusReused] > 0 {
		parts = append(parts, fmt.Sprintf("%d reused", counts[engine.StatusReused]))
	}
	for _, item := range []struct {
		status engine.JobStatus
		label  string
	}{
		{engine.StatusRunning, "running"}, {engine.StatusFailed, "failed"},
		{engine.StatusPending, "waiting"}, {engine.StatusSkipped, "skipped"},
		{engine.StatusCanceled, "canceled"}, {engine.StatusManual, "manual"},
		{engine.StatusBlocked, "blocked"},
	} {
		if count := counts[item.status]; count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, item.label))
		}
	}
	if warnings > 0 {
		label := "warning"
		if warnings > 1 {
			label = "warnings"
		}
		parts = append(parts, fmt.Sprintf("%d %s", warnings, label))
	}
	allowed := warnings > 0 && counts[engine.StatusFailed] == 0
	return reporter.jobIcon(string(status), allowed) + " " + safeInline(group.label.Name) + "  " + strings.Join(parts, " · ")
}

func (graph *runGraph) groupRowCount(interactive bool) int {
	total := 0
	for _, group := range graph.groups {
		if group.label != nil {
			total++
		}
		if !interactive || !group.collapsed {
			total += group.size()
		}
	}
	return total
}

// size counts the group's jobs including nested child-pipeline jobs.
func (group *graphGroup) size() int {
	total := len(group.jobs)
	for _, job := range group.jobs {
		total += countDescendants(job)
	}
	return total
}

func countDescendants(job *graphJob) int {
	return len(job.descendants)
}

// entry resolves a row within the group to its root job index and, for a
// child-pipeline row, the nested job.
func (group *graphGroup) entry(index int) (int, *nestedJob) {
	for root, job := range group.jobs {
		if index == 0 {
			return root, nil
		}
		index--
		if count := countDescendants(job); index < count {
			return root, &job.descendants[index]
		} else {
			index -= count
		}
	}
	return -1, nil
}

// groupRow resolves a virtual row without formatting or allocating hidden job rows.
func (graph *runGraph) groupRow(index int, interactive bool) (*graphGroup, int) {
	for _, group := range graph.groups {
		if group.label != nil {
			if index == 0 {
				return group, -1
			}
			index--
		}
		if !interactive || !group.collapsed {
			size := group.size()
			if index < size {
				return group, index
			}
			index -= size
		}
	}
	return nil, -1
}

func (graph *runGraph) selectedJob() *graphJob {
	if len(graph.groups) == 0 {
		var selected *graphJob
		index := 0
		graph.eachRunRow(func(job *graphJob, _ *nestedJob) bool {
			if index == graph.cursor {
				selected = job
				return false
			}
			index++
			return true
		})
		return selected
	}
	group, index := graph.groupRow(graph.cursor, true)
	if group == nil || index < 0 {
		return nil
	}
	root, nested := group.entry(index)
	if root < 0 {
		return nil
	}
	if nested != nil {
		return nested.job
	}
	return group.jobs[root]
}

func (graph *runGraph) navigate(key string) {
	if len(graph.groups) == 0 {
		total := 0
		graph.eachRunRow(func(_ *graphJob, _ *nestedJob) bool { total++; return true })
		if total == 0 {
			return
		}
		switch key {
		case "\x1b[A":
			graph.cursor = max(0, graph.cursor-1)
		case "\x1b[B":
			graph.cursor = min(total-1, graph.cursor+1)
		case "\x1b[5~":
			graph.cursor = max(0, graph.cursor-max(1, graph.page))
		case "\x1b[6~":
			graph.cursor = min(total-1, graph.cursor+max(1, graph.page))
		case "\x1b[H", "\x1b[1~", "\x1b[7~", "\x1bOH":
			graph.cursor = 0
		case "\x1b[F", "\x1b[4~", "\x1b[8~", "\x1bOF":
			graph.cursor = total - 1
		default:
			return
		}
		graph.browsing = true
		return
	}
	total := graph.groupRowCount(true)
	if total == 0 {
		return
	}
	graph.browsing = true
	graph.cursor = min(graph.cursor, total-1)
	switch key {
	case "\x1b[A":
		graph.cursor = max(0, graph.cursor-1)
	case "\x1b[B":
		graph.cursor = min(total-1, graph.cursor+1)
	case "\x1b[5~":
		graph.cursor = max(0, graph.cursor-max(1, graph.page))
	case "\x1b[6~":
		graph.cursor = min(total-1, graph.cursor+max(1, graph.page))
	case "\x1b[H", "\x1b[1~", "\x1b[7~", "\x1bOH":
		graph.cursor = 0
	case "\x1b[F", "\x1b[4~", "\x1b[8~", "\x1bOF":
		graph.cursor = total - 1
	case "\r", "\n":
		group, child := graph.groupRow(graph.cursor, true)
		if group.label != nil {
			if child >= 0 {
				graph.cursor -= child + 1
			}
			group.collapsed = !group.collapsed
		}
	}
}

func (graph *runGraph) groupedLines(reporter *Reporter, final, output bool) []string {
	interactive := !final && reporter.viewer != nil
	total := graph.groupRowCount(interactive)
	if total == 0 {
		return nil
	}
	start, end, pinned := 0, total, false
	var contextGroup *graphGroup
	height := reporter.windowLines()
	if reporter.runID != "" {
		height--
	}
	if reporter.viewer != nil {
		height--
	}
	if !final {
		if height <= 0 {
			return nil
		}
		if !graph.browsing {
			offset := 0
			graph.cursor = 0
			for _, group := range graph.groups {
				if group.label != nil {
					offset++
				}
				if interactive && group.collapsed {
					continue
				}
				found := false
				position := offset
				for _, job := range group.jobs {
					if job.status == string(engine.StatusRunning) {
						found = true
						break
					}
					position++
					for _, nested := range job.descendants {
						if nested.job.status == string(engine.StatusRunning) {
							found = true
							break
						}
						position++
					}
					if found {
						break
					}
				}
				if found {
					graph.cursor = position
					break
				}
				offset += group.size()
			}
		}
		graph.cursor = min(graph.cursor, total-1)
		capacity := height
		if total > height && height > 1 {
			capacity--
		}
		start = min(graph.top, max(0, total-capacity))
		if graph.cursor < start {
			start = graph.cursor
		}
		if graph.cursor >= start+capacity {
			start = graph.cursor - capacity + 1
		}
		for i := 0; i < 2; i++ {
			group, child := graph.groupRow(start, interactive)
			pinned = child >= 0 && group.label != nil && capacity > 1
			slots := capacity
			if pinned {
				slots--
			}
			if graph.cursor < start+slots {
				break
			}
			start = graph.cursor - slots + 1
		}
		contextGroup, _ = graph.groupRow(start, interactive)
		graph.page = capacity
		if pinned {
			capacity--
		}
		end = min(total, start+capacity)
		graph.top = start
	}
	selected, _ := graph.groupRow(min(graph.cursor, total-1), interactive)
	width := graph.nameWidth()
	var lines []string
	header := func(group *graphGroup) string {
		line := group.summary(reporter)
		if interactive {
			marker, action := "▾", "collapse"
			if group.collapsed {
				marker, action = "▸", "expand"
			}
			line += "   " + marker
			if group == selected {
				line = "> " + line + " Enter to " + action
			} else {
				line = "  " + line
			}
		}
		return line
	}
	if pinned {
		lines = append(lines, header(contextGroup))
	}
	for row := start; row < end; row++ {
		group, child := graph.groupRow(row, interactive)
		if child < 0 {
			lines = append(lines, header(group))
			continue
		}
		root, nested := group.entry(child)
		job := group.jobs[root]
		prefix := ""
		if group.label != nil {
			branch := "├"
			if root == len(group.jobs)-1 {
				branch = "╰"
			} else if root == 0 {
				branch = "╭"
			}
			prefix = "  " + branch + "─ "
		}
		if nested != nil {
			// Child pipeline rows hang below the trigger job's icon.
			prefix = ""
			if group.label != nil {
				trunk := "│"
				if root == len(group.jobs)-1 {
					trunk = " "
				}
				prefix = "  " + trunk + "  "
			}
		}
		if interactive && row == graph.cursor {
			if prefix == "" {
				prefix = "> "
			} else {
				prefix = "> " + string([]rune(prefix)[2:])
			}
		}
		if nested != nil {
			lines = append(lines, reporter.dim(prefix)+graph.nestedLine(reporter, *nested, final, output))
			if final && output {
				indent := strings.Repeat(" ", len([]rune(prefix))+len([]rune(nested.prefix)))
				for _, text := range graph.jobOutput(reporter, nested.job, true) {
					lines = append(lines, indent+text)
				}
			}
			continue
		}
		state := graph.jobState(job)
		if !final && output {
			state = reporter.withPullProgress(job, state)
		}
		line := prefix + reporter.jobIcon(job.status, job.allowFailure) + " " +
			fmt.Sprintf("%-*s  %s", width, safeInline(job.id), state)
		if job.description != "" {
			line += " · " + safeInline(job.description)
		}
		if !output && len(job.dependencies) > 0 {
			line += " · needs " + strings.Join(dependencyLabels(job.dependencies, final), ", ")
		}
		lines = append(lines, line)
		if final && output {
			for _, text := range graph.jobOutput(reporter, job, true) {
				lines = append(lines, "    "+text)
			}
		}
	}
	if !final && (start > 0 || end < total) && len(lines) < height {
		hiddenJobs, hiddenGroups := 0, 0
		offset := 0
		for _, group := range graph.groups {
			if group.label != nil {
				if (offset < start || offset >= end) && (!pinned || group != contextGroup) {
					hiddenGroups++
				}
				offset++
			}
			if interactive && group.collapsed {
				continue
			}
			visible := max(0, min(end, offset+group.size())-max(start, offset))
			hiddenJobs += group.size() - visible
			offset += group.size()
		}
		label := fmt.Sprintf("%d more jobs", hiddenJobs)
		if hiddenJobs == 0 {
			label = fmt.Sprintf("%d more groups", hiddenGroups)
		}
		if interactive {
			label += " · ↑/↓ scroll"
		}
		lines = append(lines, "  "+label)
	}
	return lines
}

// withPullProgress surfaces the latest runtime pull message from the sanitized
// job log without adding a registry request or changing a runtime's pull policy.
func (reporter *Reporter) withPullProgress(job *graphJob, state string) string {
	if !job.ociImage || job.status != string(engine.StatusRunning) {
		return state
	}
	view := reporter.jobs[jobKey(engine.JobIdentity{RunID: job.run.runID, JobID: job.id, Attempt: job.attempt})]
	if view == nil {
		return state
	}
	line := strings.TrimSpace(string(view.current))
	for i := len(view.lines) - 1; line == "" && i >= 0; i-- {
		line = strings.TrimSpace(view.lines[i])
	}
	if isImagePullProgress(line) {
		return "Image pull · " + line + strings.TrimPrefix(state, "Running")
	}
	return state
}

func isImagePullProgress(line string) bool {
	// Podman reports the image reference and the copy steps on a cold run.
	if strings.HasPrefix(line, "Trying to pull ") || line == "Getting image source signatures" ||
		strings.HasPrefix(line, "Copying blob ") || strings.HasPrefix(line, "Copying config ") {
		return true
	}
	// Docker reports the image miss, then progress scoped to the tag or layer.
	if strings.HasPrefix(line, "Unable to find image ") && strings.HasSuffix(line, " locally") {
		return true
	}
	id, status, ok := strings.Cut(line, ": ")
	if !ok {
		return false
	}
	if strings.HasPrefix(status, "Pulling from ") {
		return true
	}
	if len(id) != 12 || strings.Trim(id, "0123456789abcdef") != "" {
		return false
	}
	return status == "Pulling fs layer" || status == "Waiting" || status == "Verifying Checksum" ||
		status == "Download complete" || status == "Pull complete" || status == "Already exists" ||
		strings.HasPrefix(status, "Downloading") || strings.HasPrefix(status, "Extracting")
}
