//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// smbClientPort is 0: mount_smbfs and mount.cifs dial any port.
func smbClientPort() int { return 0 }

// mountRoots is empty: Unix kernels resolve absolute links through the mount.
func mountRoots(string) []string { return nil }

// smbAccount is empty: mount_smbfs and mount.cifs connect as guest.
func smbAccount(string) (user, password string, err error) { return "", "", nil }

// mountServer mounts the localhost NFS or SMB server at addr on mount with the
// system client with the requested settings.
func mountServer(proto string, addr net.Addr, mount, user, password string, settings mountSettings) error {
	if err := settings.validate(); err != nil {
		return err
	}
	cmd := mountCmd(proto, addr, mount, settings, "ovnfs", user, password)
	_, err := mountOutput(context.Background(), cmd)
	return err
}

// matchMount preserves compatible mounts. macOS cannot update NFS buffer
// sizes in place, so mismatched parameters require a bounded forced unmount.
func matchMount(proto string, addr net.Addr, dir string, settings mountSettings) error {
	if err := settings.validate(); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" && proto == "nfs" {
		out, err := mountOutput(context.Background(), []string{"/usr/bin/nfsstat", "-f", "JSON", "-m", dir})
		if err != nil {
			return err
		}
		cmd := mountCmd(proto, addr, dir, settings, "ovnfs", "", "")
		reason, err := nfsMountMismatch(out, mountPath(dir), cmd)
		if err != nil {
			return err
		}
		if reason == "" {
			return nil
		}
		log.Printf("replacing NFS mount at %s: %s; forcing unmount (open handles and unflushed writes may be lost)", dir, reason)
		if err := unmount(dir, true); err != nil {
			return fmt.Errorf("replacing NFS mount: %w", err)
		}
		return mountServer(proto, addr, dir, "", "", settings)
	}
	if current, ok := mountAtime(dir); !ok || current == settings.Atime {
		return nil
	}
	cmd := remountCmd(dir, atimeOption(settings.Atime))
	_, err := mountOutput(context.Background(), cmd)
	return err
}

// claimMount lets a starting daemon on state reconcile the mount already at
// dir only when the mount is its own: one dialing state's NFS socket or
// savedPort, the TCP port it last served. A mount whose server cannot be read
// counts as its own. The mount default does not depend on the state, so a
// daemon on another state would otherwise replace a live daemon's mount, and
// with it every checkout that daemon serves.
func claimMount(dir, state string, savedPort int) error {
	server, err := mountedServer(dir)
	if err != nil {
		return fmt.Errorf("reading the server of the mount at %s: %w", dir, err)
	}
	if foreignServer(server, state, savedPort) {
		return fmt.Errorf("%s is mounted from %s, not by this daemon (state %s): stop the daemon serving it (unmount it if none does) or pass this daemon its own --mount", dir, server, state)
	}
	return nil
}

// foreignServer reports whether a mount dialing server belongs to another
// server than the daemon on state, which last served TCP on savedPort (0 when
// it served none or the NFS socket). server is an NFS socket path or a TCP
// host:port; "", unreadable, counts as the daemon's own.
func foreignServer(server, state string, savedPort int) bool {
	if server == "" {
		return false
	}
	if filepath.IsAbs(server) {
		return mountPath(server) != mountPath(nfsSocket(state))
	}
	host, port, err := net.SplitHostPort(server)
	return err != nil || host != "127.0.0.1" || savedPort == 0 || port != strconv.Itoa(savedPort)
}

// makeMountPoint creates the directory the mount covers.
func makeMountPoint(dir string) error { return os.MkdirAll(dir, 0o755) }

// unmount detaches either protocol; an already removed mount counts as success.
func unmount(dir string, force bool) error {
	if !mounted(dir) {
		return nil
	}
	args := []string{"umount", dir}
	if force {
		args = []string{"umount", "-f", dir}
	}
	if _, err := mountOutput(context.Background(), args); err != nil {
		var hung *hungCommand
		if errors.As(err, &hung) && hung.pid > 0 {
			log.Printf("%s of %s passed its deadline; pid %d can still hold the mount point", hung.name, dir, hung.pid)
		}
		return err
	}
	if mounted(dir) {
		return fmt.Errorf("%s is still mounted after umount", dir)
	}
	return nil
}

// mountSpellings are the names a working directory inside the mount can give
// it: as reported and with its parent's symlinks resolved.
func mountSpellings(mount string) []string {
	return []string{mount, mountPath(mount)}
}

// mountPath resolves aliases in the parent without entering a possibly hung mount.
func mountPath(dir string) string {
	dir = filepath.Clean(dir)
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return dir
	}
	return filepath.Join(parent, filepath.Base(dir))
}
