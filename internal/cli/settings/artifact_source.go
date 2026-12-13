package settings

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
)

func assignArtifactSource(s *Settings, key, value string) error {
	switch key {
	case "gitlab.url", "artifact_url":
		origin, err := url.Parse(value)
		if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
			strings.ContainsAny(value, "?#") || (origin.Path != "" && origin.Path != "/") {
			return invalidf("%s must be an HTTPS origin without credentials, path, query, or fragment", key)
		}
		origin.Host = strings.ToLower(origin.Host)
		origin.Path, origin.RawPath = "", ""
		if key == "gitlab.url" {
			s.GitLabURL = origin.String()
		} else {
			s.ArtifactURL = origin.String()
		}
	case "artifact_source":
		if !slices.Contains(SettingChoices(key), value) {
			return invalidf("artifact_source must be gitlab or none")
		}
		s.ArtifactSource = value
	case "artifact_token_env":
		if !secret.ValidEnvName(value) {
			return invalidf("artifact_token_env must be an environment variable name")
		}
		s.ArtifactTokenEnv = value
	case "artifact_token_ref":
		scope, name, ok := strings.Cut(value, "/")
		if !ok || (secret.Ref{Scope: scope, Name: name}).Validate() != nil {
			return invalidf("artifact_token_ref must be an OS keyring reference in SCOPE/NAME form")
		}
		s.ArtifactTokenRef = value
	case "gitlab.source_hosts", "artifact_hosts":
		var hosts []string
		if err := json.Unmarshal([]byte(value), &hosts); err != nil || hosts == nil {
			return invalidf("%s must be a JSON array of host strings", key)
		}
		for i, host := range hosts {
			origin, err := url.Parse("https://" + host)
			if err != nil || origin.Hostname() == "" || strings.ContainsAny(host, "/@?#") || strings.TrimSpace(host) != host {
				return invalidf("%s entries must be exact host names, optionally with a port", key)
			}
			origin.Host = strings.ToLower(origin.Host)
			hosts[i] = strings.TrimPrefix(origin.String(), "https://")
		}
		slices.Sort(hosts)
		if key == "gitlab.source_hosts" {
			s.SourceHosts = slices.Compact(hosts)
		} else {
			s.ArtifactHosts = slices.Compact(hosts)
		}
	}
	return nil
}
