package storage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// MaxCacheBytes limits each cache blob both on publication and replay,
	// unless the cache has its own limit; see NewCacheWithLimit.
	MaxCacheBytes = 1 << 30
	// MaxCacheBytesCeiling is the largest supported cache blob limit.
	MaxCacheBytesCeiling = 4 << 30
	cacheKind            = "cache"
	maxCacheScope        = 4096
	maxCacheKey          = 4096
	cacheDomain          = "nodra-cache-v1\x00"
)

var (
	ErrCacheTooLarge       = errors.New("cache blob exceeds size limit")
	ErrCacheExpiryMismatch = errors.New("cache expiry differs from retained record")
	ErrCacheExpired        = ErrExpired
)

// Cache is a byte-stream cache backed by Store. A stable, trusted tenant or
// project scope is required on every operation; scope is not authorization.
// The store must satisfy Store's atomic publication and update contracts. Each
// publication stores the original payload bytes, shared with every other kind.
type Cache struct {
	store    ExpiringStore
	maxBytes int64
}

// NewCache returns a cache limited to MaxCacheBytes per blob.
func NewCache(store ExpiringStore) (*Cache, error) {
	return NewCacheWithLimit(store, MaxCacheBytes)
}

// NewCacheWithLimit returns a cache using maxBytes as its blob size limit. A
// larger blob saved under another limit cannot be restored.
func NewCacheWithLimit(store ExpiringStore, maxBytes int64) (*Cache, error) {
	if store == nil {
		return nil, errors.New("cache requires a store")
	}
	if maxBytes < 1 || maxBytes > MaxCacheBytesCeiling {
		return nil, fmt.Errorf("cache size limit must be between 1 and %d bytes", int64(MaxCacheBytesCeiling))
	}
	return &Cache{store: store, maxBytes: maxBytes}, nil
}

// MaxBytes returns the blob size limit.
func (c *Cache) MaxBytes() int64 { return c.maxBytes }

