package ui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/azinke/nodra/internal/termsafe"
	"golang.org/x/term"
)

// logViewer is used under the reporter's lock; it is not concurrency-safe.
type logViewer struct {
	file        *os.File
	path        string
	jobPaths    map[string]string
	jobFiles    []viewerJobFile
	index       viewerIndex
	jobIndexes  map[string]*viewerIndex
	preview     viewerPreviewLines
	jobPreviews map[string]*viewerPreviewLines
	jobSource   func() (string, string)
	color       bool
	fd          int
	state       *term.State
	suspended   bool
	active      bool
	interrupted bool
	closed      bool
	escape      string
	escapeAt    time.Time
	top         int
	total       int
	page        int
	follow      bool
	revision    uint64
	onKey       func(string)
	onOpen      func()
	shellKey    bool
	notice      string
}

type viewerPreviewLines struct {
	lines   map[int]struct{}
	line    int
	current bool
}

func (lines *viewerPreviewLines) append(data []byte, preview bool) {
	for _, value := range data {
		if preview && value != '\n' {
			lines.current = true
		}
		if value == '\n' {
			if lines.current {
				if lines.lines == nil {
					lines.lines = make(map[int]struct{})
				}
				lines.lines[lines.line] = struct{}{}
			}
			lines.line++
			lines.current = false
		}
	}
}

// savedPreviewSplitter marks saved-log lines starting with "$ " as command
// previews, since persisted logs do not retain the preview stream.
type savedPreviewSplitter struct {
	viewer    *logViewer
	prefix    []byte
	lineStart bool
	preview   bool
}

func (s *savedPreviewSplitter) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		if s.lineStart {
			value := data[0]
			data = data[1:]
			s.prefix = append(s.prefix, value)
			if value != '\n' && len(s.prefix) < 2 {
				continue
			}
			s.preview = string(s.prefix) == "$ "
			s.lineStart = value == '\n'
			if err := s.flush(); err != nil {
				return 0, err
			}
			continue
		}
		end := bytes.IndexByte(data, '\n') + 1
		if end == 0 {
			end = len(data)
		} else {
			s.lineStart = true
		}
		if err := s.write(data[:end]); err != nil {
			return 0, err
		}
		data = data[end:]
	}
	return n, nil
}

func (s *savedPreviewSplitter) flush() error {
	if len(s.prefix) == 0 {
		return nil
	}
	err := s.write(s.prefix)
	s.prefix = s.prefix[:0]
	return err
}

func (s *savedPreviewSplitter) close() error {
	s.preview = false
	return s.flush()
}

func (s *savedPreviewSplitter) write(data []byte) error {
	write := s.viewer.Write
	if s.preview {
		write = s.viewer.writePreview
	}
	_, err := write(data)
	return err
}

func (lines *viewerPreviewLines) isPreview(line int) bool {
	if lines == nil {
		return false
	}
	if _, ok := lines.lines[line]; ok {
		return true
	}
	return line == lines.line && lines.current
}

type viewerJobFile struct {
	key  string
	file *os.File
}

const maxOpenViewerJobFiles = 16

func newLogViewer(input io.Reader) (*logViewer, error) {
	file, ok := input.(interface{ Fd() uintptr })
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return nil, nil
	}
	if err := viewerPlatformSupported(); err != nil {
		return nil, err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("viewer cache directory: %w", err)
	}
	dir := filepath.Join(cache, "nodra")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("viewer cache directory: %w", err)
	}
	spool, err := os.CreateTemp(dir, ".viewer-*")
	if err != nil {
		return nil, fmt.Errorf("create viewer spool: %w", err)
	}
	fd := int(file.Fd())
	state, err := viewerMakeRaw(fd)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("set viewer terminal raw: %w", err), spool.Close(), os.Remove(spool.Name()))
	}
	return &logViewer{file: spool, path: spool.Name(), fd: fd, state: state, follow: true, page: 1}, nil
}

func (v *logViewer) Write(p []byte) (int, error) {
	if v.closed {
		return 0, os.ErrClosed
	}
	n, err := v.file.Write(p)
	if n > 0 {
		v.preview.append(p[:n], false)
		v.revision++
	}
	return n, err
}

func (v *logViewer) writePreview(p []byte) (int, error) {
	if v.closed {
		return 0, os.ErrClosed
	}
	n, err := v.file.Write(p)
	if n > 0 {
		v.preview.append(p[:n], true)
		v.revision++
	}
	return n, err
}

func (v *logViewer) writeJob(key string, p []byte) error {
	return v.writeJobWithPreview(key, p, false)
}

