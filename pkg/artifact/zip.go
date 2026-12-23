package artifact

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/azinke/nodra/pkg/fsroot"
)

// MaxZIPDirectoryBytes bounds the amount of archive metadata read during
// import. The same allowance covers ZIP overhead in the downloaded file.
const MaxZIPDirectoryBytes = 16 << 20

// MaterializeZIP overlays an artifact ZIP on a workspace. It preflights every
// entry and its declared size before writing, imports only regular files and
// symbolic links that satisfy fsroot.ValidLink, and never writes through
// archive links or into Git metadata directories. Any other entry rejects the
// whole archive.
func MaterializeZIP(ctx context.Context, source io.ReaderAt, size int64, workspace string, limits Limits) (resultErr error) {
	if err := limits.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if size > limits.TotalBytes+MaxZIPDirectoryBytes {
		return errors.New("artifact ZIP exceeds download size limit")
	}
	entries, err := checkZIPDirectory(source, size)
	if err != nil {
		return err
	}
	archive, err := zip.NewReader(source, size)
	if err != nil {
		return fmt.Errorf("open artifact ZIP: %w", err)
	}
	if uint64(len(archive.File)) != entries {
		return zip.ErrFormat
	}
	var files []*zip.File
	var links []fsroot.Link
	paths := make(map[string]bool, len(archive.File))
	var total uint64
	for _, file := range archive.File {
		kind := file.Mode().Type()
		name := file.Name
		if kind == fs.ModeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if err := validatePath(name); err != nil {
			return err
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) || gitMetadataPath(name) {
			return fmt.Errorf("invalid artifact path %q", name)
		}
		if _, exists := paths[name]; exists {
			return fmt.Errorf("duplicate artifact path %q", name)
		}
		paths[name] = kind == fs.ModeDir
		if kind == fs.ModeDir {
			continue
		}
		if kind != 0 && kind != fs.ModeSymlink {
			return fmt.Errorf("artifact path %q is not a regular file or symbolic link", name)
		}
		if len(files)+len(links) >= limits.Files || file.UncompressedSize64 > uint64(limits.FileBytes) || file.UncompressedSize64 > uint64(limits.TotalBytes)-total {
			return fmt.Errorf("artifact path %q exceeds file count or size limits: %w", name, ErrLimit)
		}
		total += file.UncompressedSize64
		if kind == fs.ModeSymlink {
			target, err := zipLinkTarget(ctx, file)
			if err != nil {
				return err
			}
			links = append(links, fsroot.Link{Name: name, Target: target})
			continue
		}
		files = append(files, file)
	}
	if len(files)+len(links) == 0 {
		return errors.New("artifact ZIP contains no files")
	}
	for name := range paths {
		for prefix := path.Dir(name); prefix != "."; prefix = path.Dir(prefix) {
			if directory, exists := paths[prefix]; exists && !directory {
				return fmt.Errorf("artifact path %q conflicts with file %q", name, prefix)
			}
		}
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if file.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := fsroot.WriteFile(root, file.Name, mode, func(destination io.Writer) error {
			contents, err := file.Open()
			if err != nil {
				return err
			}
			_, err = copyBounded(ctx, destination, contents, int64(file.UncompressedSize64))
			return errors.Join(err, contents.Close())
		}); err != nil {
			return fmt.Errorf("materialize artifact %q: %w", file.Name, err)
		}
	}
	if err := fsroot.WriteLinks(ctx, root, links); err != nil {
		return fmt.Errorf("materialize artifact links: %w", err)
	}
	return nil
}

// zipLinkTarget reads and validates the target of a symbolic link entry.
func zipLinkTarget(ctx context.Context, file *zip.File) (string, error) {
	if file.UncompressedSize64 > fsroot.MaxLinkBytes {
		return "", fmt.Errorf("invalid symbolic link artifact %q", file.Name)
	}
	contents, err := file.Open()
	if err != nil {
		return "", err
	}
	var target strings.Builder
	_, err = copyBounded(ctx, &target, contents, int64(file.UncompressedSize64))
	if err := errors.Join(err, contents.Close()); err != nil {
		return "", fmt.Errorf("read artifact link %q: %w", file.Name, err)
	}
	if !fsroot.ValidLink(file.Name, target.String()) {
		return "", fmt.Errorf("artifact %q is a symbolic link that may leave the workspace", file.Name)
	}
	return target.String(), nil
}

