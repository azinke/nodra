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
		{"storage.root", s.StorageRoot},
		{"isolation", s.Isolation},
		{"workspace_seed", s.WorkspaceSeed},
		{"keep_failed_workspaces", s.KeepFailedWorkspaces},
		{"pages", s.Pages},
		{"no_git_context", s.NoGitContext},
		{"scratch_root", s.ScratchRoot},
		{"artifact_source", s.ArtifactSource},
		{"artifact_url", s.ArtifactURL},
		{"artifact_token_env", s.ArtifactTokenEnv},
		{"artifact_token_ref", s.ArtifactTokenRef},
		{"artifact_hosts", s.ArtifactHosts},
		{"artifact_max_files", s.ArtifactMaxFiles},
		{"artifact_max_file_size", s.ArtifactMaxFileSize},
		{"artifact_max_total_size", s.ArtifactMaxTotalSize},
		{"pages_max_site_size", s.PagesMaxSiteSize},
		{"grace_period", s.GracePeriod},
		{"secret_provider", s.SecretProvider},
	}
	origin := func(key string) string {
		if content.Sources == nil {
			return ""
		}
		if value, ok := (*content.Sources)[key]; ok {
			return " (origin: " + safeInline(value) + ")"
		}
		return ""
	}
	text.WriteString("Settings:\n")
	text.indent = "  "
	defer func() { text.indent = "" }()
	for _, field := range fields {
		value := fmt.Sprint(field.value)
		if value == "" {
			value = "-"
		}
		text.field(field.key, value+origin(field.key))
	}
	for _, field := range []struct {
		key   string
		value map[string]string
	}{
		{"environment", s.Environment},
		{"secret_env", s.SecretEnv},
		{"secret_grants", s.SecretGrants},
	} {
		text.stringMap(field.key+origin(field.key), field.value)
	}
	for _, path := range slices.Sorted(maps.Keys(s.CommandDefaults)) {
		key := settings.CommandPrefix + path
		text.field(key, fmt.Sprint(s.CommandDefaults[path])+origin(key))
	}
}
