package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/azinke/nodra/internal/privatefs"
)

const maxCacheBytes = MaxSourceBytes*2 + 4096

var cacheSequence atomic.Uint64

func (resolver *HTTPSourceResolver) openCache() (*os.Root, error) {
	directory := resolver.options.CacheDir
	if directory == "" {
		return nil, ErrCacheMiss
	}
	if !resolver.options.Offline {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, fmt.Errorf("create remote configuration cache: %w", err)
		}
	}
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrCacheMiss
	}
	if err != nil {
		return nil, fmt.Errorf("inspect remote configuration cache: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("remote configuration cache must be a private directory, not a symlink")
	}
	directoryFile, err := os.Open(directory)
	if err != nil {
		return nil, err
	}
	defer directoryFile.Close()
	if err := privatefs.Check(directoryFile, true); err != nil {
		return nil, fmt.Errorf("remote configuration cache directory: %w", err)
	}
	return os.OpenRoot(directory)
}

func (resolver *HTTPSourceResolver) readCache(key string, target any) error {
	if resolver.options.CacheDir == "" {
		return ErrCacheMiss
	}
	root, err := resolver.openCache()
	if err != nil {
		return err
	}
	defer root.Close()
	name := sourceDigest([]byte(key)) + ".json"
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return ErrCacheMiss
	}
	if err != nil {
		return fmt.Errorf("inspect remote configuration cache entry: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxCacheBytes {
		return errors.New("remote configuration cache entry is not a bounded private regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := privatefs.Check(file, false); err != nil {
		return fmt.Errorf("remote configuration cache entry: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCacheBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxCacheBytes || json.Unmarshal(data, target) != nil {
		return errors.New("invalid remote configuration cache entry")
	}
	return nil
}

func (resolver *HTTPSourceResolver) writeCache(key string, value any) error {
	if resolver.options.CacheDir == "" || resolver.options.Offline {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil || len(data) > maxCacheBytes {
		return errors.New("remote configuration cache entry exceeds size limit")
	}
	root, err := resolver.openCache()
	if err != nil {
		return err
	}
	defer root.Close()
	name := sourceDigest([]byte(key)) + ".json"
	// A unique private staging file is atomically renamed within the confined root.
	var staging string
	var file *os.File
	for attempt := 0; attempt < 10; attempt++ {
		staging = fmt.Sprintf(".%s.%d.%d", name, os.Getpid(), cacheSequence.Add(1))
		file, err = root.OpenFile(staging, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if !errors.Is(err, os.ErrExist) {
			break
		}
	}
	if err != nil {
		return err
	}
	defer root.Remove(staging)
	if err := privatefs.Check(file, false); err != nil {
		file.Close()
		return fmt.Errorf("remote configuration cache staging file: %w", err)
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	directory, err := filepath.Abs(resolver.options.CacheDir)
	if err != nil {
		return err
	}
	expected, err := root.Stat(".")
	if err != nil {
		return err
	}
	actual, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !actual.IsDir() || !os.SameFile(expected, actual) {
		return errors.New("remote configuration cache directory changed during write")
	}
	// Go 1.24 lacks Root.Rename. Both basenames are generated here, and the
	// private destination directory still matches the confined open root.
	return os.Rename(filepath.Join(directory, staging), filepath.Join(directory, name))
}

func (resolver *HTTPSourceResolver) readSourceCache(identity string) (ResolvedSource, error) {
	var source ResolvedSource
	if err := resolver.readCache("source:"+identity, &source); err != nil {
		return source, err
	}
	expectedIdentity := identity
	if !strings.HasPrefix(identity, "gitlab+") {
		expectedIdentity += "#sha256=" + source.Digest
		if source.Repository != nil {
			return ResolvedSource{}, errors.New("generic URL cache entry cannot have a repository context")
		}
	}
	if source.Identity != expectedIdentity || source.Digest != sourceDigest(source.Data) || len(source.Data) > MaxSourceBytes {
		return ResolvedSource{}, errors.New("remote configuration cache source identity or digest mismatch")
	}
	if source.Repository != nil && (!commitSHA.MatchString(source.Repository.Ref) ||
		!validRepositoryPath(source.Repository.Project) || !resolver.trusted[source.Repository.Host]) {
		return ResolvedSource{}, errors.New("invalid cached repository context")
	}
	if source.Repository != nil {
		scheme := "https"
		if source.Repository.Host == resolver.endpoint.Host {
			scheme = resolver.endpoint.Scheme
		}
		prefix := "gitlab+" + scheme + "://" + source.Repository.Host + "/" + source.Repository.Project + "@" + source.Repository.Ref + "/"
		if !strings.HasPrefix(identity, prefix) || !validRepositoryPath(strings.TrimPrefix(identity, prefix)) {
			return ResolvedSource{}, errors.New("cached repository context does not match source identity")
		}
	}
	return source, nil
}
