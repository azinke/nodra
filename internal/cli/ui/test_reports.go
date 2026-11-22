package ui

import (
	"fmt"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
)

func writeTestSummaries(output *strings.Builder, run engine.RunResult) {
	for _, job := range run.Jobs {
		if job.Tests == nil {
			continue
		}
		tests := job.Tests
		fmt.Fprintf(output, "  Tests %s: %d total, %d failed, %d errors, %d skipped\n", safeInline(job.JobID), tests.Tests, tests.Failed, tests.Errors, tests.Skipped)
		for _, failure := range tests.Failures {
			name := failure.Name
			if failure.Class != "" {
				name = failure.Class + "." + name
			}
			fmt.Fprintf(output, "    FAIL %s", safeInline(name))
			if failure.Message != "" {
				fmt.Fprintf(output, ": %s", safeInline(failure.Message))
			}
			output.WriteByte('\n')
		}
		if tests.Truncated {
			output.WriteString("    Additional failures omitted; inspect the raw JUnit artifacts.\n")
		}
	}
	for _, child := range run.Children {
		writeTestSummaries(output, child)
	}
}
