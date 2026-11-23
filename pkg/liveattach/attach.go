// Package liveattach provides same-user, process-local live job shell discovery
// and streaming. Only attempt identities cross the discovery socket; job
// environments and approved secrets remain in the executing backend's memory.
// Attachment supports Linux with pidfds, macOS, and Windows with ConPTY.
package liveattach

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

var ErrUnavailable = errors.New("attempt is not running or does not support live attachment")

// ErrInvalidArgument identifies invalid Attach arguments, including an invalid
// or non-unique attempt prefix, no matching attempt, and an invalid shell path.
var ErrInvalidArgument = errors.New("invalid live attachment argument")

// ErrAttemptFinished lets a backend report ordinary foreground completion when
// its shell observes the container stopping before registration retirement.
var ErrAttemptFinished = errors.New("job attempt finished")
var ErrShellStart = errors.New("cannot start attached shell; check that the shell executable exists in the job environment")
var ErrShellCleanup = errors.New("attached shell cleanup failed")

// Attempt describes a currently executing backend call. Successive job steps
// use the same attempt ID, but never share registrations or shell lifetimes.
type Attempt struct {
	Identity  engine.JobIdentity
	AttemptID string
	Backend   string
}

// Handler runs a fresh shell until it exits or ctx is canceled. It must clean
// up its host-side terminal/client processes before returning. Local handlers
// also clean up the shell session; OCI exec processes may remain in a running
// job container after client disconnect. Its backend must stop/remove that
// container before artifact or secret cleanup. Shell is an absolute path.
// NonTerminalInput reports the client's input mode through ctx.
type Handler func(ctx context.Context, shell string, stdin io.Reader, stdout, stderr io.Writer) error

type registration struct {
	attempt Attempt
	handler Handler
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	sealed  bool
	active  int
	err     error
}

// Registration controls admission and cleanup for an attachable execution.
type Registration struct {
	server *Server
	entry  *registration
}

// Server owns a private endpoint and live registrations. Create it only for an
// active run, share it across runner backends and child runs, and defer Close.
type Server struct {
	mu       sync.Mutex
	listener net.Listener
	path     string
	entries  map[string]*registration
	conns    map[net.Conn]bool
	closed   bool
	wg       sync.WaitGroup
	errors   chan error
}

