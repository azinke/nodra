package settings

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const CommandPrefix = "commands."

// commandValues flattens the command tree into setting keys. JSON preserves
// the YAML value types in the existing string-valued configuration layers.
func commandValues(values map[string]string, prefix string, node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return invalidf("%s must be a mapping", strings.TrimSuffix(prefix, "."))
	}
	seen := make(map[string]bool)
	for i := 0; i < len(node.Content); i += 2 {
		name, value := node.Content[i], node.Content[i+1]
		if name.Kind != yaml.ScalarNode || name.Tag != "!!str" || name.Value == "" || strings.ContainsAny(name.Value, "._") {
			return invalidf("%s names must use command and long option names with hyphens", strings.TrimSuffix(prefix, "."))
		}
		key := prefix + name.Value
		if seen[key] {
			return invalidf("duplicate setting %q", key)
		}
		seen[key] = true
		if value.Kind == yaml.MappingNode {
			if len(value.Content) == 0 {
				return invalidf("%s must contain a subcommand or option", key)
			}
			if err := commandValues(values, key+".", value); err != nil {
				return err
			}
			continue
		}
		var decoded any
		switch value.Tag {
		case "!!str", "!!bool", "!!int":
			if err := value.Decode(&decoded); err != nil {
				return invalidf("invalid value for %s: %v", key, err)
			}
		case "!!seq":
			encoded, err := stringSequenceJSON(key, value)
			if err != nil {
				return err
			}
			values[key] = encoded
			continue
		default:
			return invalidf("%s must be a string, bool, integer, or sequence of strings", key)
		}
		encoded, err := json.Marshal(decoded)
		if err != nil {
			return err
		}
		values[key] = string(encoded)
	}
	return nil
}

func parseCommandValue(key, kind string, choices []string, value string, encoded bool) (any, error) {
	var err error
	var parsed any
	switch kind {
	case "string", "duration":
		if encoded {
			var decoded string
			err = json.Unmarshal([]byte(value), &decoded)
			value = decoded
		}
		parsed = value
		if err == nil && kind == "duration" {
			var duration time.Duration
			duration, err = time.ParseDuration(value)
			parsed = duration.String()
		}
	case "bool":
		if encoded {
			var decoded bool
			err = json.Unmarshal([]byte(value), &decoded)
			parsed = decoded
		} else {
			parsed, err = strconv.ParseBool(value)
		}
	case "int":
		base := 0
		if encoded {
			base = 10
		}
		parsed, err = strconv.ParseInt(value, base, strconv.IntSize)
	case "stringArray":
		var items []*string
		if err = json.Unmarshal([]byte(value), &items); err != nil {
			break
		}
		if items == nil {
			err = fmt.Errorf("expected a JSON array of strings")
			break
		}
		list := make([]string, 0, len(items))
		for _, item := range items {
			if item == nil {
				err = fmt.Errorf("expected a JSON array of strings")
				break
			}
			list = append(list, *item)
		}
		parsed = list
	default:
		return nil, unknownCommandSetting(key)
	}
	if err != nil {
		return nil, invalidf("invalid %s value for %s: %v", kind, key, err)
	}
	if len(choices) != 0 {
		switch value := parsed.(type) {
		case string:
			if !slices.Contains(choices, value) {
				return nil, invalidCommandChoice(key, choices)
			}
		case []string:
			for _, item := range value {
				if !slices.Contains(choices, item) {
					return nil, invalidCommandChoice(key, choices)
				}
			}
		}
	}
	// Saved paths that grant trust must identify the same file or checkout
	// regardless of the workspace in which a command runs.
	switch value := parsed.(type) {
	case string:
		if strings.HasSuffix(key, ".runners") && value != "" && !filepath.IsAbs(value) {
			return nil, invalidf("%s requires an absolute path or an empty value to disable runner profiles", key)
		}
	case []string:
		if strings.HasSuffix(key, ".project-workspace") {
			for _, entry := range value {
				project, path, found := strings.Cut(entry, "=")
				if !found || project == "" || !filepath.IsAbs(path) {
					return nil, invalidf("%s entries require PROJECT=PATH with an absolute path", key)
				}
			}
		}
	}
	return parsed, nil
}

func invalidCommandChoice(key string, choices []string) error {
	labels := slices.Clone(choices)
	for i, choice := range labels {
		if choice == "" {
			labels[i] = "an empty string"
		}
	}
	return invalidf("%s accepts %s", key, strings.Join(labels, ", "))
}

func (opts Options) parseCommandValue(key, value string, encoded bool) (any, error) {
	parsed, err := parseCommandValue(key, opts.CommandFlags[key], opts.CommandChoices[key], value, encoded)
	if err != nil {
		return nil, err
	}
	if opts.ValidateCommandValue != nil {
		if err := opts.ValidateCommandValue(key, parsed); err != nil {
			return nil, invalidf("%s: %v", key, err)
		}
	}
	return parsed, nil
}

func putCommandValue(mapping *yaml.Node, path []string, value *yaml.Node) error {
	for _, name := range path[:len(path)-1] {
		next := lookupNode(mapping, name)
		if next == nil {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			put(mapping, name, next)
		} else if next.Kind != yaml.MappingNode {
			return invalidf("cannot set %s: %s must be a mapping", strings.Join(path, "."), name)
		}
		mapping = next
	}
	put(mapping, path[len(path)-1], value)
	return nil
}

func removeCommandValue(mapping *yaml.Node, path []string) bool {
	if len(path) == 1 {
		return removeNode(mapping, path[0])
	}
	child := lookupNode(mapping, path[0])
	if child == nil || child.Kind != yaml.MappingNode || !removeCommandValue(child, path[1:]) {
		return false
	}
	if len(child.Content) == 0 {
		removeNode(mapping, path[0])
	}
	return true
}

// movedCommandOptions maps command options that were promoted to shared
// user settings, so stale saved defaults get an actionable error.
var movedCommandOptions = map[string]string{
	"gitlab-url":  "gitlab.url",
	"source-host": "gitlab.source_hosts",
}

func movedCommandOption(key string) bool {
	_, ok := movedCommandOptions[key[strings.LastIndex(key, ".")+1:]]
	return ok
}

func unknownCommandSetting(key string) error {
	option := key[strings.LastIndex(key, ".")+1:]
	if setting, ok := movedCommandOptions[option]; ok {
		return invalidf("unknown setting %q: %s is now the setting %s; run `nod config remove %s` and `nod config set %s` instead", key, option, setting, key, setting)
	}
	return invalidf("unknown setting %q", key)
}
