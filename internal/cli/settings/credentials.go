package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
	"gopkg.in/yaml.v3"
)

type CredentialSource struct {
	Env string `json:"env,omitempty" yaml:"env,omitempty"`
	Ref string `json:"ref,omitempty" yaml:"ref,omitempty"`
}

type RegistryCredential struct {
	Username CredentialSource `json:"username" yaml:"username"`
	Password CredentialSource `json:"password" yaml:"password"`
}

type HostCredentials struct {
	GitLab   *CredentialSource   `json:"gitlab,omitempty" yaml:"gitlab,omitempty"`
	Registry *RegistryCredential `json:"registry,omitempty" yaml:"registry,omitempty"`
}

// UpdateGitLabCredential atomically sets or removes a user GitLab credential
// binding. The returned settings reflect all effective overrides; removed is
// true only when a binding was actually removed.
func UpdateGitLabCredential(opts Options, host string, source *CredentialSource) (removed bool, effective Effective, err error) {
	host, err = normalizeCredentialHost(host)
	if err != nil {
		return false, effective, err
	}
	if source != nil {
		if err := source.Validate(); err != nil {
			return false, effective, err
		}
	}
	if err := validateScope(opts); err != nil {
		return false, effective, err
	}
	dir, err := invocationDir(opts.Dir)
	if err != nil {
		return false, effective, err
	}
	path, err := userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return false, effective, err
	}
	opts.SkipCommandDefaults = false
	if source == nil {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			effective, err = load(opts, nil)
			return false, effective, err
		} else if err != nil {
			return false, effective, fmt.Errorf("inspect user configuration %s: %w", path, err)
		}
	}
	unlock, err := lockUserConfig(path)
	if err != nil {
		return false, effective, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	path, err = userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return false, effective, err
	}
	document, err := readConfigDocument(path, false)
	if err != nil {
		return false, effective, err
	}
	if document == nil && source == nil {
		effective, err = load(opts, nil)
		return false, effective, err
	}
	if document == nil {
		document = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
		put(document.Content[0], "version", scalar("version", "1"))
	}
	if _, err := configValues(document, false); err != nil {
		return false, effective, fmt.Errorf("configuration %s: %w", path, err)
	}
	mapping := document.Content[0]
	credentials := lookupNode(mapping, "credentials")
	var existingHost string
	var hostNode *yaml.Node
	var binding *yaml.Node
	if credentials != nil {
		for i := 0; i < len(credentials.Content); i += 2 {
			if strings.ToLower(credentials.Content[i].Value) == host {
				hostNode = credentials.Content[i]
				existingHost = credentials.Content[i].Value
				binding = credentials.Content[i+1]
				break
			}
		}
	}
	changed := false
	if source != nil {
		if credentials == nil {
			credentials = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			put(mapping, "credentials", credentials)
		}
		if binding == nil {
			binding = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		} else {
			hostNode.Value = host
		}
		var node yaml.Node
		if err := node.Encode(source); err != nil {
			return false, effective, fmt.Errorf("encode GitLab credential: %w", err)
		}
		put(binding, "gitlab", &node)
		put(credentials, host, binding)
		changed = true
	} else if binding != nil && removeNode(binding, "gitlab") {
		removed, changed = true, true
		if len(binding.Content) == 0 {
			removeNode(credentials, existingHost)
			if len(credentials.Content) == 0 {
				removeNode(mapping, "credentials")
			}
		} else {
			hostNode.Value = host
		}
	}
	values, err := configValues(document, false)
	if err != nil {
		return false, effective, fmt.Errorf("configuration %s: %w", path, err)
	}
	if err := validateUserValues(values, filepath.Dir(path)); err != nil {
		return false, effective, fmt.Errorf("configuration %s: %w", path, err)
	}
	effective, err = load(opts, &candidateUserConfig{
		values: values,
		project: func() (map[string]string, error) {
			return configValues(document, true)
		},
	})
	if err != nil {
		return false, effective, err
	}
	if changed {
		if err := writeConfigDocument(path, document); err != nil {
			return false, effective, err
		}
	}
	return removed, effective, nil
}

func normalizeCredentialHost(host string) (string, error) {
	origin, err := url.Parse("https://" + host)
	if err != nil || origin.Hostname() == "" || origin.Host != host || strings.TrimSpace(host) != host ||
		strings.ContainsAny(host, "/@?#* \t\r\n") || strings.HasSuffix(host, ":") {
		return "", invalidf("credential hosts must be exact host names, optionally with a port")
	}
	return strings.ToLower(host), nil
}

func (source CredentialSource) Validate() error {
	if (source.Env == "") == (source.Ref == "") {
		return invalidf("credential sources require exactly one of env or ref")
	}
	if source.Env != "" {
		if !secret.ValidEnvName(source.Env) {
			return invalidf("credential env must be an environment variable name")
		}
		return nil
	}
	scope, name, ok := strings.Cut(source.Ref, "/")
	if !ok || (secret.Ref{Scope: scope, Name: name}).Validate() != nil {
		return invalidf("credential ref must be an OS keyring reference in SCOPE/NAME form")
	}
	return nil
}

func assignCredentials(s *Settings, value string) error {
	if !json.Valid([]byte(value)) {
		return invalidf("credentials must be a JSON host mapping")
	}
	var document yaml.Node
	if yaml.Unmarshal([]byte(value), &document) != nil || len(document.Content) != 1 {
		return invalidf("credentials must be a JSON host mapping")
	}
	data, err := credentialMappingJSON(document.Content[0])
	if err != nil {
		return err
	}
	var hosts map[string]HostCredentials
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&hosts) != nil || hosts == nil {
		return invalidf("credentials must contain only gitlab and registry credential references")
	}
	normalized := make(map[string]HostCredentials, len(hosts))
	for host, credentials := range hosts {
		host, err := normalizeCredentialHost(host)
		if err != nil {
			return err
		}
		if _, exists := normalized[host]; exists {
			return invalidf("duplicate credential host after normalization")
		}
		if credentials.GitLab == nil && credentials.Registry == nil {
			return invalidf("credential hosts require a gitlab or registry binding")
		}
		if credentials.GitLab != nil {
			if err := credentials.GitLab.Validate(); err != nil {
				return err
			}
		}
		if credentials.Registry != nil {
			if err := credentials.Registry.Username.Validate(); err != nil {
				return err
			}
			if err := credentials.Registry.Password.Validate(); err != nil {
				return err
			}
		}
		normalized[host] = credentials
	}
	s.Credentials = normalized
	return nil
}

func credentialMappingJSON(node *yaml.Node) ([]byte, error) {
	if node.Kind != yaml.MappingNode {
		return nil, invalidf("credentials must be a mapping")
	}
	entries := make(map[string]json.RawMessage)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, invalidf("credential mapping keys must be strings")
		}
		if _, exists := entries[key.Value]; exists {
			return nil, invalidf("duplicate credential mapping key")
		}
		var data []byte
		var err error
		switch {
		case value.Kind == yaml.MappingNode:
			data, err = credentialMappingJSON(value)
		case value.Kind == yaml.ScalarNode && value.Tag == "!!str":
			data, err = json.Marshal(value.Value)
		default:
			return nil, invalidf("credential mappings must contain only mappings and string references")
		}
		if err != nil {
			return nil, err
		}
		entries[key.Value] = data
	}
	return json.Marshal(entries)
}
