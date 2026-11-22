package cli

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

func TestComparisonJobsUsesLatestTopologyAndTotalMeasuredAttempts(t *testing.T) {
	job := func(id string, status engine.JobStatus, duration time.Duration) engine.JobRunResult {
		return engine.JobRunResult{JobID: id, Status: status, Attempts: []engine.AttemptResult{{Duration: duration}}}
	}
	run := engine.RunResult{Children: []engine.RunResult{
		{ParentJobID: "bridge", Jobs: []engine.JobRunResult{job("test", engine.StatusFailed, 2*time.Second), job("removed", engine.StatusFailed, time.Second)}, Children: []engine.RunResult{
			{ParentJobID: "removed", Jobs: []engine.JobRunResult{job("nested", engine.StatusSuccess, time.Second)}},
		}},
		{ParentJobID: "bridge", Jobs: []engine.JobRunResult{job("test", engine.StatusSuccess, 3*time.Second), job("added", engine.StatusSuccess, time.Second)}},
		{ParentJobID: "bridge/other", Jobs: []engine.JobRunResult{job("test", engine.StatusSuccess, 7*time.Second)}},
	}}
	jobs := comparisonJobs(run)
	key := func(path ...string) string { data, _ := json.Marshal(path); return string(data) }
	result := jobs[key("bridge", "test")]
	if result.Status != engine.StatusSuccess || result.Attempts != 2 || result.Duration == nil || *result.Duration != 5*time.Second {
		t.Fatalf("repeated child lost measured work: %#v", result)
	}
	if _, exists := jobs[key("bridge", "removed")]; exists {
		t.Fatal("removed child job retained stale status")
	}
	if _, exists := jobs[key("bridge", "removed", "nested")]; exists {
		t.Fatal("removed child subtree retained stale status")
	}
	if len(jobs) != 3 || *jobs[key("bridge/other", "test")].Duration != 7*time.Second {
		t.Fatalf("distinct trigger path overwritten: %#v", jobs)
	}
}

func TestComparisonJobsDoesNotInventFreshTimingForReusedJobs(t *testing.T) {
	jobs := comparisonJobs(engine.RunResult{Jobs: []engine.JobRunResult{{JobID: "test", Status: engine.StatusReused}}})
	for _, job := range jobs {
		if job.Attempts != 0 || job.Duration != nil || job.ExitCode != nil {
			t.Fatalf("invented reused timing: %#v", job)
		}
	}
}
