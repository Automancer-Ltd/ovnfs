package checkout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestTouchNamedPipeDeadline(t *testing.T) {
	socket := fmt.Sprintf(`\\.\pipe\ovnfs-touch-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	name, err := windows.UTF16PtrFromString(socket)
	if err != nil {
		t.Fatal(err)
	}
	server, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 4096, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(server)
	// CreateFile connects to this first instance before ConnectNamedPipe is
	// called, so the latter observes ERROR_PIPE_CONNECTED rather than waiting.
	client, err := dialTouch(context.Background(), socket, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := windows.ConnectNamedPipe(server, nil); !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		t.Fatalf("expected the client to have connected: %v", err)
	}
	if err := client.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := io.ReadFull(client, one[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("stalled pipe read = %v, want deadline exceeded", err)
	}
	if err := client.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var written uint32
	if err := windows.WriteFile(server, []byte{1}, &written, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, one[:]); err != nil || one[0] != 1 {
		t.Fatalf("pipe read after resetting deadline = %v, %v", one, err)
	}
}
