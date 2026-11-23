package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/transfer"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

type projectArtifactConfig struct {
	Provider         string `json:",omitempty"`
	Endpoint         string
	TrustedHosts     []string
	TokenEnvironment string
	TokenRef         string `json:",omitempty"`
	RecordedRun      string `json:",omitempty"`
}

func addArtifactSourceFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String("artifact-source", "", "Remote artifact provider (gitlab or none)")
	flags.String("artifact-url", "", "Artifact provider HTTPS origin")
	flags.String("artifact-token-env", "", "Environment variable holding the artifact token")
	flags.String("artifact-token-ref", "", "OS keyring reference for the artifact token (SCOPE/NAME)")
	flags.StringArray("artifact-host", nil, "Trust an artifact redirect host (repeatable)")
	flags.Bool("gitlab-project-artifacts", false, "Legacy GitLab artifact opt-in")
	_ = flags.MarkHidden("gitlab-project-artifacts")
}

func (app *application) projectArtifacts(cmd *cobra.Command, effective settings.Effective) (engine.ProjectArtifactRestorer, *projectArtifactConfig, error) {
	s := effective.Settings
	flags := cmd.Flags()
	legacy, _ := flags.GetBool("gitlab-project-artifacts")
	record, _ := flags.GetBool("record-project-artifacts")
	explicit := flags.Changed("artifact-source") || flags.Changed("artifact-url") || flags.Changed("artifact-token-env") ||
		flags.Changed("artifact-token-ref") || flags.Changed("artifact-host")
	if flags.Changed("artifact-from") {
		source, _ := flags.GetString("artifact-from")
		if !workflow.ValidRunID(source) {
			return nil, nil, errors.New("--artifact-from requires a complete run ID")
		}
		if explicit || legacy || record {
			return nil, nil, errors.New("--artifact-from cannot be combined with remote artifact flags or --record-project-artifacts")
		}
		return unboundRecordedArtifacts{}, &projectArtifactConfig{Provider: "recorded", RecordedRun: source}, nil
	}
	if record && !legacy && (s.ArtifactSource == "" || s.ArtifactSource == "none" || s.Offline) {
		return nil, nil, errors.New("--record-project-artifacts requires an online artifact source")
	}
	if !legacy && !explicit && (s.ArtifactSource == "" || s.ArtifactSource == "none" || s.Offline) {
		return nil, nil, nil
	}
	limits := artifact.Limits{Files: s.ArtifactMaxFiles, FileBytes: s.ArtifactMaxFileSize, TotalBytes: s.ArtifactMaxTotalSize}
	if legacy {
		if explicit {
			return nil, nil, errors.New("use --artifact-source or --gitlab-project-artifacts")
		}
		resolver, err := app.sourceResolver(cmd, s)
		if err != nil {
			return nil, nil, err
		}
		restorer, err := resolver.NewProjectArtifacts(limits)
		endpoint, _ := flags.GetString("gitlab-url")
		hosts, _ := flags.GetStringArray("source-host")
		tokenEnv, _ := flags.GetString("gitlab-token-env")
		return restorer, &projectArtifactConfig{Endpoint: endpoint, TrustedHosts: artifactHosts(hosts), TokenEnvironment: tokenEnv}, err
	}
	if s.ArtifactSource == "" {
		return nil, nil, errors.New("remote artifact options require --artifact-source")
	}
	if s.ArtifactSource == "none" {
		return nil, nil, nil
	}
	if s.Offline {
		return nil, nil, errors.New("remote artifacts are unavailable in offline mode")
	}
	config := &projectArtifactConfig{
		Provider: s.ArtifactSource, Endpoint: s.ArtifactURL, TrustedHosts: s.ArtifactHosts,
		TokenEnvironment: s.ArtifactTokenEnv, TokenRef: s.ArtifactTokenRef,
	}
	if err := selectArtifactCredential(config, effective.Sources); err != nil {
		return nil, nil, err
	}
	switch s.ArtifactSource {
	case "gitlab":
		if config.Endpoint == "" {
			config.Endpoint = "https://gitlab.com"
		}
		origin, err := url.Parse(config.Endpoint)
		if err != nil {
			return nil, nil, err
		}
		origin.Host = strings.ToLower(origin.Host)
		config.Endpoint = origin.String()
		config.TrustedHosts = artifactHosts(append(slices.Clone(config.TrustedHosts), origin.Host))
		if config.TokenEnvironment == "" && config.TokenRef == "" {
			if explicit || record {
				return nil, nil, errors.New("the GitLab artifact source requires --artifact-token-env or --artifact-token-ref")
			}
			return nil, nil, nil
		}
		// Credentials are needed only if a job restores an external artifact.
		// Use the command context so one canceled job cannot poison other jobs.
		resolve := sync.OnceValues(func() (*gitlabfrontend.ProjectArtifacts, error) {
			token, err := app.artifactToken(cmd.Context(), config)
			if err != nil {
				return nil, err
			}
			resolver, err := gitlabfrontend.NewHTTPSourceResolver(gitlabfrontend.RemoteOptions{
				Endpoint: config.Endpoint, TrustedHosts: config.TrustedHosts, Tokens: map[string]string{origin.Host: token},
			})
			if err != nil {
				return nil, err
			}
			return resolver.NewProjectArtifacts(limits)
		})
		return deferredProjectArtifacts(resolve), config, nil
	default:
		return nil, nil, fmt.Errorf("unknown artifact source %q", s.ArtifactSource)
	}
}