func gitMetadataPath(name string) bool {
	for part := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".git") {
			return true
		}
	}
	return false
}

// checkZIPDirectory bounds metadata before archive/zip allocates its directory
// entries. It permits standard and ZIP64 single-disk archives.
func checkZIPDirectory(source io.ReaderAt, size int64) (uint64, error) {
	const endSize = 22
	if size < endSize {
		return 0, zip.ErrFormat
	}
	tail := make([]byte, min(size, endSize+0xffff))
	if _, err := source.ReadAt(tail, size-int64(len(tail))); err != nil {
		return 0, err
	}
	for i := len(tail) - endSize; i >= 0; i-- {
		end := tail[i:]
		if string(end[:4]) != "PK\x05\x06" {
			continue
		}
		commentSize := int(binary.LittleEndian.Uint16(end[20:]))
		if commentSize > len(end)-endSize {
			continue
		}
		if commentSize != len(end)-endSize || binary.LittleEndian.Uint32(end[4:]) != 0 ||
			binary.LittleEndian.Uint16(end[8:]) != binary.LittleEndian.Uint16(end[10:]) {
			return 0, zip.ErrFormat
		}
		position := size - int64(len(end))
		entries := uint64(binary.LittleEndian.Uint16(end[10:]))
		directorySize := uint64(binary.LittleEndian.Uint32(end[12:]))
		directoryStart := uint64(binary.LittleEndian.Uint32(end[16:]))
		// archive/zip also checks for a ZIP64 locator when the standard
		// directory size is exactly 65,535 bytes. Without a locator, this
		// size is valid for an ordinary ZIP directory.
		requiresZIP64 := entries == 0xffff || directoryStart == 0xffffffff
		if requiresZIP64 || directorySize == 0xffff {
			zip64Position, zip64Entries, zip64Size, zip64Start, err := zip64Directory(source, position)
			if err != nil {
				return 0, err
			}
			if zip64Position >= 0 {
				position, entries, directorySize, directoryStart = zip64Position, zip64Entries, zip64Size, zip64Start
			} else if requiresZIP64 {
				return 0, zip.ErrFormat
			}
		}
		if directorySize > MaxZIPDirectoryBytes || entries > 2*MaxFiles {
			return 0, errors.New("artifact ZIP directory exceeds metadata limits")
		}
		if directorySize > uint64(position) || directoryStart != uint64(position)-directorySize {
			return 0, zip.ErrFormat
		}
		return entries, nil
	}
	return 0, zip.ErrFormat
}

func zip64Directory(source io.ReaderAt, end int64) (position int64, entries, size, start uint64, err error) {
	const locatorSize, recordSize = 20, 56
	if end < locatorSize {
		return -1, 0, 0, 0, nil
	}
	locator := make([]byte, locatorSize)
	if _, err := source.ReadAt(locator, end-locatorSize); err != nil {
		return 0, 0, 0, 0, err
	}
	location := int64(binary.LittleEndian.Uint64(locator[8:]))
	if string(locator[:4]) != "PK\x06\x07" || binary.LittleEndian.Uint32(locator[4:]) != 0 ||
		binary.LittleEndian.Uint32(locator[16:]) != 1 || location < 0 {
		return -1, 0, 0, 0, nil
	}
	if location > end-locatorSize-recordSize {
		return 0, 0, 0, 0, zip.ErrFormat
	}
	record := make([]byte, recordSize)
	if _, err := source.ReadAt(record, location); err != nil {
		return 0, 0, 0, 0, err
	}
	if string(record[:4]) != "PK\x06\x06" || binary.LittleEndian.Uint64(record[4:]) != uint64(end-locatorSize-location-12) ||
		binary.LittleEndian.Uint64(record[16:]) != 0 || binary.LittleEndian.Uint64(record[24:]) != binary.LittleEndian.Uint64(record[32:]) {
		return 0, 0, 0, 0, zip.ErrFormat
	}
	return location, binary.LittleEndian.Uint64(record[32:]), binary.LittleEndian.Uint64(record[40:]), binary.LittleEndian.Uint64(record[48:]), nil
}
