// Package cache stores workspace path caches in storage.Cache as bounded tar
// archives of regular files and symbolic links.
package cache

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/fsroot"
	"github.com/azinke/nodra/pkg/storage"
)

const (
	// DefaultRetention applies when Save is given a non-positive retention.
	DefaultRetention = 7 * 24 * time.Hour
	// MaxFiles bounds the number of files in one cache archive.
	MaxFiles = 100_000

	saveAttempts = 3
	// tarOverhead conservatively accounts for one header and its padding.
	tarOverhead = 3 * 512
)

var errPublishDone = errors.New("cache publication stopped reading")

// Save archives the selected files (relative slash paths, e.g. from
// pathglob.SelectWithLinks) from root and publishes them under scope and key.
// Symbolic links are archived as links and never followed. Files that vanished,
// special files and links that do not satisfy fsroot.ValidLink are skipped;
// files are opened through os.Root, so symbolic links cannot escape root. A
// live entry keeps its expiry; otherwise the entry expires after retention.
func Save(ctx context.Context, c *storage.Cache, scope, key, root string, files []string, retention time.Duration) (resultErr error) {
	if ctx == nil || c == nil || root == "" {
		return errors.New("cache save requires context, cache and root")
	}
	if len(files) > MaxFiles {
		return fmt.Errorf("cache exceeds %d files", MaxFiles)
	}
	for _, name := range files {
		if !fsroot.ValidName(name) {
			return fmt.Errorf("invalid cache path %q", name)
		}
	}
	if retention <= 0 {
		retention = DefaultRetention
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open cache source: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	for attempt := 1; ; attempt++ {
		err := save(ctx, c, scope, key, dir, files, retention)
		// Competing publishers conflict; retry with a fresh archive and expiry.
		if attempt == saveAttempts || !errors.Is(err, storage.ErrConflict) && !errors.Is(err, storage.ErrCacheExpiryMismatch) {
			return err
		}
	}
}

func save(ctx context.Context, c *storage.Cache, scope, key string, dir *os.Root, files []string, retention time.Duration) error {
	expires, err := c.Expiry(ctx, scope, key)
	if errors.Is(err, storage.ErrNotFound) {
		expires = time.Now().Add(retention)
	} else if err != nil {
		return err
	}
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := writeArchive(ctx, dir, files, nonEmptyWriter{writer}, c.MaxBytes())
		_ = writer.CloseWithError(err)
		done <- err
	}()
	publishErr := c.Publish(ctx, scope, key, expires, reader)
	_ = reader.CloseWithError(errPublishDone)
	if archiveErr := <-done; archiveErr != nil && !errors.Is(archiveErr, errPublishDone) {
		return archiveErr
	}
	return publishErr
}

func writeArchive(ctx context.Context, dir *os.Root, files []string, destination io.Writer, limit int64) error {
	archive := tar.NewWriter(destination)
	var total int64
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, err := addFile(ctx, archive, dir, name, limit-total)
		if err != nil {
			return err
		}
		total += size
	}
	return archive.Close()
}

// addFile appends one regular file or symbolic link and returns the archive
// bytes it used.
func addFile(ctx context.Context, archive *tar.Writer, dir *os.Root, name string, budget int64) (used int64, resultErr error) {
	native := filepath.FromSlash(name)
	info, err := dir.Lstat(native)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Mode().Type() == fs.ModeSymlink {
		return addLink(archive, dir, name, budget)
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	file, err := dir.OpenFile(native, readFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	opened, err := file.Stat()
	if err != nil {
		return 0, err
	}
	// The entry may have been replaced between Lstat and open.
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return 0, nil
	}
	size := opened.Size()
	if size > budget-tarOverhead {
		return 0, storage.ErrCacheTooLarge
	}
	mode := int64(0o644)
	if opened.Mode().Perm()&0o111 != 0 {
		mode = 0o755
	}
	header := &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: mode, ModTime: opened.ModTime()}
	if err := archive.WriteHeader(header); err != nil {
		return 0, err
	}
	if _, err := io.CopyN(archive, contextReader{ctx, file}, size); err != nil {
		return 0, fmt.Errorf("archive cache file %q: %w", name, err)
	}
	return size + tarOverhead, nil
}

func addLink(archive *tar.Writer, dir *os.Root, name string, budget int64) (int64, error) {
	target, err := dir.Readlink(filepath.FromSlash(name))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	target = filepath.ToSlash(target)
	if !fsroot.ValidLink(name, target) {
		return 0, nil
	}
	size := int64(len(target)) + tarOverhead
	if size > budget {
		return 0, storage.ErrCacheTooLarge
	}
	return size, archive.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777})
}

// Restore extracts the entry stored under scope and key into root, creating
// directories and overwriting existing files. found is false on a cache miss.
// The entry is downloaded and fully validated before root is modified; only
// regular files with mode 0644 or 0755 and symbolic links that satisfy
// fsroot.ValidLink are accepted, all with clean relative paths. Links are
// written after every file, and an entry beneath a link is rejected.
func Restore(ctx context.Context, c *storage.Cache, scope, key, root string) (found bool, resultErr error) {
	_, err := extract(ctx, c, scope, key, root, true)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return true, err
}

