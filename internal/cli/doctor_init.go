package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/internal/termsafe"
	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type doctorRunner struct {
	Name     string `json:"name"`
	Executor string `json:"executor"`
	Runtime  string `json:"runtime,omitempty"`
}

// utilityResult keeps utility commands structured in JSON and readable in text.
func (app *application) utilityResult(format string, data any, lines []string) {
	app.outcome.Data = data
	if format == "text" {
		app.outcome.Data = ui.LogContent{Copy: func(w io.Writer) error {
			for _, line := range lines {
				clean := strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(string(termsafe.Clean([]byte(line))))
				if _, err := fmt.Fprintln(w, clean); err != nil {
					return err
				}
			}
			return nil
		}}
	}
}

func (app *application) doctorCommand() *cobra.Command {
	command := &cobra.Command{Use: "doctor", Short: "Check local configuration and tool availability without running jobs", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			s := effective.Settings
			checks := []doctorCheck{{"configuration", "ok", "settings parsed successfully"}, {"platform", "ok", runtime.GOOS + "/" + runtime.GOARCH}}
			runners := []doctorRunner{}
			runtimes := map[string]string{}
			add := func(name, status, detail string) { checks = append(checks, doctorCheck{name, status, detail}) }
			runtimeEnvironment := app.ociRuntimeEnvironment(app.executionEnvironment(s, s.Environment))
			if info, err := os.Stat(s.Workspace); err != nil || !info.IsDir() {
				add("workspace", "error", "workspace is not an accessible directory")
			} else {
				add("workspace", "ok", s.Workspace)
			}
			if info, err := os.Stat(s.File); err != nil || !info.Mode().IsRegular() {
				add("workflow", "warning", "configured workflow file is absent or not regular: "+s.File)
			} else {
				add("workflow", "ok", s.File)
			}
			for _, name := range []string{"git", "podman", "docker"} {
				if path, err := exec.LookPath(name); err == nil {
					add(name, "ok", path+" (executable availability)")
					if name != "git" {
						runtimes[path] = name
					}
				} else {
					add(name, "warning", "executable not found on PATH")
				}
			}
			runnerFile, err := app.runnerFile(cmd)
			if err != nil {
				add("runner configuration", "error", err.Error())
			} else if runnerFile == "" {
				add("runner configuration", "info", "no runner profiles selected")
			} else {
				if !filepath.IsAbs(runnerFile) {
					runnerFile = filepath.Join(s.Workspace, runnerFile)
				}
				config, err := loadRunners(s.Workspace, runnerFile)
				if err != nil {
					add("runner configuration", "error", runnerFile+": "+err.Error())
				} else {
					add("runner configuration", "ok", runnerFile)
					for _, name := range slices.Sorted(maps.Keys(config.Runners)) {
						profile := config.Runners[name]
						entry := doctorRunner{Name: name, Executor: profile.Executor}
						if profile.OCI != nil {
							entry.Runtime = profile.OCI.Runtime
							path, err := oci.FindRunnerRuntime(entry.Runtime, runtimeEnvironment["PATH"])
							if err != nil {
								add("runner-runtime:"+name, "error", err.Error())
							} else {
								add("runner-runtime:"+name, "ok", path)
								if _, found := runtimes[path]; !found {
									runtimes[path] = "runner:" + name
								}
							}
						}
						runners = append(runners, entry)
						add("runner:"+name, "ok", "configured "+profile.Executor)
					}
				}
			}
			probe, _ := cmd.Flags().GetBool("probe-runtime")
			if probe {
				ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
				defer cancel()
				paths := make([]string, 0, len(runtimes))
				for path := range runtimes {
					paths = append(paths, path)
				}
				slices.Sort(paths)
				if len(paths) == 0 {
					add("runtime-probe", "error", "no OCI runtime available to probe")
				}
				for _, path := range paths {
					probeCtx, stop := context.WithTimeout(ctx, 2*time.Second)
					probeCommand := exec.CommandContext(probeCtx, path, "info")
					probeCommand.Env = make([]string, 0, len(runtimeEnvironment))
					for key, value := range runtimeEnvironment {
						probeCommand.Env = append(probeCommand.Env, key+"="+value)
					}
					probeCommand.WaitDelay = 250 * time.Millisecond
					err := probeCommand.Run()
					stop()
					if err != nil {
						add("runtime-probe:"+runtimes[path], "error", "runtime info failed or timed out; no output retained")
					} else {
						add("runtime-probe:"+runtimes[path], "ok", "runtime info succeeded")
					}
				}
			}
			if err := cmd.Context().Err(); err != nil {
				return app.failure(err, false)
			}
			ancestor := s.StorageRoot
			for {
				info, statErr := os.Stat(ancestor)
				if statErr == nil {
					if !info.IsDir() {
						add("storage", "error", "storage ancestor is not a directory: "+ancestor)
					} else {
						add("storage", "ok", "existing directory: "+ancestor+"; write access not tested")
					}
					break
				}
				parent := filepath.Dir(ancestor)
				if !os.IsNotExist(statErr) || parent == ancestor {
					add("storage", "error", "cannot inspect storage directory")
					break
				}
				ancestor = parent
			}
			if runtime.GOOS == "linux" {
				value, err := os.ReadFile("/sys/fs/selinux/enforce")
				if err == nil {
					add("selinux", "ok", "enforcement flag: "+strings.TrimSpace(string(value))+"; OCI mount labeling may require configuration")
				} else {
					add("selinux", "info", "enforcement flag unavailable")
				}
			}
			lines := make([]string, 0, len(checks))
			for _, check := range checks {
				lines = append(lines, fmt.Sprintf("%s: %s — %s", check.Name, check.Status, check.Detail))
				if check.Status == "error" {
					app.outcome.ExitCode = 2
				}
			}
			app.utilityResult(s.Format, struct {
				Checks  []doctorCheck  `json:"checks"`
				Runners []doctorRunner `json:"runners"`
			}{checks, runners}, lines)
			return nil
		},
	}
	command.Flags().Bool("probe-runtime", false, "Run bounded read-only runtime info checks (contacts the runtime daemon)")
	command.Flags().String("runners", "", "Inspect a trusted runner profile file (relative to the workspace; empty disables profiles)")
	return command
}

