// Package pages keeps local Pages deployments in a content store. Each
// deployment is one record whose blob is a zip archive of the published
// site; the newest deployment per workspace scope and path prefix is active.
package pages

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/workflow"
)

const (
	// Kind is the storage record kind of deployments.
	Kind = "pages"
	// MaxSiteBytes bounds the files of one site, independently of artifact
	// limits, because served sites are held in memory.
	MaxSiteBytes = 256 << 20
	// MaxSiteBytesCeiling is the largest supported site limit.
	MaxSiteBytesCeiling = artifact.MaxTotalBytes
	// MaxArchiveBytes bounds a stored archive: the site size limit, its
	// worst-case deflate expansion and zip framing for the maximum number of
	// files with maximum-length names.
	MaxArchiveBytes = MaxSiteBytesCeiling + MaxSiteBytesCeiling/256 + artifact.MaxFiles*(2*4096+256)
	metadataVersion = 1
)

// ErrEmptySite reports a publish directory without files in the artifacts.
var ErrEmptySite = errors.New("the publish directory contains no artifact files")

// Lister lists unexpired records of a kind, newest first.
type Lister interface {
	List(kind string, now time.Time) ([]storage.Record, error)
}

type metadata struct {
	Version     int       `json:"version"`
	ScopeDigest string    `json:"scope_digest"`
	PathPrefix  string    `json:"path_prefix,omitempty"`
	Expires     time.Time `json:"expires,omitzero"`
	Publish     string    `json:"publish"`
	RunID       string    `json:"run_id"`
	Job         string    `json:"job"`
	Attempt     int       `json:"attempt"`
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
}

type generation struct {
	Version           int       `json:"version"`
	ScopeDigest       string    `json:"scope_digest"`
	PathPrefix        string    `json:"path_prefix,omitempty"`
	DeploymentID      string    `json:"deployment_id"`
	DeploymentCreated time.Time `json:"deployment_created"`
}

// Deployment describes one stored site.
type Deployment struct {
	ID         string    `json:"id"`
	PathPrefix string    `json:"path_prefix,omitempty"`
	Publish    string    `json:"publish"`
	RunID      string    `json:"run_id"`
	Job        string    `json:"job"`
	Attempt    int       `json:"attempt"`
	Files      int       `json:"files"`
	Bytes      int64     `json:"bytes"`
	Created    time.Time `json:"created"`
	Expires    time.Time `json:"expires,omitzero"`
	record     storage.Record
	scope      string
}

// ScopeDigest identifies a workspace scope without storing it in metadata.
func ScopeDigest(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:])
}

func clock(store any) time.Time {
	if timed, ok := store.(interface{ Now() time.Time }); ok {
		return timed.Now().UTC()
	}
	return time.Now().UTC()
}

// Publish archives the files under spec.Publish from source, rebased to the
// site root, as a new deployment of scope. When the store supports it, the
// deployments it replaces are expired at once; see also Superseded. Symbolic
// links in source are not published.
func Publish(ctx context.Context, store storage.Store, scope string, source artifact.Snapshot, spec workflow.Pages) (Deployment, error) {
	return PublishWithLimit(ctx, store, scope, source, spec, MaxSiteBytes)
}

