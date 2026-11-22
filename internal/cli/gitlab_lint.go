package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/spf13/cobra"
)

type lintComparison struct {
	Server     gitlabfrontend.LintResult `json:"server"`
	LocalValid bool                      `json:"local_valid"`
	LocalError string                    `json:"local_error,omitempty"`
	LocalJobs  []string                  `json:"local_jobs"`
	OnlyLocal  []string                  `json:"only_local"`
	OnlyServer []string                  `json:"only_server"`
	Matching   bool                      `json:"matching"`
	Note       string                    `json:"note"`
}

func (app *application) gitlabLintCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "gitlab-lint", Short: "Compare local job selection with an explicitly trusted GitLab CI lint server", Args: cobra.NoArgs}
	f := cmd.Flags()
	f.String("file", "", "Workflow YAML to upload (defaults to configured workflow file)")
	f.String("project", "", "Explicit GitLab numeric project ID or namespace/project")
	f.String("gitlab-url", "https://gitlab.com", "GitLab HTTPS origin")
	f.StringArray("source-host", nil, "Explicitly trust an exact configuration and lint server host (repeatable)")
	f.String("gitlab-token-env", "", "Environment variable holding an explicitly granted GitLab credential")
	f.String("gitlab-template-ref", "", "Pinned GitLab commit SHA for bundled CI templates")
	f.Bool("offline", false, "Forbid network access (incompatible with server lint)")
	f.String("ref", "", "Ref used for server simulation and local rule context")
	f.String("event", "", "Local pipeline event context (server uses its own simulation context)")
	f.StringArray("changed-path", nil, "Local changed path for rules:changes (repeatable)")
	f.StringArray("compare-to-changes", nil, "Local compare_to changes REF=PATH (repeatable)")
	f.Bool("no-git-context", false, "Do not derive local Git context")
	f.StringArray("env", nil, "Local non-secret variable NAME=VALUE; never uploaded separately")
	f.StringArray("input", nil, "Local typed pipeline input NAME=YAML_VALUE; never uploaded separately")
	f.StringArray("job-input", nil, "Local typed job input JOB/NAME=YAML_VALUE; never uploaded separately")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		effective, err := app.configure(cmd)
		if err != nil {
			return err
		}
		s := effective.Settings
		if s.Offline {
			return app.failure(errors.New("GitLab server lint is unavailable offline"), true)
		}
		project, _ := cmd.Flags().GetString("project")
		if project == "" {
			return app.failure(errors.New("--project is required; project identity is never inferred from Git remotes"), true)
		}
		resolver, err := app.sourceResolver(cmd, s)
		if err != nil {
			return app.failure(err, true)
		}
		httpResolver, ok := resolver.(*gitlabfrontend.HTTPSourceResolver)
		if !ok {
			return app.failure(errors.New("GitLab lint requires HTTP configuration transport"), false)
		}
		file, err := os.Open(s.File)
		if err != nil {
			return app.failure(fmt.Errorf("read lint workflow: %w", err), true)
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			file.Close()
			return app.failure(errors.New("lint workflow must be a regular file"), true)
		}
		content, readErr := io.ReadAll(io.LimitReader(file, gitlabfrontend.MaxSourceBytes+1))
		if err := errors.Join(readErr, file.Close()); err != nil {
			return app.failure(err, false)
		}
		invocation, err := parseInvocationContext(cmd)
		if err != nil {
			return app.failure(err, true)
		}
		variables := maps.Clone(s.Environment)
		if variables == nil {
			variables = map[string]string{}
		}
		entries, _ := cmd.Flags().GetStringArray("env")
		for _, entry := range entries {
			name, value, ok := strings.Cut(entry, "=")
			if !ok || !secret.ValidEnvName(name) {
				return app.failure(errors.New("--env must be NAME=VALUE with a valid variable name"), true)
			}
			variables[name] = value
		}
		inputs, err := parseInputs(cmd)
		if err != nil {
			return app.failure(err, true)
		}
		jobInputs, err := parseJobInputs(cmd)
		if err != nil {
			return app.failure(err, true)
		}
		// Explicitly named command and host authorize uploading this file, even if
		// local translation rejects syntax the server supports.
		server, err := httpResolver.Lint(cmd.Context(), project, content, invocation.Ref)
		if err != nil {
			return app.failure(err, true)
		}
		predefined, _ := localPagesVariables("http://localhost:8080/")
		if !s.NoGitContext {
			for key, value := range gitContextVariables(cmd.Context(), newGitContextRequest(s.Workspace, variables, invocation)) {
				predefined[key] = value
			}
		}
		loaded, loadErr := (gitlabfrontend.Frontend{Shell: "sh", Resolver: resolver, GitHistory: localGitFileCommits}).Load(cmd.Context(), engine.LoadRequest{
			File: s.File, Workspace: s.Workspace, Variables: variables, Predefined: predefined,
			Inputs: inputs, JobInputs: jobInputs, Context: invocation,
		})
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, loaded.Diagnostics...)
		result := lintComparison{Server: server, LocalValid: loadErr == nil && !diagnosticErrors(loaded.Diagnostics), LocalJobs: []string{}, OnlyLocal: []string{}, OnlyServer: []string{},
			Note: "Comparison covers validation and selected job names only. The server uses hosted project variables and includes; local variables, inputs and changed paths are not uploaded separately. Matching names do not establish execution parity."}
		if loadErr != nil {
			result.LocalError = loadErr.Error()
		}
		for _, job := range loaded.Workflow.Jobs() {
			result.LocalJobs = append(result.LocalJobs, job.ID)
		}
		slices.Sort(result.LocalJobs)
		localNames := make(map[string]struct{}, len(result.LocalJobs))
		serverNames := make(map[string]struct{}, len(server.Jobs))
		for _, job := range result.LocalJobs {
			localNames[job] = struct{}{}
		}
		for _, job := range server.Jobs {
			serverNames[job] = struct{}{}
			if _, exists := localNames[job]; !exists {
				result.OnlyServer = append(result.OnlyServer, job)
			}
		}
		for _, job := range result.LocalJobs {
			if _, exists := serverNames[job]; !exists {
				result.OnlyLocal = append(result.OnlyLocal, job)
			}
		}
		result.Matching = result.LocalValid && server.Valid && len(result.OnlyLocal) == 0 && len(result.OnlyServer) == 0
		if !result.Matching {
			app.outcome.ExitCode = 2
		}
		lines := []string{fmt.Sprintf("Local valid: %t; server valid: %t; matching job selection: %t", result.LocalValid, server.Valid, result.Matching), "Only local: " + strings.Join(result.OnlyLocal, ", "), "Only server: " + strings.Join(result.OnlyServer, ", ")}
		if result.LocalError != "" {
			lines = append(lines, "Local error: "+result.LocalError)
		}
		for _, value := range server.Errors {
			lines = append(lines, "Server error: "+value)
		}
		for _, value := range server.Warnings {
			lines = append(lines, "Server warning: "+value)
		}
		lines = append(lines, result.Note)
		app.utilityResult(s.Format, result, lines)
		return nil
	}
	return cmd
}
