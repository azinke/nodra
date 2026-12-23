package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/azinke/nodra/pkg/fsroot"
)

// Materialize writes downloadable stored files into workspace, creating parent
// directories and replacing existing files, so later artifacts overwrite
// earlier ones. Paths are resolved through os.Root and cannot escape the
// workspace. Executable files are written with mode 0755, others with 0644.
// Symbolic links are written after every file. A file whose copy fails is
// removed; files written earlier are kept.
func Materialize(ctx context.Context, stored Stored, workspace string) (resultErr error) {
	return materialize(ctx, stored, workspace, true, true)
}

// Extract writes stored artifacts into an existing directory. Unless overwrite
// is true, existing destinations are rejected before any files are written.
// Files written before a copy error are kept, but the failing file is removed.
func Extract(ctx context.Context, stored Stored, destination string, overwrite bool) error {
	return materialize(ctx, stored, destination, overwrite, false)
}

func materialize(ctx context.Context, stored Stored, workspace string, overwrite, downloadableOnly bool) (resultErr error) {
	if ctx == nil || stored.store == nil || workspace == "" {
		return errors.New("artifact materialization requires context, stored artifacts and workspace")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return fmt.Errorf("open artifact destination: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	if !overwrite {
		for _, file := range stored.manifest.Files {
			if downloadableOnly && file.ReportOnly {
				continue
			}
			if _, err := root.Lstat(filepath.FromSlash(file.Path)); err == nil {
				return fmt.Errorf("artifact %q already exists: %w", file.Path, fs.ErrExist)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("inspect artifact destination %q: %w", file.Path, err)
			}
		}
	}
	writeFile, writeLinks := fsroot.CreateFile, fsroot.CreateLinks
	if overwrite {
		writeFile, writeLinks = fsroot.WriteFile, fsroot.WriteLinks
	}
	var links []fsroot.Link
	for _, file := range stored.manifest.Files {
		if !file.Symlink || downloadableOnly && file.ReportOnly {
			continue
		}
		target, err := linkTarget(ctx, stored, file.Path)
		if err != nil {
			return fmt.Errorf("read artifact link %q: %w", file.Path, err)
		}
		links = append(links, fsroot.Link{Name: file.Path, Target: target})
	}
	for _, file := range stored.manifest.Files {
		if file.Symlink || downloadableOnly && file.ReportOnly {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if file.Executable {
			mode = 0o755
		}
		name := file.Path
		if err := writeFile(root, name, mode, func(destination io.Writer) error {
			return stored.Copy(ctx, name, destination)
		}); err != nil {
			return fmt.Errorf("materialize artifact %q: %w", name, err)
		}
	}
	if err := writeLinks(ctx, root, links); err != nil {
		return fmt.Errorf("materialize artifact links: %w", err)
	}
	return nil
}
