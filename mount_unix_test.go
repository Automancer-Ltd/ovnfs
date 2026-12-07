//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestForeignServer keeps a starting daemon off a mount another server holds:
// only a mount dialing its own state's NFS socket or the port it last served
// is its own to reconcile.
func TestForeignServer(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	for _, tc := range []struct {
		name, server string
		savedPort    int
		foreign      bool
	}{
		{name: "own socket", server: nfsSocket(state)},
		{name: "own socket through an alias", server: nfsSocket(alias)},
		{name: "other state's socket", server: nfsSocket(other), foreign: true},
		{name: "other state's socket while this state served TCP", server: nfsSocket(other), savedPort: 4049, foreign: true},
		{name: "own port", server: "127.0.0.1:4049", savedPort: 4049},
		{name: "other port", server: "127.0.0.1:4050", savedPort: 4049, foreign: true},
		{name: "TCP mount when this state served the socket", server: "127.0.0.1:4049", foreign: true},
		{name: "same port on another host", server: "10.0.0.2:4049", savedPort: 4049, foreign: true},
		{name: "unreadable server", server: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := foreignServer(tc.server, state, tc.savedPort); got != tc.foreign {
				t.Fatalf("foreignServer(%q, %q, %d) = %v, want %v", tc.server, state, tc.savedPort, got, tc.foreign)
			}
		})
	}
}

// TestMountPathResolvesOnlyParent protects restart from inspecting the mount itself.
func TestMountPathResolvesOnlyParent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "parent")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "mount")
	if err := os.Symlink("unreachable-target", target); err != nil {
		t.Fatal(err)
	}
	if got := mountPath(filepath.Join(alias, "mount")); got != target {
		t.Fatalf("mountPath followed the mount target: got %q, want %q", got, target)
	}
	if mounted(filepath.Join(alias, "mount")) {
		t.Fatal("unmounted target reported as mounted")
	}
}
