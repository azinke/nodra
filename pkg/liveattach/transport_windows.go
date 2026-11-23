//go:build windows

package liveattach

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// The marker is a private, empty file. The pipe name is derived from its path
// and the current logon and integrity level, never from marker contents.
func endpointName(name string) bool {
	nonce, ok := strings.CutSuffix(name, ".pipe")
	if !ok || len(nonce) != 24 {
		return false
	}
	_, err := hex.DecodeString(nonce)
	return err == nil
}

func endpointGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) || errors.Is(err, windows.ERROR_BROKEN_PIPE)
}

func prepareEndpointDirectory(root string) error {
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sa, err := privateEndpointAttributes(user.User.Sid.String())
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(path, sa); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("create attachment directory: %w", err)
	}
	return checkPrivate(root, true)
}

func privateEndpointAttributes(sid string) (*windows.SecurityAttributes, error) {
	descriptor, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;" + sid + ")")
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}, nil
}

// Check the opened object and its DACL without modifying existing paths.
// Only the same user may write either the discovery directory or its markers.
func checkPrivate(path string, dir bool) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if errors.Is(err, windows.ERROR_DELETE_PENDING) {
		// A concurrent listener shutdown already removed this endpoint.
		return os.ErrNotExist
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		dir != (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) || !dir && info.NumberOfLinks != 1 {
		return errors.New("live attachment endpoint must not be a reparse point or hard link")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(user.User.Sid) || control&windows.SE_DACL_PROTECTED == 0 || dacl == nil || dacl.AceCount != 1 {
		return errors.New("live attachment endpoint must be private and owned by the current user")
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return err
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != 0 ||
		!(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(user.User.Sid) {
		return errors.New("live attachment endpoint must grant access only to the current user")
	}
	return nil
}

type pipeIdentity struct {
	user, logon, integrity string
}

func tokenPipeIdentity(token windows.Token) (pipeIdentity, error) {
	user, err := token.GetTokenUser()
	if err != nil {
		return pipeIdentity{}, err
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return pipeIdentity{}, err
	}
	var identity pipeIdentity
	identity.user = user.User.Sid.String()
	for _, group := range groups.AllGroups() {
		if group.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			identity.logon = group.Sid.String()
			break
		}
	}
	if identity.logon == "" {
		return pipeIdentity{}, errors.New("live attachment requires a Windows logon SID")
	}
	var size uint32
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, nil, 0, &size); !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return pipeIdentity{}, fmt.Errorf("query Windows process integrity: %w", err)
	}
	if size < uint32(unsafe.Sizeof(windows.Tokenmandatorylabel{})) || size > 4096 {
		return pipeIdentity{}, errors.New("invalid Windows process integrity label")
	}
	// Use aligned storage for the TOKEN_MANDATORY_LABEL and its variable SID.
	wordSize := uint32(unsafe.Sizeof(uintptr(0)))
	data := make([]uintptr, (size+wordSize-1)/wordSize)
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&data[0])), size, &size); err != nil {
		return pipeIdentity{}, err
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&data[0]))
	if label.Label.Sid == nil || !label.Label.Sid.IsValid() {
		return pipeIdentity{}, errors.New("invalid Windows process integrity SID")
	}
	identity.integrity = label.Label.Sid.String()
	runtime.KeepAlive(data)
	return identity, nil
}

func windowsPipeName(marker string, identity pipeIdentity) string {
	scope := identity.user + "\x00" + identity.logon + "\x00" + identity.integrity
	digest := sha256.Sum256([]byte(strings.ToUpper(marker) + "\x00" + scope))
	return fmt.Sprintf("\\\\.\\pipe\\nodra-attach-%x", digest)
}

func listenEndpoint(root, nonce string) (net.Listener, string, error) {
	marker := filepath.Join(root, nonce+".pipe")
	identity, err := tokenPipeIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		return nil, "", err
	}
	// go-winio creates the first instance exclusively and rejects remote
	// clients. Restrict the DACL to our logon and block lower integrity peers.
	descriptor := "O:" + identity.user + "D:P(A;;GRGW;;;" + identity.logon + ")(A;;0x0;;;OW)S:(ML;;NRNWNX;;;" + identity.integrity + ")"
	listener, err := winio.ListenPipe(windowsPipeName(marker, identity), &winio.PipeConfig{SecurityDescriptor: descriptor})
	if err != nil {
		return nil, "", err
	}
	markerHandle, err := publishPipeMarker(marker, identity.user)
	if err != nil {
		listener.Close()
		return nil, "", err
	}
	return &windowsPipeListener{Listener: listener, marker: markerHandle, identity: identity}, marker, nil
}