// PublishWithLimit publishes a site using maxSiteBytes as its uncompressed
// size limit. The limit must be within the supported site-size range.
func PublishWithLimit(ctx context.Context, store storage.Store, scope string, source artifact.Snapshot, spec workflow.Pages, maxSiteBytes int64) (Deployment, error) {
	if ctx == nil || store == nil || source == nil || strings.TrimSpace(scope) == "" {
		return Deployment{}, errors.New("pages publication requires context, store, scope and source")
	}
	if maxSiteBytes < 1 || maxSiteBytes > MaxSiteBytesCeiling {
		return Deployment{}, fmt.Errorf("Pages site size limit must be between 1 and %d bytes", MaxSiteBytesCeiling)
	}
	if !workflow.ValidPagesPublish(spec.Publish) || !workflow.ValidPagesPathPrefix(spec.PathPrefix) || spec.ExpireIn < 0 {
		return Deployment{}, errors.New("invalid pages specification")
	}
	directory := spec.Publish + "/"
	links, _ := source.(interface{ Symlink(string) bool })
	var names []string
	for _, name := range source.Paths() {
		if strings.HasPrefix(name, directory) && (links == nil || !links.Symlink(name)) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return Deployment{}, fmt.Errorf("%w: %s", ErrEmptySite, spec.Publish)
	}
	var size int64
	for _, name := range names {
		n, _ := source.Size(name)
		if size += n; size > maxSiteBytes {
			return Deployment{}, fmt.Errorf("pages directory %q exceeds the site limit of %d bytes", spec.Publish, maxSiteBytes)
		}
	}
	sort.Strings(names)
	id, err := randomID()
	if err != nil {
		return Deployment{}, err
	}
	identity := source.Identity()
	now := clock(store)
	writer, err := store.NewWriter()
	if err != nil {
		return Deployment{}, err
	}
	var committed storage.Record
	err = func() error {
		archive := zip.NewWriter(writer)
		var total int64
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			relative := strings.TrimPrefix(name, directory)
			method := zip.Deflate
			if precompressed[strings.ToLower(path.Ext(relative))] {
				method = zip.Store
			}
			header := &zip.FileHeader{Name: relative, Method: method, Modified: now}
			header.SetMode(0o644)
			entry, err := archive.CreateHeader(header)
			if err != nil {
				return err
			}
			counter := &countingWriter{dst: entry}
			if err := source.Copy(ctx, name, counter); err != nil {
				return fmt.Errorf("copy %s: %w", name, err)
			}
			total += counter.n
		}
		if err := archive.Close(); err != nil {
			return err
		}
		expires := time.Time{}
		if spec.ExpireIn > 0 {
			// Created orders deployments by start; the lifetime starts once
			// the archive is complete.
			expires = clock(store).Add(spec.ExpireIn)
		}
		data, err := json.Marshal(metadata{
			Version: metadataVersion, ScopeDigest: ScopeDigest(scope), PathPrefix: spec.PathPrefix, Publish: spec.Publish,
			Expires: expires, RunID: identity.RunID, Job: identity.JobID, Attempt: identity.Attempt, Files: len(names), Bytes: total,
		})
		if err != nil {
			return err
		}
		record := storage.Record{Version: 1, Kind: Kind, ID: id, Created: now, Retain: true, Metadata: data}
		if err := ctx.Err(); err != nil {
			return err
		}
		committed, err = writer.Commit(record)
		return err
	}()
	if err := errors.Join(err, writer.Close()); err != nil {
		return Deployment{}, err
	}
	deployment, err := decode(committed, scope)
	if err != nil {
		return Deployment{}, err
	}
	if err := persistGeneration(ctx, store, deployment); err != nil {
		return deployment, fmt.Errorf("record Pages deployment generation: %w", err)
	}
	return deployment, retire(store, deployment)
}

// persistGeneration records the deployment that may be served for one
// workspace and path prefix. The site record is already committed and retained
// before this index changes, so either record protects against resurrection.
func persistGeneration(ctx context.Context, store storage.Store, deployment Deployment) error {
	generationID := generationRecordID(deployment.scope, deployment.PathPrefix)
	data, err := json.Marshal(generation{
		Version: metadataVersion, ScopeDigest: deployment.scope, PathPrefix: deployment.PathPrefix,
		DeploymentID: deployment.ID, DeploymentCreated: deployment.Created,
	})
	if err != nil {
		return err
	}
	for range 32 {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := clock(store)
		current, err := store.Lookup(Kind, generationID, now)
		if errors.Is(err, storage.ErrNotFound) {
			_, err = storage.Publish(store, storage.Record{
				Version: 1, Kind: Kind, ID: generationID, Created: now, Retain: true, Metadata: data,
			}, strings.NewReader(""))
			if errors.Is(err, storage.ErrConflict) {
				continue
			}
			return err
		}
		if err != nil {
			return err
		}
		previous, err := decodeGeneration(current)
		if err != nil {
			return err
		}
		if older(deployment, Deployment{ID: previous.DeploymentID, Created: previous.DeploymentCreated}) {
			return nil
		}
		if previous.DeploymentID == deployment.ID {
			return nil
		}
		current.Metadata = data
		current.Retain = true
		_, err = store.Update(current, strings.NewReader(""))
		if errors.Is(err, storage.ErrConflict) {
			continue
		}
		return err
	}
	return errors.New("Pages deployment generation changed too often")
}

