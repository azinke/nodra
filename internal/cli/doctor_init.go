package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/internal/termsafe"
	"github.com/spf13/cobra"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type doctorRunner struct {
	Name     string `json:"name"`
	Backend  string `json:"backend,omitempty"`
	Executor string `json:"executor,omitempty"`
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
			if cmd.Flags().Changed("runners") {
				file, _ := cmd.Flags().GetString("runners")
				config, err := loadRunners(s.Workspace, file)
				if err != nil {
					return app.failure(err, true)
				}
				if config != nil {
					names := make([]string, 0, len(config.Runners))
					for name := range config.Runners {
						names = append(names, name)
					}
					slices.Sort(names)
					for _, name := range names {
						profile := config.Runners[name]
						entry := doctorRunner{Name: name, Backend: profile.Backend, Executor: profile.Executor}
						if profile.OCI != nil {
							entry.Runtime = profile.OCI.Runtime
							if entry.Runtime != "" {
								if !filepath.IsAbs(entry.Runtime) {
									add("runner-runtime:"+name, "error", "OCI runtime path must be absolute")
								} else if info, err := os.Stat(entry.Runtime); err != nil || !info.Mode().IsRegular() {
									add("runner-runtime:"+name, "error", "OCI runtime is not an accessible regular file")
								} else {
									runtimes[entry.Runtime] = "runner:" + name
								}
							}
						}
						runners = append(runners, entry)
						add("runner:"+name, "ok", "configured "+profile.Backend+profile.Executor)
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
				environment := app.ociRuntimeEnvironment(map[string]string{"PATH": os.Getenv("PATH")})
				for _, path := range paths {
					probeCtx, stop := context.WithTimeout(ctx, 2*time.Second)
					probeCommand := exec.CommandContext(probeCtx, path, "info")
					probeCommand.Env = make([]string, 0, len(environment))
					for key, value := range environment {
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
	command.Flags().String("runners", "", "Inspect this explicitly trusted runner profile file")
	return command
}

func (app *application) initCommand() *cobra.Command {
	return &cobra.Command{Use: "init", Short: "Create project settings for an existing workflow without overwriting files", Args: cobra.NoArgs,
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
			frontend, workflowFile := "", ""
			for _, candidate := range []struct{ frontend, file string }{{"gitlab", ".gitlab-ci.yml"}, {"gitlab", ".gitlab-ci.yaml"}, {"json", "nod.workflow.json"}} {
				if info, err := os.Stat(filepath.Join(s.Workspace, candidate.file)); err == nil && info.Mode().IsRegular() {
					frontend, workflowFile = candidate.frontend, candidate.file
					break
				}
			}
			if frontend == "" {
				return app.failure(errors.New("no .gitlab-ci.yml, .gitlab-ci.yaml or nod.workflow.json found; create a workflow first"), true)
			}
			path := filepath.Join(s.Workspace, ".nod.yaml")
			file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return app.failure(fmt.Errorf("create project settings: %w", err), false)
			}
			_, writeErr := fmt.Fprintf(file, "version: 1\nfrontend: %s\nfile: %s\n", frontend, workflowFile)
			if err := errors.Join(writeErr, file.Close()); err != nil {
				return app.failure(errors.Join(err, os.Remove(path)), false)
			}
			result := struct {
				Path     string `json:"path"`
				Frontend string `json:"frontend"`
				File     string `json:"file"`
			}{path, frontend, workflowFile}
			app.utilityResult(s.Format, result, []string{"Created " + path, "Workflow: " + workflowFile + " (" + frontend + ")", "Run nod doctor to check local tools."})
			return nil
		},
	}
}