// DefaultDirectory returns the per-user discovery directory. Callers may use
// an explicit directory to isolate independent installations or tests.
func DefaultDirectory() (string, error) {
	if err := platformError(); err != nil {
		return "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "nodra", "attach"), nil
}

func directory(root string) (string, error) {
	if root == "" {
		return DefaultDirectory()
	}
	if err := platformError(); err != nil {
		return "", err
	}
	return filepath.Abs(root)
}

func NewServer(root string) (*Server, error) {
	root, err := directory(root)
	if err != nil {
		return nil, err
	}
	if err := prepareEndpointDirectory(root); err != nil {
		return nil, err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	listener, path, err := listenEndpoint(root, hex.EncodeToString(nonce[:]))
	if err != nil {
		return nil, fmt.Errorf("listen for live attachment: %w", err)
	}
	server := &Server{listener: listener, path: path, entries: make(map[string]*registration), conns: make(map[net.Conn]bool), errors: make(chan error, 16)}
	server.wg.Add(1)
	go server.accept()
	return server, nil
}

// Register publishes an already-started backend execution. retire must be
// called as soon as the foreground process/container stops, before cleanup.
// It prevents new attachments, cancels client handlers, and waits for host-side
// cleanup. For OCI it does not terminate detached exec descendants: the owning
// backend must remove the job container before returning from Execute.
func (server *Server) Register(ctx context.Context, identity engine.JobIdentity, backend string, handler Handler) (retire func() error, err error) {
	registration, err := server.RegisterRetainable(ctx, identity, backend, handler)
	if err != nil {
		return nil, err
	}
	return registration.Retire, nil
}

// RegisterRetainable publishes an execution whose backend can retain its
// environment after foreground completion, until all current shells exit.
// Call Retire on cancellation or Wait on ordinary completion before cleanup.
func (server *Server) RegisterRetainable(ctx context.Context, identity engine.JobIdentity, backend string, handler Handler) (*Registration, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if identity.RunID == "" || identity.JobID == "" || identity.Attempt < 1 || handler == nil {
		server.reportUnavailable()
		return nil, errors.New("live attachment requires a complete attempt identity and handler")
	}
	id := identity.AttemptID()
	ctx, cancel := context.WithCancel(ctx)
	entry := &registration{attempt: Attempt{Identity: identity, AttemptID: id, Backend: backend}, ctx: ctx, cancel: cancel, handler: handler}
	server.mu.Lock()
	ended := ctx.Err() != nil
	if server.closed || server.entries[id] != nil || ended {
		server.mu.Unlock()
		cancel()
		if !ended {
			server.reportUnavailable()
		}
		return nil, ErrUnavailable
	}

	server.entries[id] = entry
	server.mu.Unlock()
	return &Registration{server: server, entry: entry}, nil
}

// Seal prevents new attachments without interrupting active shells. Its
// result reports whether an attachment was active when admission closed.
func (registration *Registration) Seal() bool {
	server, entry := registration.server, registration.entry
	server.mu.Lock()
	defer server.mu.Unlock()
	entry.sealed = true
	return entry.active != 0
}

// Wait seals the registration and waits for active shells to finish.
// Cancellation of the registration's parent context still stops shells.
func (registration *Registration) Wait() error {
	registration.Seal()
	server, entry := registration.server, registration.entry
	entry.wg.Wait()
	entry.cancel()
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.entries[entry.attempt.AttemptID] == entry {
		delete(server.entries, entry.attempt.AttemptID)
	}
	entry.handler = nil
	return entry.err
}

// Retire seals the registration, cancels active shells, and waits for cleanup.
func (registration *Registration) Retire() error {
	registration.Cancel()
	return registration.Wait()
}

// Cancel seals the registration and cancels active shells. Call Wait before
// cleaning up resources shared by the job and the shells.
func (registration *Registration) Cancel() {
	registration.Seal()
	registration.entry.cancel()
}

// Errors reports optional attachment-registration failures without affecting
// foreground execution. Values are generic and never contain backend secrets.
// The bounded channel is intentionally not closed; callers stop with their run.
func (server *Server) Errors() <-chan error { return server.errors }

func (server *Server) reportUnavailable() {
	select {
	case server.errors <- ErrUnavailable:
	default:
	}
}

func (server *Server) Close() error {
	server.mu.Lock()
	if server.closed {
		server.mu.Unlock()
		return nil
	}
	server.closed = true
	for _, entry := range server.entries {
		entry.cancel()
	}
	conns := make([]net.Conn, 0, len(server.conns))
	for conn := range server.conns {
		conns = append(conns, conn)
	}
	server.mu.Unlock()
	err := server.listener.Close()
	for _, conn := range conns {
		conn.Close()
	}
	server.wg.Wait()
	server.mu.Lock()
	for _, entry := range server.entries {
		entry.handler = nil
		err = errors.Join(err, entry.err)
	}
	clear(server.entries)
	server.mu.Unlock()
	return err
}

func (server *Server) accept() {
	defer server.wg.Done()
	for {
		conn, err := server.listener.Accept()
		if err != nil {
			return
		}
		if err := sameUser(conn); err != nil {
			conn.Close()
			continue
		}
		server.mu.Lock()
		if server.closed {
			server.mu.Unlock()
			conn.Close()
			continue
		}
		server.conns[conn] = true
		server.wg.Add(1)
		server.mu.Unlock()
		go func() {
			defer server.wg.Done()
			defer conn.Close()
			defer func() {
				server.mu.Lock()
				delete(server.conns, conn)
				server.mu.Unlock()
			}()
			server.serve(conn)
		}()
	}
}

type request struct {
	Operation        string
	AttemptID        string
	Shell            string
	Size             Size
	Stream           bool
	NonTerminalInput bool
}

type response struct {
	Attempts  []Attempt
	Error     string
	Streaming bool
	Done      bool
}

const completionWriteTimeout = 2 * time.Second

func (server *Server) serve(conn net.Conn) {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	var req request
	// A request is a single bounded JSON frame. No client-supplied environment
	// values or command arguments are accepted.
	if err := readJSON(conn, &req); err != nil {
		return
	}
	server.mu.Lock()
	if req.Operation == "list" {
		var attempts []Attempt
		for _, entry := range server.entries {
			if !entry.sealed && entry.ctx.Err() == nil {
				attempts = append(attempts, entry.attempt)
			}
		}
		server.mu.Unlock()
		if !req.Stream {
			if err := writeJSON(conn, response{Attempts: attempts}); errors.Is(err, errFrameTooLarge) {
				writeJSON(conn, response{Error: "live attachment list exceeds maximum frame size"})
			}
			return
		}
		for _, attempt := range attempts {
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			if err := writeJSON(conn, response{Attempts: []Attempt{attempt}, Streaming: true}); err != nil {
				if errors.Is(err, errFrameTooLarge) {
					writeJSON(conn, response{Streaming: true, Error: "live attachment attempt exceeds maximum frame size"})
				}
				return
			}
		}
		writeJSON(conn, response{Streaming: true, Done: true})
		return
	}
	entry := server.entries[req.AttemptID]
	if req.Operation != "attach" || entry == nil || entry.sealed || entry.ctx.Err() != nil || ValidateShellForBackend(req.Shell, entry.attempt.Backend) != nil {
		server.mu.Unlock()
		writeJSON(conn, response{Error: ErrUnavailable.Error()})
		return
	}
	entry.wg.Add(1)
	entry.active++
	server.mu.Unlock()
	defer func() {
		server.mu.Lock()
		entry.active--
		server.mu.Unlock()
		entry.wg.Done()
	}()
	if err := writeJSON(conn, response{}); err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	ctx, cancel := context.WithCancel(entry.ctx)
	stopDisconnectWatch := watchDisconnect(ctx, conn, cancel)
	defer stopDisconnectWatch()
	resizes := make(chan Size, 1)
	ctx = context.WithValue(ctx, terminalKey{}, terminalState{initial: req.Size, resizes: resizes})
	ctx = context.WithValue(ctx, nonTerminalInputKey{}, req.NonTerminalInput)
	defer cancel()
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			// Interrupt input, but keep output open long enough to deliver a
			// normal attempt-completion notification after shell cleanup.
			conn.SetReadDeadline(time.Now())
			conn.SetWriteDeadline(time.Now().Add(completionWriteTimeout))
			input.Close()
			writer.Close()
		case <-done:
		}
	}()
	go func() {
		// Decouple bounded input delivery from socket reads. Reading must stay
		// responsive to EOF even when the PTY/handler stops consuming stdin.
		// The independent kernel hangup watch keeps disconnect observable even
		// when this queue and the socket's receive buffer are backpressured.
		inputFrames := make(chan []byte, 8)
		defer func() {
			if inputFrames != nil {
				close(inputFrames)
			}
		}()
		go func(frames <-chan []byte) {
			defer writer.Close()
			for data := range frames {
				if _, err := writer.Write(data); err != nil {
					return
				}
			}
		}(inputFrames)
		eof := false
		for {
			tag, data, err := readFrame(conn)
			if err != nil {
				cancel()
				return
			}
			if tag == 3 {
				if eof {
					cancel()
					return
				}
				// Queued stdin is delivered before EOF. Keep reading the socket
				// afterward so a disconnected client still cancels the handler.
				close(inputFrames)
				inputFrames = nil
				eof = true
				continue
			}
			if tag == 5 {
				var size Size
				if json.Unmarshal(data, &size) != nil || !size.valid() {
					cancel()
					return
				}
				// Keep the newest size if the backend is still applying an
				// earlier change. This reader is the only sender.
				select {
				case <-resizes:
				default:
				}
				resizes <- size
				continue
			}
			if tag != 0 || eof {
				cancel()
				return
			}
			select {
			case inputFrames <- data:
			case <-ctx.Done():
				return
			}
		}
	}()
	stream := &streamWriter{conn: conn}
	err := entry.handler(ctx, req.Shell, input, taggedWriter{stream, 1}, taggedWriter{stream, 2})
	// Release any blocked output writer and give completion frames a fresh
	// bounded window, even if cancellation preceded lengthy shell cleanup.
	conn.SetWriteDeadline(time.Now().Add(completionWriteTimeout))
	ended := errors.Is(err, ErrAttemptFinished)
	if ended {
		err = nil
	}
	if errors.Is(err, ErrShellCleanup) {
		server.mu.Lock()
		entry.err = errors.Join(entry.err, ErrShellCleanup)
		server.mu.Unlock()
	}
	// Never put backend errors on the wire: runtime errors can contain secrets.
	message := ""
	if err != nil {
		message = "attached shell failed"
		for _, known := range []error{ErrShellStart, ErrShellCleanup} {
			if errors.Is(err, known) {
				message = known.Error()
				break
			}
		}
	}
	if (entry.ctx.Err() != nil || ended) && err == nil {
		stream.write(1, []byte("\r\n[Job attempt finished; shell closed.]\r\n"))
	}
	stream.write(3, []byte(message))
}

