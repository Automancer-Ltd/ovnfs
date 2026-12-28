package base

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// volumeOf returns the volume directory p is on. Volumes of different devices
// cannot share reflink extents, but for btrfs subvolumes.
func volumeOf(p string) (volume, error) {
	info, err := os.Stat(p)
	if err != nil {
		return volume{}, err
	}
	v := volume{device: info.Sys().(*syscall.Stat_t).Dev}
	var fs unix.Statfs_t
	if unix.Statfs(p, &fs) == nil && fs.Type == unix.OVERLAYFS_SUPER_MAGIC {
		v.layers = new(sync.Map)
	}
	return v, nil
}

// holds reports whether the entry at host, which info describes, is on v.
func (v volume) holds(host string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Dev == v.device {
		return true
	}
	if v.layers == nil || info.IsDir() {
		return false // an overlayfs reports its own device for each directory
	}
	if _, known := v.layers.Load(st.Dev); known {
		return true
	}
	// No other filesystem has a layer's device, so one file of it settles the
	// rest: one in a directory of v, and not a mount point there.
	var file, dir unix.Statx_t
	const flags = unix.AT_SYMLINK_NOFOLLOW | unix.AT_STATX_DONT_SYNC
	if unix.Statx(unix.AT_FDCWD, host, flags, unix.STATX_MNT_ID, &file) != nil ||
		unix.Statx(unix.AT_FDCWD, filepath.Dir(host), flags, unix.STATX_MNT_ID, &dir) != nil ||
		file.Mask&dir.Mask&unix.STATX_MNT_ID == 0 || file.Mnt_id != dir.Mnt_id ||
		unix.Mkdev(file.Dev_major, file.Dev_minor) != st.Dev || unix.Mkdev(dir.Dev_major, dir.Dev_minor) != v.device {
		return false
	}
	v.layers.Store(st.Dev, nil)
	return true
}

// splitsInodes reports whether files on v report other devices than its
// directories do. Inode numbers then repeat between the two, and a directory's
// changes when the kernel drops it from memory. It makes and removes a file in
// dir, a directory on v.
func (v volume) splitsInodes(dir string) bool {
	if v.layers == nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".device-*")
	if err != nil {
		return true
	}
	defer os.Remove(f.Name())
	defer f.Close()
	info, err := f.Stat()
	return err != nil || info.Sys().(*syscall.Stat_t).Dev != v.device
}
