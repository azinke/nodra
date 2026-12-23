package ui

import (
	"fmt"
	"maps"
	"slices"

	"github.com/azinke/nodra/internal/cli/settings"
)

func (text *textFields) config(content ConfigShow) {
	s := content.Settings
	fields := []struct {
		key   string
		value any
	}{
		{"version", s.Version},
		{"workspace", s.Workspace},
		{"frontend", s.Frontend},
		{"file", s.File},
		{"backend", s.Backend},
		{"concurrency", s.Concurrency},
		{"offline", s.Offline},
		{"format", s.Format},
		{"quiet", s.Quiet},
		{"no_color", s.NoColor},
		{"non_interactive", s.NonInteractive},
		{"storage_root", s.StorageRoot},
		{"isolation", s.Isolation},
		{"workspace_seed", s.WorkspaceSeed},
		{"keep_failed_workspaces", s.KeepFailedWorkspaces},
		{"pages", s.Pages},
		{"gitlab.no_git_context", s.NoGitContext},
		{"scratch_root", s.ScratchRoot},
		{"gitlab.url", s.GitLabURL},
		{"gitlab.source_hosts", s.SourceHosts},
		{"artifact_source", s.ArtifactSource},
		{"artifact_url", s.ArtifactURL},
		{"artifact_token_env", s.ArtifactTokenEnv},
		{"artifact_token_ref", s.ArtifactTokenRef},
		{"artifact_hosts", s.ArtifactHosts},
		{"artifact_max_files", s.ArtifactMaxFiles},
		{"artifact_max_file_size", s.ArtifactMaxFileSize},
		{"artifact_max_total_size", s.ArtifactMaxTotalSize},
		{"gitlab.max_inputs", s.GitLabMaxInputs},
		{"gitlab.max_extends_depth", s.GitLabMaxExtendsDepth},
		{"gitlab.max_source_files", s.GitLabMaxSourceFiles},
		{"gitlab.allow_duplicate_keys", s.GitLabAllowDuplicateKeys},
		{"pages_max_site_size", s.PagesMaxSiteSize},
		{"cache_max_size", s.CacheMaxSize},
		{"grace_period", s.GracePeriod},
		{"secret_provider", s.SecretProvider},
	}
	originSuffix := func(value string) string {
		if value != "" {
			return " (origin: " + safeInline(value) + ")"
		}
		return ""
	}
	origin := func(key string) string {
		if content.Sources != nil {
			return originSuffix((*content.Sources)[key])
		}
		return ""
	}
	if content.UserOnly {
		text.WriteString("User settings:\n")
	} else {
		text.WriteString("Settings:\n")
	}
	text.indent = "  "
	defer func() { text.indent = "" }()
	if len(content.Files) != 0 {
		text.stringMap("Configuration files", content.Files)
	}
	for _, field := range fields {
		value := fmt.Sprint(field.value)
		if value == "" {
			value = "-"
		}
		text.field(field.key, value+origin(field.key))
	}
	if s.EnvironmentMerge || origin("environment_merge") != "" {
		text.field("environment_merge", fmt.Sprint(s.EnvironmentMerge)+origin("environment_merge"))
	}
	credentials := make(map[string]string)
	reference := func(source settings.CredentialSource) string {
		if source.Env != "" {
			return "env: " + source.Env
		}
		return "ref: " + source.Ref
	}
	for host, binding := range s.Credentials {
		if binding.GitLab != nil {
			credentials[host+".gitlab"] = reference(*binding.GitLab)
		}
		if binding.Registry != nil {
			credentials[host+".registry.username"] = reference(binding.Registry.Username)
			credentials[host+".registry.password"] = reference(binding.Registry.Password)
		}
	}
	if len(credentials) != 0 {
		text.stringMap("credentials"+origin("credentials"), credentials)
	}
	for _, field := range []struct {
		key   string
		value map[string]string
	}{
		{"environment", s.Environment},
		{"secret_env", s.SecretEnv},
		{"secret_grants", s.SecretGrants},
	} {
		if field.key == "environment" && len(content.EnvironmentSources) != 0 {
			fmt.Fprintf(&text.Builder, "%s%s:\n", text.indent, safeInline(field.key+origin(field.key)))
			text.indent = "    "
			for _, name := range slices.Sorted(maps.Keys(field.value)) {
				text.field(name, field.value[name]+originSuffix(content.EnvironmentSources[name]))
			}
			text.indent = "  "
		} else {
			text.stringMap(field.key+origin(field.key), field.value)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(s.CommandDefaults)) {
		key := settings.CommandPrefix + path
		text.field(key, fmt.Sprint(s.CommandDefaults[path])+origin(key))
	}
}
