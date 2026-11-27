package gitlab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

var ErrSourceNotFound = errors.New("remote configuration source not found")
var ErrCacheMiss = errors.New("remote configuration offline cache miss")

// RemoteOptions opts into trusted configuration transport. Tokens are keyed by
// exact host (including port), never forwarded on redirects or stored in cache.
type RemoteOptions struct {
	Endpoint     string
	TrustedHosts []string
	Tokens       map[string]string
	// TokenProvider resolves an API credential only when a trusted host is
	// requested. Explicit Tokens take precedence.
	TokenProvider     func(context.Context, string) (string, error)
	CacheDir          string
	Offline           bool
	AllowHTTPForTests bool
	TemplateRef       string
	Timeout           time.Duration
}

type HTTPSourceResolver struct {
	endpoint   *url.URL
	trusted    map[string]bool
	tokens     map[string]string
	options    RemoteOptions
	client     *http.Client
	refs       map[string]string
	components map[string]componentRevision
	mu         sync.Mutex
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func NewHTTPSourceResolver(options RemoteOptions) (*HTTPSourceResolver, error) {
	if options.Endpoint == "" {
		options.Endpoint = "https://gitlab.com"
	}
	endpoint, err := url.Parse(options.Endpoint)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("GitLab endpoint must be an origin URL without credentials")
	}
	if endpoint.Scheme != "https" && !(options.AllowHTTPForTests && endpoint.Scheme == "http") {
		return nil, errors.New("GitLab endpoint must use HTTPS")
	}
	endpoint.Host = strings.ToLower(endpoint.Host)
	trusted := make(map[string]bool)
	for _, host := range options.TrustedHosts {
		if host == "" || strings.ContainsAny(host, "/@?#") || strings.Contains(host, "://") {
			return nil, errors.New("trusted hosts must be exact host names, optionally with a port")
		}
		trusted[strings.ToLower(host)] = true
	}
	tokens := make(map[string]string)
	for host, token := range options.Tokens {
		if !trusted[strings.ToLower(host)] {
			return nil, errors.New("token host must be explicitly trusted")
		}
		tokens[strings.ToLower(host)] = token
	}
	timeout := options.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	if timeout <= 0 || timeout > time.Minute {
		return nil, errors.New("remote timeout must be greater than zero and at most one minute")
	}
	if options.TemplateRef != "" && !commitSHA.MatchString(options.TemplateRef) {
		return nil, errors.New("GitLab template ref must be a pinned 40-character commit SHA")
	}
	// Do not retain the caller's mutable token map.
	options.Tokens = nil
	resolver := &HTTPSourceResolver{
		endpoint: endpoint, trusted: trusted, tokens: tokens, options: options,
		client: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		refs: make(map[string]string), components: make(map[string]componentRevision),
	}
	// An existing cache is validated eagerly, but it is only created on first
	// write so purely local workflows never need a writable source cache.
	if options.CacheDir != "" {
		if _, err := os.Lstat(options.CacheDir); !errors.Is(err, os.ErrNotExist) {
			root, err := resolver.openCache()
			if err != nil {
				return nil, err
			}
			root.Close()
		}
	}
	return resolver, nil
}

func sourceDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// NewSession shares immutable transport policy but starts a fresh ref snapshot.
func (resolver *HTTPSourceResolver) NewSession() SourceResolver {
	return &HTTPSourceResolver{
		endpoint: resolver.endpoint, trusted: resolver.trusted, tokens: resolver.tokens,
		options: resolver.options, client: resolver.client, refs: make(map[string]string), components: make(map[string]componentRevision),
	}
}

func (resolver *HTTPSourceResolver) checkedURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalidConfig(errors.New("remote source URL must be an absolute URL without credentials, query, or fragment"))
	}
	if u.Scheme != "https" && !(resolver.options.AllowHTTPForTests && u.Scheme == "http") {
		return nil, invalidConfig(errors.New("remote source URL must use HTTPS"))
	}
	u.Host = strings.ToLower(u.Host)
	if !resolver.trusted[u.Host] {
		return nil, invalidConfig(errors.New("remote source host is not explicitly trusted"))
	}
	return u, nil
}

