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
	for _, job := range group.jobs {
		counts[engine.JobStatus(job.status)]++
	}
	status := engine.StatusSuccess
	for _, candidate := range []engine.JobStatus{
		engine.StatusSkipped, engine.StatusCanceled, engine.StatusManual,
		engine.StatusPending, engine.StatusFailed, engine.StatusRunning,
	} {
		if counts[candidate] > 0 {
			status = candidate
		}
	}
	parts := []string{fmt.Sprintf("%d/%d passed", counts[engine.StatusSuccess], len(group.jobs))}
	for _, item := range []struct {
		status engine.JobStatus
		label  string
	}{
		{engine.StatusRunning, "running"}, {engine.StatusFailed, "failed"},
		{engine.StatusPending, "waiting"}, {engine.StatusSkipped, "skipped"},
		{engine.StatusCanceled, "canceled"}, {engine.StatusManual, "manual"},
	} {
		if count := counts[item.status]; count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, item.label))
		}
	}
	return reporter.jobIcon(string(status), false) + " " + safeInline(group.label.Name) + "  " + strings.Join(parts, " · ")
}

func (graph *runGraph) groupRowCount(interactive bool) int {
	total := 0
	for _, group := range graph.groups {
		if group.label != nil {
			total++
		}
		if !interactive || !group.collapsed {
			total += len(group.jobs)
		}
	}
	return total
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
			if index < len(group.jobs) {
				return group, index
			}
			index -= len(group.jobs)
		}
	}
	return nil, -1
}

func (graph *runGraph) navigate(key string) {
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
				for index, job := range group.jobs {
					if job.status == string(engine.StatusRunning) {
						graph.cursor = offset + index
						found = true
						break
					}
				}
				if found {
					break
				}
				offset += len(group.jobs)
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
		job := group.jobs[child]
		prefix := ""
		if group.label != nil {
			branch := "├"
			if child == len(group.jobs)-1 {
				branch = "╰"
			} else if child == 0 {
				branch = "╭"
			}
			prefix = "  " + branch + "─ "
		}
		if interactive && row == graph.cursor {
			if prefix == "" {
				prefix = "> "
			} else {
				prefix = "> " + prefix[2:]
			}
		}
		line := prefix + reporter.jobIcon(job.status, job.allowFailure) + " " +
			fmt.Sprintf("%-*s  %s", width, safeInline(job.id), graph.jobState(job))
		if job.description != "" {
			line += " · " + safeInline(job.description)
		}
		if !output && len(job.dependencies) > 0 {
			var needs []string
			for _, dependency := range job.dependencies {
				label := safeInline(dependency.JobID)
				if dependency.Condition != "" && dependency.Condition != workflow.OnSuccess {
					label += " on " + string(dependency.Condition)
				}
				needs = append(needs, label)
				if !final && len(needs) == 4 && len(job.dependencies) > 4 {
					needs = append(needs, fmt.Sprintf("+%d more", len(job.dependencies)-4))
					break
				}
			}
			line += " · needs " + strings.Join(needs, ", ")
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
			visible := max(0, min(end, offset+len(group.jobs))-max(start, offset))
			hiddenJobs += len(group.jobs) - visible
			offset += len(group.jobs)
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
