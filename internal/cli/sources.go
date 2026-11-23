package cli

import (
	"errors"
	"net/url"
	"path/filepath"

	"github.com/azinke/nodra/internal/cli/settings"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/spf13/cobra"
)

func (app *application) sourceResolver(cmd *cobra.Command, s settings.Settings) (*gitlabfrontend.HTTPSourceResolver, error) {
	endpoint, _ := cmd.Flags().GetString("gitlab-url")
	hosts, _ := cmd.Flags().GetStringArray("source-host")
	tokenEnv, _ := cmd.Flags().GetString("gitlab-token-env")
	templateRef, _ := cmd.Flags().GetString("gitlab-template-ref")
	options := gitlabfrontend.RemoteOptions{
		Endpoint: endpoint, TrustedHosts: hosts, Offline: s.Offline, TemplateRef: templateRef,
	}
	if len(hosts) > 0 {
		options.CacheDir = filepath.Join(s.StorageRoot, "sources")
	}
	if tokenEnv != "" {
		if !secret.ValidEnvName(tokenEnv) {
			return nil, errors.New("--gitlab-token-env requires an environment variable name")
		}
		token, present := app.options.LookupEnv(tokenEnv)
		if !present || token == "" {
			return nil, errors.New("GitLab token environment variable is unset or empty")
		}
		origin, err := url.Parse(endpoint)
		if err != nil || origin.Host == "" {
			return nil, errors.New("GitLab endpoint must be an HTTPS origin")
		}
		options.Tokens = map[string]string{origin.Host: token}
	}
	return gitlabfrontend.NewHTTPSourceResolver(options)
}
