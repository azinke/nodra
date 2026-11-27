package settings

import (
	"bytes"
	"encoding/json"
	"net/url"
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
		origin, err := url.Parse("https://" + host)
		if err != nil || origin.Hostname() == "" || origin.Host != host || strings.TrimSpace(host) != host ||
			strings.ContainsAny(host, "/@?#* \t\r\n") || strings.HasSuffix(host, ":") {
			return invalidf("credential hosts must be exact host names, optionally with a port")
		}
		host = strings.ToLower(host)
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