// ValidateShell validates an explicit shell path. Unlike Attach, it does not
// interpret an empty path as the default shell. It accepts both local and OCI
// paths; Attach validates the path against the selected backend as well.
func ValidateShell(shell string) error {
	if strings.ContainsAny(shell, "\x00\r\n") || (!filepath.IsAbs(shell) && !path.IsAbs(shell)) {
		return fmt.Errorf("%w: shell must be an absolute executable path", ErrInvalidArgument)
	}
	return nil
}

// ValidateShellForBackend validates the path in the job's filesystem, which is
// distinct from the host's filesystem for OCI jobs.
func ValidateShellForBackend(shell, backend string) error {
	isAbs := filepath.IsAbs
	if backend == "oci" {
		isAbs = path.IsAbs
	}
	if !isAbs(shell) || strings.ContainsAny(shell, "\x00\r\n") {
		return fmt.Errorf("%w: shell must be an absolute executable path in the %s job", ErrInvalidArgument, backend)
	}
	return nil
}

type foundAttempt struct {
	Attempt
	socket string
}

// Bound the entire discovery, including empty streamed frames and all servers.
const (
	maxDiscoveryBytes    = 32 * 1024 * 1024
	maxDiscoveryAttempts = 100000
)

type discoveryBudget struct {
	bytes    int
	attempts int
}

