package artifact

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/fsroot"
	"github.com/azinke/nodra/pkg/storage"
)

const (
	fileKind     = "artifactfiles"
	manifestKind = "artifacts"
	maxManifest  = 64 << 20
	retention    = 24 * time.Hour
)

// Snapshot supplies immutable, bounded files for publication through storage.Store.
// Implementations must not change their identity, paths, or contents during Publish.
type Snapshot interface {
	Identity() Identity
	Paths() []string
	Size(string) (int64, bool)
	Digest(string) ([32]byte, bool)
	Copy(context.Context, string, io.Writer) error
}

// entry describes one stored file. The content of a symbolic link is its
// slash-separated target.
type entry struct {
	Path       string         `json:"path"`
	Size       int64          `json:"size"`
	Executable bool           `json:"executable,omitempty"`
	Symlink    bool           `json:"symlink,omitempty"`
	ReportOnly bool           `json:"report_only,omitempty"`
	Record     storage.Record `json:"record"`
}

// executableSnapshot is optionally implemented by snapshots that preserve
// the executable file mode, such as Stored.
type executableSnapshot interface {
	Executable(string) bool
}

// symlinkSnapshot is optionally implemented by snapshots that preserve
// symbolic links, such as Stored. The content of a link is its target.
type symlinkSnapshot interface {
	Symlink(string) bool
}

// captured describes the content copied for one entry.
type captured struct {
	size       int64
	digest     [32]byte
	executable bool
	symlink    bool
}

type manifest struct {
	Version        int      `json:"version"`
	IdentityDigest string   `json:"identity_digest"`
	Files          []entry  `json:"files"`
	Metadata       Metadata `json:"metadata,omitempty"`
}

// Stored is an immutable indexed manifest backed exclusively by storage.Store.
// It owns no files or handles; the caller owns the store and its lifetime.
type Stored struct {
	store    storage.Store
	manifest manifest
	identity Identity
	byPath   map[string]int
}

