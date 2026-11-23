package gitlab

import (
	"bytes"
	"errors"
	"slices"

	"gopkg.in/yaml.v3"
)

func mergedSource(config map[string]any) (string, error) {
	value, err := resolveReferences(config)
	if err != nil {
		return "", err
	}
	node, err := mergedYAMLNode(value)
	if err != nil {
		return "", err
	}
	buffer := &mergedYAMLBuffer{}
	encoder := yaml.NewEncoder(buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		return "", err
	}
	if err := encoder.Close(); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

type mergedYAMLBuffer struct{ bytes.Buffer }

func (buffer *mergedYAMLBuffer) Write(data []byte) (int, error) {
	if len(data) > MaxSourceBytes-buffer.Len() {
		return 0, errors.New("merged GitLab configuration exceeds 8 MiB")
	}
	return buffer.Buffer.Write(data)
}

func mergedYAMLNode(value any) (*yaml.Node, error) {
	node := &yaml.Node{}
	switch value := value.(type) {
	case map[string]any:
		node.Kind, node.Tag = yaml.MappingNode, "!!map"
		for _, key := range mergedMappingKeys(value) {
			child, err := mergedYAMLNode(value[key])
			if err != nil {
				return nil, err
			}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, child)
		}
	case []any:
		node.Kind, node.Tag = yaml.SequenceNode, "!!seq"
		for _, item := range value {
			child, err := mergedYAMLNode(item)
			if err != nil {
				return nil, err
			}
			node.Content = append(node.Content, child)
		}
	default:
		if err := node.Encode(value); err != nil {
			return nil, err
		}
	}
	return node, nil
}

func mergedMappingKeys(mapping map[string]any) []string {
	if _, isMatrix := mapping[matrixKeyOrderKey]; isMatrix {
		return matrixEntryKeys(mapping)
	}
	keys := make([]string, 0, len(mapping))
	for key := range mapping {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