// EnsureGenerations persists the newest site record for every key before
// pruning can expire or remove it. Site records are retained until their
// generation marker is durable, so a failed publication remains discoverable.
func EnsureGenerations(store storage.Store, now time.Time) error {
	lister, ok := store.(Lister)
	if !ok {
		return errors.New("Pages generation repair requires a listable store")
	}
	records, err := lister.List(Kind, now)
	if err != nil {
		return err
	}
	latest := make(map[[2]string]Deployment)
	generations := make(map[[2]string]generation)
	for _, record := range records {
		if record.Retain {
			if state, err := decodeGeneration(record); err == nil {
				key := [2]string{state.ScopeDigest, state.PathPrefix}
				if current, exists := generations[key]; !exists || older(
					Deployment{ID: current.DeploymentID, Created: current.DeploymentCreated},
					Deployment{ID: state.DeploymentID, Created: state.DeploymentCreated},
				) {
					generations[key] = state
				}
				continue
			}
		}
		deployment, err := decode(record, "")
		if err != nil {
			continue
		}
		key := [2]string{deployment.scope, deployment.PathPrefix}
		if current, exists := latest[key]; !exists || older(current, deployment) {
			latest[key] = deployment
		}
	}
	for key, deployment := range latest {
		current, exists := generations[key]
		if exists && !older(
			Deployment{ID: current.DeploymentID, Created: current.DeploymentCreated}, deployment,
		) {
			continue
		}
		if err := persistGeneration(context.Background(), store, deployment); err != nil {
			return fmt.Errorf("repair Pages generation for deployment %s: %w", deployment.ID, err)
		}
	}
	return nil
}

func generationRecordID(scope, prefix string) string {
	digest := sha256.Sum256([]byte("nodra-pages-generation\x00" + scope + "\x00" + prefix))
	return hex.EncodeToString(digest[:])
}

func decodeGeneration(record storage.Record) (generation, error) {
	var state generation
	decoder := json.NewDecoder(bytes.NewReader(record.Metadata))
	decoder.DisallowUnknownFields()
	if record.Kind != Kind || !record.Retain || decoder.Decode(&state) != nil ||
		state.Version != metadataVersion || !validID(state.ScopeDigest) ||
		!workflow.ValidPagesPathPrefix(state.PathPrefix) || !validID(state.DeploymentID) ||
		state.DeploymentCreated.IsZero() {
		return generation{}, fmt.Errorf("invalid Pages generation record %s", record.ID)
	}
	if record.ID != generationRecordID(state.ScopeDigest, state.PathPrefix) {
		return generation{}, fmt.Errorf("Pages generation record %s has an invalid identity", record.ID)
	}
	return state, nil
}

func validID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

