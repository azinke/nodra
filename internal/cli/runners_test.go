package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunnerConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yaml")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("runners:\n  shell:\n    backend: local\n    tags: [linux]\n    run_untagged: true\n    concurrency: 2\n    queue_limit: 4\n    queue_timeout: 3s\n    workflows: [test]\n")
	config, err := loadRunners(dir, "runners.yaml")
	if err != nil {
		t.Fatal(err)
	}
	profile := config.profiles()["shell"]
	if profile.QueueTimeout != 3*time.Second || profile.Concurrency != 2 || !profile.RunUntagged || len(profile.Tags) != 1 {
		t.Fatalf("profile = %#v", profile)
	}
	for name, data := range map[string]string{
		"unknown":         "runners:\n  shell: {backend: local, command: touch}\n",
		"duplicate":       "runners:\n  shell: {backend: local}\n  shell: {backend: local}\n",
		"duplicate key":   "runners:\n  shell: {backend: local, backend: local}\n",
		"negative":        "runners:\n  shell: {backend: local, concurrency: -1}\n",
		"bad timeout":     "runners:\n  shell: {backend: local, concurrency: 1, queue_timeout: later}\n",
		"number timeout":  "runners:\n  shell: {backend: local, concurrency: 1, queue_timeout: 2}\n",
		"extra document":  "runners:\n  shell: {backend: local}\n---\n{}\n",
		"empty":           "{}",
		"unknown backend": "runners:\n  shell: {backend: absent}\n",
		"duplicate tags":  "runners:\n  shell: {backend: local, concurrency: 1, tags: [linux, linux]}\n",
		"unbounded queue": "runners:\n  shell: {backend: local, concurrency: 1, queue_limit: 2}\n",
		"oversize":        strings.Repeat(" ", maxRunnerConfigBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			write(data)
			if _, err := loadRunners(dir, path); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}
