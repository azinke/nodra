package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func readConfig(path string, required, project bool) (map[string]string, *yaml.Node, error) {
	document, err := readConfigDocument(path, required)
	if err != nil || document == nil {
		return nil, nil, err
	}
	values, err := configValues(document, project)
	if err != nil {
		return nil, nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	return values, document, nil
}

func readConfigDocument(path string, required bool) (*yaml.Node, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil, nil
		}
		if os.IsNotExist(err) {
			return nil, invalidf("configuration %s does not exist", path)
		}
		return nil, fmt.Errorf("inspect configuration %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("configuration %s must be a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil, nil
		}
		return nil, fmt.Errorf("read configuration %s: %w", path, err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, invalidf("parse configuration %s: %v", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, invalidf("configuration %s must contain one YAML document", path)
		}
		return nil, invalidf("parse configuration %s: %v", path, err)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, invalidf("configuration %s: expected a settings mapping", path)
	}
	return &document, nil
}

func configValues(document *yaml.Node, project bool) (map[string]string, error) {
	return configLayerValues(document, project, false)
}

func configLayerValues(document *yaml.Node, project, skipCommandDefaults bool) (map[string]string, error) {
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, invalidf("expected a settings mapping")
	}
	values := make(map[string]string)
	root := document.Content[0]
	flattened := &yaml.Node{Kind: yaml.MappingNode}
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if strings.HasPrefix(key.Value, "gitlab.") {
			return nil, invalidf("GitLab settings must be nested under gitlab")
		}
		if key.Value != "gitlab" || key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			flattened.Content = append(flattened.Content, key, value)
			continue
		}
		if value.Kind != yaml.MappingNode {
			return nil, invalidf("gitlab must be a mapping")
		}
		// Retain the namespace marker to detect duplicate gitlab mappings.
		flattened.Content = append(flattened.Content, key, &yaml.Node{Kind: yaml.MappingNode})
		for j := 0; j < len(value.Content); j += 2 {
			child := value.Content[j]
			if child.Kind != yaml.ScalarNode || child.Tag != "!!str" || strings.Contains(child.Value, ".") {
				return nil, invalidf("gitlab setting names must be strings without dots")
			}
			flattened.Content = append(flattened.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "gitlab." + child.Value}, value.Content[j+1])
		}
	}
	seen := make(map[string]bool)
	for i := 0; i < len(flattened.Content); i += 2 {
		keyNode, valueNode := flattened.Content[i], flattened.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" {
			return nil, invalidf("setting names must be strings")
		}
		key := keyNode.Value
		if seen[key] {
			return nil, invalidf("duplicate setting %q", key)
		}
		seen[key] = true
		if key == "gitlab" {
			continue
		}
		if key == "commands" {
			if project {
				return nil, invalidf("project configuration cannot set commands")
			}
			if !skipCommandDefaults {
				if err := commandValues(values, CommandPrefix, valueNode); err != nil {
					return nil, err
				}
			}
			continue
		}
		if project && userOnlySetting(key) {
			return nil, invalidf("project configuration cannot set %s", key)
		}
		switch key {
		case "environment_merge":
			if !project {
				return nil, invalidf("user configuration cannot set %s", key)
			}
			if valueNode.Kind != yaml.ScalarNode || valueNode.Tag != "!!bool" {
				return nil, invalidf("%s must be a bool scalar", key)
			}
			var enabled bool
			if err := valueNode.Decode(&enabled); err != nil {
				return nil, invalidf("%s must be a bool scalar", key)
			}
			values[key] = strconv.FormatBool(enabled)
			continue
		}
		switch key {
		case "credentials":
			data, err := credentialMappingJSON(valueNode)
			if err != nil {
				return nil, err
			}
			var validation Settings
			if err := assignCredentials(&validation, string(data)); err != nil {
				return nil, err
			}
			values[key] = string(data)
			continue
		case "environment", "secret_env", "secret_grants":
			value, err := stringMappingJSON(key, valueNode)
			if err != nil {
				return nil, err
			}
			var validation Settings
			if err := assign(&validation, key, value, "."); err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			values[key] = value
			continue
		case "artifact_hosts", "gitlab.source_hosts":
			value, err := stringSequenceJSON(key, valueNode)
			if err != nil {
				return nil, err
			}
			var validation Settings
			if err := assign(&validation, key, value, "."); err != nil {
				return nil, err
			}
			values[key] = value
			continue
		}
		tag := "!!str"
		switch key {
		case "version", "concurrency", "artifact_max_files", "gitlab.max_inputs", "gitlab.max_source_files", "gitlab.max_extends_depth":
			tag = "!!int"
		case "artifact_max_file_size", "artifact_max_total_size", "pages_max_site_size", "cache_max_size":
			// Sizes are plain integers or strings with a unit; both are
			// parsed as base-10 text by assign, never as YAML integers.
			if valueNode.Tag == "!!int" {
				tag = "!!int"
			}
		case "offline", "quiet", "no_color", "non_interactive", "keep_failed_workspaces", "gitlab.no_git_context", "gitlab.allow_duplicate_keys", "pages":
			tag = "!!bool"
		case "workspace", "frontend", "file", "backend", "format", "storage_root", "grace_period", "secret_provider",
			"isolation", "workspace_seed", "scratch_root", "gitlab.url", "artifact_source", "artifact_url", "artifact_token_env", "artifact_token_ref":
		default:
			return nil, invalidf("unknown setting %q", key)
		}
		if valueNode.Kind != yaml.ScalarNode || valueNode.Tag != tag {
			return nil, invalidf("%s must be a %s scalar", key, tag[2:])
		}
		value := valueNode.Value
		if tag == "!!int" && key != "artifact_max_file_size" && key != "artifact_max_total_size" && key != "pages_max_site_size" && key != "cache_max_size" {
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

func userOnlySetting(key string) bool {
	switch key {
	case "storage_root", "scratch_root", "secret_provider", "secret_env", "secret_grants",
		"gitlab.source_hosts", "artifact_source", "artifact_url", "artifact_token_env", "artifact_token_ref", "artifact_hosts", "credentials":
		return true
	default:
		return false
	}
}

// Set atomically updates one non-secret setting in the user configuration,
// holding a cross-process lock throughout the read-modify-write transaction.
func Set(userConfig, key, value, dir string) (err error) {
	return set(Options{Dir: dir, UserConfig: userConfig}, key, value, nil)
}

// SetEffective validates and resolves the candidate while holding the user
// configuration lock, then publishes it. The returned snapshot corresponds to
// this update, even if another writer updates the user configuration afterward.
func SetEffective(opts Options, key, value string) (Effective, error) {
	var effective Effective
	opts.SkipCommandDefaults = false
	err := set(opts, key, value, func(document *yaml.Node, values map[string]string) error {
		var err error
		effective, err = load(opts, &candidateUserConfig{
			values: values,
			project: func() (map[string]string, error) {
				return configValues(document, true)
			},
		})
		return err
	})
	return effective, err
}

// RemoveEffective removes one setting from the user configuration while
// holding the configuration lock and validates the resulting effective settings.
func RemoveEffective(opts Options, key string) (bool, error) {
	removed, _, err := RemoveWithSettings(opts, key)
	return removed, err
}

// RemoveWithSettings also returns the settings snapshot used to validate a
// removal. On a validation error the snapshot may be partial.
func RemoveWithSettings(opts Options, key string) (wasRemoved bool, snapshot *Effective, err error) {
	if err := validateScope(opts); err != nil {
		return false, nil, err
	}
	dir, err := invocationDir(opts.Dir)
	if err != nil {
		return false, nil, err
	}
	key = canonicalKey(key)
	if key == "version" {
		return false, nil, invalidf("version is not removable")
	}
	field, name, entry := mapEntryKey(key)
	commandKey := strings.HasPrefix(key, CommandPrefix)
	if entry && name == "" {
		return false, nil, invalidf("setting name is empty")
	}
	if commandKey && opts.CommandFlags[key] == "" && !movedCommandOption(key) {
		return false, nil, unknownCommandSetting(key)
	}
	if !commandKey && !entry && key != "commands" && !slices.Contains(SupportedKeys(), key) {
		return false, nil, invalidf("unknown setting %q", key)
	}
	path, err := userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return false, nil, err
	}
	// A concurrent first write can be ordered after this no-op, so a missing
	// configuration needs no lock or newly created directory.
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return false, nil, nil
	} else if err != nil {
		return false, nil, fmt.Errorf("inspect user configuration %s: %w", path, err)
	}
	unlock, err := lockUserConfig(path)
	if err != nil {
		return false, nil, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	path, err = userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return false, nil, err
	}
	document, err := readConfigDocument(path, false)
	if err != nil {
		return false, nil, err
	}
	if document == nil {
		return false, nil, nil
	}
	mapping := document.Content[0]
	removed := false
	switch {
	case commandKey:
		removed = removeCommandValue(mapping, strings.Split(key, "."))
	case strings.HasPrefix(key, "gitlab."):
		removed = removeCommandValue(mapping, strings.Split(key, "."))
	case entry:
		fieldNode := lookupNode(mapping, field)
		if fieldNode != nil && fieldNode.Kind == yaml.MappingNode {
			removed = removeNode(fieldNode, name)
			if removed && len(fieldNode.Content) == 0 {
				removeNode(mapping, field)
			}
		}
	case key == "commands" || key == "environment" || key == "secret_env" || key == "secret_grants":
		removed = removeNode(mapping, key)
	default:
		removed = removeNode(mapping, key)
	}
	if !removed {
		return false, nil, nil
	}
	opts.SkipCommandDefaults = false
	values, err := configValues(document, false)
	if err != nil {
		return false, nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	// Each moved default is removed separately, so the others must not
	// block validation of the partially migrated candidate.
	maps.DeleteFunc(values, func(key, _ string) bool {
		return strings.HasPrefix(key, CommandPrefix) && opts.CommandFlags[key] == "" && movedCommandOption(key)
	})
	if err := validateUserValues(values, filepath.Dir(path)); err != nil {
		return false, nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	effective, err := load(opts, &candidateUserConfig{
		values: values,
		project: func() (map[string]string, error) {
			return configValues(document, true)
		},
	})
	if err != nil {
		return false, &effective, err
	}
	if err := writeConfigDocument(path, document); err != nil {
		return false, &effective, err
	}
	return true, &effective, nil
}

func set(opts Options, key, value string, validate func(*yaml.Node, map[string]string) error) (err error) {
	if err := validateScope(opts); err != nil {
		return err
	}
	dir, err := invocationDir(opts.Dir)
	if err != nil {
		return err
	}
	key = canonicalKey(key)
	if key == "version" {
		return invalidf("version is not writable")
	}
	var setting Settings
	var commandNode *yaml.Node
	if strings.HasPrefix(key, CommandPrefix) {
		parsed, err := opts.parseCommandValue(key, value, false)
		if err != nil {
			return err
		}
		commandNode = new(yaml.Node)
		if err := commandNode.Encode(parsed); err != nil {
			return fmt.Errorf("encode %s setting: %w", key, err)
		}
	} else if err := assign(&setting, key, value, dir); err != nil {
		return err
	}
	if key == "frontend" {
		if err := checkFrontend(value, opts.Frontends); err != nil {
			return err
		}
	}
	if key == "backend" && opts.Frontends != nil {
		if err := checkBackend(value); err != nil {
			return err
		}
	}
	switch key {
	case "workspace":
		value = setting.Workspace
	case "file":
		value = setting.File
	case "storage_root":
		value = setting.StorageRoot
		if err := validateStorage(value); err != nil {
			return err
		}
	case "scratch_root":
		value = setting.ScratchRoot
	case "artifact_url":
		value = setting.ArtifactURL
	case "gitlab.url":
		value = setting.GitLabURL
	}
	path, err := userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return err
	}
	unlock, err := lockUserConfig(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	path, err = userConfigPath(opts.UserConfig, dir)
	if err != nil {
		return err
	}
	document, err := readConfigDocument(path, false)
	if err != nil {
		return err
	}
	field, name, entry := mapEntryKey(key)
	switch key {
	case "environment", "secret_env", "secret_grants":
		field = key
	}
	if document == nil {
		document = &yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}},
		}
		put(document.Content[0], "version", scalar("version", "1"))
	}
	mapping := document.Content[0]
	if commandNode != nil {
		if err := putCommandValue(mapping, strings.Split(key, "."), commandNode); err != nil {
			return err
		}
	} else if strings.HasPrefix(key, "gitlab.") {
		var fieldNode *yaml.Node
		if key == "gitlab.source_hosts" {
			fieldNode = new(yaml.Node)
			if err := fieldNode.Encode(setting.SourceHosts); err != nil {
				return fmt.Errorf("encode %s: %w", key, err)
			}
		} else {
			fieldNode = scalar(key, value)
		}
		if err := putCommandValue(mapping, strings.Split(key, "."), fieldNode); err != nil {
			return err
		}
	} else if entry {
		fieldNode := lookupNode(mapping, field)
		if fieldNode == nil {
			fieldNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			put(mapping, field, fieldNode)
		} else if fieldNode.Kind != yaml.MappingNode {
			return invalidf("%s must be a mapping", field)
		}
		put(fieldNode, name, scalar(key, value))
	} else if field != "" {
		var entries map[string]string
		switch field {
		case "environment":
			entries = setting.Environment
		case "secret_env":
			entries = setting.SecretEnv
		case "secret_grants":
			entries = setting.SecretGrants
		}
		var fieldNode yaml.Node
		if err := fieldNode.Encode(entries); err != nil {
			return fmt.Errorf("encode %s setting: %w", field, err)
		}
		put(mapping, field, &fieldNode)
	} else if key == "credentials" {
		var fieldNode yaml.Node
		if err := fieldNode.Encode(setting.Credentials); err != nil {
			return fmt.Errorf("encode credentials: %w", err)
		}
		put(mapping, key, &fieldNode)
	} else if key == "artifact_hosts" {
		hosts := setting.ArtifactHosts
		var fieldNode yaml.Node
		if err := fieldNode.Encode(hosts); err != nil {
			return fmt.Errorf("encode %s: %w", key, err)
		}
		put(mapping, key, &fieldNode)
	} else {
		put(mapping, key, scalar(key, value))
	}
	values, err := configValues(document, false)
	if err != nil {
		return fmt.Errorf("configuration %s: %w", path, err)
	}
	if err := validateUserValues(values, filepath.Dir(path)); err != nil {
		return fmt.Errorf("configuration %s: %w", path, err)
	}
	if validate != nil {
		if err := validate(document, values); err != nil {
			return err
		}
	}
	return writeConfigDocument(path, document)
}