func bindRecordedProjectArtifacts(cmd *cobra.Command, store storage.ExpiringStore, provider engine.ProjectArtifactRestorer, config *projectArtifactConfig, scope, runID string, s settings.Settings) (engine.ProjectArtifactRestorer, error) {
	limits := artifact.Limits{Files: s.ArtifactMaxFiles, FileBytes: s.ArtifactMaxFileSize, TotalBytes: s.ArtifactMaxTotalSize}
	if config != nil && config.RecordedRun != "" {
		snapshot, err := readRunSnapshot(store, config.RecordedRun)
		if err != nil {
			return nil, fmt.Errorf("open artifact source run: %w", err)
		}
		if snapshot.ID != config.RecordedRun || snapshot.Scope != scope || snapshot.Result == nil || snapshot.Result.Outcome == "" {
			return nil, errors.New("artifact replay requires a completed run from this workspace")
		}
		return transfer.ReplayProjectArtifacts(store, scope, config.RecordedRun, limits)
	}
	if record, _ := cmd.Flags().GetBool("record-project-artifacts"); record {
		return transfer.RecordProjectArtifacts(store, scope, runID, limits, provider)
	}
	return provider, nil
}

type unboundRecordedArtifacts struct{}

func (unboundRecordedArtifacts) RestoreProjectArtifacts(context.Context, workflow.ProjectArtifact, string) error {
	return errors.New("recorded project artifact storage is not attached")
}

type deferredProjectArtifacts func() (*gitlabfrontend.ProjectArtifacts, error)

func (restore deferredProjectArtifacts) RestoreProjectArtifacts(ctx context.Context, source workflow.ProjectArtifact, root string) error {
	_, err := restore.RestoreProjectArtifactsWithVariables(ctx, source, root)
	return err
}

func (restore deferredProjectArtifacts) RestoreProjectArtifactsWithVariables(ctx context.Context, source workflow.ProjectArtifact, root string) (map[string]string, error) {
	provider, err := restore()
	if err != nil {
		return nil, err
	}
	return provider.RestoreProjectArtifactsWithVariables(ctx, source, root)
}

func (restore deferredProjectArtifacts) CheckoutProject(ctx context.Context, project, branch, destination string) (gitlabfrontend.ProjectWorkspace, error) {
	provider, err := restore()
	if err != nil {
		return gitlabfrontend.ProjectWorkspace{}, err
	}
	return provider.CheckoutProject(ctx, project, branch, destination)
}

func (restore deferredProjectArtifacts) ResolvePipelineStatus(ctx context.Context, status workflow.PipelineStatus) (engine.JobStatus, error) {
	provider, err := restore()
	if err != nil {
		return "", err
	}
	return provider.ResolvePipelineStatus(ctx, status)
}

func selectArtifactCredential(config *projectArtifactConfig, sources map[string]string) error {
	if config.TokenEnvironment == "" || config.TokenRef == "" {
		return nil
	}
	priority := func(source string) int {
		switch source {
		case "flag":
			return 2
		case "env":
			return 1
		default:
			return 0
		}
	}
	envPriority := priority(sources["artifact_token_env"])
	refPriority := priority(sources["artifact_token_ref"])
	switch {
	case envPriority > refPriority:
		config.TokenRef = ""
	case envPriority < refPriority:
		config.TokenEnvironment = ""
	default:
		return errors.New("choose one artifact credential at each setting priority: artifact_token_env or artifact_token_ref")
	}
	return nil
}

func (app *application) artifactToken(ctx context.Context, config *projectArtifactConfig) (string, error) {
	if config.TokenEnvironment != "" {
		token, present := app.options.LookupEnv(config.TokenEnvironment)
		if !present || token == "" {
			return "", errors.New("artifact token environment variable is unset or empty")
		}
		return token, nil
	}
	scope, name, _ := strings.Cut(config.TokenRef, "/")
	ref := secret.Ref{Scope: scope, Name: name}
	store, err := app.secretStore()
	if err != nil {
		return "", safeStoreError("read", ref, err)
	}
	value, err := store.Resolve(ctx, ref)
	if err != nil {
		return "", safeStoreError("read", ref, err)
	}
	buffer := value.Reveal()
	defer clear(buffer)
	return string(buffer), nil
}

func artifactHosts(hosts []string) []string {
	hosts = slices.Clone(hosts)
	for i, host := range hosts {
		hosts[i] = strings.ToLower(host)
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}
