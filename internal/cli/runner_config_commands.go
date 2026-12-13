package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/internal/filelock"
	"github.com/azinke/nodra/internal/privatefs"
	"github.com/azinke/nodra/internal/termsafe"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type runnerEditResult struct {
	Action  string `json:"action"`
	Name    string `json:"name,omitempty"`
	Path    string `json:"path"`
	Warning string `json:"warning,omitempty"`
}

type invalidRunnerEdit struct{ error }

func (err invalidRunnerEdit) Unwrap() error { return err.error }

type runnerInfrastructureError struct{ error }

func (err runnerInfrastructureError) Unwrap() error { return err.error }

func runnerEditIsInvalid(err error) bool {
	var infrastructure runnerInfrastructureError
	if errors.As(err, &infrastructure) {
		return false
	}
	var invalid invalidRunnerEdit
	return errors.As(err, &invalid)
}

const runnerLockName = ".nod-runners.lock"

func (app *application) addRunnerConfigCommands(parent *cobra.Command) {
	for _, action := range []string{"add", "set"} {
		use := action + " NAME"
		if action == "add" {
			use = "add [NAME]"
		}
		cmd := &cobra.Command{
			Use: use, Short: strings.ToUpper(action[:1]) + action[1:] + " a runner profile",
			Args: cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return app.editRunnerProfile(cmd, action, args)
			},
		}
		cmd.Flags().String("runners", "", "Explicit trusted runner profile YAML file")
		cmd.Flags().String("executor", "auto", "Executor: auto, shell, or oci")
		cmd.Flags().Int("concurrency", 1, "Maximum concurrent jobs")
		cmd.Flags().StringSlice("tags", nil, "Runner tags (comma-separated; empty clears)")
		cmd.Flags().Bool("run-untagged", true, "Accept jobs without tags")
		cmd.Flags().String("runtime", "", "OCI runtime executable (empty selects automatically)")
		cmd.Flags().String("default-image", "", "Default OCI image")
		cmd.Flags().String("platform", "", "OCI platform, such as linux/arm64")
		if action == "add" {
			cmd.Flags().Bool("interactive", false, "Guide runner setup in a terminal")
		}
		parent.AddCommand(cmd)
	}
	show := &cobra.Command{
		Use: "show NAME", Short: "Show one runner profile", Args: cobra.ExactArgs(1),
		RunE: app.showRunnerProfile,
	}
	show.Flags().String("runners", "", "Explicit trusted runner profile YAML file")
	parent.AddCommand(show)
	remove := &cobra.Command{
		Use: "remove NAME", Aliases: []string{"rm"}, Short: "Remove a runner profile", Args: cobra.ExactArgs(1),
		RunE: app.removeRunnerProfile,
	}
	remove.Flags().String("runners", "", "Explicit trusted runner profile YAML file")
	remove.Flags().Bool("yes", false, "Confirm removal")
	parent.AddCommand(remove)
	fallback := &cobra.Command{
		Use: "fallback", Short: "Set automatic fallback for unmatched jobs", Args: cobra.NoArgs,
		RunE: app.setRunnerFallback,
	}
	fallback.Flags().String("runners", "", "Explicit trusted runner profile YAML file")
	fallback.Flags().Bool("auto", false, "Enable or disable automatic fallback")
	parent.AddCommand(fallback)
}

func (app *application) runnerEditPath(cmd *cobra.Command, workspace string) (string, bool, error) {
	explicit := cmd.Flags().Changed("runners")
	if explicit {
		path, err := cmd.Flags().GetString("runners")
		if err != nil {
			return "", false, err
		}
		if path == "" {
			return "", false, invalidRunnerEdit{errors.New("--runners= disables profiles and cannot be used for configuration")}
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(workspace, path)
		}
		path, err = filepath.Abs(path)
		return path, true, err
	}
	path, err := app.defaultRunnerPath()
	return path, false, err
}