func publishPipeMarker(marker, userSID string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(marker)
	if err != nil {
		return windows.InvalidHandle, err
	}
	sa, err := privateEndpointAttributes(userSID)
	if err != nil {
		return windows.InvalidHandle, err
	}
	// Keep this handle open while the listener exists. Windows removes the
	// marker even when the process exits without closing the server.
	return windows.CreateFile(name, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,
		sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
}

type windowsPipeListener struct {
	net.Listener
	marker   windows.Handle
	identity pipeIdentity
}

func (listener *windowsPipeListener) Accept() (net.Conn, error) {
	conn, err := listener.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &windowsPipeConn{Conn: conn, server: true, identity: listener.identity}, nil
}

func (listener *windowsPipeListener) Close() error {
	return errors.Join(windows.CloseHandle(listener.marker), listener.Listener.Close())
}

type windowsPipeConn struct {
	net.Conn
	mu       sync.Mutex
	closed   bool
	server   bool
	identity pipeIdentity
}

// go-winio exposes the handle but does not synchronize Fd with Close. Keep
// our short native queries under a lock so a recycled handle is never used.
func (conn *windowsPipeConn) control(f func(windows.Handle) error) error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.closed {
		return net.ErrClosed
	}
	handle, ok := conn.Conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("live attachment requires a Windows named pipe")
	}
	return f(windows.Handle(handle.Fd()))
}

func (conn *windowsPipeConn) Close() error {
	conn.mu.Lock()
	if conn.closed {
		conn.mu.Unlock()
		return nil
	}
	conn.closed = true
	conn.mu.Unlock()
	return conn.Conn.Close()
}

func sameUser(conn net.Conn) error {
	pipe, ok := conn.(*windowsPipeConn)
	if !ok {
		return errors.New("live attachment requires a Windows named pipe")
	}
	return pipe.control(func(handle windows.Handle) error {
		peerPID := windows.GetNamedPipeServerProcessId
		if pipe.server {
			peerPID = windows.GetNamedPipeClientProcessId
		} else if err := verifyPipeSecurity(handle, pipe.identity); err != nil {
			return err
		}
		var pid uint32
		if err := peerPID(handle, &pid); err != nil {
			return err
		}
		process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(process)
		var token windows.Token
		if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
			return err
		}
		defer token.Close()
		identity, err := tokenPipeIdentity(token)
		if err != nil {
			return err
		}
		if identity != pipe.identity {
			return errors.New("live attachment peer belongs to another user, logon or integrity level")
		}
		// Do not trust a PID from a pipe whose peer already disconnected.
		return connectedPipe(handle)
	})
}

// On the client, check the pipe object that is open, in addition to the
// process token. A reused server PID cannot authenticate a lookalike pipe
// that was created by another account or at a lower integrity level.
func verifyPipeSecurity(handle windows.Handle, identity pipeIdentity) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if owner == nil || owner.String() != identity.user {
		return errors.New("live attachment pipe is owned by another user")
	}
	sacl, _, err := sd.SACL()
	if err != nil {
		return err
	}
	if sacl == nil || sacl.AceCount != 1 {
		return errors.New("live attachment pipe is missing its mandatory integrity label")
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(sacl, 0, &ace); err != nil {
		return err
	}
	// SYSTEM_MANDATORY_LABEL_ACE has the same layout as ACCESS_ALLOWED_ACE.
	const mandatoryLabelACE = 0x11
	const noWriteOrReadUp = 0x3
	if ace.Header.AceType != mandatoryLabelACE || ace.Mask&noWriteOrReadUp != noWriteOrReadUp ||
		(*windows.SID)(unsafe.Pointer(&ace.SidStart)).String() != identity.integrity {
		return errors.New("live attachment pipe has an unexpected integrity label")
	}
	return nil
}

func dial(ctx context.Context, marker string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkPrivate(marker, false); err != nil {
		return nil, err
	}
	identity, err := tokenPipeIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := winio.DialPipeContext(ctx, windowsPipeName(marker, identity))
	if err != nil {
		return nil, err
	}
	wrapped := &windowsPipeConn{Conn: conn, identity: identity}
	if err := sameUser(wrapped); err != nil {
		wrapped.Close()
		return nil, err
	}
	return wrapped, nil
}

func watchDisconnect(ctx context.Context, conn net.Conn, cancel context.CancelFunc) func() {
	pipe, ok := conn.(*windowsPipeConn)
	if !ok {
		cancel()
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				if err := pipe.control(connectedPipe); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

// Query the pipe's kernel state independently of read buffering. A peer can
// close while the input frame queue is full and no reads are in flight.
func connectedPipe(handle windows.Handle) error {
	const filePipeLocalInformation = 24
	// FILE_PIPE_LOCAL_INFORMATION is ten ULONGs in the same layout on every
	// Windows architecture.
	var info struct {
		_     [8]uint32
		state uint32
		_     uint32
	}
	err := windows.NtQueryInformationFile(handle, &windows.IO_STATUS_BLOCK{},
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), filePipeLocalInformation)
	if err != nil {
		return err
	}
	if info.state != windows.FILE_PIPE_CONNECTED_STATE {
		return net.ErrClosed
	}
	return nil
}
