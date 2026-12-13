package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/variables"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type variableSourceIdentity struct {
	Registry  *registryCredentialSources `json:",omitempty"`
	Files     []variableFileIdentity
	Source    string
	URL       string
	TokenEnv  string
	Groups    []string
	Instance  bool
	Protected bool
}

type variableFileIdentity struct {
	Path   string
	Digest string
}

func addVariableFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringArray("vars", nil, "Private scoped variables YAML file (repeatable, highest precedence first)")
	flags.String("vars-from", "", "Private variable source, e.g. gitlab:GROUP/PROJECT")
	flags.String("vars-url", "", "HTTPS origin for the selected variable source (default: gitlab.url)")
	flags.String("vars-token-env", "", "Environment variable holding the variable source credential")
	flags.StringArray("vars-group", nil, "Also fetch private variables for this parent group (repeatable)")
	flags.Bool("vars-instance", false, "Also fetch instance variables using the administrator credential")
	flags.Bool("protected-ref", false, "Allow protected variables for a trusted ref")
}

type lazyVariables struct {
	load func() (*variables.Scoped, error)
}

func (source lazyVariables) Variables(ctx context.Context, request engine.VariableRequest) (map[string]engine.RuntimeVariable, error) {
	provider, err := source.load()
	if err != nil {
		return nil, err
	}
	return provider.Variables(ctx, request)
}

func (app *application) runtimeVariables(cmd *cobra.Command, s settings.Settings, effective settings.Effective) (engine.VariableProvider, *variableSourceIdentity, error) {
	flags := cmd.Flags()
	files, _ := flags.GetStringArray("vars")
	source, _ := flags.GetString("vars-from")
	endpoint, _ := flags.GetString("vars-url")
	tokenEnv, _ := flags.GetString("vars-token-env")
	groups, _ := flags.GetStringArray("vars-group")
	instance, _ := flags.GetBool("vars-instance")
	protected, _ := flags.GetBool("protected-ref")
	if source == "" && (endpoint != "" || tokenEnv != "" || len(groups) > 0 || instance) {
		return nil, nil, errors.New("remote variable options require --vars-from")
	}
	if source == "" && len(files) == 0 {
		return nil, nil, nil
	}
	identity := &variableSourceIdentity{
		Source: source, URL: endpoint, TokenEnv: tokenEnv, Groups: groups, Instance: instance, Protected: protected,
	}
	var layers [][]variables.Entry
	if len(files) > 16 {
		return nil, nil, errors.New("too many private variable files")
	}
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if !filepath.IsAbs(file) {
			file = filepath.Join(s.Workspace, file)
		}
		file, err := filepath.EvalSymlinks(file)
		if err != nil {
			return nil, nil, fmt.Errorf("locate private variable file: %w", err)
		}
		if err := validatePrivateVariablePath(file, s.Workspace); err != nil {
			return nil, nil, err
		}
		if seen[file] {
			return nil, nil, errors.New("duplicate private variable file")
		}
		seen[file] = true
		entries, digest, err := readRuntimeVariables(file)
		if err != nil {
			return nil, nil, fmt.Errorf("load private variable file %q: %w", file, err)
		}
		identity.Files = append(identity.Files, variableFileIdentity{Path: file, Digest: digest})
		layers = append(layers, entries)
	}
	if source == "" {
		provider, err := variables.NewScoped(layers, protected)
		return provider, identity, err
	}
	if s.Offline {
		return nil, nil, errors.New("remote variable sources are unavailable offline")
	}
	kind, project, _ := strings.Cut(source, ":")
	if kind != "gitlab" || project == "" || !secret.ValidEnvName(tokenEnv) {
		return nil, nil, errors.New("--vars-from gitlab:GROUP/PROJECT requires --vars-token-env NAME")
	}
	defaulted := endpoint == ""
	if defaulted {
		endpoint = gitLabOrigin(s)
	}
	identity.URL = endpoint
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" ||
		origin.Fragment != "" || origin.Path != "" && origin.Path != "/" {
		return nil, nil, errors.New("private variable endpoint must be an HTTPS origin")
	}
	if defaulted {
		if err := confirmHomeCredential(effective, origin.Host, "--vars-token-env"); err != nil {
			return nil, nil, err
		}
	}
	provider := lazyVariables{load: sync.OnceValues(func() (*variables.Scoped, error) {
		token, present := app.options.LookupEnv(tokenEnv)
		if !present || token == "" {
			return nil, errors.New("private variable token environment variable is unset or empty")
		}
		resolver, err := gitlabfrontend.NewHTTPSourceResolver(gitlabfrontend.RemoteOptions{
			Endpoint: endpoint, TrustedHosts: []string{origin.Host}, Tokens: map[string]string{origin.Host: token},
		})
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 45*time.Second)
		defer cancel()
		remote, err := resolver.LoadRuntimeVariables(ctx, gitlabfrontend.VariableSources{Project: project, Groups: groups, Instance: instance})
		if err != nil {
			return nil, err
		}
		return variables.NewScoped(append(layers, remote...), protected)
	})}
	return provider, identity, nil
}

func validatePrivateVariablePath(file, workspace string) error {
	root, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return err
	}
	if pathIsWithinAny(file, []string{root}) {
		return errors.New("private variable files must be outside executable workspaces")
	}
	return nil
}

func readRuntimeVariables(filename string) ([]variables.Entry, string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", errors.New("expected a regular file")
	}
	const maxVariableFile = 2 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxVariableFile+1))
	if err != nil || len(data) > maxVariableFile {
		return nil, "", errors.New("could not read bounded variable file")
	}
	defer clear(data)
	var document struct {
		Variables []struct {
			Name      string `yaml:"name"`
			Scope     string `yaml:"scope"`
			Value     string `yaml:"value"`
			File      bool   `yaml:"file"`
			Expand    bool   `yaml:"expand"`
			Protected bool   `yaml:"protected"`
		} `yaml:"variables"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&document); err != nil || document.Variables == nil || len(document.Variables) > 10000 {
		return nil, "", errors.New("expected a private variable file with a bounded variables list")
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return nil, "", errors.New("expected one private variable document")
	}
	entries := make([]variables.Entry, 0, len(document.Variables))
	for _, item := range document.Variables {
		if len(item.Value) > 10000 {
			return nil, "", errors.New("private variable value exceeds size limit")
		}
		var value secret.Value
		if item.Value != "" {
			value, _ = secret.NewValue([]byte(item.Value))
		}
		entries = append(entries, variables.Entry{
			Name: item.Name, Scope: item.Scope, Protected: item.Protected,
			Variable: engine.RuntimeVariable{Value: value, File: item.File, Expand: item.Expand},
		})
	}
	return entries, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
