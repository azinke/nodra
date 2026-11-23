package artifact

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaterializeZIPRejectsUnsafeOrOversizedEntriesBeforeWriting(t *testing.T) {
	for _, test := range []struct {
		name string
		mode fs.FileMode
		data string
	}{
		{"../escape", 0o644, "payload"},
		{".git/hooks/pre-commit", 0o755, "payload"},
		{"link", fs.ModeSymlink | 0o777, "outside"},
		{"oversized", 0o644, "123456789"},
		{"first", 0o644, "duplicate"},
		{"first/second", 0o644, "conflict"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var payload bytes.Buffer
			archive := zip.NewWriter(&payload)
			for _, item := range []struct {
				name string
				mode fs.FileMode
				data string
			}{{"first", 0o644, "initial"}, test} {
				header := &zip.FileHeader{Name: item.name}
				header.SetMode(item.mode)
				writer, err := archive.CreateHeader(header)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := writer.Write([]byte(item.data)); err != nil {
					t.Fatal(err)
				}
			}
			if err := archive.Close(); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			err := MaterializeZIP(t.Context(), bytes.NewReader(payload.Bytes()), int64(payload.Len()), root, Limits{Files: 5, FileBytes: 8, TotalBytes: 30})
			if err == nil {
				t.Fatal("invalid archive succeeded")
			}
			if _, err := os.Stat(filepath.Join(root, "first")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("archive wrote a file before all entries were validated: %v", err)
			}
		})
	}
}

func TestMaterializeZIPChecksOptionalZIP64LocatorAtDirectorySize65535(t *testing.T) {
	const directorySize, directoryHeaderSize, endSize = 0xffff, 46, 22
	const name = "artifact"
	var payload bytes.Buffer
	archive := zip.NewWriter(&payload)
	entry, err := archive.CreateHeader(&zip.FileHeader{
		Name: name, Comment: strings.Repeat("x", directorySize-directoryHeaderSize-len(name)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte("regular ZIP")); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	data := payload.Bytes()
	endOffset := len(data) - endSize
	end := data[endOffset:]
	if size := binary.LittleEndian.Uint32(end[12:]); size != directorySize {
		t.Fatalf("standard ZIP directory is %d bytes, want %d", size, directorySize)
	}
	root := t.TempDir()
	if err := MaterializeZIP(t.Context(), bytes.NewReader(data), int64(len(data)), root, DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != "regular ZIP" {
		t.Fatalf("artifact contents = %q, %v", got, err)
	}

	// Make the standard fields self-consistent while a ZIP64 locator selects
	// an alternate oversized directory instead.
	record, locator := make([]byte, 56), make([]byte, 20)
	copy(record, "PK\x06\x06")
	binary.LittleEndian.PutUint64(record[4:], 44)
	binary.LittleEndian.PutUint64(record[24:], 1)
	binary.LittleEndian.PutUint64(record[32:], 1)
	binary.LittleEndian.PutUint64(record[40:], MaxZIPDirectoryBytes+1)
	copy(locator, "PK\x06\x07")
	binary.LittleEndian.PutUint64(locator[8:], uint64(endOffset))
	binary.LittleEndian.PutUint32(locator[16:], 1)
	modifiedEnd := bytes.Clone(end)
	standardOffset := binary.LittleEndian.Uint32(end[16:])
	binary.LittleEndian.PutUint32(modifiedEnd[16:], standardOffset+uint32(len(record)+len(locator)))
	alternate := bytes.Join([][]byte{data[:endOffset], record, locator, modifiedEnd}, nil)
	_, err = checkZIPDirectory(bytes.NewReader(alternate), int64(len(alternate)))
	if err == nil || !strings.Contains(err.Error(), "exceeds metadata limits") {
		t.Fatalf("alternate directory validation = %v", err)
	}
}