func manifestID(scope string, id Identity) string {
	data, _ := json.Marshal(struct {
		Scope    string
		Identity Identity
	}{scope, id})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validScope(scope string) bool {
	return strings.TrimSpace(scope) != "" && len(scope) <= 4096 &&
		utf8.ValidString(scope) && !strings.ContainsRune(scope, 0)
}

func randomID() (string, error) {
	var data [32]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

// Publish commits each bounded file and then the attempt manifest. Scope is
// an explicit project namespace, not an authorization boundary. Failed
// publications may leave records reclaimed by normal store pruning. Publish
// uses the local 24-hour default; PublishWorkspace accepts explicit retention
// through Output. An attempt can be published only once per scope.
func Publish(ctx context.Context, store storage.Store, scope string, snapshot Snapshot) (Stored, error) {
	if ctx == nil || store == nil || snapshot == nil {
		return Stored{}, errors.New("artifact publication requires context, store and snapshot")
	}
	modes, _ := snapshot.(executableSnapshot)
	links, _ := snapshot.(symlinkSnapshot)
	metadata := Metadata{}
	if stored, ok := snapshot.(interface{ Metadata() Metadata }); ok {
		metadata = stored.Metadata()
	}
	reportOnly := make(map[string]bool)
	if source, ok := snapshot.(interface{ Downloadable(string) bool }); ok {
		for _, name := range snapshot.Paths() {
			if !source.Downloadable(name) {
				reportOnly[name] = true
			}
		}
	}
	return publish(ctx, store, scope, snapshot.Identity(), snapshot.Paths(), CeilingLimits(), metadata, nil, reportOnly, func(path string, destination io.Writer, limit int64) (captured, error) {
		size, ok := snapshot.Size(path)
		digest, hasDigest := snapshot.Digest(path)
		if !ok || !hasDigest || size < 0 {
			return captured{}, errors.New("invalid artifact size or digest")
		}
		if size > limit {
			return captured{}, fmt.Errorf("%w at %q", ErrLimit, path)
		}
		if links != nil && links.Symlink(path) {
			if _, err := linkTarget(ctx, snapshot, path); err != nil {
				return captured{}, err
			}
			return captured{size: size, digest: digest, symlink: true}, snapshot.Copy(ctx, path, destination)
		}
		return captured{size: size, digest: digest, executable: modes != nil && modes.Executable(path)}, snapshot.Copy(ctx, path, destination)
	})
}

// PublishWorkspace captures exact files from one pinned workspace directory
// directly into the shared blob store. The producer must have stopped writing
// before capture. It does not evaluate the output condition. Execute
// permission is recorded where the platform has one. Symbolic links are
// recorded without being followed and must satisfy fsroot.ValidLink. Files
// beyond limits fail with ErrLimit. A close error may accompany a committed
// result.
func PublishWorkspace(ctx context.Context, store storage.Store, scope, workspace string, id Identity, output Output, limits Limits) (result Stored, resultErr error) {
	if workspace == "" {
		return Stored{}, errors.New("artifact workspace must not be empty")
	}
	if err := limits.Validate(); err != nil {
		return Stored{}, err
	}
	paths := output.Paths()
	if _, err := NewOutput(paths, output.When()); err != nil {
		return Stored{}, err
	}
	if ctx == nil || store == nil || !validScope(scope) || id.validate() != nil {
		return Stored{}, errors.New("artifact publication requires a valid scope, identity, context and store")
	}
	root, err := OpenWorkspace(ctx, workspace)
	if err != nil {
		return Stored{}, err
	}
	defer func() {
		if err := root.Close(); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	return publish(ctx, store, scope, id, paths, limits, output.metadata, output.expireIn, output.reportOnly, func(path string, destination io.Writer, limit int64) (captured, error) {
		target, link, err := root.readLink(path)
		if err != nil {
			return captured{}, err
		}
		if link {
			return captureLink(path, target, destination, limit)
		}
		size, digest, executable, err := root.capture(ctx, path, destination, limit)
		return captured{size: size, digest: digest, executable: executable}, err
	})
}

// captureLink copies the target of the symbolic link at name as its content.
func captureLink(name, target string, destination io.Writer, limit int64) (captured, error) {
	if !fsroot.ValidLink(name, target) {
		return captured{}, fmt.Errorf("artifact %q is a symbolic link that may leave the workspace", name)
	}
	if int64(len(target)) > limit {
		return captured{}, fmt.Errorf("%w at %q", ErrLimit, name)
	}
	_, err := io.WriteString(destination, target)
	return captured{size: int64(len(target)), digest: sha256.Sum256([]byte(target)), symlink: true}, err
}

// linkTarget reads and validates the target of the symbolic link at name.
func linkTarget(ctx context.Context, snapshot Snapshot, name string) (string, error) {
	size, ok := snapshot.Size(name)
	if !ok || size > fsroot.MaxLinkBytes {
		return "", fmt.Errorf("invalid symbolic link artifact %q", name)
	}
	var target bytes.Buffer
	if err := snapshot.Copy(ctx, name, &boundedWriter{ctx: ctx, dst: &target, remaining: size}); err != nil {
		return "", err
	}
	if !fsroot.ValidLink(name, target.String()) {
		return "", fmt.Errorf("artifact %q is a symbolic link that may leave the workspace", name)
	}
	return target.String(), nil
}

// checkLinks rejects entries beneath a symbolic link, so that no entry is ever
// written through another one.
func checkLinks(files []entry) error {
	links := make(map[string]bool)
	for _, file := range files {
		if file.Symlink {
			links[file.Path] = true
		}
	}
	if len(links) == 0 {
		return nil
	}
	for _, file := range files {
		for parent := path.Dir(file.Path); parent != "."; parent = path.Dir(parent) {
			if links[parent] {
				return fmt.Errorf("artifact path %q conflicts with symbolic link %q", file.Path, parent)
			}
		}
	}
	return nil
}

func publish(ctx context.Context, store storage.Store, scope string, id Identity, paths []string, limits Limits, metadata Metadata, expireIn *time.Duration, reportOnly map[string]bool, copyFile func(string, io.Writer, int64) (captured, error)) (Stored, error) {
	if ctx == nil || store == nil || !validScope(scope) || id.validate() != nil {
		return Stored{}, errors.New("artifact publication requires a valid scope, identity, context and store")
	}
	if _, err := NewOutput(paths, OnSuccess); err != nil {
		return Stored{}, err
	}
	if err := metadata.Validate(); err != nil {
		return Stored{}, err
	}
	selected := make(map[string]bool, len(paths))
	for _, name := range paths {
		selected[name] = true
	}
	for _, report := range metadata.Reports {
		for _, name := range report.Paths {
			if err := validatePath(name); err != nil {
				return Stored{}, err
			}
			if !selected[name] {
				return Stored{}, errors.New("artifact report refers to an absent file")
			}
		}
	}
	if len(paths) > limits.Files {
		return Stored{}, &LimitError{Kind: LimitFiles, Limit: int64(limits.Files),
			Detail: fmt.Sprintf("%d files exceed the limit of %d files", len(paths), limits.Files)}
	}
	now := storeNow(store).UTC()
	duration := retention
	if expireIn != nil {
		duration = *expireIn
	}
	if duration < 0 {
		return Stored{}, errors.New("artifact expiration must be non-negative")
	}
	var expires time.Time
	if duration > 0 {
		expires = now.Add(duration)
	}
	retain := duration == 0
	if err := checkManifestSize(scope, id, paths, now, expires, metadata); err != nil {
		return Stored{}, err
	}
	m := manifest{Version: 1, IdentityDigest: manifestID(scope, id), Files: make([]entry, 0, len(paths)), Metadata: metadata.Clone()}
	var total int64
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return Stored{}, err
		}
		fileID, err := randomID()
		if err != nil {
			return Stored{}, err
		}
		writer, err := store.NewWriter()
		if err != nil {
			return Stored{}, err
		}
		hash := sha256.New()
		limit := min(limits.FileBytes, limits.TotalBytes-total)
		limited := &boundedWriter{ctx: ctx, dst: io.MultiWriter(writer, hash), remaining: limit}
		file, copyErr := copyFile(path, limited, limit)
		if errors.Is(copyErr, ErrLimit) {
			if limit < limits.FileBytes {
				copyErr = &LimitError{Kind: LimitTotalBytes, Limit: limits.TotalBytes,
					Detail: fmt.Sprintf("%q exceeds the total limit of %d bytes (%d bytes remain)", path, limits.TotalBytes, limit)}
			} else {
				copyErr = &LimitError{Kind: LimitFileBytes, Limit: limits.FileBytes,
					Detail: fmt.Sprintf("%q exceeds the per-file limit of %d bytes", path, limits.FileBytes)}
			}
		}
		if copyErr == nil && (file.size < 0 || file.size != limit-limited.remaining || !bytes.Equal(hash.Sum(nil), file.digest[:])) {
			copyErr = errors.New("artifact content does not match snapshot")
		}
		if copyErr == nil {
			copyErr = ctx.Err()
		}
		var record storage.Record
		if copyErr == nil {
			record, copyErr = writer.Commit(storage.Record{Version: 1, Kind: fileKind, ID: fileID, Created: now, Expires: expires, Retain: retain})
			if copyErr == nil && record.Blob != hex.EncodeToString(file.digest[:]) {
				copyErr = errors.New("storage returned an incorrect artifact digest")
			}
		}
		if err := errors.Join(copyErr, writer.Close()); err != nil {
			return Stored{}, err
		}
		total += file.size
		m.Files = append(m.Files, entry{Path: path, Size: file.size, Executable: file.executable, Symlink: file.symlink, ReportOnly: reportOnly[path], Record: record})
	}
	if err := checkLinks(m.Files); err != nil {
		return Stored{}, err
	}
	data, err := json.Marshal(m)
	if err != nil || len(data) > maxManifest {
		return Stored{}, errors.New("artifact manifest exceeds the size limit")
	}
	if err := ctx.Err(); err != nil {
		return Stored{}, err
	}
	_, err = storage.Publish(store, storage.Record{Version: 1, Kind: manifestKind, ID: m.IdentityDigest, Created: now, Expires: expires, Retain: retain}, bytes.NewReader(data))
	if err != nil {
		return Stored{}, err
	}
	return newStored(store, id, m), nil
}

// checkManifestSize rejects path lists whose manifest could exceed its size
// limit before any file is stored, using the largest possible entries.
func checkManifestSize(scope string, id Identity, paths []string, now, expires time.Time, metadata Metadata) error {
	digest := strings.Repeat("f", 64)
	m := manifest{Version: 1, IdentityDigest: manifestID(scope, id), Files: make([]entry, len(paths)), Metadata: metadata}
	for i, path := range paths {
		m.Files[i] = entry{Path: path, Size: MaxTotalBytes, Executable: true, ReportOnly: true, Record: storage.Record{
			Version: 1, Kind: fileKind, ID: digest, Blob: digest, Revision: digest, Created: now, Expires: expires,
		}}
	}
	data, err := json.Marshal(m)
	if err != nil || len(data) > maxManifest {
		return errors.New("artifact manifest would exceed the size limit; reduce the number or length of artifact paths")
	}
	return nil
}

// Load obtains an attempt manifest by its exact scope and identity. It never
// falls back to another scope or an earlier attempt.
func Load(ctx context.Context, store storage.Store, scope string, id Identity) (Stored, error) {
	if ctx == nil || store == nil || !validScope(scope) || id.validate() != nil {
		return Stored{}, errors.New("invalid artifact lookup")
	}
	if err := ctx.Err(); err != nil {
		return Stored{}, err
	}
	digest := manifestID(scope, id)
	record, err := store.Lookup(manifestKind, digest, storeNow(store))
	if err != nil {
		return Stored{}, err
	}
	var data bytes.Buffer
	if err := store.Read(record, &boundedWriter{ctx: ctx, dst: &data, remaining: maxManifest}); err != nil {
		return Stored{}, err
	}
	decoder := json.NewDecoder(&data)
	decoder.DisallowUnknownFields()
	var m manifest
	if err := decoder.Decode(&m); err != nil {
		return Stored{}, fmt.Errorf("invalid artifact manifest: %w", err)
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF || m.Version != 1 || m.IdentityDigest != digest {
		return Stored{}, errors.New("invalid artifact manifest identity or encoding")
	}
	if err := m.Metadata.Validate(); err != nil {
		return Stored{}, fmt.Errorf("invalid artifact metadata: %w", err)
	}
	paths := make([]string, 0, len(m.Files))
	ids := make(map[string]bool, len(m.Files))
	var total int64
	for _, file := range m.Files {
		paths = append(paths, file.Path)
		r := file.Record
		if file.Size < 0 || file.Size > MaxFileBytes || file.Size > MaxTotalBytes-total || file.Symlink && file.Executable ||
			r.Version != 1 || r.Kind != fileKind || !validDigest(r.ID) || !validDigest(r.Blob) ||
			ids[r.ID] || !r.Created.Equal(record.Created) || !r.Expires.Equal(record.Expires) {
			return Stored{}, errors.New("invalid artifact manifest entry")
		}
		ids[r.ID] = true
		total += file.Size
	}
	if _, err := NewOutput(paths, OnSuccess); err != nil {
		return Stored{}, err
	}
	if err := checkLinks(m.Files); err != nil {
		return Stored{}, err
	}
	selected := make(map[string]bool, len(paths))
	for _, name := range paths {
		selected[name] = true
	}
	for _, report := range m.Metadata.Reports {
		for _, name := range report.Paths {
			if !selected[name] {
				return Stored{}, errors.New("artifact report refers to an absent file")
			}
		}
	}
	return newStored(store, id, m), nil
}

func storeNow(store storage.Store) time.Time {
	if clock, ok := store.(interface{ Now() time.Time }); ok {
		return clock.Now()
	}
	return time.Now()
}

func newStored(store storage.Store, id Identity, m manifest) Stored {
	index := make(map[string]int, len(m.Files))
	for i, file := range m.Files {
		index[file.Path] = i
	}
	return Stored{store: store, identity: id, manifest: m, byPath: index}
}

func validDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s Stored) Identity() Identity { return s.identity }

func (s Stored) Metadata() Metadata { return s.manifest.Metadata.Clone() }

// Downloadable reports whether name belongs to the downstream artifact archive.
// Report-only files remain accessible through Paths, Copy and Extract.
func (s Stored) Downloadable(name string) bool {
	index, ok := s.byPath[name]
	return ok && !s.manifest.Files[index].ReportOnly
}

func (s Stored) Size(name string) (int64, bool) {
	index, ok := s.byPath[name]
	if !ok {
		return 0, false
	}
	return s.manifest.Files[index].Size, true
}

func (s Stored) Digest(name string) ([32]byte, bool) {
	var digest [32]byte
	index, ok := s.byPath[name]
	if !ok {
		return digest, false
	}
	// Manifests are validated before constructing Stored.
	_, err := hex.Decode(digest[:], []byte(s.manifest.Files[index].Record.Blob))
	return digest, err == nil
}

// Executable reports whether name was captured with an execute permission bit.
func (s Stored) Executable(name string) bool {
	index, ok := s.byPath[name]
	return ok && s.manifest.Files[index].Executable
}

// Symlink reports whether name is a symbolic link, whose content is its target.
func (s Stored) Symlink(name string) bool {
	index, ok := s.byPath[name]
	return ok && s.manifest.Files[index].Symlink
}

func (s Stored) Paths() []string {
	paths := make([]string, 0, len(s.manifest.Files))
	for _, file := range s.manifest.Files {
		paths = append(paths, file.Path)
	}
	return paths
}

// Copy verifies size and digest; callers must discard partial destination data
// on any error. It does not create or replace workspace paths; see Materialize.
func (s Stored) Copy(ctx context.Context, name string, destination io.Writer) error {
	if ctx == nil || destination == nil || s.store == nil {
		return errors.New("artifact copy requires context, destination and store")
	}
	if index, ok := s.byPath[name]; ok {
		file := s.manifest.Files[index]
		hash := sha256.New()
		writer := &boundedWriter{ctx: ctx, dst: io.MultiWriter(destination, hash), remaining: file.Size}
		if err := s.store.Read(file.Record, writer); err != nil {
			return err
		}
		if writer.remaining != 0 || hex.EncodeToString(hash.Sum(nil)) != file.Record.Blob {
			return errors.New("artifact content does not match manifest")
		}
		return ctx.Err()
	}
	return errors.New("artifact path not found")
}

type boundedWriter struct {
	ctx       context.Context
	dst       io.Writer
	remaining int64
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		return 0, errors.New("artifact exceeds declared size")
	}
	n, err := w.dst.Write(p)
	w.remaining -= int64(n)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}
