package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
)

type componentRevision struct {
	SHA     string `json:"sha"`
	Version string `json:"version,omitempty"`
}

var (
	partialComponentVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)(?:\.(0|[1-9][0-9]*))?$`)
	fullComponentVersion    = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
)

func (resolver *HTTPSourceResolver) resolveComponentRef(ctx context.Context, origin, project, ref string) (componentRevision, error) {
	if commitSHA.MatchString(ref) {
		return componentRevision{SHA: ref}, nil
	}
	partial := partialComponentVersion.FindStringSubmatch(ref)
	exact := fullComponentVersion.MatchString(ref)
	if partial == nil && !exact && ref != "~latest" {
		sha, err := resolver.resolveRef(ctx, origin, project, ref)
		return componentRevision{SHA: sha}, err
	}
	key := "component:" + origin + "/" + project + "@" + ref
	if revision, exists := resolver.components[key]; exists {
		return revision, nil
	}
	var revision componentRevision
	if resolver.options.Offline {
		if err := resolver.readCache(key, &revision); err != nil {
			if errors.Is(err, ErrCacheMiss) && ref != "~latest" {
				// An earlier fetch might have cached a literal tag or branch.
				sha, refErr := resolver.resolveRef(ctx, origin, project, ref)
				if refErr == nil {
					return componentRevision{SHA: sha}, nil
				}
			}
			return componentRevision{}, err
		}
		if !commitSHA.MatchString(revision.SHA) || revision.Version != "" && !fullComponentVersion.MatchString(revision.Version) {
			return componentRevision{}, errors.New("invalid cached CI/CD component revision")
		}
	} else {
		if ref != "~latest" {
			sha, err := resolver.resolveRef(ctx, origin, project, ref)
			if err != nil && (exact || !errors.Is(err, ErrSourceNotFound)) {
				return componentRevision{}, err
			}
			revision.SHA = sha
		}
		if exact || revision.SHA == "" {
			resolved, err := resolver.catalogComponentVersion(ctx, origin, project, ref, revision.SHA, partial)
			if err != nil {
				return componentRevision{}, err
			}
			if resolved.SHA != "" {
				revision = resolved
			}
		}
		if revision.SHA == "" {
			return componentRevision{}, ErrSourceNotFound
		}
		if err := resolver.writeCache(key, revision); err != nil {
			return componentRevision{}, err
		}
	}
	resolver.components[key] = revision
	return revision, nil
}

const catalogVersionQuery = `query($project: ID!, $version: String, $after: String) {
  ciCatalogResource(fullPath: $project) {
    versions(name: $version, first: 100, after: $after) {
      nodes { name commit { sha } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`

func (resolver *HTTPSourceResolver) catalogComponentVersion(ctx context.Context, origin, project, ref, exactSHA string, partial []string) (componentRevision, error) {
	var revision componentRevision
	var highest [3]uint64
	variables := map[string]string{"project": project}
	if exactSHA != "" {
		variables["version"] = ref
	}
	for range 10 {
		args, err := json.Marshal(variables)
		if err != nil {
			return componentRevision{}, err
		}
		query := url.Values{"query": {catalogVersionQuery}, "variables": {string(args)}}
		data, err := resolver.get(ctx, origin+"/api/graphql?"+query.Encode(), true)
		if errors.Is(err, ErrSourceNotFound) && exactSHA != "" {
			// Servers without a Catalog API can still use a literal Git tag.
			return revision, nil
		}
		if err != nil {
			return componentRevision{}, err
		}
		var response struct {
			Errors []json.RawMessage
			Data   struct {
				Resource *struct {
					Versions struct {
						Nodes []struct {
							Name   string
							Commit struct{ SHA string }
						}
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
					}
				} `json:"ciCatalogResource"`
			}
		}
		if json.Unmarshal(data, &response) != nil {
			return componentRevision{}, errors.New("GitLab API returned invalid CI/CD Catalog versions")
		}
		if len(response.Errors) > 0 {
			return componentRevision{}, errors.New("GitLab API rejected the CI/CD Catalog query; check the instance, credentials, and Catalog API compatibility")
		}
		if response.Data.Resource == nil {
			return revision, nil
		}
		versions := response.Data.Resource.Versions
		for _, version := range versions.Nodes {
			if !commitSHA.MatchString(version.Commit.SHA) {
				continue
			}
			if exactSHA != "" {
				if version.Name == ref && version.Commit.SHA == exactSHA {
					return componentRevision{SHA: exactSHA, Version: version.Name}, nil
				}
				continue
			}
			number := fullComponentVersion.FindStringSubmatch(version.Name)
			if number == nil || number[4] != "" || partial != nil && (number[1] != partial[1] || partial[2] != "" && number[2] != partial[2]) {
				continue
			}
			var parts [3]uint64
			for i := range parts {
				parts[i], err = strconv.ParseUint(number[i+1], 10, 64)
				if err != nil {
					return componentRevision{}, errors.New("GitLab Catalog version number exceeds supported range")
				}
			}
			if revision.SHA == "" || slices.Compare(parts[:], highest[:]) > 0 {
				highest = parts
				revision = componentRevision{SHA: version.Commit.SHA, Version: version.Name}
			}
		}
		if !versions.PageInfo.HasNextPage {
			return revision, nil
		}
		cursor := versions.PageInfo.EndCursor
		if cursor == "" || cursor == variables["after"] || len(cursor) > 1024 {
			return componentRevision{}, errors.New("GitLab API returned an invalid CI/CD Catalog pagination cursor")
		}
		variables["after"] = cursor
	}
	return componentRevision{}, errors.New("GitLab CI/CD Catalog lookup exceeded ten result pages")
}
