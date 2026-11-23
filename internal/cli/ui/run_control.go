package ui

import (
	"fmt"
	"io"
)

type DetachedRun struct {
	ID      string `json:"id"`
	Started bool   `json:"started"`
}

func (run DetachedRun) Write(output io.Writer) error {
	status := "Starting"
	if run.Started {
		status = "Started"
	}
	_, err := fmt.Fprintf(output, "%s detached run %s\n", status, run.ID)
	return err
}

type ActiveRuns struct {
	IDs []string `json:"ids"`
}

type ActiveRunJob struct {
	RunID     string `json:"run_id"`
	JobID     string `json:"job"`
	AttemptID string `json:"attempt_id,omitempty"`
	State     string `json:"state"`
}

type ActiveRunStatus struct {
	ID   string         `json:"id"`
	Jobs []ActiveRunJob `json:"jobs"`
}

func (status ActiveRunStatus) Write(output io.Writer) error {
	if len(status.Jobs) == 0 {
		_, err := fmt.Fprintln(output, "No running or manual jobs")
		return err
	}
	for _, job := range status.Jobs {
		if _, err := fmt.Fprintf(output, "%-8s %q", job.State, job.JobID); err != nil {
			return err
		}
		if job.AttemptID != "" {
			if _, err := fmt.Fprintf(output, "  %s", job.AttemptID[:min(8, len(job.AttemptID))]); err != nil {
				return err
			}
		}
		if job.RunID != status.ID {
			if _, err := fmt.Fprintf(output, "  (child %s)", job.RunID); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(output); err != nil {
			return err
		}
	}
	return nil
}

func (runs ActiveRuns) Write(output io.Writer) error {
	if len(runs.IDs) == 0 {
		_, err := fmt.Fprintln(output, "No active detached runs")
		return err
	}
	for _, id := range runs.IDs {
		if _, err := fmt.Fprintln(output, id); err != nil {
			return err
		}
	}
	return nil
}

type CanceledRun struct {
	ID string `json:"id"`
}

func (run CanceledRun) Write(output io.Writer) error {
	_, err := fmt.Fprintf(output, "Cancellation requested for run %s\n", run.ID)
	return err
}

type ApprovedRunJob struct {
	ID  string `json:"id"`
	Job string `json:"job"`
}

func (approval ApprovedRunJob) Write(output io.Writer) error {
	_, err := fmt.Fprintf(output, "Approval requested for job %q in run %s\n", approval.Job, approval.ID)
	return err
}
