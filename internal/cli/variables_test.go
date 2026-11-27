package cli

import (
	"strings"
	"testing"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/spf13/cobra"
)

func TestRemoteVariablesDefaultToGitLabInstance(t *testing.T) {
	cmd := &cobra.Command{}
	addVariableFlags(cmd)
	if err := cmd.ParseFlags([]string{"--vars-from", "gitlab:group/project", "--vars-token-env", "TOKEN"}); err != nil {
		t.Fatal(err)
	}
	app := &application{}
	s := settings.Settings{GitLabURL: "https://gitlab.example.com"}
	effective := settings.Effective{Settings: s, Sources: map[string]string{"gitlab_url": "user"}}
	_, identity, err := app.runtimeVariables(cmd, s, effective)
	if err != nil || identity.URL != "https://gitlab.example.com" {
		t.Fatalf("remote variables endpoint: identity=%+v err=%v", identity, err)
	}
	effective.Sources["gitlab_url"] = "project"
	if _, _, err := app.runtimeVariables(cmd, s, effective); err == nil || !strings.Contains(err.Error(), "--vars-token-env") {
		t.Fatalf("project gitlab_url must not receive an unconfirmed token: %v", err)
	}
	effective.UserGitLabURL = "https://GitLab.example.com"
	if _, _, err := app.runtimeVariables(cmd, s, effective); err != nil {
		t.Fatalf("an unchanged user gitlab_url confirms the project value: %v", err)
	}
	effective.UserGitLabURL, effective.Settings.SourceHosts = "", []string{"gitlab.example.com"}
	if _, _, err := app.runtimeVariables(cmd, s, effective); err != nil {
		t.Fatalf("user source_hosts confirms the project gitlab_url: %v", err)
	}
}
