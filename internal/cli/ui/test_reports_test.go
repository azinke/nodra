package ui

import (
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestTestSummaryIncludesChildFailuresAndSanitizesText(t *testing.T) {
	var output strings.Builder
	writeTestSummaries(&output, engine.RunResult{Children: []engine.RunResult{{Jobs: []engine.JobRunResult{{JobID: "child", Tests: &engine.TestSummary{Tests: 2, Failed: 1, Truncated: true, Failures: []engine.TestFailure{{Class: "suite", Name: "bad\x1b[31m", Message: "broken\nline"}}}}}}}})
	text := output.String()
	if !strings.Contains(text, "Tests child: 2 total, 1 failed") || !strings.Contains(text, "FAIL suite.bad") || !strings.Contains(text, "Additional failures omitted") || strings.Contains(text, "\x1b") {
		t.Fatalf("summary: %q", text)
	}
}