func (v *logViewer) writeJobPreview(key string, p []byte) error {
	return v.writeJobWithPreview(key, p, true)
}

func (v *logViewer) writeJobWithPreview(key string, p []byte, preview bool) error {
	if v.closed {
		return os.ErrClosed
	}
	if v.jobPaths == nil {
		v.jobPaths = make(map[string]string)
	}
	for i, cached := range v.jobFiles {
		if cached.key == key {
			copy(v.jobFiles[i:], v.jobFiles[i+1:])
			v.jobFiles[len(v.jobFiles)-1] = cached
			if err := writeFull(cached.file, p); err != nil {
				return err
			}
			if len(p) > 0 {
				v.jobPreviewState(key).append(p, preview)
				v.revision++
			}
			return nil
		}
	}
	if len(v.jobFiles) == maxOpenViewerJobFiles {
		oldest := v.jobFiles[0]
		v.jobFiles = v.jobFiles[1:]
		if err := oldest.file.Close(); err != nil {
			return fmt.Errorf("close viewer job spool: %w", err)
		}
	}
	path := v.jobPaths[key]
	var file *os.File
	var err error
	if path == "" {
		file, err = os.CreateTemp(filepath.Dir(v.path), ".viewer-job-*")
		if err == nil {
			path = file.Name()
			v.jobPaths[key] = path
		}
	} else {
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	}
	if err != nil {
		return err
	}
	v.jobFiles = append(v.jobFiles, viewerJobFile{key: key, file: file})
	err = writeFull(file, p)
	if err == nil && len(p) > 0 {
		v.jobPreviewState(key).append(p, preview)
		v.revision++
	}
	return err
}

func (v *logViewer) jobPreviewState(key string) *viewerPreviewLines {
	if v.jobPreviews == nil {
		v.jobPreviews = make(map[string]*viewerPreviewLines)
	}
	if v.jobPreviews[key] == nil {
		v.jobPreviews[key] = &viewerPreviewLines{}
	}
	return v.jobPreviews[key]
}

func (v *logViewer) Active() bool { return v.active }

// Interrupted reports a raw Ctrl-C. The caller should cancel the run.
func (v *logViewer) Interrupted() bool { return v.interrupted }

func (v *logViewer) Poll() error {
	if v.closed {
		return os.ErrClosed
	}
	v.shellKey = false
	var data [8]byte
	// Bound work per tick even if another process continuously writes input.
	for i := 0; i < 4096; i++ {
		n, err := viewerReadInput(v.fd, data[:])
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
		for _, b := range data[:n] {
			v.key(b)
		}
		if v.shellKey {
			break
		}
	}
	if v.escape != "" && time.Since(v.escapeAt) >= 100*time.Millisecond {
		bare := v.escape == "\x1b"
		v.escape = ""
		if bare && v.active {
			v.setActive(false)
		}
	}
	return nil
}

func (v *logViewer) key(b byte) {
	if b == 3 {
		v.interrupted = true
		return
	}
	if v.escape != "" {
		v.escape += string(b)
		seq := v.escape
		switch seq {
		case "\x1bOR", "\x1b[13~":
			v.shellKey = true
		case "\x1bOQ", "\x1b[12~":
			v.setActive(!v.active)
			if v.active && v.onOpen != nil {
				v.onOpen()
				v.top, v.total, v.follow = 0, 0, true
			}
		case "\x1b[A", "\x1b[B", "\x1b[5~", "\x1b[6~", "\x1b[H", "\x1b[F", "\x1b[1~", "\x1b[4~", "\x1b[7~", "\x1b[8~", "\x1bOH", "\x1bOF":
			if v.active {
				v.navigate(seq)
			} else if v.onKey != nil {
				v.onKey(seq)
			}
		default:
			for _, known := range []string{"\x1bOQ", "\x1b[12~", "\x1bOR", "\x1b[13~", "\x1b[A", "\x1b[B", "\x1b[5~", "\x1b[6~", "\x1b[H", "\x1b[F", "\x1b[1~", "\x1b[4~", "\x1b[7~", "\x1b[8~", "\x1bOH", "\x1bOF"} {
				if strings.HasPrefix(known, seq) {
					return
				}
			}
			// A bare Escape followed by a normal key closes the viewer.
			if len(seq) == 2 && b != '[' && b != 'O' && v.active {
				v.setActive(false)
			}
		}
		v.escape = ""
		return
	}
	if b == 0x1b {
		v.escape, v.escapeAt = "\x1b", time.Now()
	} else if b == 'q' && v.active {
		v.setActive(false)
	} else if (b == '\r' || b == '\n') && !v.active && v.onKey != nil {
		v.onKey(string(b))
	}
}

