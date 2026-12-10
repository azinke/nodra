//go:build linux

package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPageSanitizesAndRemovesSpool(t *testing.T) {
	_, slave := viewerPTY(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "spool-path")
	pager := filepath.Join(dir, "less")
	script := "#!/bin/sh\nprintf '%s' \"$3\" > \"$PAGER_TEST_MARKER\"\n/bin/cat \"$3\"\n"
	if err := os.WriteFile(pager, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("PAGER_TEST_MARKER", marker)
	var output, stderr bytes.Buffer
	content := strings.Repeat("long line "+strings.Repeat("x", 1024)+"\n", 500)
	err := Page(context.Background(), slave, &output, &stderr, false, func(w io.Writer) error {
		_, err := io.WriteString(w, "\x1b[31mred\x1b[0m\n"+content)
		return err
	})
	if err != nil || output.String() != "red\n"+content || stderr.Len() != 0 {
		t.Fatalf("pager: %v, output length %d, stderr %q", err, output.Len(), stderr.String())
	}
	path, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(path)); !os.IsNotExist(err) {
		t.Fatalf("pager spool remains: %v", err)
	}
}

func TestPageColorsCommandPreviewsAfterSanitizing(t *testing.T) {
	_, slave := viewerPTY(t)
	dir := t.TempDir()
	pager := filepath.Join(dir, "less")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\"\n/bin/cat \"$3\"\n"
	if err := os.WriteFile(pager, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	var output bytes.Buffer
	err := Page(context.Background(), slave, &output, io.Discard, true, func(w io.Writer) error {
		_, err := io.WriteString(w, "$ echo \x1b[31mhi\x1b[0m\nhi\n")
		return err
	})
	want := "-FRX\n\x1b[36m$ echo hi\x1b[0m\nhi\n"
	if err != nil || output.String() != want {
		t.Fatalf("pager: %v, output %q, want %q", err, output.String(), want)
	}
}

func TestPageReportsSourceAndPagerErrors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	sourceErr := errors.New("source failed")
	err := Page(context.Background(), strings.NewReader(""), io.Discard, io.Discard, false, func(io.Writer) error {
		return sourceErr
	})
	if !errors.Is(err, sourceErr) {
		t.Fatalf("source error = %v", err)
	}
	err = Page(context.Background(), strings.NewReader(""), io.Discard, io.Discard, false, func(io.Writer) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "install less") {
		t.Fatalf("missing pager error = %v", err)
	}
}
