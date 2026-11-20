//go:build linux

package runnerpool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDirectorySymlinksAreRejected(t *testing.T) {
	for _, ancestor := range []bool{false, true} {
		name := "root"
		if ancestor {
			name = "ancestor"
		}
		t.Run(name, func(t *testing.T) {
			root := testRoot(t)
			parent := filepath.Dir(root)
			real := filepath.Join(parent, "real")
			if err := os.Mkdir(real, 0700); err != nil {
				t.Fatal(err)
			}
			link := root
			if ancestor {
				link = filepath.Join(parent, "link")
				root = filepath.Join(link, "state")
			}
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			a := testAllocator(t, root)
			if _, err := a.List(context.Background()); err == nil {
				t.Fatal("directory symlink accepted")
			}
			entries, err := os.ReadDir(real)
			if err != nil || len(entries) != 0 {
				t.Fatalf("symlink target changed: %v, %v", entries, err)
			}
		})
	}
}

func TestPrivateDirectoriesAndFilesAreNotRepairedSilently(t *testing.T) {
	t.Run("root permissions", func(t *testing.T) {
		root := testRoot(t)
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := testAllocator(t, root).List(context.Background()); err == nil {
			t.Fatal("non-private root accepted")
		}
		info, err := os.Stat(root)
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("root permissions changed: info=%v err=%v", info, err)
		}
	})
	t.Run("writable ancestor", func(t *testing.T) {
		root := testRoot(t)
		parent := filepath.Join(filepath.Dir(root), "writable")
		if err := os.Mkdir(parent, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0777); err != nil {
			t.Fatal(err)
		}
		root = filepath.Join(parent, "state")
		if _, err := testAllocator(t, root).List(context.Background()); err == nil {
			t.Fatal("unsafe writable ancestor accepted")
		}
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state created under unsafe ancestor: %v", err)
		}
	})
	for _, name := range []string{transactionName, ledgerName} {
		t.Run("file permissions "+name, func(t *testing.T) {
			root := testRoot(t)
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, []byte("user data"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := testAllocator(t, root).List(context.Background()); err == nil {
				t.Fatal("non-private file accepted")
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0644 {
				t.Fatalf("file permissions changed: info=%v err=%v", info, err)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "user data" {
				t.Fatalf("file content changed: %q, %v", data, err)
			}
		})
	}
	t.Run("foreign owned root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("changing ownership requires root")
		}
		root := testRoot(t)
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(root, 65534, -1); err != nil {
			t.Skipf("cannot create foreign-owned test directory: %v", err)
		}
		if _, err := testAllocator(t, root).List(context.Background()); err == nil {
			t.Fatal("foreign-owned root accepted")
		}
	})
}

func TestPrivateFileLinksAreRejectedWithoutClobbering(t *testing.T) {
	for _, name := range []string{transactionName, ledgerName} {
		for _, kind := range []string{"symlink", "hardlink"} {
			t.Run(name+" "+kind, func(t *testing.T) {
				root := testRoot(t)
				if err := os.Mkdir(root, 0700); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(filepath.Dir(root), "canary")
				if err := os.WriteFile(target, []byte("do not modify"), 0600); err != nil {
					t.Fatal(err)
				}
				var err error
				if kind == "symlink" {
					err = os.Symlink(target, filepath.Join(root, name))
				} else {
					err = os.Link(target, filepath.Join(root, name))
				}
				if err != nil {
					t.Fatalf("create %s: %v", kind, err)
				}
				a := testAllocator(t, root)
				if _, err := a.List(context.Background()); err == nil {
					t.Fatalf("%s %s accepted", name, kind)
				}
				if _, ok, err := a.TryAcquire(context.Background(), testRequest()); err == nil || ok {
					t.Fatalf("acquire through %s: ok=%v err=%v", kind, ok, err)
				}
				data, err := os.ReadFile(target)
				if err != nil || string(data) != "do not modify" {
					t.Fatalf("link target changed: %q, %v", data, err)
				}
				info, err := os.Stat(target)
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatalf("link target permissions changed: info=%v err=%v", info, err)
				}
			})
		}
	}
}

func TestOwnerSymlinkCannotBeRecoveredOrReleased(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	lease := mustAcquire(t, a, testRequest())
	owner := filepath.Join(root, ownerName(lease.ID()))
	saved := owner + ".saved"
	if err := os.Rename(owner, saved); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(filepath.Dir(root), "canary")
	if err := os.WriteFile(target, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := a.List(context.Background()); err == nil {
		t.Fatal("owner symlink accepted")
	}
	if err := a.Recover(context.Background(), lease.ID()); err == nil {
		t.Fatal("recovered through owner symlink")
	}
	if err := lease.Release(context.Background()); err == nil {
		t.Fatal("released through owner symlink")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "preserve" {
		t.Fatalf("symlink target changed: %q, %v", data, err)
	}
	if err := os.Remove(owner); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, owner); err != nil {
		t.Fatal(err)
	}
	if records := mustList(t, a); len(records) != 1 || !records[0].Active {
		t.Fatalf("original owner lock lost: %+v", records)
	}
	mustRelease(t, lease)
}

func TestSpecialLockFilesAreRejectedWithoutBlocking(t *testing.T) {
	root := testRoot(t)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, transactionName), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	_, err := testAllocator(t, root).List(ctx)
	if err == nil || !strings.Contains(err.Error(), "regular") || time.Since(started) >= time.Second {
		t.Fatalf("FIFO lock was not rejected promptly: %v", err)
	}
}

func TestExistingAncestorSyncFailureStopsTransactions(t *testing.T) {
	root := testRoot(t)
	a := testAllocator(t, root)
	mustList(t, a)
	dir, err := openStateDir(root)
	if err != nil {
		t.Fatal(err)
	}
	last := len(dir.ancestors) - 1
	if last < 0 {
		t.Fatal("expected pinned ancestor directories")
	}
	if err := closeFile(dir.ancestors[last], "test ancestor"); err != nil {
		t.Fatal(err)
	}
	lock, err := transactionLock(context.Background(), dir, true)
	if lock != nil || err == nil || !strings.Contains(err.Error(), "sync ancestor") {
		t.Fatalf("transaction proceeded without durable ancestor: lock=%v err=%v", lock, err)
	}
	dir.ancestors = dir.ancestors[:last]
	if err := dir.close(); err != nil {
		t.Fatal(err)
	}
	if records := mustList(t, a); len(records) != 0 {
		t.Fatalf("failed transaction changed state: %+v", records)
	}
}
