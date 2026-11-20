package pages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/storage"
)

// Source is a content store that can list deployments.
type Source interface {
	storage.Store
	Lister
}

// refreshInterval bounds how often a Handler looks for new deployments.
const refreshInterval = time.Second

// Handler serves the active deployments of one workspace scope with GitLab
// Pages resolution rules: index.html for directories, a redirect to the
// directory when only its index exists, a .html fallback, 404.html pages,
// and precompressed .br and .gz siblings.
type Handler struct {
	store   Source
	scope   string
	base    string
	mu      sync.Mutex
	checked time.Time
	sites   map[string]*Site
	err     error
}

// NewHandler serves scope under basePath, which must be absolute.
func NewHandler(store Source, scope, basePath string) (*Handler, error) {
	if store == nil || strings.TrimSpace(scope) == "" {
		return nil, errors.New("pages handler requires a store and scope")
	}
	base, err := NormalizeBasePath(basePath)
	if err != nil {
		return nil, err
	}
	return &Handler{store: store, scope: scope, base: base}, nil
}

// NormalizeBasePath returns "/" or an absolute, clean path ending in "/".
func NormalizeBasePath(value string) (string, error) {
	if value == "" || value == "/" {
		return "/", nil
	}
	trimmed := strings.Trim(value, "/")
	if !strings.HasPrefix(value, "/") || trimmed == "" || !fs.ValidPath(trimmed) ||
		strings.ContainsAny(value, "?#\\%") {
		return "", fmt.Errorf("invalid pages base path %q", value)
	}
	return "/" + trimmed + "/", nil
}

// Deployments returns the currently served deployments.
func (handler *Handler) Deployments(ctx context.Context) ([]Deployment, error) {
	sites, err := handler.load(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]Deployment, 0, len(sites))
	for _, site := range sites {
		result = append(result, site.Deployment)
	}
	sortDeployments(result)
	return result, nil
}

func sortDeployments(deployments []Deployment) {
	sort.Slice(deployments, func(i, j int) bool { return deployments[i].PathPrefix < deployments[j].PathPrefix })
}

func (handler *Handler) load(ctx context.Context) (map[string]*Site, error) {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	now := clock(handler.store)
	if !handler.checked.IsZero() && now.Sub(handler.checked) >= 0 && now.Sub(handler.checked) < refreshInterval {
		return handler.sites, handler.err
	}
	handler.checked = now
	deployments, err := List(handler.store, handler.scope, now)
	if err != nil {
		// Keep serving cached sites, but never past their expiry. Returned
		// maps are read without the lock, so the cache is replaced, not changed.
		cached := make(map[string]*Site, len(handler.sites))
		for prefix, site := range handler.sites {
			if site.Deployment.Expires.IsZero() || now.Before(site.Deployment.Expires) {
				cached[prefix] = site
			}
		}
		handler.sites, handler.err = cached, err
		return cached, err
	}
	sites := make(map[string]*Site, len(deployments))
	var openErr error
	for _, deployment := range deployments {
		if old := handler.sites[deployment.PathPrefix]; old != nil && old.Deployment.ID == deployment.ID {
			sites[deployment.PathPrefix] = old
			continue
		}
		// An unreadable deployment is left out rather than falling back to
		// the one it replaced.
		site, err := Open(ctx, handler.store, deployment)
		if err != nil && ctx.Err() != nil {
			// A canceled request must not change what other clients see.
			handler.checked = time.Time{}
			return handler.sites, err
		}
		if err != nil {
			openErr = errors.Join(openErr, fmt.Errorf("open pages deployment %s: %w", deployment.ID, err))
			continue
		}
		sites[deployment.PathPrefix] = site
	}
	handler.sites, handler.err = sites, openErr
	return sites, openErr
}

func (handler *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	requestPath := r.URL.Path
	if handler.base != "/" && requestPath == strings.TrimSuffix(handler.base, "/") {
		redirect(w, r, handler.base)
		return
	}
	if !strings.HasPrefix(requestPath, handler.base) {
		http.NotFound(w, r)
		return
	}
	rest := requestPath[len(handler.base):]
	directory := rest == "" || strings.HasSuffix(rest, "/")
	name := strings.TrimSuffix(rest, "/")
	if name != "" && !fs.ValidPath(name) {
		http.NotFound(w, r)
		return
	}
	sites, err := handler.load(r.Context())
	if err != nil && sites == nil {
		http.Error(w, "pages deployments are unavailable", http.StatusServiceUnavailable)
		return
	}
	main := sites[""]
	site, sub := main, name
	if name != "" {
		first, remainder, nested := strings.Cut(name, "/")
		if prefixed := sites[first]; prefixed != nil && first != "" {
			if !nested && !directory {
				redirect(w, r, requestPath+"/")
				return
			}
			site, sub = prefixed, remainder
		}
	}
	if site == nil {
		http.Error(w, "no Pages deployment", http.StatusNotFound)
		return
	}
	file, redirectToDirectory := resolve(site, sub, directory)
	if redirectToDirectory {
		redirect(w, r, requestPath+"/")
		return
	}
	if file != "" {
		serveFile(w, r, site, file, http.StatusOK)
		return
	}
	for _, candidate := range []*Site{site, main} {
		if candidate != nil && candidate.Has("404.html") {
			serveFile(w, r, candidate, "404.html", http.StatusNotFound)
			return
		}
	}
	http.NotFound(w, r)
}

func resolve(site *Site, name string, directory bool) (file string, redirectToDirectory bool) {
	if directory || name == "" {
		index := path.Join(name, "index.html")
		if site.Has(index) {
			return index, false
		}
		return "", false
	}
	switch {
	case site.Has(name):
		return name, false
	case site.dirs[name]:
		return "", true
	case site.Has(name + ".html"):
		return name + ".html", false
	}
	return "", false
}

func redirect(w http.ResponseWriter, r *http.Request, location string) {
	if r.URL.RawQuery != "" {
		location += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, location, http.StatusFound)
}

func serveFile(w http.ResponseWriter, r *http.Request, site *Site, name string, status int) {
	stored, encoding := name, ""
	for _, candidate := range []struct{ token, suffix string }{{"br", ".br"}, {"gzip", ".gz"}} {
		if site.Has(name+candidate.suffix) && accepts(r.Header.Get("Accept-Encoding"), candidate.token) {
			stored, encoding = name+candidate.suffix, candidate.token
			break
		}
	}
	data, err := site.Read(stored)
	if err != nil {
		http.Error(w, "pages file is unavailable", http.StatusInternalServerError)
		return
	}
	header := w.Header()
	if site.Has(name+".br") || site.Has(name+".gz") {
		header.Add("Vary", "Accept-Encoding")
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = http.DetectContentType(data)
		if encoding != "" {
			contentType = "application/octet-stream"
		}
	}
	header.Set("Content-Type", contentType)
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	if status != http.StatusOK {
		header.Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
		return
	}
	http.ServeContent(w, r, "", site.Deployment.Created, bytes.NewReader(data))
}

// accepts reports whether an Accept-Encoding header allows token.
func accepts(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), token) {
			continue
		}
		for _, param := range strings.Split(params, ";") {
			key, value, _ := strings.Cut(strings.TrimSpace(param), "=")
			if strings.EqualFold(strings.TrimSpace(key), "q") {
				if quality, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && quality == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}
