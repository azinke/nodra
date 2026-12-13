package cli

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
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

func gitLabLintWorkflow(effective settings.Effective) (string, error) {
	s := effective.Settings
	switch effective.Sources["file"] {
	case "flag":
		return s.File, nil
	case "default":
		name, err := settings.FindGitLabWorkflow(s.Workspace)
		if err != nil {
			return "", err
		}
		if name == "" {
			return "", errors.New("no .gitlab-ci.yml or .gitlab-ci.yaml found; use --file to select a GitLab CI workflow")
		}
		return filepath.Join(s.Workspace, name), nil
	}
	if effective.ConfiguredFrontend == "gitlab" ||
		(effective.ConfiguredFrontend == "" && settings.IsConventionalGitLabWorkflow(s.File)) {
		return s.File, nil
	}
	return "", fmt.Errorf("use --file to select a GitLab CI workflow; configured path %q was not declared as GitLab CI", s.File)
}

func (app *application) lintCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "lint",
		Short:   "Compare local job selection with hosted CI lint",
		Long:    "Upload the selected GitLab CI file to the configured GitLab instance and compare job selection. Use nod validate for local validation.",
		Example: "  nod lint --project group/project --gitlab-url https://gitlab.example.com",
		Args:    cobra.NoArgs,
	}
	f := cmd.Flags()
	f.String("file", "", "Upload workflow from `FILE` (defaults to configured GitLab CI or .gitlab-ci.yml/.yaml)")
	f.String("frontend", "", "Select the workflow `FRONTEND` (gitlab only, default when unconfigured)")
	f.String("project", "", "GitLab project ID or namespace/project (required)")
	f.String("gitlab-url", "", "GitLab HTTPS instance URL (default from gitlab.url, else https://gitlab.com)")
	f.Int("gitlab-max-source-files", 0, "Maximum local GitLab source-file loads (default from gitlab.max_source_files, else 512)")
	f.Int("gitlab-max-extends-depth", 0, "Maximum local GitLab extends links per job (default from gitlab.max_extends_depth, else 32)")
	f.StringArray("source-host", nil, "Trust an additional configuration source `HOST` (repeatable)")
	f.String("gitlab-token-env", "", "Environment variable holding the GitLab source credential")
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
		if effective.Sources["frontend"] != "default" && s.Frontend != "gitlab" {
			return app.failure(fmt.Errorf("hosted lint is unavailable for frontend %q; use nod validate or select --frontend gitlab", s.Frontend), true)
		}
		if s.Offline {
			return app.failure(errors.New("GitLab server lint requires network access; use nod validate --offline"), true)
		}
		project, _ := cmd.Flags().GetString("project")
		if project == "" {
			return app.failure(errors.New("--project is required; project identity is never inferred from Git remotes"), true)
		}
		s.File, err = gitLabLintWorkflow(effective)
		if err != nil {
			return app.failure(err, true)
		}
		resolver, err := app.sourceResolver(cmd, s, effective)
		if err != nil {
			return app.failure(err, true)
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
		inputSource, err := inputYAML(cmd)
		if err != nil {
			return app.failure(err, true)
		}
		jobInputs, err := parseJobInputs(cmd)
		if err != nil {
			return app.failure(err, true)
		}
		predefined, _ := localPagesVariables("http://localhost:8080/")
		if !s.NoGitContext {
			for key, value := range gitContextVariables(cmd.Context(), newGitContextRequest(s.Workspace, variables, invocation)) {
				predefined[key] = value
			}
		}
		comparison, err := resolver.CompareLint(cmd.Context(), project, gitlabfrontend.Frontend{MaxInputs: s.GitLabMaxInputs, MaxExtendsDepth: s.GitLabMaxExtendsDepth, MaxSourceFiles: s.GitLabMaxSourceFiles, AllowDuplicateKeys: s.GitLabAllowDuplicateKeys, GitHistory: localGitFileCommits}, engine.LoadRequest{
			File: s.File, Workspace: s.Workspace, Variables: variables, Predefined: predefined,
			Inputs: inputs, InputYAML: inputSource, JobInputs: jobInputs, Context: invocation,
		})
		if err != nil {
			return app.failure(err, true)
		}
		server, loaded, loadErr := comparison.Server, comparison.Local, comparison.LocalError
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
