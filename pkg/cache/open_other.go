//go:build !unix

package cache

import "os"

const readFlags = os.O_RDONLY
