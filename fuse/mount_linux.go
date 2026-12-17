package fuse

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gofuse "github.com/hanwen/go-fuse/v2/fuse"
	"github.com/stencil-hq/ovnfs/export"
	"golang.org/x/sys/unix"
)

// fuseConf is where fusermount reads whether unprivileged mounts may use allow_other.
const fuseConf = "/etc/fuse.conf"

// Server is an active FUSE mount of the export root.
type Server struct {
	srv        *gofuse.Server
	fs         *exportFS
	since      time.Time // when the mount started serving
	mountpoint string
	mountID    string   // mountinfo's major:minor for this mount; empty when unknown
	abort      *os.File // this connection's fusectl abort file; nil without fusectl
}

// Mount serves e at mountpoint until Unmount, creating the directory. A dead
// mount left there by a server that was killed before it unmounted (kill -9,
// the OOM killer) is detached first, since it fails both mkdir and a new
// mount; a live ovnfs mount left by a daemon that lost its state is detached
// too. It mounts through fusermount3 (or fusermount), so it needs no root
// where the distribution allows unprivileged FUSE mounts.
func Mount(e *export.Export, mountpoint string, opts Options) (*Server, error) {
	if opts.AllowOther && os.Geteuid() != 0 {
		if err := checkUserAllowOther(fuseConf); err != nil {
			return nil, err
		}
	}
	if err := detachDead(mountpoint); err != nil {
		return nil, err
	}
	if err := detachLive(mountpoint); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(mountpoint, 0o755); err != nil {
		return nil, fmt.Errorf("fuse: mount directory: %w", err)
	}
	fsName := opts.FsName
	if fsName == "" {
		fsName = "ovnfs"
	}
	// The kernel checks modes and owners itself; nodev and nosuid are what
	// fusermount forces on unprivileged mounts anyway.
	options := []string{"default_permissions", "nodev", "nosuid"}
	if !opts.Atime {
		options = append(options, "noatime")
	}
	fs := newExportFS(e.Nodes())
	srv, err := gofuse.NewServer(fs, mountpoint, &gofuse.MountOptions{
		AllowOther: opts.AllowOther,
		FsName:     fsName,
		Name:       "ovnfs",
		Options:    options,
		MaxWrite:   gofuse.MAX_KERNEL_WRITE,
		Debug:      opts.Debug,
	})
	if err != nil {
		return nil, fmt.Errorf("fuse: mount %s: %w", mountpoint, err)
	}
	go srv.Serve()
	if err := srv.WaitMount(); err != nil {
		srv.Unmount()
		return nil, fmt.Errorf("fuse: mount %s: %w", mountpoint, err)
	}
	since := time.Now()
	stop := make(chan struct{})
	go func() { srv.Wait(); close(stop) }()
	go fs.pruneIdle(stop, cmp.Or(opts.PruneDelay, DefaultPruneDelay))
	// fusectl names a connection by its mount's device number in the kernel's
	// encoding (major<<20 | minor). The file stays open: once the connection
	// is gone a write to it is a no-op, where the path could by then name a
	// later mount given the same number. Without fusectl it stays nil and a
	// forced Unmount can only unmount plainly.
	var stx unix.Statx_t
	var abort *os.File
	var mountID string
	if err := unix.Statx(unix.AT_FDCWD, mountpoint, unix.AT_STATX_DONT_SYNC, 0, &stx); err == nil {
		mountID = fmt.Sprintf("%d:%d", stx.Dev_major, stx.Dev_minor)
		abort, _ = os.OpenFile(fmt.Sprintf("/sys/fs/fuse/connections/%d/abort", stx.Dev_major<<20|stx.Dev_minor), os.O_WRONLY, 0)
	}
	return &Server{srv: srv, fs: fs, since: since, mountpoint: mountpoint, mountID: mountID, abort: abort}, nil
}

// detachDead lazily unmounts mountpoint when it is a FUSE mount whose server
// is gone, which the kernel answers with ENOTCONN; anything else, a live mount
// included, is left alone. Lazily, because processes may still hold the dead
// mount as their working directory.
func detachDead(mountpoint string) error {
	// Forced: a plain stat is answered from attributes the kernel still caches
	// for up to TTL after the server died.
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, mountpoint, unix.AT_STATX_FORCE_SYNC, unix.STATX_TYPE, &stx); !errors.Is(err, unix.ENOTCONN) {
		return nil
	}
	bin, err := fusermount()
	if err != nil {
		return fmt.Errorf("fuse: detach dead mount %s: %w", mountpoint, err)
	}
	if out, err := exec.Command(bin, "-u", "-z", mountpoint).CombinedOutput(); err != nil {
		return fmt.Errorf("fuse: detach dead mount %s: %w: %s", mountpoint, err, bytes.TrimSpace(out))
	}
	return nil
}

