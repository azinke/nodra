//go:build linux

package artifact

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func openDirectory(name string) (int, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return -1, err
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Clean(absolute), "/"), string(filepath.Separator)) {
		if part == "" {
			continue
		}
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			return -1, errors.Join(fmt.Errorf("open directory component %q without following symlinks: %w", part, openErr), unix.Close(fd))
		}
		if closeErr := unix.Close(fd); closeErr != nil {
			return -1, errors.Join(closeErr, unix.Close(next))
		}
		fd = next
	}
	return fd, nil
}

// openArtifactPath returns an O_PATH descriptor of name. With O_NOFOLLOW in
// flags, name itself may be a symbolic link.
func openArtifactPath(rootFD int, name string, flags int) (int, error) {
	fd, err := unix.Openat2(rootFD, name, &unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_CLOEXEC | flags),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV),
	})
	if err != nil {
		return -1, fmt.Errorf("open artifact %q with openat2 no-symlink/no-mount resolution: %w", name, err)
	}
	return fd, nil
}

func openArtifact(rootFD int, name string) (resultFD int, resultErr error) {
	pathFD, err := openArtifactPath(rootFD, name, 0)
	if err != nil {
		return -1, err
	}
	defer func() {
		if err := unix.Close(pathFD); err != nil {
			if resultFD >= 0 {
				err = errors.Join(err, unix.Close(resultFD))
				resultFD = -1
			}
			resultErr = errors.Join(resultErr, err)
		}
	}()
	var pathInfo unix.Stat_t
	if err := unix.Fstat(pathFD, &pathInfo); err != nil {
		return -1, err
	}
	if pathInfo.Mode&unix.S_IFMT != unix.S_IFREG || pathInfo.Nlink != 1 {
		return -1, fmt.Errorf("artifact %q must be a single-link regular file", name)
	}
	// O_PATH rejects special files before invoking their open handlers. procfs
	// resolves this pinned descriptor, not the untrusted workspace path.
	fd, err := unix.Open(fmt.Sprintf("/proc/self/fd/%d", pathFD), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return -1, fmt.Errorf("open validated artifact descriptor %q: %w", name, err)
	}
	var fileInfo unix.Stat_t
	if err := unix.Fstat(fd, &fileInfo); err != nil {
		return -1, errors.Join(err, unix.Close(fd))
	}
	if fileInfo.Mode&unix.S_IFMT != unix.S_IFREG || fileInfo.Nlink != 1 ||
		fileInfo.Dev != pathInfo.Dev || fileInfo.Ino != pathInfo.Ino {
		return -1, errors.Join(fmt.Errorf("artifact %q changed during secure open", name), unix.Close(fd))
	}
	return fd, nil
}
