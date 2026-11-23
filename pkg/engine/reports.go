package engine

import "github.com/azinke/nodra/pkg/artifact"

type TestSummary = artifact.TestSummary
type TestFailure = artifact.TestFailure

func (r *redactions) testSummary(summary *TestSummary) {
	if summary == nil {
		return
	}
	for index := range summary.Failures {
		failure := &summary.Failures[index]
		failure.Class = r.text(failure.Class)
		failure.Name = r.text(failure.Name)
		failure.Message = r.text(failure.Message)
	}
}