func discover(ctx context.Context, root string) ([]foundAttempt, error) {
	root, err := directory(root)
	if err != nil {
		return nil, err
	}
	if err := checkPrivate(root, true); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	files, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var found []foundAttempt
	budget := discoveryBudget{bytes: maxDiscoveryBytes, attempts: maxDiscoveryAttempts}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !endpointName(file.Name()) {
			continue
		}
		socket := filepath.Join(root, file.Name())
		if err := checkPrivate(socket, false); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("check live attachment endpoint: %w", err)
		}
		conn, err := dial(ctx, socket)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if endpointGone(err) {
				continue
			}
			return nil, fmt.Errorf("connect to live attachment endpoint: %w", err)
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		attempts, err := listEndpoint(conn, &budget)
		stop()
		conn.Close()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("list live attachment endpoint: %w", err)
		}
		for _, attempt := range attempts {
			found = append(found, foundAttempt{Attempt: attempt, socket: socket})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return found, nil
}

func listEndpoint(conn net.Conn, budget *discoveryBudget) ([]Attempt, error) {
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeJSON(conn, request{Operation: "list", Stream: true}); err != nil {
		return nil, err
	}
	var attempts []Attempt
	streaming := false
	for {
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		tag, data, err := readFrame(conn)
		if err != nil {
			return nil, err
		}
		if len(data)+5 > budget.bytes {
			return nil, errors.New("live attachment discovery exceeds maximum response size")
		}
		budget.bytes -= len(data) + 5
		if tag != 4 {
			return nil, errors.New("invalid live attachment list response")
		}
		var reply response
		if err := json.Unmarshal(data, &reply); err != nil {
			return nil, err
		}
		if reply.Error != "" {
			return nil, errors.New(reply.Error)
		}
		if streaming && !reply.Streaming {
			return nil, errors.New("invalid live attachment list response")
		}
		if len(reply.Attempts) > budget.attempts {
			return nil, errors.New("live attachment discovery exceeds maximum attempt count")
		}
		budget.attempts -= len(reply.Attempts)
		for _, attempt := range reply.Attempts {
			if attempt.AttemptID != attempt.Identity.AttemptID() {
				return nil, errors.New("invalid live attachment attempt identity")
			}
			attempts = append(attempts, attempt)
		}
		if !reply.Streaming || reply.Done {
			return attempts, nil
		}
		streaming = true
	}
}