func (v *logViewer) setActive(active bool) {
	v.active = active
	v.notice = ""
	v.revision++
}

func (v *logViewer) suspend() error {
	if v.state == nil || v.suspended {
		return nil
	}
	if err := term.Restore(v.fd, v.state); err != nil {
		return fmt.Errorf("restore viewer terminal: %w", err)
	}
	v.suspended = true
	return nil
}

func (v *logViewer) resume() error {
	if !v.suspended {
		return nil
	}
	if _, err := viewerMakeRaw(v.fd); err != nil {
		return fmt.Errorf("set viewer terminal raw: %w", err)
	}
	v.suspended = false
	return nil
}

func (v *logViewer) navigate(seq string) {
	last := max(0, v.total-v.page)
	switch seq {
	case "\x1b[H", "\x1b[1~", "\x1b[7~", "\x1bOH":
		v.top, v.follow = 0, false
	case "\x1b[F", "\x1b[4~", "\x1b[8~", "\x1bOF":
		v.top, v.follow = last, true
	case "\x1b[A":
		v.top, v.follow = max(0, v.top-1), false
	case "\x1b[5~":
		v.top, v.follow = max(0, v.top-v.page), false
	case "\x1b[B":
		v.top = min(last, v.top+1)
		v.follow = v.top == last
	case "\x1b[6~":
		v.top = min(last, v.top+v.page)
		v.follow = v.top == last
	}
	v.revision++
}

// filteredViewerReader bounds storage independently of input line length.
type filteredViewerReader struct {
	reader *bufio.Reader
	filter termsafe.Filter
}

func (r *filteredViewerReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		b, err := r.reader.ReadByte()
		if err != nil {
			if n > 0 {
				return n, nil
			}
			return 0, err
		}
		if b, ok := r.filter.Next(b); ok {
			p[n] = b
			n++
		}
	}
	return n, nil
}

// Lines returns one header and at most height-1 log lines. Long lines are
// clipped while streaming, without storing the rest of the line in memory.
func (v *logViewer) Lines(width, height int) ([]string, error) {
	if v.closed {
		return nil, os.ErrClosed
	}
	if width <= 0 || height <= 0 {
		return []string{}, nil
	}
	width, height = min(width, 4096), min(height, 10000)
	frame := func(header string, selected []string) []string {
		if v.notice != "" && height == 1 {
			return []string{viewerClip(safeInline(v.notice), width)}
		}
		lines := []string{viewerClip(header, width)}
		if v.notice != "" {
			lines = append(lines, viewerClip(safeInline(v.notice), width))
		}
		return append(lines, selected...)
	}
	rows := height - 1
	if v.notice != "" {
		rows = max(0, rows-1)
	}
	v.page = max(1, rows)
	file := v.file
	index := &v.index
	previewLines := &v.preview
	title := "Full output"
	if v.jobSource != nil {
		key, name := v.jobSource()
		if name == "" {
			return frame("Select a job to view its output  F2/Esc/q close", nil), nil
		}
		title = "Output: " + safeInline(name)
		path := v.jobPaths[key]
		if path == "" {
			v.total, v.top = 0, 0
			return frame(title+"  0-0/0  F2/Esc/q close", nil), nil
		}
		previewLines = v.jobPreviews[key]
		var err error
		file, err = os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		if v.jobIndexes == nil {
			v.jobIndexes = make(map[string]*viewerIndex)
		}
		index = v.jobIndexes[key]
		if index == nil {
			index = &viewerIndex{}
			v.jobIndexes[key] = index
		}
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if err := index.update(file, info.Size()); err != nil {
		return nil, err
	}
	total := index.total()
	last := max(0, total-rows)
	if v.follow {
		v.top = last
	} else if v.top > last {
		v.top = last
	}
	checkpoint := index.checkpoint(v.top)
	section := io.NewSectionReader(file, 0, info.Size())
	raw := bufio.NewReader(section)
	filtered := &filteredViewerReader{reader: raw}
	reader := bufio.NewReader(filtered)
	seek := func(checkpoint viewerCheckpoint) error {
		if _, err := section.Seek(checkpoint.offset, io.SeekStart); err != nil {
			return err
		}
		raw.Reset(section)
		filtered.filter = checkpoint.filter
		reader.Reset(filtered)
		return nil
	}
	if err := seek(checkpoint); err != nil {
		return nil, err
	}
	selected := make([]string, 0, rows)
	var line strings.Builder
	position := checkpoint.line
	hasData, clipped := false, false
	var next viewerCheckpoint
	emit := func() {
		if position >= v.top && len(selected) < rows {
			text := line.String()
			if v.color && previewLines.isPreview(position) {
				text = "\x1b[36m" + text + "\x1b[0m"
			}
			selected = append(selected, text)
		}
		position++
		line.Reset()
		hasData = false
		clipped = false
	}
	for len(selected) < rows && position < total {
		if !hasData && !clipped {
			next = index.checkpoint(position + 1)
			if next.line == position+1 && next.empty {
				emit()
				if err := seek(next); err != nil {
					return nil, err
				}
				continue
			}
		}
		r, _, readErr := reader.ReadRune()
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return nil, readErr
			}
			break
		}
		if r == '\n' {
			emit()
			continue
		}
		hasData = true
		if position < v.top {
			continue
		}
		if r == '\t' {
			r = ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if !clipped && line.Len()+utf8.RuneLen(r) <= width {
			line.WriteRune(r)
		} else if !clipped {
			clipped = true
			if len(selected) == rows-1 || position+1 >= total {
				emit()
				break
			}
			if next.line == position+1 {
				emit()
				if err := seek(next); err != nil {
					return nil, err
				}
			}
		}
	}
	if hasData {
		emit()
	}
	v.total = total
	header := fmt.Sprintf("%s  %d-%d/%d  ↑↓ PgUp/PgDn Home/End  F2/Esc/q close", title, min(total, v.top+1), min(total, v.top+rows), total)
	return frame(header, selected), nil
}