func cacheID(scope, key string) (string, error) {
	if len(scope) == 0 || len(scope) > maxCacheScope || len(key) == 0 || len(key) > maxCacheKey {
		return "", errors.New("cache scope and key must be nonempty and within size limits")
	}
	hash := sha256.New()
	_, _ = io.WriteString(hash, cacheDomain)
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(scope)))
	_, _ = hash.Write(length[:])
	_, _ = io.WriteString(hash, scope)
	binary.BigEndian.PutUint64(length[:], uint64(len(key)))
	_, _ = hash.Write(length[:])
	_, _ = io.WriteString(hash, key)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func validCacheRecord(record Record, id string) bool {
	if record.Version != 1 || record.Kind != cacheKind || record.ID != id ||
		record.Created.IsZero() || record.Expires.IsZero() || !record.Expires.After(record.Created) ||
		len(record.Metadata) != 0 || len(record.Blob) != sha256.Size*2 {
		return false
	}
	for _, c := range record.Blob {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Publish creates or atomically replaces a scoped cache blob. Expiry must be
// explicit and in the future. Updating a live record requires the same expiry;
// an expired record may be replaced with a new expiry. Competing publishers
// can return ErrConflict and must retry with a fresh source.
func (c *Cache) Publish(ctx context.Context, scope, key string, expires time.Time, source io.Reader) error {
	if c == nil || c.store == nil || ctx == nil || source == nil {
		return errors.New("cache publication requires context, store and source")
	}
	id, err := cacheID(scope, key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := c.store.Now().UTC()
	if expires.IsZero() || !expires.After(now) {
		return errors.New("cache expiry must be in the future")
	}
	expires = expires.UTC()
	// A zero lookup time includes expired records for conditional replacement.
	record, err := c.store.Lookup(cacheKind, id, time.Time{})
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil {
		if !validCacheRecord(record, id) {
			return errors.New("invalid cache record")
		}
		if now.Before(record.Expires) && !record.Expires.Equal(expires) {
			return ErrCacheExpiryMismatch
		}
	}
	reader := &cacheReader{ctx: ctx, source: source, remaining: c.maxBytes}
	switch {
	case errors.Is(err, ErrNotFound):
		_, err = Publish(c.store, Record{Version: 1, Kind: cacheKind, ID: id, Created: now, Expires: expires}, reader)
		return err
	case !now.Before(record.Expires):
		_, err = c.store.ReplaceExpired(record, expires, reader)
		return err
	default:
		_, err = c.store.Update(record, reader)
		return err
	}
}

// Expiry returns the expiry of a live scoped cache record so callers can
// republish it with the same expiry. ErrNotFound indicates a miss.
func (c *Cache) Expiry(ctx context.Context, scope, key string) (time.Time, error) {
	if c == nil || c.store == nil || ctx == nil {
		return time.Time{}, errors.New("cache expiry lookup requires context and store")
	}
	id, err := cacheID(scope, key)
	if err != nil {
		return time.Time{}, err
	}
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	record, err := c.store.Lookup(cacheKind, id, c.store.Now())
	if err != nil {
		return time.Time{}, err
	}
	if !validCacheRecord(record, id) {
		return time.Time{}, errors.New("invalid cache record")
	}
	return record.Expires, nil
}

// Remove deletes an exact scoped cache entry and collects unreferenced
// content. A missing entry returns (false, nil).
func (c *Cache) Remove(ctx context.Context, scope, key string) (bool, error) {
	if c == nil || c.store == nil || ctx == nil {
		return false, errors.New("cache removal requires context and store")
	}
	id, err := cacheID(scope, key)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	deleter, ok := c.store.(RecordDeleter)
	if !ok {
		return false, errors.New("cache removal requires a store that supports record deletion")
	}
	return deleter.DeleteRecord(cacheKind, id)
}

// Restore streams a scoped cache hit. ErrNotFound indicates a miss; corruption,
// conflicts, cancellation and storage errors are returned separately. Discard
// bytes written to destination if an error is returned.
func (c *Cache) Restore(ctx context.Context, scope, key string, destination io.Writer) error {
	if c == nil || c.store == nil || ctx == nil || destination == nil {
		return errors.New("cache restore requires context, store and destination")
	}
	id, err := cacheID(scope, key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record, err := c.store.Lookup(cacheKind, id, c.store.Now())
	if err != nil {
		return err
	}
	if !validCacheRecord(record, id) {
		return errors.New("invalid cache record")
	}
	writer := &cacheWriter{ctx: ctx, destination: destination, remaining: c.maxBytes}
	err = c.store.Read(record, writer)
	if errors.Is(err, ErrNotFound) {
		// Read can race an atomic replacement after Lookup. That is not a miss.
		current, lookupErr := c.store.Lookup(cacheKind, id, c.store.Now())
		if lookupErr == nil {
			if !validCacheRecord(current, id) {
				return errors.New("invalid cache record")
			}
			return ErrConflict
		}
		if !errors.Is(lookupErr, ErrNotFound) {
			return lookupErr
		}
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ctx.Err()
}

type cacheReader struct {
	ctx       context.Context
	source    io.Reader
	remaining int64
}

func (r *cacheReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p)) > r.remaining {
		p = p[:int(r.remaining)+1]
	}
	n, err := r.source.Read(p)
	if int64(n) > r.remaining {
		return 0, ErrCacheTooLarge
	}
	if cancelErr := r.ctx.Err(); cancelErr != nil {
		return 0, cancelErr
	}
	r.remaining -= int64(n)
	if n == 0 && err == nil {
		return 0, io.ErrNoProgress
	}
	return n, err
}

type cacheWriter struct {
	ctx         context.Context
	destination io.Writer
	remaining   int64
}

func (w *cacheWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		return 0, ErrCacheTooLarge
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := w.destination.Write(p)
	w.remaining -= int64(n)
	if n != len(p) && err == nil {
		return n, io.ErrShortWrite
	}
	return n, err
}
