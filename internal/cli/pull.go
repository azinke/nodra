package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type imagePrefetcher interface {
	Prefetch(context.Context, workflow.Job, map[string]struct{}) ([]oci.ImagePull, error)
}

func (backend pooledOCIBackend) Prefetch(ctx context.Context, job workflow.Job, seen map[string]struct{}) ([]oci.ImagePull, error) {
	return backend.Backend.(imagePrefetcher).Prefetch(ctx, job, seen)
}

func (app *application) pullImages(ctx context.Context, plan *engine.Plan, backends map[string]engine.Backend, profiles map[string]engine.RunnerProfile) error {
	seen := make(map[string]struct{})
	images := make([]oci.ImagePull, 0)
	var pull func(*engine.Plan) error
	pull = func(plan *engine.Plan) error {
		for _, planned := range plan.Jobs() {
			if planned.BlockedReason() != "" {
				continue
			}
			// Images are pulled outside any attempt.
			job := workflow.BindAttempt(planned.Job(), "", "")
			if job.Trigger != nil {
				if planned.Child() != nil {
					if err := pull(planned.Child()); err != nil {
						return err
					}
				} else {
					app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
						Severity: workflow.SeverityWarning, Code: "pull.child.deferred", JobID: job.ID,
						Message: "child workflow is resolved at run time; its images could not be prefetched",
					})
				}
				continue
			}
			names := []string{planned.Backend()}
			for _, runner := range planned.CandidateRunners() {
				if profile, ok := profiles[runner]; ok && profile.Backend != planned.Backend() {
					names = append(names, profile.Backend)
				}
			}
			for _, name := range names {
				if backend, ok := backends[name].(imagePrefetcher); ok {
					items, err := backend.Prefetch(ctx, job, seen)
					images = append(images, items...)
					if err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err := pull(plan)
	app.outcome.Data = ui.TextResult{Data: images, Write: func(w io.Writer) error {
		for _, image := range images {
			platform := ""
			if image.Platform != "" {
				platform = " (" + safeRunField(image.Platform) + ")"
			}
			if _, err := fmt.Fprintf(w, "Pulled %s%s with %s\n", safeRunField(image.Image), platform, safeRunField(image.Runtime)); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(w, "%d image pull(s) completed\n", len(images))
		return err
	}}
	if err != nil {
		return app.failure(err, false)
	}
	return nil
}