// retire expires the older deployments of the same workspace and prefix,
// so they can never become active again, even once deployment expires.
func retire(store storage.Store, deployment Deployment) error {
	lister, listOK := store.(Lister)
	expirer, expireOK := store.(storage.RecordExpirer)
	if !listOK || !expireOK {
		return nil
	}
	now := clock(store)
	records, err := lister.List(Kind, now)
	if err != nil {
		return fmt.Errorf("retire superseded pages deployments: %w", err)
	}
	var same []Deployment
	newest := deployment
	if stateRecord, err := store.Lookup(Kind, generationRecordID(deployment.scope, deployment.PathPrefix), now); err == nil {
		state, err := decodeGeneration(stateRecord)
		if err != nil {
			return fmt.Errorf("retire superseded pages deployments: %w", err)
		}
		indexed := Deployment{ID: state.DeploymentID, Created: state.DeploymentCreated}
		if older(newest, indexed) {
			newest = indexed
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("retire superseded pages deployments: %w", err)
	}
	for _, record := range records {
		old, err := decode(record, "")
		if err != nil || old.scope != deployment.scope || old.PathPrefix != deployment.PathPrefix {
			continue
		}
		same = append(same, old)
		if older(newest, old) {
			newest = old
		}
	}
	// A slower publisher may commit after a newer deployment retired the
	// others; it then retires itself.
	var errs []error
	for _, old := range same {
		if !older(old, newest) {
			continue
		}
		if err := expirer.ExpireRecord(Kind, old.ID, now); err != nil && !errors.Is(err, storage.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("retire superseded pages deployments: %w", err)
	}
	return nil
}

// older reports whether a precedes b in the store's newest-first listing order.
func older(a, b Deployment) bool {
	if a.Created.Equal(b.Created) {
		return a.ID > b.ID
	}
	return a.Created.Before(b.Created)
}

// precompressed lists formats that are archived without deflate.
var precompressed = map[string]bool{
	".br": true, ".gz": true, ".zip": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".avif": true, ".woff": true, ".woff2": true, ".mp4": true, ".webm": true, ".mp3": true,
}

type countingWriter struct {
	dst io.Writer
	n   int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	w.n += int64(n)
	return n, err
}

func randomID() (string, error) {
	var data [32]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

func decode(record storage.Record, scope string) (Deployment, error) {
	var meta metadata
	decoder := json.NewDecoder(bytes.NewReader(record.Metadata))
	decoder.DisallowUnknownFields()
	if record.Kind != Kind || decoder.Decode(&meta) != nil || meta.Version != metadataVersion ||
		len(meta.ScopeDigest) != 64 || !workflow.ValidPagesPathPrefix(meta.PathPrefix) ||
		!workflow.ValidPagesPublish(meta.Publish) || meta.Files < 1 || meta.Files > artifact.MaxFiles ||
		meta.Bytes < 0 || meta.Bytes > MaxSiteBytesCeiling || meta.Attempt < 1 {
		return Deployment{}, fmt.Errorf("invalid pages deployment record %s", record.ID)
	}
	if scope != "" && meta.ScopeDigest != ScopeDigest(scope) {
		return Deployment{}, fmt.Errorf("pages deployment %s belongs to another workspace", record.ID)
	}
	expires := meta.Expires
	if !record.Expires.IsZero() && (expires.IsZero() || record.Expires.Before(expires)) {
		expires = record.Expires
	}
	return Deployment{
		ID: record.ID, PathPrefix: meta.PathPrefix, Publish: meta.Publish, RunID: meta.RunID, Job: meta.Job,
		Attempt: meta.Attempt, Files: meta.Files, Bytes: meta.Bytes, Created: record.Created, Expires: expires,
		record: record, scope: meta.ScopeDigest,
	}, nil
}

// List returns the active deployments of scope, the main deployment first
// and then by path prefix. Records that cannot be decoded are skipped.
func List(store Lister, scope string, now time.Time) ([]Deployment, error) {
	active, _, err := partition(store, now)
	if err != nil {
		return nil, err
	}
	digest := ScopeDigest(scope)
	var result []Deployment
	for _, deployment := range active {
		if deployment.scope == digest {
			result = append(result, deployment)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].PathPrefix < result[j].PathPrefix })
	return result, nil
}

// Superseded returns deployments that are replaced or logically expired.
// They are never served and can be removed.
func Superseded(store Lister, now time.Time) ([]Deployment, error) {
	_, superseded, err := partition(store, now)
	return superseded, err
}

func partition(store Lister, now time.Time) (active, superseded []Deployment, err error) {
	if store == nil {
		return nil, nil, errors.New("pages listing requires a store")
	}
	records, err := store.List(Kind, now)
	if err != nil {
		return nil, nil, err
	}
	latest := make(map[[2]string]generation)
	deployments := make([]Deployment, 0, len(records))
	for _, record := range records {
		if !record.Retain {
			deployment, err := decode(record, "")
			if err == nil {
				deployments = append(deployments, deployment)
			}
			continue
		}
		if state, err := decodeGeneration(record); err == nil {
			key := [2]string{state.ScopeDigest, state.PathPrefix}
			if old, ok := latest[key]; !ok || older(
				Deployment{ID: old.DeploymentID, Created: old.DeploymentCreated},
				Deployment{ID: state.DeploymentID, Created: state.DeploymentCreated},
			) {
				latest[key] = state
			}
			continue
		}
		deployment, err := decode(record, "")
		if err != nil {
			return nil, nil, fmt.Errorf("invalid retained Pages record %s", record.ID)
		}
		deployments = append(deployments, deployment)
	}
	for _, deployment := range deployments {
		key := [2]string{deployment.scope, deployment.PathPrefix}
		current := latest[key]
		if current.DeploymentID == "" || older(
			Deployment{ID: current.DeploymentID, Created: current.DeploymentCreated}, deployment,
		) {
			latest[key] = generation{
				Version: metadataVersion, ScopeDigest: deployment.scope, PathPrefix: deployment.PathPrefix,
				DeploymentID: deployment.ID, DeploymentCreated: deployment.Created,
			}
		}
	}
	for _, deployment := range deployments {
		key := [2]string{deployment.scope, deployment.PathPrefix}
		if state := latest[key]; deployment.ID == state.DeploymentID &&
			(deployment.Expires.IsZero() || now.Before(deployment.Expires)) {
			active = append(active, deployment)
			continue
		}
		superseded = append(superseded, deployment)
	}
	return active, superseded, nil
}

// Find resolves a deployment of scope by a unique ID prefix.
func Find(store storage.Store, scope, prefix string, now time.Time) (Deployment, error) {
	if !validIDPrefix(prefix) {
		return Deployment{}, storage.ErrInvalidID
	}
	lister, ok := store.(Lister)
	if !ok {
		return Deployment{}, errors.New("Pages lookup requires a listable store")
	}
	deployments, err := List(lister, scope, now)
	if err != nil {
		return Deployment{}, err
	}
	var matches []Deployment
	for _, deployment := range deployments {
		if strings.HasPrefix(deployment.ID, prefix) {
			matches = append(matches, deployment)
		}
	}
	switch len(matches) {
	case 0:
		return Deployment{}, storage.ErrNotFound
	case 1:
		return matches[0], nil
	default:
		ids := make([]string, len(matches))
		for i, deployment := range matches {
			ids[i] = deployment.ID
		}
		return Deployment{}, &storage.AmbiguousIDError{IDs: ids}
	}
}

func validIDPrefix(value string) bool {
	if len(value) < 2 || len(value) > 64 {
		return false
	}
	for _, char := range value {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

// Remove deletes a deployment record; unshared content is collected.
func Remove(ctx context.Context, store storage.Store, deployment Deployment) error {
	if ctx == nil || store == nil || deployment.ID == "" {
		return errors.New("pages removal requires context, store and deployment")
	}
	deleter, ok := store.(storage.RecordDeleter)
	if !ok {
		return errors.New("pages removal requires a record-deleting store")
	}
	if err := persistGeneration(ctx, store, deployment); err != nil {
		return fmt.Errorf("protect Pages deployment removal: %w", err)
	}
	_, err := deleter.DeleteRecord(Kind, deployment.ID)
	return err
}

// Site is a verified, in-memory deployment archive.
type Site struct {
	Deployment Deployment
	files      map[string]*zip.File
	dirs       map[string]bool
}

// Open reads and verifies the archive of a listed or found deployment.
func Open(ctx context.Context, store storage.Store, deployment Deployment) (*Site, error) {
	if ctx == nil || store == nil || deployment.record.ID == "" {
		return nil, errors.New("pages open requires context, store and a listed deployment")
	}
	var data bytes.Buffer
	if err := store.Read(deployment.record, &limitedWriter{ctx: ctx, dst: &data, remaining: MaxArchiveBytes}); err != nil {
		return nil, err
	}
	reader, err := zip.NewReader(bytes.NewReader(data.Bytes()), int64(data.Len()))
	if err != nil {
		return nil, fmt.Errorf("invalid pages archive: %w", err)
	}
	if len(reader.File) == 0 || len(reader.File) > artifact.MaxFiles {
		return nil, errors.New("invalid pages archive file count")
	}
	files := make(map[string]*zip.File, len(reader.File))
	dirs := make(map[string]bool)
	var total uint64
	for _, file := range reader.File {
		name := file.Name
		if !fs.ValidPath(name) || name == "." || strings.ContainsRune(name, '\\') || files[name] != nil ||
			file.Mode().IsDir() || (file.Method != zip.Store && file.Method != zip.Deflate) ||
			file.UncompressedSize64 > artifact.MaxFileBytes || total+file.UncompressedSize64 > MaxSiteBytesCeiling {
			return nil, fmt.Errorf("invalid pages archive entry %q", name)
		}
		total += file.UncompressedSize64
		files[name] = file
		for dir := path.Dir(name); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	return &Site{Deployment: deployment, files: files, dirs: dirs}, nil
}

// Has reports whether the site contains a file named name.
func (site *Site) Has(name string) bool {
	_, ok := site.files[name]
	return ok
}

// Read returns the verified content of name.
func (site *Site) Read(name string) ([]byte, error) {
	file, ok := site.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, int64(file.UncompressedSize64)+1))
	if err := errors.Join(readErr, reader.Close()); err != nil {
		return nil, err
	}
	if uint64(len(data)) != file.UncompressedSize64 {
		return nil, fmt.Errorf("pages file %q does not match its archive size", name)
	}
	return data, nil
}

type limitedWriter struct {
	ctx       context.Context
	dst       io.Writer
	remaining int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		return 0, errors.New("pages archive exceeds the size limit")
	}
	w.remaining -= int64(len(p))
	return w.dst.Write(p)
}