// runnerConfigTransaction serializes CLI edits without changing permissions on
// an explicitly selected file's potentially shared parent directory.
func (app *application) runnerConfigTransaction(cmd *cobra.Command, workspace, expectedPath string, edit func(*yaml.Node, bool) error) (path string, first bool, err error) {
	path, explicit, err := app.runnerEditPath(cmd, workspace)
	if err != nil {
		return "", false, err
	}
	if strings.EqualFold(filepath.Base(path), runnerLockName) {
		return "", false, invalidRunnerEdit{fmt.Errorf("runner configuration cannot use reserved filename %s", runnerLockName)}
	}
	if explicit {
		if _, inspectErr := os.Lstat(path); errors.Is(inspectErr, os.ErrNotExist) {
			return "", false, invalidRunnerEdit{fmt.Errorf("explicit runner configuration does not exist: %s", path)}
		} else if inspectErr != nil {
			return "", false, fmt.Errorf("inspect runner configuration: %w", inspectErr)
		}
	}
	if !explicit {
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", false, fmt.Errorf("create user runner configuration directory: %w", err)
		}
		info, inspectErr := os.Lstat(filepath.Dir(path))
		if inspectErr != nil {
			return "", false, fmt.Errorf("inspect user runner configuration directory: %w", inspectErr)
		}
		if !info.IsDir() {
			return "", false, invalidRunnerEdit{errors.New("user runner configuration directory must not be a symlink")}
		}
		parent, openErr := os.Open(filepath.Dir(path))
		if openErr != nil {
			return "", false, openErr
		}
		err = errors.Join(privatefs.Check(parent, true), parent.Close())
		if err != nil {
			return "", false, fmt.Errorf("user runner configuration directory must be private: %w", err)
		}
	}
	lockDir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", false, fmt.Errorf("resolve runner configuration directory: %w", err)
	}
	// All selected files in the directory share a lock, including the default
	// .yaml and .yml alternatives.
	unlock, err := filelock.AcquireInDirectory(lockDir, runnerLockName)
	if err != nil {
		return "", false, fmt.Errorf("lock runner configuration: %w", err)
	}
	defer func() {
		if unlockErr := unlock(); unlockErr != nil {
			err = errors.Join(fmt.Errorf("release runner configuration lock: %w", unlockErr), err)
			err = runnerInfrastructureError{err}
		}
	}()

	path, explicit, err = app.runnerEditPath(cmd, workspace)
	if err != nil {
		return "", false, err
	}
	if expectedPath != "" && path != expectedPath {
		return "", false, invalidRunnerEdit{errors.New("runner configuration selection changed during setup; start again")}
	}
	target := filepath.Join(lockDir, filepath.Base(path))
	if !explicit {
		// Reuse the read path's ownership, mode and symlink checks.
		_, err = app.runnerFile(cmd)
		if err != nil {
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				return "", false, err
			}
			return "", false, invalidRunnerEdit{err}
		}
		// A new default file must live in a private directory as well.
		parent, openErr := os.Open(filepath.Dir(path))
		if openErr != nil {
			return "", false, openErr
		}
		err = errors.Join(privatefs.Check(parent, true), parent.Close())
		if err != nil {
			return "", false, fmt.Errorf("user runner configuration directory must be private: %w", err)
		}
	}
	info, err := os.Lstat(target)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return "", false, fmt.Errorf("inspect runner configuration: %w", err)
	}
	if missing && explicit {
		return "", false, invalidRunnerEdit{fmt.Errorf("explicit runner configuration does not exist: %s", path)}
	}
	document := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	if !missing {
		if !info.Mode().IsRegular() {
			return "", false, invalidRunnerEdit{errors.New("runner configuration must be a regular file, not a symlink")}
		}
		if info.Size() > maxRunnerConfigBytes {
			return "", false, invalidRunnerEdit{errors.New("runner configuration exceeds 1 MiB")}
		}
		input, readErr := os.Open(target)
		if readErr != nil {
			return "", false, fmt.Errorf("read runner configuration: %w", readErr)
		}
		if !explicit {
			if checkErr := privatefs.Check(input, false); checkErr != nil {
				if closeErr := input.Close(); closeErr != nil {
					return "", false, errors.Join(fmt.Errorf("user runner configuration must be private: %w", checkErr), closeErr)
				}
				return "", false, invalidRunnerEdit{fmt.Errorf("user runner configuration must be private: %w", checkErr)}
			}
		}
		data, readErr := io.ReadAll(io.LimitReader(input, maxRunnerConfigBytes+1))
		readErr = errors.Join(readErr, input.Close())
		if readErr != nil {
			return "", false, fmt.Errorf("read runner configuration: %w", readErr)
		}
		if _, err = decodeRunnerConfig(data); err != nil {
			return "", false, invalidRunnerEdit{err}
		}
		if err = yaml.Unmarshal(data, document); err != nil {
			return "", false, invalidRunnerEdit{fmt.Errorf("parse runner configuration: %w", err)}
		}
		if hasRunnerAliases(document) {
			return "", false, invalidRunnerEdit{errors.New("cannot safely edit runner configuration containing YAML anchors or aliases; edit it manually")}
		}
	}
	if err = edit(document.Content[0], missing); err != nil {
		return "", false, invalidRunnerEdit{err}
	}
	var encoded bytes.Buffer
	encoder := yaml.NewEncoder(&encoded)
	encoder.SetIndent(2)
	if err = encoder.Encode(document); err != nil {
		return "", false, fmt.Errorf("encode runner configuration: %w", err)
	}
	if err = encoder.Close(); err != nil {
		return "", false, err
	}
	if _, err = decodeRunnerConfig(encoded.Bytes()); err != nil {
		return "", false, invalidRunnerEdit{fmt.Errorf("invalid resulting runner configuration: %w", err)}
	}
	if err = writeRunnerConfig(target, encoded.Bytes()); err != nil {
		return "", false, err
	}
	return path, missing, nil
}

