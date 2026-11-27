package oci

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Preserve only Docker endpoint selection and its TLS material. Native registry
// auths, credential helpers, and unrelated client configuration stay isolated.
func preserveDockerContext(destination string, environment []string) (string, error) {
	native := dockerEnvironmentValue(environment, "DOCKER_CONFIG")
	if native == "" {
		home := dockerEnvironmentValue(environment, "HOME")
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", errors.New("locate native Docker context configuration")
			}
		}
		native = filepath.Join(home, ".docker")
	}
	var config struct {
		CurrentContext string `json:"currentContext"`
	}
	data, err := os.ReadFile(filepath.Join(native, "config.json"))
	if err != nil && !os.IsNotExist(err) {
		return "", errors.New("read native Docker context configuration")
	}
	if err == nil && json.Unmarshal(data, &config) != nil {
		return "", errors.New("decode native Docker context configuration")
	}
	selected := dockerEnvironmentValue(environment, "DOCKER_CONTEXT")
	if selected == "" {
		selected = config.CurrentContext
	}
	if selected != "" && selected != "default" {
		hash := sha256.Sum256([]byte(selected))
		id := hex.EncodeToString(hash[:])
		metadata := filepath.Join("contexts", "meta", id, "meta.json")
		// Let Docker apply its own environment-variable precedence. A host
		// override can bypass a stale saved context, which must not fail here.
		required := dockerEnvironmentValue(environment, "DOCKER_HOST") == ""
		if err := copyDockerContextFile(native, destination, metadata, required); err != nil {
			return "", err
		}
		for _, filename := range []string{"ca.pem", "cert.pem", "key.pem"} {
			tls := filepath.Join("contexts", "tls", id, "docker", filename)
			if err := copyDockerContextFile(native, destination, tls, false); err != nil {
				return "", err
			}
		}
	}
	// Docker's legacy default endpoint TLS files live next to config.json when
	// DOCKER_CERT_PATH is unset. An explicit path remains in the pull environment.
	defaultEndpoint := selected == "" || selected == "default" || dockerEnvironmentValue(environment, "DOCKER_HOST") != ""
	tlsEnabled := dockerEnvironmentValue(environment, "DOCKER_TLS") != "" || dockerEnvironmentValue(environment, "DOCKER_TLS_VERIFY") != ""
	if defaultEndpoint && tlsEnabled && dockerEnvironmentValue(environment, "DOCKER_CERT_PATH") == "" {
		for _, filename := range []string{"ca.pem", "cert.pem", "key.pem"} {
			if err := copyDockerContextFile(native, destination, filename, false); err != nil {
				return "", err
			}
		}
	}
	return config.CurrentContext, nil
}

func dockerEnvironmentValue(environment []string, variable string) string {
	for _, entry := range environment {
		name, value, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, variable) {
			return value
		}
	}
	return ""
}

func copyDockerContextFile(source, destination, relative string, required bool) error {
	data, err := os.ReadFile(filepath.Join(source, relative))
	if os.IsNotExist(err) && !required {
		return nil
	}
	if err != nil {
		return errors.New("read native Docker endpoint context or TLS file")
	}
	target := filepath.Join(destination, relative)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return errors.New("create private Docker endpoint context directory")
	}
	if err := os.WriteFile(target, data, 0600); err != nil {
		return errors.New("write private Docker endpoint context or TLS file")
	}
	return nil
}
