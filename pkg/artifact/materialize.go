package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/azinke/nodra/pkg/fsroot"
)

// Materialize writes every stored file into workspace, creating parent
// directories and replacing existing files, so later artifacts overwrite
// earlier ones. Paths are resolved through os.Root and cannot escape the
// workspace. Executable files are written with mode 0755, others with 0644.
// A file whose copy fails is removed; files written earlier are kept.
func Materialize(ctx context.Context, stored Stored, workspace string) (resultErr error) {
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
	for _, file := range stored.manifest.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if file.Executable {
			mode = 0o755
		}
		name := file.Path
		if err := fsroot.WriteFile(root, name, mode, func(destination io.Writer) error {
			return stored.Copy(ctx, name, destination)
		}); err != nil {
			return fmt.Errorf("materialize artifact %q: %w", name, err)
		}
	}
	return nil
}