func hasRunnerAliases(node *yaml.Node) bool {
	if node.Anchor != "" || node.Kind == yaml.AliasNode {
		return true
	}
	for _, child := range node.Content {
		if hasRunnerAliases(child) {
			return true
		}
	}
	return false
}

func writeRunnerConfig(path string, data []byte) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".nod-runners-*")
	if err != nil {
		return fmt.Errorf("create runner configuration replacement: %w", err)
	}
	defer os.Remove(file.Name())
	if err = privatefs.Check(file, false); err != nil {
		return errors.Join(fmt.Errorf("secure runner configuration replacement: %w", err), file.Close())
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return fmt.Errorf("write runner configuration replacement: %w", err)
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace runner configuration: %w", err)
	}
	if runtime.GOOS != "windows" {
		directory, err := os.Open(dir)
		if err != nil {
			return err
		}
		err = errors.Join(directory.Sync(), directory.Close())
		if err != nil {
			return fmt.Errorf("sync runner configuration directory: %w", err)
		}
	}
	return nil
}

func runnerNode(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func putRunnerNode(mapping *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			old := mapping.Content[i+1]
			value.HeadComment, value.LineComment, value.FootComment = old.HeadComment, old.LineComment, old.FootComment
			mapping.Content[i+1] = value
			return
		}
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func removeRunnerNode(mapping *yaml.Node, key string) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return
		}
	}
}

func runnerValue(value any) (*yaml.Node, error) {
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return nil, err
	}
	return &node, nil
}