func (resolver *HTTPSourceResolver) Resolve(ctx context.Context, request SourceRequest) (ResolvedSource, error) {
	resolver.mu.Lock()
	defer resolver.mu.Unlock()
	if request.Offline && !resolver.options.Offline {
		options := resolver.options
		options.Offline = true
		cached := &HTTPSourceResolver{
			endpoint: resolver.endpoint, trusted: resolver.trusted, tokens: resolver.tokens,
			options: options, client: resolver.client, refs: resolver.refs, components: resolver.components,
		}
		return cached.Resolve(ctx, request)
	}
	if err := ctx.Err(); err != nil {
		return ResolvedSource{}, err
	}
	var result ResolvedSource
	var cacheIdentity string
	var componentVersion string
	if request.Template != "" {
		if request.URL != "" || request.Project != "" || resolver.options.TemplateRef == "" {
			return result, invalidConfig(errors.New("include:template requires a configured pinned GitLab template ref"))
		}
		request.Project, request.Ref = "gitlab-org/gitlab", resolver.options.TemplateRef
		request.File = "lib/gitlab/ci/templates/" + request.Template
		request.Template = ""
	}
	if request.URL != "" {
		if request.Project != "" || request.File != "" || request.Ref != "" || request.Host != "" {
			return result, invalidConfig(errors.New("remote URL cannot also specify repository fields"))
		}
		u, err := resolver.checkedURL(request.URL)
		if err != nil {
			return result, err
		}
		identity := u.String()
		cacheIdentity = identity
		if resolver.options.Offline {
			return resolver.readSourceCache(identity)
		}
		data, err := resolver.get(ctx, identity, false)
		if err != nil {
			return result, err
		}
		digest := sourceDigest(data)
		result = ResolvedSource{Identity: identity + "#sha256=" + digest, Data: data, Digest: digest}
	} else {
		host := request.Host
		if host == "" {
			host = resolver.endpoint.Host
		}
		scheme := "https"
		if strings.EqualFold(host, resolver.endpoint.Host) {
			scheme = resolver.endpoint.Scheme
		}
		origin, err := resolver.checkedURL(scheme + "://" + host)
		if err != nil {
			return result, err
		}
		if !validRepositoryPath(request.Project) || strings.ContainsAny(request.Project, "@:#?%") || !validRepositoryPath(strings.TrimPrefix(request.File, "/")) {
			return result, invalidConfig(errors.New("project and file must be literal confined repository paths"))
		}
		request.File = strings.TrimPrefix(request.File, "/")
		ref := request.Ref
		if ref == "" {
			ref = "HEAD"
		}
		var revision componentRevision
		if request.Component != "" {
			revision, err = resolver.resolveComponentRef(ctx, origin.String(), request.Project, ref)
		} else {
			revision.SHA, err = resolver.resolveRef(ctx, origin.String(), request.Project, ref)
		}
		if err != nil {
			return result, err
		}
		sha := revision.SHA
		componentVersion = revision.Version
		identity := "gitlab+" + origin.String() + "/" + request.Project + "@" + sha + "/" + request.File
		cacheIdentity = identity
		if found, err := resolver.readSourceCache(identity); err == nil {
			found.ComponentVersion = revision.Version
			return found, nil
		} else if resolver.options.Offline || !errors.Is(err, ErrCacheMiss) {
			return result, err
		}
		api := origin.String() + "/api/v4/projects/" + url.PathEscape(request.Project) + "/repository/files/" + url.PathEscape(request.File) + "/raw?ref=" + sha
		data, err := resolver.get(ctx, api, true)
		if err != nil {
			return result, err
		}
		result = ResolvedSource{Identity: identity, Data: data, Digest: sourceDigest(data),
			Repository: &RepositoryContext{Host: origin.Host, Project: request.Project, Ref: sha}}
	}
	if err := resolver.writeCache("source:"+cacheIdentity, result); err != nil {
		return ResolvedSource{}, err
	}
	result.ComponentVersion = componentVersion
	return result, nil
}

