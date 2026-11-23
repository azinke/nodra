// Package publish provides local, write-once storage for CI publications.
package publish

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

var ErrLimit = errors.New("publication exceeds size limit")

type Store struct {
	root *os.Root
}

func Open(directory string) (*Store, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("local publication directory must be private")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

func (store *Store) Close() error { return store.root.Close() }

func (store *Store) file(namespace, key string) string {
	return filepath.Join(fmt.Sprintf("%x", sha256.Sum256([]byte(namespace))), fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
}

// Put publishes a bounded object atomically. Existing objects remain intact,
// including when writes race or a request ends partway through its body.
func (store *Store) Put(namespace, key string, body io.Reader, limit int64) error {
	if limit < 0 {
		return ErrLimit
	}
	name := store.file(namespace, key)
	if err := store.root.Mkdir(filepath.Dir(name), 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	staging, err := os.CreateTemp(store.root.Name(), ".upload-*")
	if err != nil {
		return err
	}
	defer store.root.Remove(filepath.Base(staging.Name()))
	written, writeErr := io.Copy(staging, io.LimitReader(body, limit+1))
	if closeErr := staging.Close(); writeErr != nil || closeErr != nil {
		return errors.Join(writeErr, closeErr)
	}
	if written > limit {
		return ErrLimit
	}
	return store.root.Link(filepath.Base(staging.Name()), name)
}

func (store *Store) Get(namespace, key string) (*os.File, error) {
	return store.root.Open(store.file(namespace, key))
}
