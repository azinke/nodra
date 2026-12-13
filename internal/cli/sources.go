package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/spf13/cobra"
)

func (app *application) sourceResolver(cmd *cobra.Command, s settings.Settings, effective settings.Effective) (*gitlabfrontend.HTTPSourceResolver, error) {
	endpoint := gitLabOrigin(s)
	tokenEnv, _ := cmd.Flags().GetString("gitlab-token-env")
	templateRef, _ := cmd.Flags().GetString("gitlab-template-ref")
	options := gitlabfrontend.RemoteOptions{
		Endpoint: endpoint, TrustedHosts: sourceHosts(s), Offline: s.Offline, TemplateRef: templateRef,
		Tokens: make(map[string]string), CacheDir: filepath.Join(s.StorageRoot, "sources"),
	}
	if tokenEnv != "" {
		if !secret.ValidEnvName(tokenEnv) {
			return nil, errors.New("--gitlab-token-env requires an environment variable name")
		}
		origin, err := url.Parse(endpoint)
		if err != nil || origin.Host == "" {
			return nil, errors.New("GitLab endpoint must be an HTTPS origin")
		}
		if !s.Offline {
			if err := confirmHomeCredential(effective, origin.Host, "--gitlab-token-env"); err != nil {
				return nil, err
			}
		}
		value, err := app.resolveCredential(cmd.Context(), settings.CredentialSource{Env: tokenEnv}, "GitLab token")
		if err != nil {
			return nil, err
		}
		buffer := value.Reveal()
		options.Tokens[strings.ToLower(origin.Host)] = string(buffer)
		clear(buffer)
	}
	if !s.Offline {
		origin, err := url.Parse(endpoint)
		if err != nil {
			return nil, errors.New("GitLab endpoint must be an HTTPS origin")
		}
		overrideHost := ""
		if cmd.Flags().Changed("gitlab-token-env") {
			overrideHost = strings.ToLower(origin.Host)
		}
		options.TokenProvider = func(ctx context.Context, host string) (string, error) {
			if host == overrideHost {
				return "", nil
			}
			if source := s.Credentials[host].GitLab; source != nil {
				value, err := app.resolveCredential(ctx, *source, "GitLab token")
				if err != nil {
					return "", err
				}
				buffer := value.Reveal()
				defer clear(buffer)
				return string(buffer), nil
			}
			return "", nil
		}
	}
	return gitlabfrontend.NewHTTPSourceResolver(options)
}

// sourceHosts trusts the home instance, explicitly listed hosts, and hosts
// that the user has bound to a GitLab credential.
func sourceHosts(s settings.Settings) []string {
	hosts := slices.Clone(s.SourceHosts)
	if origin, err := url.Parse(gitLabOrigin(s)); err == nil && origin.Host != "" {
		hosts = append(hosts, strings.ToLower(origin.Host))
	}
	for host, binding := range s.Credentials {
		if binding.GitLab != nil {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// confirmHomeCredential refuses to send a credential that is not bound to a
// host to a gitlab.url chosen by project configuration, unless the user's own
// gitlab.url, gitlab.source_hosts or credentials mapping already names that host.
func confirmHomeCredential(effective settings.Effective, host, credential string) error {
	s := effective.Settings
	if effective.Sources["gitlab.url"] != "project" {
		return nil
	}
	host = strings.ToLower(host)
	if user, err := url.Parse(effective.UserGitLabURL); err == nil && strings.EqualFold(user.Host, host) {
		return nil
	}
	if _, mapped := s.Credentials[host]; mapped || slices.Contains(s.SourceHosts, host) {
		return nil
	}
	return fmt.Errorf("gitlab.url %s comes from project configuration; before %s is sent to it, set the same user gitlab.url or add %s to your user gitlab.source_hosts or credentials", gitLabOrigin(s), credential, host)
}

func gitLabOrigin(s settings.Settings) string {
	if s.GitLabURL == "" {
		return "https://gitlab.com"
	}
	return s.GitLabURL
}