// List returns all discovered attempts or an error if discovery is incomplete.
// Discovery is limited to 100,000 attempts and 32 MiB of response frames.
func List(ctx context.Context, root string) ([]Attempt, error) {
	found, err := discover(ctx, root)
	attempts := make([]Attempt, len(found))
	for i := range found {
		attempts[i] = found[i].Attempt
	}
	sort.Slice(attempts, func(i, j int) bool { return attempts[i].AttemptID < attempts[j].AttemptID })
	return attempts, err
}

// Attach selects a unique hexadecimal attempt-ID prefix across active runs.
// Invalid arguments and an unmatched prefix wrap ErrInvalidArgument. An
// unmatched prefix also wraps ErrUnavailable. Empty shell selects the job's
// platform default (the system cmd.exe for native Windows jobs, /bin/sh otherwise).
// Backends allocate a controlling PTY and its combined output is sent to stdout.
// The Unix local backend runs the shell non-interactively with a pipe for
// non-terminal input while retaining the controlling PTY and its output.
// Windows and OCI input remain terminal-backed and may require
// an explicit exit command when finite input ends. Interactive callers should
// enter raw mode and restore their terminal afterward. Cancellation interrupts
// a network stream; stdin must be a file, in-memory reader, or ContextReader.
// Attach never closes a caller's terminal and joins its input reader before returning.
func Attach(ctx context.Context, root, attemptPrefix, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(attemptPrefix) == 0 || len(attemptPrefix) > 64 {
		return fmt.Errorf("%w: an attempt ID or unambiguous prefix is required", ErrInvalidArgument)
	}
	if _, err := hex.DecodeString(attemptPrefix + strings.Repeat("0", len(attemptPrefix)%2)); err != nil {
		return fmt.Errorf("%w: attempt ID prefix must be hexadecimal", ErrInvalidArgument)
	}
	if shell != "" {
		if err := ValidateShell(shell); err != nil {
			return err
		}
	}
	if err := validateInput(stdin); err != nil {
		return err
	}
	// Capture terminal identity before discovery/handshake: a hangup can make
	// IsTerminal fail before the asynchronous reader gets scheduled.
	terminalInput := inputIsTerminal(stdin)
	ctx = context.WithValue(ctx, inputTerminalKey{}, terminalInput)
	found, err := discover(ctx, root)
	if err != nil {
		return err
	}
	var selected *foundAttempt
	attemptPrefix = strings.ToLower(attemptPrefix)
	for i := range found {
		if strings.HasPrefix(found[i].AttemptID, attemptPrefix) {
			if selected != nil {
				return fmt.Errorf("%w: attempt ID prefix is ambiguous", ErrInvalidArgument)
			}
			selected = &found[i]
		}
	}
	if selected == nil {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, ErrUnavailable)
	}
	return attachAttempt(ctx, *selected, shell, stdin, stdout, stderr)
}

