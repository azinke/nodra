//go:build unix

package cache

import (
	"os"
	"syscall"
)

// O_NONBLOCK keeps a file swapped for a FIFO after Lstat from blocking open.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK
