package checkout

import (
	"context"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

func dialTouch(_ context.Context, socket string, _ time.Time) (touchConn, error) {
	const prefix = `\\.\pipe\`
	// Windows limits a pipe name to 256 characters.
	if len(socket) <= len(prefix) || len(socket) > 4*256 || !strings.EqualFold(socket[:len(prefix)], prefix) {
		return nil, os.ErrInvalid
	}
	leaf := socket[len(prefix):]
	if leaf == "." || leaf == ".." || strings.ContainsAny(leaf, `\/`) {
		return nil, os.ErrInvalid
	}
	name, err := windows.UTF16PtrFromString(socket)
	if err != nil {
		return nil, err
	}
	// CreateFile on a local pipe returns immediately if no instance is
	// available. NewFile detects the overlapped handle and uses Go's poller
	// for the deadlines; the server must not impersonate the daemon.
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), socket), nil
}
