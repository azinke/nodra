package ui

import (
	"fmt"
	"strings"
)

type RunnerSummary struct {
	Name        string   `json:"name"`
	Backend     string   `json:"backend,omitempty"`
	Executor    string   `json:"executor,omitempty"`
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
	for _, runner := range content.Runners {
		tags := "-"
		if len(runner.Tags) > 0 {
			safeTags := make([]string, len(runner.Tags))
			for i, tag := range runner.Tags {
				safeTags[i] = safeInline(tag)
			}
			tags = strings.Join(safeTags, ", ")
		}
		if _, err := fmt.Fprintf(&output, "%s  backend=%s  executor=%s  tags=%s  untagged=%t  concurrency=%d  pool=%s\n",
			safeInline(runner.Name), runnerListField(runner.Backend), runnerListField(runner.Executor),
			tags, runner.RunUntagged, runner.Concurrency,
			runnerListField(runner.Pool)); err != nil {
			return err
		}
	}
	return writeFull(reporter.options.Stdout, []byte(output.String()))
}

func runnerListField(value string) string {
	if value == "" {
		return "-"
	}
	return safeInline(value)
}
