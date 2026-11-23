package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const repositoryTreePageSize = 100

func (resolver *HTTPSourceResolver) ResolveRepositoryTree(ctx context.Context, source RepositoryContext) (RepositoryTree, error) {
	return resolver.resolveRepositoryTree(ctx, source, resolver.options.Offline)
}

func (resolver *HTTPSourceResolver) ResolveCachedRepositoryTree(ctx context.Context, source RepositoryContext) (RepositoryTree, error) {
	return resolver.resolveRepositoryTree(ctx, source, true)
}

func (resolver *HTTPSourceResolver) resolveRepositoryTree(ctx context.Context, source RepositoryContext, offline bool) (RepositoryTree, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return RepositoryTree{}, err
	}
	host := source.Host
	if host == "" {
		host = resolver.endpoint.Host
	}
	scheme := "https"
	if strings.EqualFold(host, resolver.endpoint.Host) {
		scheme = resolver.endpoint.Scheme
	}
	origin, err := resolver.checkedURL(scheme + "://" + host)
	if err != nil {
		return RepositoryTree{}, err
	}
	if origin.Path != "" || !validProjectPath(source.Project) {
		return RepositoryTree{}, errors.New("repository tree requires a trusted host and full GitLab project path")
	}
	ref := source.Ref
	if ref == "" {
		ref = "HEAD"
	}
	if !validProjectRef(ref) {
		return RepositoryTree{}, errors.New("repository tree requires a valid GitLab ref")
	}
	revisionResolver := resolver
	if offline && !resolver.options.Offline {
		options := resolver.options
		options.Offline = true
		// An explicit cache-only lookup must never use a transport, even
		// through a caller whose resolver supports online requests.
		revisionResolver = &HTTPSourceResolver{
			endpoint: resolver.endpoint, trusted: resolver.trusted, options: options,
			refs: make(map[string]string),
		}
	}
	sha, err := revisionResolver.resolveRef(ctx, origin.String(), source.Project, ref)
	if err != nil {
		return RepositoryTree{}, err
	}
	identity := RepositoryContext{Host: origin.Host, Project: source.Project, Ref: sha}
	key := "repository-tree:" + origin.String() + "/" + identity.Project + "@" + sha
	var tree RepositoryTree
	if err := revisionResolver.readCache(key, &tree); err == nil {
		if tree.Repository != identity {
			return RepositoryTree{}, errors.New("cached repository tree identity does not match the requested GitLab commit")
		}
		return tree, tree.check(identity.Project)
	} else if offline || !errors.Is(err, ErrCacheMiss) {
		return RepositoryTree{}, err
	}
	tree = RepositoryTree{Repository: identity}
	address, err := url.Parse(origin.String() + "/api/v4/projects/" + url.PathEscape(identity.Project) + "/repository/tree")
	if err != nil {
		return RepositoryTree{}, errors.New("invalid GitLab repository tree URL")
	}
	query := url.Values{"ref": {identity.Ref}, "recursive": {"true"}, "per_page": {strconv.Itoa(repositoryTreePageSize)}, "pagination": {"keyset"}}
	const maxPages = maxTreeEntries/repositoryTreePageSize + 1
	totalBytes := 0
	seen := make(map[string]bool)
	seenTokens := make(map[string]bool)
	for page := range maxPages {
		address.RawQuery = query.Encode()
		data, headers, err := resolver.getWithHeaders(ctx, address.String(), true)
		if err != nil {
			return RepositoryTree{}, err
		}
		var entries []struct {
			Path string `json:"path"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &entries); err != nil || entries == nil || len(entries) > repositoryTreePageSize {
			return RepositoryTree{}, errors.New("GitLab returned an invalid repository tree page")
		}
		if len(tree.Entries)+len(entries) > maxTreeEntries {
			return RepositoryTree{}, fmt.Errorf("GitLab repository tree exceeds %d entries", maxTreeEntries)
		}
		for _, entry := range entries {
			totalBytes += len(entry.Path)
			if totalBytes > maxTreePathBytes || !validTreePath(entry.Path) || seen[entry.Path] {
				return RepositoryTree{}, errors.New("GitLab repository tree path is invalid, duplicated, or exceeds the size budget")
			}
			seen[entry.Path] = true
			switch entry.Type {
			case "blob", "tree", "commit":
			default:
				return RepositoryTree{}, errors.New("GitLab returned an invalid repository tree entry type")
			}
			tree.Entries = append(tree.Entries, RepositoryTreeEntry{Path: entry.Path, Directory: entry.Type == "tree"})
		}
		token, err := nextRepositoryTreeToken(address, headers)
		if err != nil {
			return RepositoryTree{}, err
		}
		if token == "" {
			break
		}
		if len(entries) == 0 || seenTokens[token] {
			return RepositoryTree{}, errors.New("GitLab repository tree pagination did not advance")
		}
		if page == maxPages-1 {
			return RepositoryTree{}, errors.New("GitLab repository tree exceeds its pagination budget")
		}
		seenTokens[token] = true
		query.Set("page_token", token)
	}
	if err := tree.check(identity.Project); err != nil {
		return RepositoryTree{}, err
	}
	if err := resolver.writeCache(key, tree); err != nil {
		return RepositoryTree{}, err
	}
	return tree, nil
}

// Extract only the opaque token. Other parameters in the link cannot change
// the request's trust origin, endpoint, pinned commit, or page size.
func nextRepositoryTreeToken(request *url.URL, headers http.Header) (string, error) {
	for _, value := range headers.Values("Link") {
		for link := range strings.SplitSeq(value, ",") {
			address, attributes, ok := strings.Cut(strings.TrimSpace(link), ">")
			if !ok || !strings.HasPrefix(address, "<") || !strings.Contains(attributes, `rel="next"`) {
				continue
			}
			next, err := request.Parse(address[1:])
			if err != nil || next.Scheme != request.Scheme || !strings.EqualFold(next.Host, request.Host) ||
				next.Path != request.Path || next.User != nil || next.Fragment != "" {
				return "", errors.New("GitLab returned an invalid repository tree pagination link")
			}
			token := next.Query().Get("page_token")
			if len(token) == 0 || len(token) > 4096 || strings.ContainsAny(token, "\x00\r\n") {
				return "", errors.New("GitLab returned an invalid repository tree pagination token")
			}
			return token, nil
		}
	}
	return "", nil
}
