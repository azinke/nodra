package secretfiles

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/azinke/nodra/pkg/secret"
)

func TestNewCreatesRestrictedFilesAndCloseRemovesThem(t *testing.T) {
	if !PlatformSupported() {
		t.Skip("secret file permissions are unsupported on Windows")
	}
	value, err := secret.NewValue([]byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	set, err := New(map[string]secret.Value{"TOKEN": value}, []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	paths := set.Paths()
	if len(paths) != 1 || !filepath.IsAbs(paths["TOKEN"]) {
		t.Fatalf("secret paths = %#v", paths)
	}
	content, err := os.ReadFile(paths["TOKEN"])
	if err != nil || string(content) != "credential" {
		t.Fatalf("secret file = %q, %v", content, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(paths["TOKEN"])
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("secret file mode = %v, %v", info, err)
		}
		info, err = os.Stat(filepath.Dir(paths["TOKEN"]))
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("secret directory mode = %v, %v", info, err)
		}
	}
	if err := set.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths["TOKEN"]); !os.IsNotExist(err) {
		t.Fatalf("secret file still exists after cleanup: %v", err)
	}
	if got := set.Paths(); !reflect.DeepEqual(got, map[string]string(nil)) {
		t.Fatalf("closed paths = %#v", got)
	}
}

func TestValidateAcceptsPrivateAndOCIReadOnlyModes(t *testing.T) {
	if !PlatformSupported() {
		t.Skip("secret file permissions are unsupported on Windows")
	}
	value, err := secret.NewValue([]byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	files, err := New(map[string]secret.Value{"TOKEN": value}, []string{"TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()

	path := files.Paths()["TOKEN"]
	for _, mode := range []os.FileMode{0o600, 0o400, 0o444} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if err := Validate(files.Paths(), []string{"TOKEN"}); err != nil {
			t.Errorf("Validate rejected mode %#o: %v", mode, err)
		}
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Validate(files.Paths(), []string{"TOKEN"}); err == nil {
		t.Fatal("Validate accepted a broadly readable and owner-writable file")
	}
}

func TestNewRejectsMissingAndInvalidValues(t *testing.T) {
	value, err := secret.NewValue([]byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		values map[string]secret.Value
		names  []string
	}{
		{name: "missing", names: []string{"TOKEN"}},
		{name: "invalid name", values: map[string]secret.Value{"BAD=NAME": value}, names: []string{"BAD=NAME"}},
		{name: "duplicate", values: map[string]secret.Value{"TOKEN": value}, names: []string{"TOKEN", "TOKEN"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := New(test.values, test.names); err == nil {
				t.Fatal("New accepted invalid secret files")
			}
		})
	}
}

func TestValidateAcceptsJobsWithoutSecretFiles(t *testing.T) {
	if err := Validate(nil, nil); err != nil {
		t.Fatalf("empty secret file set was rejected: %v", err)
	}
}