func (app *application) editRunnerProfile(cmd *cobra.Command, action string, args []string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	interactive := action == "add" && cmd.Flags().Changed("interactive")
	if interactive {
		interactive, _ = cmd.Flags().GetBool("interactive")
	}
	var name, expectedPath string
	if len(args) == 1 {
		name = args[0]
	}
	if interactive {
		if effective.Settings.NonInteractive || effective.Settings.Format != "text" || !ui.IsTerminalInput(app.options.Stdin) || !ui.IsTerminal(app.options.Stderr) {
			return app.failure(errors.New("--interactive requires terminal input and output, text format, and interactive mode"), true)
		}
		for _, flag := range []string{"executor", "concurrency", "tags", "run-untagged", "runtime", "default-image", "platform"} {
			if cmd.Flags().Changed(flag) {
				return app.failure(fmt.Errorf("--interactive cannot be combined with --%s", flag), true)
			}
		}
		name, expectedPath, err = app.promptRunner(cmd, name, effective.Settings.Workspace)
		if err != nil {
			return app.failure(err, runnerEditIsInvalid(err))
		}
	}
	if err = validRunnerName(name); err != nil {
		return app.failure(fmt.Errorf("runner name: %w", err), true)
	}
	if action == "set" {
		changed := false
		for _, flag := range []string{"executor", "concurrency", "tags", "run-untagged", "runtime", "default-image", "platform"} {
			changed = changed || cmd.Flags().Changed(flag)
		}
		if !changed {
			return app.failure(errors.New("specify at least one runner option to update"), true)
		}
	}
	path, first, err := app.runnerConfigTransaction(cmd, effective.Settings.Workspace, expectedPath, func(root *yaml.Node, missing bool) error {
		runners := runnerNode(root, "runners")
		if runners == nil && action == "add" {
			runners = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			putRunnerNode(root, "runners", runners)
		}
		profile := runnerNode(runners, name)
		if action == "add" && profile != nil {
			return fmt.Errorf("runner %q already exists; use nod runners set", name)
		}
		if action == "set" && profile == nil {
			return fmt.Errorf("runner %q does not exist", name)
		}
		if profile == nil {
			profile = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			putRunnerNode(runners, name, profile)
		}
		if profile.Kind != yaml.MappingNode {
			return errors.New("runner profile is not an editable mapping")
		}
		if action == "set" && cmd.Flags().Changed("executor") {
			executor, err := cmd.Flags().GetString("executor")
			if err != nil {
				return err
			}
			if executor != "oci" {
				if oci := runnerNode(profile, "oci"); oci != nil {
					if oci.Kind == yaml.MappingNode {
						for i := 0; i < len(oci.Content); i += 2 {
							switch oci.Content[i].Value {
							case "runtime", "default_image", "platform":
							default:
								return errors.New("cannot change executor while advanced OCI settings are configured; edit them manually first")
							}
						}
					} else if oci.Tag != "!!null" {
						return errors.New("OCI settings are not an editable mapping")
					}
					removeRunnerNode(profile, "oci")
				}
			}
		}
		for _, field := range []struct{ flag, key string }{
			{"executor", "executor"}, {"concurrency", "concurrency"}, {"tags", "tags"}, {"run-untagged", "run_untagged"},
		} {
			if action != "add" && !cmd.Flags().Changed(field.flag) {
				continue
			}
			if action == "add" && field.flag == "tags" && !cmd.Flags().Changed("tags") {
				continue
			}
			var value any
			switch field.flag {
			case "concurrency":
				value, err = cmd.Flags().GetInt(field.flag)
			case "tags":
				value, err = cmd.Flags().GetStringSlice(field.flag)
			case "run-untagged":
				value, err = cmd.Flags().GetBool(field.flag)
			default:
				value, err = cmd.Flags().GetString(field.flag)
			}
			if err != nil {
				return err
			}
			node, err := runnerValue(value)
			if err != nil {
				return err
			}
			putRunnerNode(profile, field.key, node)
		}
		for _, field := range []struct{ flag, key string }{
			{"runtime", "runtime"}, {"default-image", "default_image"}, {"platform", "platform"},
		} {
			if !cmd.Flags().Changed(field.flag) {
				continue
			}
			executor := runnerNode(profile, "executor")
			if executor == nil || executor.Value != "oci" {
				return fmt.Errorf("--%s requires an OCI executor", field.flag)
			}
			oci := runnerNode(profile, "oci")
			if oci == nil {
				oci = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				putRunnerNode(profile, "oci", oci)
			}
			if oci.Kind != yaml.MappingNode {
				return errors.New("OCI settings are not an editable mapping")
			}
			value, err := cmd.Flags().GetString(field.flag)
			if err != nil {
				return err
			}
			node, err := runnerValue(value)
			if err != nil {
				return err
			}
			putRunnerNode(oci, field.key, node)
		}
		return nil
	})
	if err != nil {
		return app.failure(err, runnerEditIsInvalid(err))
	}
	result := runnerEditResult{Action: action, Name: name, Path: path}
	lines := []string{fmt.Sprintf("Runner %s: %s", action, name), "Configuration: " + path}
	if first {
		result.Warning = "Profiles now control routing; unmatched tagged jobs are blocked unless automatic fallback is enabled."
		lines = append(lines, "Warning: "+result.Warning, "Use nod plan to check job placement.")
	}
	app.utilityResult(effective.Settings.Format, result, lines)
	return nil
}