// detachLive lazily unmounts mountpoint when it is a live ovnfs FUSE mount.
// A daemon whose state directory was removed leaves exactly that: the mount
// still answers, but no admin socket can stop it, and fusermount3 then fails
// its writable-mountpoint check against the read-only export root. Lazily,
// because processes may still hold the mount as their working directory.
func detachLive(mountpoint string) error {
	info, mounted, err := mountAt(mountpoint)
	if err != nil {
		return fmt.Errorf("fuse: inspect mount %s: %w", mountpoint, err)
	}
	if !mounted || info.fstype != "fuse.ovnfs" {
		return nil
	}
	bin, err := fusermount()
	if err != nil {
		return fmt.Errorf("fuse: detach live mount %s: %w", mountpoint, err)
	}
	if out, err := exec.Command(bin, "-u", "-z", mountpoint).CombinedOutput(); err != nil {
		return fmt.Errorf("fuse: detach live mount %s: %w: %s", mountpoint, err, bytes.TrimSpace(out))
	}
	return nil
}

// mountInfo is the mountinfo identity of one mount point.
type mountInfo struct {
	id     string // major:minor
	fstype string
}

// mountAt returns the mount at dir, or false when dir is not a mount point.
func mountAt(dir string) (mountInfo, bool, error) {
	target := canonicalPath(dir)
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return mountInfo{}, false, err
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		sep := slices.Index(fields[6:], "-")
		if sep < 0 {
			continue
		}
		sep += 6
		if sep+1 >= len(fields) || unescape.Replace(fields[4]) != target {
			continue
		}
		return mountInfo{id: fields[2], fstype: fields[sep+1]}, true, nil
	}
	return mountInfo{}, false, nil
}

// canonicalPath resolves aliases in dir's parent without entering a possibly
// mounted directory.
func canonicalPath(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	dir = filepath.Clean(dir)
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return dir
	}
	return filepath.Join(parent, filepath.Base(dir))
}

// fusermount finds the unprivileged FUSE mount helper.
func fusermount() (string, error) {
	if bin, err := exec.LookPath("fusermount3"); err == nil {
		return bin, nil
	}
	if bin, err := exec.LookPath("fusermount"); err == nil {
		return bin, nil
	}
	return "", errors.New("fusermount3/fusermount not found")
}

// Unmount ends the mount and returns once the server has stopped. It fails
// while files on it are in use, unless force is set: then it aborts the
// connection, so whatever still uses the mount fails (ENOTCONN; EIO for
// reads of uncached data) and no request reaches the export any more, and
// detaches the dead mount. Without fusectl at mount time force cannot abort,
// and a busy mount fails as without it.
func (s *Server) Unmount(force bool) error {
	if !s.mountIsOurs() {
		// The mount was replaced or detached from outside: unmounting the path
		// would end somebody else's mount. Abort this connection instead.
		if s.abort != nil {
			_, _ = s.abort.Write([]byte("1"))
		}
		s.srv.Wait()
	} else if err := s.srv.Unmount(); err != nil {
		err = fmt.Errorf("fuse: unmount %s: %w", s.mountpoint, err)
		if !force {
			return err
		}
		if s.abort == nil {
			return fmt.Errorf("%w (not forced: no fusectl at /sys/fs/fuse/connections when it was mounted)", err)
		}
		if _, err := s.abort.Write([]byte("1")); err != nil {
			return fmt.Errorf("fuse: abort %s: %w", s.mountpoint, err)
		}
		s.srv.Wait()
		// Only the dead mount: the path may since have been unmounted, or
		// hold a later live mount.
		if err := detachDead(s.mountpoint); err != nil {
			return err
		}
	}
	if s.abort != nil {
		s.abort.Close()
		s.abort = nil
	}
	return nil
}

// mountIsOurs reports whether mountpoint still carries this server's mount.
// Mount may replace a live mount, after which the old server's Unmount must
// not detach the new one. An unknown mount ID or an unreadable mount table
// keeps the old behaviour of unmounting the path.
func (s *Server) mountIsOurs() bool {
	if s.mountID == "" {
		return true
	}
	info, mounted, err := mountAt(s.mountpoint)
	if err != nil {
		return true
	}
	return mounted && info.fstype == "fuse.ovnfs" && info.id == s.mountID
}

// Invalidate drops the kernel's cached copies of checkout paths the daemon
// changed behind the mount, and of the roots of trees; see
// [checkout.Config.Invalidate]. The caller must hold no lock a FUSE request
// takes.
func (s *Server) Invalidate(checkout string, paths, trees []string) {
	s.fs.invalidate(checkout, paths, trees)
}

// Wait blocks until the mount is gone, by Unmount or an external umount.
func (s *Server) Wait() { s.srv.Wait() }

// checkUserAllowOther fails unless the fuse.conf at path has an uncommented
// user_allow_other line, without which fusermount refuses allow_other to a
// user other than root with an error that does not say how to fix it.
func checkUserAllowOther(path string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("fuse: allow_other: %w", err)
	}
	for line := range strings.Lines(string(data)) {
		if line, _, _ = strings.Cut(line, "#"); strings.TrimSpace(line) == "user_allow_other" {
			return nil
		}
	}
	return fmt.Errorf("fuse: allow_other needs a user_allow_other line in %s when the daemon does not run as root", path)
}
