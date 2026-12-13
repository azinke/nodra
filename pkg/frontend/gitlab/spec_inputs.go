package gitlab

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

func (loader *sourceLoader) inputDefinitions(source string, spec *sourceSpec, component *componentContext, template bool) (map[string]inputDefinition, error) {
	var raw map[string]any
	if spec != nil {
		raw = spec.inputs
		if len(spec.includes) > 0 {
			if component != nil {
				return nil, invalidConfig(withSource(errors.New("spec:include is not allowed in components"), source, spec.includeNode))
			}
			raw = make(map[string]any)
			for _, location := range spec.includes {
				if err := loader.readInputInclude(location, raw, template); err != nil {
					return nil, sourceIncludeError(withSource(fmt.Errorf("GitLab spec:include in %q: %w", source, err), source, spec.includeNode))
				}
			}
			if err := mergeInputDefinitions(raw, spec.inputs); err != nil {
				return nil, invalidConfig(withSource(err, source, spec.includeNode))
			}
		}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	definitions, err := parseInputDefinitions(raw, loader.inputLimit())
	if err != nil {
		return nil, invalidConfig(withSource(err, source, nil))
	}
	return definitions, nil
}

func mergeInputDefinitions(dst, src map[string]any) error {
	for name, definition := range src {
		if _, exists := dst[name]; exists {
			return fmt.Errorf("duplicate input %q across spec:include and spec:inputs", name)
		}
		dst[name] = definition
	}
	return nil
}

func (loader *sourceLoader) readInputInclude(raw any, definitions map[string]any, template bool) error {
	entry := configMap(raw)
	kind := ""
	for _, key := range []string{"local", "remote", "project"} {
		if _, exists := entry[key]; exists {
			if kind != "" {
				return errors.New("spec:include must specify exactly one source kind")
			}
			kind = key
		}
	}
	text, ok := entry[kind].(string)
	if kind == "" || !ok || text == "" {
		return errors.New("spec:include requires a non-empty local, remote, or project location")
	}
	for key := range entry {
		if key != kind && !(kind == "project" && (key == "file" || key == "ref")) {
			return fmt.Errorf("spec:include keyword %q is not supported", key)
		}
	}
	if kind == "local" && template {
		return errors.New("spec:include:local is unavailable in a built-in template")
	}
	if kind == "local" && !loader.remote {
		matches, _, err := loader.includeMatches(text, nil)
		if err != nil {
			return err
		}
		for _, match := range matches {
			source, data, err := loader.readLocalSource(match)
			if err != nil {
				return err
			}
			if err := loader.readInputFile(source, data, definitions); err != nil {
				return err
			}
		}
		return nil
	}
	request, files, err := loader.includeSourceRequest(kind, text, entry)
	if err != nil {
		return err
	}
	for _, file := range files {
		request.File = file
		source, err := loader.resolveSource(request)
		if err != nil {
			return err
		}
		if err := loader.readInputFile(source.Identity, source.Data, definitions); err != nil {
			return err
		}
	}
	return nil
}

func (loader *sourceLoader) readInputFile(source string, data []byte, definitions map[string]any) error {
	if err := loader.addSource(source, data); err != nil {
		return err
	}
	node, spec, err := parseSourceDocuments(data, loader.allowDuplicateKeys)
	if err != nil {
		return withSource(err, source, nil)
	}
	if spec != nil || len(node.Content) != 2 || !hasRootKey(node, "inputs") {
		return withSource(errors.New("spec:include source must contain only an inputs mapping"), source, node)
	}
	inputs := mappingValue(node, "inputs")
	value, err := decodeYAMLNodeFromSource(inputs, make(map[*yaml.Node]bool), source)
	if err != nil {
		return withSource(err, source, inputs)
	}
	mapping := configMap(value)
	if mapping == nil {
		return withSource(errors.New("spec:include source inputs must be a mapping"), source, inputs)
	}
	orderInputDefinitions(mapping, inputs)
	if err := mergeInputDefinitions(definitions, mapping); err != nil {
		return withSource(err, source, inputs)
	}
	return nil
}