func (app *application) showRunnerProfile(cmd *cobra.Command, args []string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	path, err := app.runnerFile(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	config, err := loadRunners(effective.Settings.Workspace, path)
	if err != nil {
		return app.failure(err, true)
	}
	if config == nil {
		return app.failure(fmt.Errorf("runner %q does not exist", args[0]), true)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(effective.Settings.Workspace, path)
	}
	input, err := os.Open(path)
	if err != nil {
		return app.failure(err, false)
	}
	data, err := io.ReadAll(io.LimitReader(input, maxRunnerConfigBytes+1))
	err = errors.Join(err, input.Close())
	if err != nil {
		return app.failure(err, false)
	}
	if _, err = decodeRunnerConfig(data); err != nil {
		return app.failure(err, true)
	}
	var document yaml.Node
	if err = yaml.Unmarshal(data, &document); err != nil {
		return app.failure(err, true)
	}
	node := runnerNode(runnerNode(document.Content[0], "runners"), args[0])
	if node == nil {
		return app.failure(fmt.Errorf("runner %q does not exist", args[0]), true)
	}
	var profile map[string]any
	if err = node.Decode(&profile); err != nil {
		return app.failure(err, true)
	}
	var display any = node
	if hasRunnerAliases(node) {
		display = profile
	}
	encoded, err := yaml.Marshal(display)
	if err != nil {
		return app.failure(err, false)
	}
	result := struct {
		Name    string         `json:"name"`
		Path    string         `json:"path"`
		Profile map[string]any `json:"profile"`
	}{args[0], path, profile}
	lines := []string{"Runner: " + args[0], "Configuration: " + path}
	lines = append(lines, strings.Split(strings.TrimSpace(string(encoded)), "\n")...)
	app.utilityResult(effective.Settings.Format, result, lines)
	return nil
}

func (app *application) removeRunnerProfile(cmd *cobra.Command, args []string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	yes, _ := cmd.Flags().GetBool("yes")
	if !yes {
		if effective.Settings.NonInteractive || !ui.IsTerminalInput(app.options.Stdin) {
			return app.failure(errors.New("runner removal requires --yes in non-interactive mode"), true)
		}
		yes, err = ui.Confirm("Remove runner "+string(termsafe.Clean([]byte(args[0])))+"? [y/N] ", app.options.Stdin, app.options.Stderr)
		if err != nil {
			return app.failure(err, false)
		}
		if !yes {
			return app.failure(errors.New("runner removal cancelled"), true)
		}
	}
	path, _, err := app.runnerConfigTransaction(cmd, effective.Settings.Workspace, "", func(root *yaml.Node, _ bool) error {
		runners := runnerNode(root, "runners")
		if runnerNode(runners, args[0]) == nil {
			return fmt.Errorf("runner %q does not exist", args[0])
		}
		if len(runners.Content) <= 2 {
			return errors.New("cannot remove the last runner; remove the configuration file manually to return to automatic execution")
		}
		for i := 0; i < len(runners.Content); i += 2 {
			if runners.Content[i].Value == args[0] {
				runners.Content = append(runners.Content[:i], runners.Content[i+2:]...)
				break
			}
		}
		return nil
	})
	if err != nil {
		return app.failure(err, runnerEditIsInvalid(err))
	}
	app.utilityResult(effective.Settings.Format, runnerEditResult{Action: "remove", Name: args[0], Path: path},
		[]string{"Removed runner " + args[0], "Configuration: " + path})
	return nil
}

func (app *application) setRunnerFallback(cmd *cobra.Command, _ []string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	if !cmd.Flags().Changed("auto") {
		return app.failure(errors.New("specify --auto=true or --auto=false"), true)
	}
	enabled, _ := cmd.Flags().GetBool("auto")
	path, _, err := app.runnerConfigTransaction(cmd, effective.Settings.Workspace, "", func(root *yaml.Node, missing bool) error {
		if missing {
			return errors.New("add a runner before configuring fallback")
		}
		node, err := runnerValue(enabled)
		if err == nil {
			putRunnerNode(root, "fallback_to_auto", node)
		}
		return err
	})
	if err != nil {
		return app.failure(err, runnerEditIsInvalid(err))
	}
	result := struct {
		Auto bool   `json:"auto"`
		Path string `json:"path"`
	}{enabled, path}
	app.utilityResult(effective.Settings.Format, result, []string{fmt.Sprintf("Automatic fallback: %t", enabled), "Configuration: " + path})
	return nil
}

func (app *application) promptRunner(cmd *cobra.Command, name, workspace string) (string, string, error) {
	input := bufio.NewReader(app.options.Stdin)
	ask := func(question, def string) (string, error) {
		if def != "" {
			question += " [" + def + "]"
		}
		if _, err := fmt.Fprint(app.options.Stderr, question+": "); err != nil {
			return "", err
		}
		value, err := input.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("read runner setup: %w", err)
		}
		value = strings.TrimSpace(value)
		if value == "" {
			value = def
		}
		return value, nil
	}
	var err error
	if name == "" {
		name, err = ask("Runner name", "local")
		if err != nil {
			return "", "", err
		}
	}
	if _, err = fmt.Fprintln(app.options.Stderr, "Executors: auto (host or image), shell (host), oci (container image). None is a sandbox."); err != nil {
		return "", "", err
	}
	for _, field := range []struct{ question, flag, def string }{
		{"Executor", "executor", "auto"}, {"Concurrent jobs", "concurrency", "1"},
		{"Tags (comma-separated, optional; tags route jobs and do not provide isolation)", "tags", ""},
		{"Accept untagged jobs (true/false)", "run-untagged", "true"},
	} {
		value, err := ask(field.question, field.def)
		if err != nil {
			return "", "", err
		}
		if field.flag == "tags" && value == "" {
			continue
		}
		if err := cmd.Flags().Set(field.flag, value); err != nil {
			return "", "", invalidRunnerEdit{err}
		}
	}
	executor, _ := cmd.Flags().GetString("executor")
	if executor == "oci" {
		for _, field := range []struct{ question, flag string }{
			{"Runtime (empty chooses Podman or Docker)", "runtime"},
			{"Default image (optional; otherwise jobs need an image)", "default-image"},
			{"Platform (optional, e.g. linux/arm64)", "platform"},
		} {
			value, err := ask(field.question, "")
			if err != nil {
				return "", "", err
			}
			if value != "" {
				if err = cmd.Flags().Set(field.flag, value); err != nil {
					return "", "", invalidRunnerEdit{err}
				}
			}
		}
	}
	path, _, err := app.runnerEditPath(cmd, workspace)
	if err != nil {
		return "", "", err
	}
	concurrency, _ := cmd.Flags().GetInt("concurrency")
	tags, _ := cmd.Flags().GetStringSlice("tags")
	untagged, _ := cmd.Flags().GetBool("run-untagged")
	runtimeName, _ := cmd.Flags().GetString("runtime")
	image, _ := cmd.Flags().GetString("default-image")
	platform, _ := cmd.Flags().GetString("platform")
	if _, err = fmt.Fprintf(app.options.Stderr, "Configuration: %s\nRunner: %s; executor: %s; concurrency: %d; tags: %s; untagged: %t\n",
		string(termsafe.Clean([]byte(path))), string(termsafe.Clean([]byte(name))), string(termsafe.Clean([]byte(executor))),
		concurrency, string(termsafe.Clean([]byte(strings.Join(tags, ",")))), untagged); err != nil {
		return "", "", err
	}
	if executor == "oci" {
		if _, err = fmt.Fprintf(app.options.Stderr, "OCI runtime: %s; default image: %s; platform: %s\n",
			string(termsafe.Clean([]byte(runtimeName))), string(termsafe.Clean([]byte(image))), string(termsafe.Clean([]byte(platform)))); err != nil {
			return "", "", err
		}
	}
	if _, err = fmt.Fprintln(app.options.Stderr, "With profiles, unmatched tagged jobs are blocked unless automatic fallback is enabled."); err != nil {
		return "", "", err
	}
	answer, err := ask("Save runner? (yes/no)", "no")
	if err != nil {
		return "", "", err
	}
	if !strings.EqualFold(answer, "yes") && !strings.EqualFold(answer, "y") {
		return "", "", invalidRunnerEdit{errors.New("runner setup cancelled")}
	}
	return name, path, nil
}
