package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
)

var _ engine.ArtifactReader = (*Files)(nil)

func (files *Files) ReadArtifact(ctx context.Context, job engine.JobIdentity, name string, limit int64) ([]byte, error) {
	if limit < 0 || limit > engine.MaxChildSourceBytes {
		return nil, errors.New("invalid child artifact byte limit")
	}
	stored, err := artifact.Load(ctx, files.store, files.scope, identity(job))
	if err != nil {
		return nil, err
	}
	size, exists := stored.Size(name)
	if !exists {
		return nil, fmt.Errorf("artifact file %q was not published", name)
	}
	if !stored.Downloadable(name) {
		return nil, fmt.Errorf("artifact file %q is report-only, not a downloadable child source", name)
	}
	if stored.Symlink(name) {
		return nil, fmt.Errorf("artifact file %q is a symbolic link, not a child source", name)
	}
	if size > limit {
		return nil, errors.New("child configuration artifacts exceed 8 MiB")
	}
	var data bytes.Buffer
	if err := stored.Copy(ctx, name, &data); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}
