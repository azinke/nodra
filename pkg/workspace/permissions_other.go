//go:build !unix

package workspace

import "io/fs"

func hasMultipleLinks(fs.FileInfo) bool { return false }