// Extract writes the entry stored under scope and key into root and returns
// the extracted relative paths. A miss returns storage.ErrNotFound. Unless
// overwrite is set, existing destination entries fail with fs.ErrExist before
// anything is written. Validation matches Restore.
func Extract(ctx context.Context, c *storage.Cache, scope, key, root string, overwrite bool) ([]string, error) {
	return extract(ctx, c, scope, key, root, overwrite)
}

func extract(ctx context.Context, c *storage.Cache, scope, key, root string, overwrite bool) (files []string, resultErr error) {
	if ctx == nil || c == nil || root == "" {
		return nil, errors.New("cache restore requires context, cache and root")
	}
	temp, err := os.CreateTemp("", "nodra-cache-*.tar")
	if err != nil {
		return nil, err
	}
	// Unlink the open file where the platform allows it, so that an interrupted
	// restore cannot leave it behind.
	removeErr := os.Remove(temp.Name())
	defer func() {
		resultErr = errors.Join(resultErr, temp.Close())
		if removeErr != nil {
			resultErr = errors.Join(resultErr, os.Remove(temp.Name()))
		}
	}()
	if err := c.Restore(ctx, scope, key, temp); err != nil {
		return nil, err
	}
	files, err = validateArchive(temp, c.MaxBytes())
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open cache destination: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	if !overwrite {
		for _, name := range files {
			if _, err := dir.Lstat(filepath.FromSlash(name)); err == nil {
				return nil, fmt.Errorf("cache file %q already exists: %w", name, fs.ErrExist)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("inspect cache destination %q: %w", name, err)
			}
		}
	}
	if err := extractArchive(ctx, dir, temp, overwrite, c.MaxBytes()); err != nil {
		return nil, err
	}
	return files, nil
}

// validateArchive returns the archived file and link names in archive order.
func validateArchive(source io.ReadSeeker, limit int64) ([]string, error) {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	archive := tar.NewReader(source)
	files := make(map[string]bool)
	directories := make(map[string]bool)
	var names []string
	var total int64
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return nil, fmt.Errorf("invalid cache archive: %w", err)
		}
		if len(files) >= MaxFiles {
			return nil, fmt.Errorf("cache archive exceeds %d files", MaxFiles)
		}
		name := header.Name
		file := header.Typeflag == tar.TypeReg && header.Size >= 0 && (header.Mode == 0o644 || header.Mode == 0o755)
		link := header.Typeflag == tar.TypeSymlink && header.Size == 0 && fsroot.ValidLink(name, header.Linkname)
		if !file && !link || !fsroot.ValidName(name) || sparse(header) {
			return nil, fmt.Errorf("invalid cache archive entry %q", name)
		}
		if header.Size > limit-total {
			return nil, storage.ErrCacheTooLarge
		}
		total += header.Size
		if files[name] || directories[name] {
			return nil, fmt.Errorf("conflicting cache archive entry %q", name)
		}
		files[name] = true
		names = append(names, name)
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if files[parent] {
				return nil, fmt.Errorf("conflicting cache archive entry %q", name)
			}
			directories[parent] = true
		}
	}
}

func extractArchive(ctx context.Context, dir *os.Root, source io.ReadSeeker, overwrite bool, remaining int64) error {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	archive := tar.NewReader(source)
	writeFile, writeLinks := fsroot.CreateFile, fsroot.CreateLinks
	if overwrite {
		writeFile, writeLinks = fsroot.WriteFile, fsroot.WriteLinks
	}
	var links []fsroot.Link
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeSymlink {
			links = append(links, fsroot.Link{Name: header.Name, Target: header.Linkname})
			continue
		}
		if err := writeFile(dir, header.Name, fs.FileMode(header.Mode), func(destination io.Writer) error {
			n, err := io.Copy(destination, io.LimitReader(contextReader{ctx, archive}, remaining+1))
			if remaining -= n; err == nil && remaining < 0 {
				err = storage.ErrCacheTooLarge
			}
			return err
		}); err != nil {
			return fmt.Errorf("restore cache file %q: %w", header.Name, err)
		}
	}
	if err := writeLinks(ctx, dir, links); err != nil {
		return fmt.Errorf("restore cache links: %w", err)
	}
	return nil
}

// nonEmptyWriter drops empty writes, which io.Pipe would deliver as reads
// returning no data and no error.
type nonEmptyWriter struct{ io.Writer }

func (w nonEmptyWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return w.Writer.Write(p)
}

// sparse reports PAX sparse-file records, whose holes expand to zeros far
// beyond the archived bytes.
func sparse(header *tar.Header) bool {
	for key := range header.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return true
		}
	}
	return false
}

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(p)
}
