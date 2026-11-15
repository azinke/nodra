package settings

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"gopkg.in/yaml.v3"
)

func readConfig(path string, required, project bool) (map[string]string, *yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil, nil, nil
		}
		if os.IsNotExist(err) {
			return nil, nil, invalidf("configuration %s does not exist", path)
		}
		return nil, nil, fmt.Errorf("read configuration %s: %w", path, err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, nil, invalidf("parse configuration %s: %v", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, nil, invalidf("configuration %s must contain one YAML document", path)
		}
		return nil, nil, invalidf("parse configuration %s: %v", path, err)
	}
	values, err := configValues(&document, project)
	if err != nil {
		return nil, nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	return values, &document, nil
}

func configValues(document *yaml.Node, project bool) (map[string]string, error) {
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, invalidf("expected a settings mapping")
	}
	values := make(map[string]string)
	root := document.Content[0]
	seen := make(map[string]bool)
	for i := 0; i < len(root.Content); i += 2 {
		keyNode, valueNode := root.Content[i], root.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" {
			return nil, invalidf("setting names must be strings")
		}
		key := keyNode.Value
		if seen[key] {
			return nil, invalidf("duplicate setting %q", key)
		}
		seen[key] = true
		if key == "storage.root" {
			return nil, invalidf("storage.root must be nested under storage")
		}
		if key == "storage" {
			if project {
				return nil, invalidf("project configuration cannot set storage")
			}
			if valueNode.Kind != yaml.MappingNode {
				return nil, invalidf("storage must be a mapping")
			}
			if len(valueNode.Content) != 2 || valueNode.Content[0].Value != "root" ||
				valueNode.Content[0].Tag != "!!str" {
				return nil, invalidf("storage must contain only root")
			}
			key = "storage.root"
			valueNode = valueNode.Content[1]
		}
		tag := "!!str"
		switch key {
		case "version", "concurrency":
			tag = "!!int"
		case "offline", "quiet", "no_color", "non_interactive":
			tag = "!!bool"
		case "workspace", "frontend", "file", "backend", "format", "storage.root", "grace_period":
		default:
			return nil, invalidf("unknown setting %q", key)
		}
		if valueNode.Kind != yaml.ScalarNode || valueNode.Tag != tag {
			return nil, invalidf("%s must be a %s scalar", key, tag[2:])
		}
		value := valueNode.Value
		if tag == "!!int" {
			var n int
			if err := valueNode.Decode(&n); err != nil {
				return nil, invalidf("invalid integer for %s: %v", key, err)
			}
			value = strconv.Itoa(n)
		}
		var validation Settings
		if err := assign(&validation, key, value, "."); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		values[key] = value
	}
	if _, ok := values["version"]; !ok {
		return nil, invalidf("version is required (expected 1)")
	}
	return values, nil
}

// Set atomically updates one non-secret setting in the user configuration,
// holding a cross-process lock throughout the read-modify-write transaction.
func Set(userConfig, key, value, dir string) (err error) {
	dir, err = invocationDir(dir)
	if err != nil {
		return err
	}
	key = canonicalKey(key)
	if key == "version" {
		return invalidf("version is not writable")
	}
	var setting Settings
	if err := assign(&setting, key, value, dir); err != nil {
		return err
	}
	switch key {
	case "workspace":
		value = setting.Workspace
	case "file":
		value = setting.File
	case "storage.root":
		value = setting.StorageRoot
		if err := validateStorage(value); err != nil {
			return err
		}
	}
	path, err := userConfigPath(userConfig, dir)
	if err != nil {
		return err
	}
	unlock, err := lockUserConfig(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	values, document, err := readConfig(path, false, false)
	if err != nil {
		return err
	}
	if storage, ok := values["storage.root"]; ok && key != "storage.root" {
		if err := validateStorage(resolvePath(storage, filepath.Dir(path))); err != nil {
			return err
		}
	}
	if document == nil {
		document = &yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}},
		}
		put(document.Content[0], "version", scalar("version", "1"))
	}
	mapping := document.Content[0]
	if key == "storage.root" {
		storage := lookupNode(mapping, "storage")
		if storage == nil {
			storage = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			put(mapping, "storage", storage)
		}
		put(storage, "root", scalar(key, value))
	} else {
		put(mapping, key, scalar(key, value))
	}
	var encoded bytes.Buffer
	encoder := yaml.NewEncoder(&encoded)
	encoder.SetIndent(2)
	if err := encoder.Encode(document); err != nil {
		return fmt.Errorf("encode user configuration: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("encode user configuration: %w", err)
	}
	return atomicWrite(path, encoded.Bytes())
}

func scalar(key, value string) *yaml.Node {
	tag := "!!str"
	switch key {
	case "version", "concurrency":
		tag = "!!int"
		n, _ := strconv.Atoi(value)
		value = strconv.Itoa(n)
	case "offline", "quiet", "no_color", "non_interactive":
		tag = "!!bool"
		b, _ := strconv.ParseBool(value)
		value = strconv.FormatBool(b)
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
}

func lookupNode(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func put(mapping *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			old := mapping.Content[i+1]
			value.HeadComment, value.LineComment, value.FootComment = old.HeadComment, old.LineComment, old.FootComment
			mapping.Content[i+1] = value
			return
		}
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".nod-config-*")
	if err != nil {
		return fmt.Errorf("create replacement user configuration: %w", err)
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write replacement user configuration: %w", err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace user configuration: %w", err)
	}
	if runtime.GOOS != "windows" {
		directory, err := os.Open(dir)
		if err != nil {
			return fmt.Errorf("open user configuration directory: %w", err)
		}
		err = directory.Sync()
		closeErr := directory.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("sync user configuration directory: %w", err)
		}
	}
	return nil
}
