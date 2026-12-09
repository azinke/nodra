package ui

import (
	"fmt"
	"strings"
)

const (
	runnerNameWidth        = 16
	runnerExecutorWidth    = 8
	runnerTagsWidth        = 18
	runnerUntaggedWidth    = 8
	runnerConcurrencyWidth = 11
	runnerPoolWidth        = 12
)

type RunnerSummary struct {
	Name        string   `json:"name"`
	Executor    string   `json:"executor"`
	Tags        []string `json:"tags,omitempty"`
	RunUntagged bool     `json:"run_untagged"`
	Concurrency int      `json:"concurrency"`
	Pool        string   `json:"pool,omitempty"`
}

type RunnerList struct {
	Runners []RunnerSummary `json:"runners"`
}

func (reporter *Reporter) writeRunnerList(content RunnerList) error {
	if len(content.Runners) == 0 {
		return writeFull(reporter.options.Stdout, []byte("No configured runners\n"))
	}

	var output strings.Builder
	fmt.Fprintf(&output, "%-*s %-*s %-*s %-*s %-*s %s\n",
		runnerNameWidth, "NAME", runnerExecutorWidth, "EXECUTOR",
		runnerTagsWidth, "TAGS", runnerUntaggedWidth, "UNTAGGED",
		runnerConcurrencyWidth, "CONCURRENCY", "POOL")
	for _, runner := range content.Runners {
		tags := "-"
		if len(runner.Tags) > 0 {
			tags = strings.Join(runner.Tags, ", ")
		}
		if _, err := fmt.Fprintf(&output, "%-*s %-*s %-*s %-*t %-*d %s\n",
			runnerNameWidth, runnerListColumn(runner.Name, runnerNameWidth),
			runnerExecutorWidth, runnerListColumn(runner.Executor, runnerExecutorWidth),
			runnerTagsWidth, runnerListColumn(tags, runnerTagsWidth),
			runnerUntaggedWidth, runner.RunUntagged,
			runnerConcurrencyWidth, runner.Concurrency,
			runnerListColumn(runnerListField(runner.Pool), runnerPoolWidth)); err != nil {
			return err
		}
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

func runnerListColumn(value string, width int) string {
	value = safeInline(value)
	runes := []rune(value)
	if len(runes) <= width {
		return value
	}
	return string(runes[:width-3]) + "..."
}

func runnerListField(value string) string {
	if value == "" {
		return "-"
	}
	return safeInline(value)
}
