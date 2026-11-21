package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/azinke/nodra/pkg/workflow"
	"gopkg.in/yaml.v3"
)

func generateMissingVariableConfig(workspace string, diagnostics []workflow.Diagnostic) (string, error) {
	names := make(map[string]bool)
	for _, diagnostic := range diagnostics {
		for _, name := range diagnostic.MissingVariables() {
			names[name] = true
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(names))
	for name := range names {
		keys = append(keys, name)
	}
	slices.Sort(keys)

	for _, name := range []string{".nod.yaml", ".nod.yml"} {
		path := filepath.Join(workspace, name)
		if _, err := os.Lstat(path); err == nil {
			return "", fmt.Errorf("cannot generate configuration: %s already exists", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect configuration %s: %w", path, err)
		}
	}
	environment := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, name := range keys {
		environment.Content = append(environment.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""},
		)
	}
	// Writing the required version last prevents an incomplete template from
	// being accepted as a valid configuration by a concurrent reader.
	document := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "environment_merge"},
		{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "environment"},
		environment,
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "version"},
		{Kind: yaml.ScalarNode, Tag: "!!int", Value: "1"},
	}}
	data, err := yaml.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("encode configuration template: %w", err)
	}
	path := filepath.Join(workspace, ".nod.yaml")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", fmt.Errorf("create configuration template %s: %w", path, err)
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return "", fmt.Errorf("write configuration template %s (file may be incomplete; remove it before retrying): %w", path, err)
	}
	return path, nil
}
