package ui

import (
	"fmt"
	"io"
	"os"
	"sort"

	"github.com/azinke/nodra/internal/termsafe"
)

const (
	viewerIndexInterval = 128
	viewerIndexLongLine = 64 * 1024
)

// Preserve filter state so a CRLF split at a checkpoint remains one line.
type viewerCheckpoint struct {
	offset int64
	line   int
	filter termsafe.Filter
	empty  bool
}

type viewerIndex struct {
	offset      int64
	filter      termsafe.Filter
	complete    int
	partial     bool
	checkpoints []viewerCheckpoint
	recent      [viewerIndexInterval]viewerCheckpoint
}

func (index *viewerIndex) update(file *os.File, size int64) error {
	if size < index.offset {
		*index = viewerIndex{}
	}
	if len(index.checkpoints) == 0 {
		index.checkpoints = append(index.checkpoints, viewerCheckpoint{})
	}
	var data [32 * 1024]byte
	for index.offset < size {
		length := min(int64(len(data)), size-index.offset)
		n, err := file.ReadAt(data[:length], index.offset)
		if err != nil {
			return fmt.Errorf("read viewer spool: %w", err)
		}
		if n != int(length) {
			return fmt.Errorf("read viewer spool: %w", io.ErrUnexpectedEOF)
		}
		for i, value := range data[:n] {
			safe, ok := index.filter.Next(value)
			if !ok {
				continue
			}
			if safe == '\n' {
				index.complete++
				end := index.offset + int64(i) + 1
				checkpoint := viewerCheckpoint{
					offset: end,
					line:   index.complete,
					filter: index.filter,
					empty:  !index.partial,
				}
				index.partial = false
				index.recent[(index.complete-1)%len(index.recent)] = checkpoint
				if index.complete%viewerIndexInterval == 0 ||
					end-index.checkpoints[len(index.checkpoints)-1].offset >= viewerIndexLongLine {
					index.checkpoints = append(index.checkpoints, checkpoint)
				}
			} else {
				index.partial = true
			}
		}
		index.offset += int64(n)
	}
	return nil
}

func (index *viewerIndex) checkpoint(line int) viewerCheckpoint {
	recentLine := min(line, index.complete)
	if recentLine > 0 {
		recent := index.recent[(recentLine-1)%len(index.recent)]
		if recent.line == recentLine {
			return recent
		}
	}
	i := sort.Search(len(index.checkpoints), func(i int) bool {
		return index.checkpoints[i].line > line
	})
	return index.checkpoints[i-1]
}

func (index *viewerIndex) total() int {
	if index.partial {
		return index.complete + 1
	}
	return index.complete
}
