package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/azinke/nodra/pkg/frontend/gitlab"
)

// mappedWorkspaceDigests covers source files of explicitly trusted project
// checkouts, including uncommitted changes not represented in Git metadata or
// the compiled CI configuration. Directory identity is part of the digest.
func mappedWorkspaceDigests(ctx context.Context, projects map[string]gitlab.ProjectWorkspace, storageRoot, scratch, poolRoot string) (map[string]string, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	sort.Strings(names)
	byDirectory := make(map[string]string)
	result := make(map[string]string, len(projects))
	for _, name := range names {
		project := projects[name]
		directory := project.Directory
		digest, ok := byDirectory[directory]
		if !ok {
			content, err := workspaceDigest(ctx, directory, storageRoot, scratch, poolRoot)
			if err != nil {
				return nil, fmt.Errorf("fingerprint mapped project %q: %w", name, err)
			}
			identity := directory
			if project.Origin != "" {
				identity = project.Origin + "@" + project.Commit
			}
			sum := sha256.Sum256([]byte(identity + "\x00" + content))
			digest = hex.EncodeToString(sum[:])
			byDirectory[directory] = digest
		}
		result[name] = digest
	}
	return result, nil
}
