package workflow

import (
	"errors"
	"strings"

	"github.com/azinke/nodra/pkg/pathglob"
)

// ChildSource identifies a deferred workflow supplied by the controller's
// loader. Artifacts name the exact published files needed to compile it.
type ChildSource struct {
	Identity  string           `json:"identity"`
	Artifacts []SourceArtifact `json:"artifacts"`
}

type SourceArtifact struct {
	JobID string `json:"job"`
	Path  string `json:"path"`
}

func (source ChildSource) Validate() error {
	if strings.TrimSpace(source.Identity) == "" || len(source.Identity) > 4096 || strings.ContainsRune(source.Identity, 0) {
		return errors.New("child source requires a bounded, NUL-free identity")
	}
	if len(source.Artifacts) == 0 || len(source.Artifacts) > 100 {
		return errors.New("child source requires between 1 and 100 artifact files")
	}
	for _, file := range source.Artifacts {
		if file.JobID == "" || len(file.JobID) > 255 || strings.ContainsRune(file.JobID, 0) {
			return errors.New("child source requires a valid artifact producer")
		}
		if err := pathglob.Validate(file.Path); err != nil {
			return err
		}
		if strings.ContainsAny(file.Path, "*?[{") || strings.HasPrefix(file.Path, "/") || strings.HasSuffix(file.Path, "/") {
			return errors.New("child source artifact must name an exact workspace-relative file")
		}
	}
	return nil
}