func (app *application) initCommand() *cobra.Command {
	command := &cobra.Command{Use: "init", Short: "Create project settings for the selected workflow", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("config") {
				return app.failure(errors.New("init creates workspace .nod.yaml; --config is not supported"), true)
			}
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			s := effective.Settings
			for _, name := range []string{".nod.yaml", ".nod.yml"} {
				if _, err := os.Lstat(filepath.Join(s.Workspace, name)); err == nil {
					return app.failure(fmt.Errorf("project settings already exist: %s", name), true)
				} else if !os.IsNotExist(err) {
					return app.failure(err, false)
				}
			}
			if info, err := os.Stat(s.File); err != nil || !info.Mode().IsRegular() {
				return app.failure(fmt.Errorf("selected workflow is unavailable: %s (use --file to select an existing workflow)", s.File), true)
			}
			if s.Frontend == "gitlab" {
				workspace, workspaceErr := filepath.EvalSymlinks(s.Workspace)
				file, fileErr := filepath.EvalSymlinks(s.File)
				if err := errors.Join(workspaceErr, fileErr); err != nil {
					return app.failure(err, false)
				}
				if relative, err := filepath.Rel(workspace, file); err != nil || !filepath.IsLocal(relative) {
					return app.failure(fmt.Errorf("GitLab CI workflow %s must be inside workspace %s", s.File, s.Workspace), true)
				}
			}
			workflowFile := s.File
			if relative, err := filepath.Rel(s.Workspace, s.File); err == nil {
				workflowFile = relative
			}
			config, err := yaml.Marshal(struct {
				Version  int    `yaml:"version"`
				Frontend string `yaml:"frontend"`
				File     string `yaml:"file"`
			}{1, s.Frontend, workflowFile})
			if err != nil {
				return app.failure(err, false)
			}
			path := filepath.Join(s.Workspace, ".nod.yaml")
			file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return app.failure(fmt.Errorf("create project settings: %w", err), false)
			}
			_, writeErr := file.Write(config)
			if err := errors.Join(writeErr, file.Close()); err != nil {
				return app.failure(errors.Join(err, os.Remove(path)), false)
			}
			result := struct {
				Path     string `json:"path"`
				Frontend string `json:"frontend"`
				File     string `json:"file"`
			}{path, s.Frontend, workflowFile}
			app.utilityResult(s.Format, result, []string{"Created " + path, "Workflow: " + workflowFile + " (" + s.Frontend + ")", "Run nod doctor to check local tools."})
			return nil
		},
	}
	command.Flags().String("file", "", "Workflow file to save (relative to the invocation directory)")
	command.Flags().String("frontend", "", "Workflow frontend (json or gitlab)")
	return command
}