func viewerClip(s string, width int) string {
	if len(s) <= width {
		return s
	}
	s = s[:width]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func (v *logViewer) Close() error {
	if v.closed {
		return nil
	}
	v.closed = true
	var restore error
	if v.state != nil {
		restore = term.Restore(v.fd, v.state)
	}
	result := errors.Join(restore, v.file.Close(), os.Remove(v.path))
	for _, cached := range v.jobFiles {
		result = errors.Join(result, cached.file.Close())
	}
	for _, path := range v.jobPaths {
		result = errors.Join(result, os.Remove(path))
	}
	return result
}

// ViewLog displays a complete log in an alternate screen until closed or cancelled.
func ViewLog(ctx context.Context, input io.Reader, output io.Writer, color bool, copyLog func(io.Writer) error) (result error) {
	v, err := newLogViewer(input)
	if err != nil {
		return err
	}
	if v == nil {
		return errors.New("interactive log viewer requires a terminal input")
	}
	defer func() { result = errors.Join(result, v.Close()) }()
	v.color = color
	outFile, ok := output.(interface{ Fd() uintptr })
	if !ok || !term.IsTerminal(int(outFile.Fd())) {
		return errors.New("interactive log viewer requires a terminal output")
	}
	if copyLog == nil {
		return errors.New("interactive log viewer requires a log source")
	}
	splitter := &savedPreviewSplitter{viewer: v, lineStart: true}
	if err := copyLog(termsafe.NewWriter(&viewerContextWriter{ctx: ctx, output: splitter})); err != nil {
		return err
	}
	if err := splitter.close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Always attempt screen restoration, including after a partial write.
	defer func() {
		result = errors.Join(result, viewerWriteString(output, "\x1b[?25h\x1b[?1049l"))
	}()
	if err := viewerWriteString(output, "\x1b[?1049h\x1b[?25l"); err != nil {
		return err
	}
	v.active = true
	var revision uint64 = ^uint64(0)
	lastWidth, lastHeight := -1, -1
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for v.active {
		width, height, err := term.GetSize(int(outFile.Fd()))
		if err != nil {
			return err
		}
		if revision != v.revision || width != lastWidth || height != lastHeight {
			lines, err := v.Lines(max(1, width-1), height)
			if err != nil {
				return err
			}
			if err := viewerWriteString(output, "\x1b[H\x1b[2J"+strings.Join(lines, "\r\n")); err != nil {
				return err
			}
			revision, lastWidth, lastHeight = v.revision, width, height
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := v.Poll(); err != nil {
				return err
			}
			if v.Interrupted() {
				return context.Canceled
			}
		}
	}
	return nil
}

func viewerWriteString(w io.Writer, s string) error {
	n, err := io.WriteString(w, s)
	if err == nil && n != len(s) {
		return io.ErrShortWrite
	}
	return err
}

type viewerContextWriter struct {
	ctx    context.Context
	output io.Writer
}

func (w *viewerContextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.output.Write(p)
}