func validateUserValues(values map[string]string, dir string) error {
	var s Settings
	for _, key := range []string{"environment", "secret_env"} {
		if value, ok := values[key]; ok {
			if err := assign(&s, key, value, dir); err != nil {
				return err
			}
		}
	}
	if err := validateEffectiveEnvNames(s); err != nil {
		return err
	}
	if storage, ok := values["storage_root"]; ok {
		if err := validateStorage(resolvePath(storage, dir)); err != nil {
			return err
		}
	}
	if values["artifact_token_env"] != "" && values["artifact_token_ref"] != "" {
		return invalidf("set either artifact_token_env or artifact_token_ref; remove the other setting first")
	}
	return nil
}

func stringSequenceJSON(key string, node *yaml.Node) (string, error) {
	if node.Kind != yaml.SequenceNode {
		return "", invalidf("%s must be a sequence of strings", key)
	}
	values := make([]string, 0, len(node.Content))
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return "", invalidf("%s must be a sequence of strings", key)
		}
		values = append(values, item.Value)
	}
	encoded, err := json.Marshal(values)
	return string(encoded), err
}

func stringMappingJSON(field string, node *yaml.Node) (string, error) {
	if node.Kind != yaml.MappingNode {
		return "", invalidf("%s must be a mapping", field)
	}
	values := make(map[string]string, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return "", invalidf("%s keys must be strings", field)
		}
		if _, exists := values[key.Value]; exists {
			return "", invalidf("duplicate %s key", field)
		}
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return "", invalidf("%s values must be strings", field)
		}
		values[key.Value] = value.Value
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", invalidf("%s must be a string mapping", field)
	}
	return string(encoded), nil
}

