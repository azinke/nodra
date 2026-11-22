package privatefs

import (
	"os"
	"testing"
)

func TestCheckAcceptsPrivateTempDirectoryAndFile(t *testing.T) {
	path := t.TempDir()
	directory, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := Check(directory, true); err != nil {
		t.Fatalf("check private temporary directory: %v", err)
	}

	file, err := os.CreateTemp(path, "private-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := Check(file, false); err != nil {
		t.Fatalf("check private temporary file: %v", err)
	}
}