func (resolver *HTTPSourceResolver) ResolveCached(ctx context.Context, request SourceRequest) (ResolvedSource, error) {
	request.Offline = true
	return resolver.Resolve(ctx, request)
}

func validRepositoryPath(value string) bool {
	return value != "" && value != "." && path.Clean(value) == value && !strings.HasPrefix(value, "/") &&
		!strings.HasPrefix(value, "../") && !strings.ContainsAny(value, "\\*?[{") && !strings.ContainsRune(value, 0)
}

func (resolver *HTTPSourceResolver) resolveRef(ctx context.Context, origin, project, ref string) (string, error) {
	if commitSHA.MatchString(ref) {
		return ref, nil
	}
	key := "ref:" + origin + "/" + project + "@" + ref
	if sha := resolver.refs[key]; sha != "" {
		return sha, nil
	}
	var sha string
	if resolver.options.Offline {
		if err := resolver.readCache(key, &sha); err != nil {
			return "", err
		}
		if !commitSHA.MatchString(sha) {
			return "", errors.New("invalid cached GitLab commit identity")
		}
		resolver.refs[key] = sha
		return sha, nil
	}
	data, err := resolver.get(ctx, origin+"/api/v4/projects/"+url.PathEscape(project)+"/repository/commits/"+url.PathEscape(ref), true)
	if err != nil {
		return "", err
	}
	var commit struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(data, &commit) != nil || !commitSHA.MatchString(commit.ID) {
		return "", errors.New("GitLab API returned an invalid commit identity")
	}
	if err := resolver.writeCache(key, commit.ID); err != nil {
		return "", err
	}
	resolver.refs[key] = commit.ID
	return commit.ID, nil
}

// apiToken returns the explicit token for host, otherwise the lazily resolved
// mapped credential. Hosts must be trusted before any credential is resolved.
func (resolver *HTTPSourceResolver) apiToken(ctx context.Context, host string) (string, error) {
	host = strings.ToLower(host)
	token := resolver.tokens[host]
	if token == "" && resolver.options.TokenProvider != nil {
		if !resolver.trusted[host] {
			return "", invalidConfig(errors.New("remote source host is not explicitly trusted"))
		}
		return resolver.options.TokenProvider(ctx, host)
	}
	return token, nil
}

func (resolver *HTTPSourceResolver) get(ctx context.Context, address string, api bool) ([]byte, error) {
	data, _, err := resolver.getWithHeaders(ctx, address, api)
	return data, err
}

func (resolver *HTTPSourceResolver) getWithHeaders(ctx context.Context, address string, api bool) ([]byte, http.Header, error) {
	if resolver.options.Offline {
		return nil, nil, ErrCacheMiss
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, errors.New("invalid remote configuration request")
	}
	if api {
		token, err := resolver.apiToken(ctx, request.URL.Host)
		if err != nil {
			return nil, nil, err
		}
		if token != "" {
			request.Header.Set("PRIVATE-TOKEN", token)
		}
	}
	response, err := resolver.client.Do(request)
	if err != nil {
		// Avoid echoing transport errors containing credential-bearing URLs.
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, errors.New("remote configuration HTTP request failed")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, nil, ErrSourceNotFound
	}
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("remote configuration HTTP status %d (redirects are not followed)", response.StatusCode)
	}
	limit := int64(MaxSourceBytes)
	if api && strings.Contains(request.URL.Path, "/repository/commits/") {
		limit = 64 << 10
	}
	if api && strings.HasSuffix(request.URL.Path, "/repository/tree") {
		limit = 2 << 20
	}
	if request.URL.Path == "/api/graphql" {
		limit = 1 << 20
	}
	if response.ContentLength > limit {
		return nil, nil, invalidConfig(errors.New("remote configuration exceeds response size budget"))
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, nil, errors.New("read remote configuration response failed")
	}
	if int64(len(data)) > limit {
		return nil, nil, invalidConfig(errors.New("remote configuration exceeds response size budget"))
	}
	return data, response.Header, nil
}