func parseStringMappingJSON(field, value string) (map[string]string, error) {
	decoder := json.NewDecoder(strings.NewReader(value))
	invalid := invalidf("%s must be a JSON string mapping", field)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, invalid
	}
	values := make(map[string]string)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, invalid
		}
		name, ok := token.(string)
		if !ok {
			return nil, invalid
		}
		if _, exists := values[name]; exists {
			return nil, invalidf("duplicate %s key", field)
		}
		token, err = decoder.Token()
		text, ok := token.(string)
		if err != nil || !ok {
			return nil, invalid
		}
		values[name] = text
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, invalid
	}
	return values, nil
}

func mapEntryKey(key string) (field, name string, ok bool) {
	for _, field := range []string{"environment", "secret_env", "secret_grants"} {
		prefix := field + "."
		if strings.HasPrefix(key, prefix) {
			return field, strings.TrimPrefix(key, prefix), true
		}
	}
	return "", "", false
}

func scalar(key, value string) *yaml.Node {
	tag := "!!str"
	switch key {
	case "version", "concurrency", "artifact_max_files", "gitlab.max_inputs", "gitlab.max_source_files", "gitlab.max_extends_depth":
		tag = "!!int"
		n, _ := strconv.Atoi(value)
		value = strconv.Itoa(n)
	case "artifact_max_file_size", "artifact_max_total_size", "pages_max_site_size", "cache_max_size":
		if n, err := strconv.ParseInt(value, 10, 64); err == nil {
			tag = "!!int"
			value = strconv.FormatInt(n, 10)
		}
	case "offline", "quiet", "no_color", "non_interactive", "keep_failed_workspaces", "gitlab.no_git_context", "gitlab.allow_duplicate_keys", "pages":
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

func removeNode(mapping *yaml.Node, key string) bool {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return true
		}
	}
	return false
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

func writeConfigDocument(path string, document *yaml.Node) error {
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