// AttachIdentity attaches to an exact attempt published by this server. A
// run's viewer already knows its server and does not need global discovery.
func (server *Server) AttachIdentity(ctx context.Context, identity engine.JobIdentity, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := validateInput(stdin); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, inputTerminalKey{}, inputIsTerminal(stdin))
	server.mu.Lock()
	entry := server.entries[identity.AttemptID()]
	if server.closed || entry == nil || entry.sealed || entry.ctx.Err() != nil {
		server.mu.Unlock()
		return ErrUnavailable
	}
	attempt := foundAttempt{Attempt: entry.attempt, socket: server.path}
	server.mu.Unlock()
	return attachAttempt(ctx, attempt, shell, stdin, stdout, stderr)
}

func attachAttempt(ctx context.Context, selected foundAttempt, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
	if shell == "" {
		shell = "/bin/sh"
		if selected.Backend != "oci" {
			var err error
			shell, err = defaultLocalShell()
			if err != nil {
				return err
			}
		}
	}
	if err := ValidateShellForBackend(shell, selected.Backend); err != nil {
		return err
	}
	conn, err := dial(ctx, selected.socket)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	defer conn.Close()
	stopCancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopCancel()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	terminalInput, _ := ctx.Value(inputTerminalKey{}).(bool)
	if err := writeJSON(conn, request{Operation: "attach", AttemptID: selected.AttemptID, Shell: shell, Size: inputSize(stdin, stdout), NonTerminalInput: !terminalInput}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if reply.Error != "" {
		if reply.Error != ErrUnavailable.Error() {
			return errors.New(reply.Error)
		}
		return ErrUnavailable
	}
	conn.SetDeadline(time.Time{})
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	stream := &streamWriter{conn: conn}
	stopResize := watchResize(stdin, stdout, func(size Size) {
		data, _ := json.Marshal(size)
		stream.write(5, data)
	})
	inputCtx, inputCancel := context.WithCancel(ctx)
	inputDone := make(chan struct{})
	defer func() {
		inputCancel()
		conn.Close()
		stopResize()
		<-inputDone
	}()
	go func() {
		defer close(inputDone)
		if stdin != nil {
			if err := copyInput(inputCtx, taggedWriter{stream, 0}, stdin); err != nil {
				conn.Close()
				return
			}
		}
		stream.write(3, nil)
	}()
	for {
		tag, data, err := readFrame(conn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return ErrUnavailable
		}
		switch tag {
		case 1:
			_, err = stdout.Write(data)
		case 2:
			_, err = stderr.Write(data)
		case 3:
			if len(data) > 0 {
				return errors.New(string(data))
			}
			return nil
		default:
			return errors.New("invalid live attachment response")
		}
		if err != nil {
			return err
		}
	}
}

// AttachIdentity selects the exact attempt reported by a viewer.
func AttachIdentity(ctx context.Context, root string, identity engine.JobIdentity, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
	return Attach(ctx, root, identity.AttemptID(), shell, stdin, stdout, stderr)
}

func writeJSON(writer io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeFrame(writer, 4, data)
}

func readJSON(reader io.Reader, value any) error {
	tag, data, err := readFrame(reader)
	if err != nil {
		return err
	}
	if tag != 4 {
		return errors.New("invalid live attachment request")
	}
	return json.Unmarshal(data, value)
}
