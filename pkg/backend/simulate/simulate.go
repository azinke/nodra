// Package simulate provides a backend that exercises runner and artifact
// scheduling without executing workflow commands.
package simulate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/fsroot"
	"github.com/azinke/nodra/pkg/pathglob"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type Backend struct {
	// Fixtures supplies exact report or child configuration content when a
	// frontend needs a structured artifact. The caller freezes these maps
	// before execution.
	Fixtures map[string]map[string]string
}

func (Backend) Check(ctx context.Context, _ workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, ctx.Err()
}

func (Backend) PrepareSources(ctx context.Context, _ engine.JobInvocation, _ engine.JobOutput) error {
	return ctx.Err()
}

func (Backend) SupportsSecretFiles() bool { return true }

func (Backend) SupportsEnvironmentTimers() bool { return true }

func (Backend) Start(ctx context.Context, deployment engine.Deployment) (string, error) {
	return deployment.Identity.AttemptID(), ctx.Err()
}

func (Backend) Finish(ctx context.Context, _ string, _ engine.JobResult) error { return ctx.Err() }

func (Backend) ResolvePipelineStatus(ctx context.Context, _ workflow.PipelineStatus) (engine.JobStatus, error) {
	return engine.StatusSuccess, ctx.Err()
}

func (backend Backend) Execute(ctx context.Context, invocation engine.JobInvocation, output engine.JobOutput) (engine.JobResult, error) {
	if err := ctx.Err(); err != nil {
		return engine.JobResult{}, err
	}
	job := invocation.Job
	if job.Artifacts != nil || len(job.Caches) > 0 {
		if err := backend.materialize(ctx, invocation.Workspace, job); err != nil {
			return engine.JobResult{}, err
		}
	}
	if output.Stdout != nil {
		_, err := fmt.Fprintln(output.Stdout, "Simulated", job.ID)
		return engine.JobResult{}, err
	}
	return engine.JobResult{}, nil
}

func (backend Backend) materialize(ctx context.Context, workspace string, job workflow.Job) error {
	if workspace == "" {
		return errors.New("simulation requires an isolated workspace")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	write := func(name, value string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fsroot.CreateFile(root, name, 0600, func(output io.Writer) error {
			_, err := io.WriteString(output, value)
			return err
		})
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	files := make(map[string]string)
	for name, value := range backend.Fixtures[job.ID] {
		files[name] = value
	}
	samplePaths := func(patterns []string, content, suffix string) error {
		for _, pattern := range patterns {
			glob, err := pathglob.Compile(pattern)
			if err != nil {
				return err
			}
			name, ok := glob.Sample()
			if pattern == "." {
				name, ok = "simulated", true
			}
			if !ok {
				continue
			}
			if strings.HasSuffix(pattern, "/") {
				name = path.Join(name, "simulated"+suffix)
			}
			if _, exists := files[name]; !exists {
				files[name] = content
			}
		}
		return nil
	}
	if spec := job.Artifacts; spec != nil {
		if err := samplePaths(spec.DotenvReports, "NOD_SIMULATED=1\n", ".env"); err != nil {
			return err
		}
		for _, report := range spec.Reports {
			content, suffix := "Simulated report\n", ".txt"
			if report.Type == "junit" {
				content, suffix = "<testsuite name=\"simulated\"><testcase name=\"placeholder\"/></testsuite>\n", ".xml"
			}
			if err := samplePaths(report.Paths, content, suffix); err != nil {
				return err
			}
		}
		if err := samplePaths(spec.Paths, "Simulated artifact\n", ".txt"); err != nil {
			return err
		}
	}
	for _, cache := range job.Caches {
		if cache.Policy != workflow.CachePull {
			if err := samplePaths(cache.Paths, "Simulated cache\n", ".txt"); err != nil {
				return err
			}
		}
	}
	directories := make(map[string]bool)
	for name := range files {
		for parent := path.Dir(name); parent != "." && !directories[parent]; parent = path.Dir(parent) {
			directories[parent] = true
		}
	}
	for name, content := range files {
		if !directories[name] {
			if err := write(name, content); err != nil {
				return err
			}
		}
	}
	return nil
}

// Resolve provides a placeholder for an explicitly granted secret without
// resolving the operator's real credential.
func (Backend) Resolve(ctx context.Context, _ secret.Ref) (secret.Value, error) {
	if err := ctx.Err(); err != nil {
		return secret.Value{}, err
	}
	return secret.NewValue([]byte("simulated-secret"))
}

// RestoreProjectArtifacts supplies an empty external input for simulation.
func (Backend) RestoreProjectArtifacts(ctx context.Context, _ workflow.ProjectArtifact, _ string) error {
	return ctx.Err()
}
