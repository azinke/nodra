//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package settings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigLockPrivatePermissions(t *testing.T) {
	opts := testOptions(t)
	writeConfig(t, opts.UserConfig, "version: 1\n")
	path := filepath.Join(filepath.Dir(opts.UserConfig), lockName)
	writeConfig(t, path, "")
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if err := Set(opts.UserConfig, "quiet", "true", opts.Dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("insecure lock mode: %o", info.Mode().Perm())
	}
}

func TestConfigLockRejectsForeignOwnership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing ownership requires root")
	}
	for _, kind := range []string{"directory", "lock"} {
		t.Run(kind, func(t *testing.T) {
			opts := testOptions(t)
			writeConfig(t, opts.UserConfig, "version: 1\n")
			path := filepath.Dir(opts.UserConfig)
			if kind == "lock" {
				path = filepath.Join(path, lockName)
				writeConfig(t, path, "")
			}
			if err := os.Chown(path, 1, -1); err != nil {
				t.Fatal(err)
			}
			defer os.Chown(path, 0, -1)
			if err := Set(opts.UserConfig, "quiet", "true", opts.Dir); err == nil || IsInvalid(err) {
				t.Fatalf("foreign-owned %s accepted: %v", kind, err)
			}
		})
	}
}
