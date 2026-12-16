// Package fuse serves the export root over the Linux kernel's FUSE protocol:
// the root lists checkouts read-only and each checkout below it is fully writable.
package fuse

import "time"

// TTL bounds how long the kernel caches entries and attributes; it is short
// because a checkout's overlay changes underneath on snapshot, fork, and removal.
const TTL = time.Second

// DefaultPruneDelay is how long a checkout stays idle before the daemon asks
// the kernel to drop the inodes of it that nothing uses (see viewHolds).
const DefaultPruneDelay = 10 * time.Second

// Options tunes one FUSE mount.
type Options struct {
	// AllowOther lets users other than the mounting one access the mount;
	// unprivileged mounts need user_allow_other in /etc/fuse.conf.
	AllowOther bool
	// FsName is the mount source shown in /proc/mounts; empty means "ovnfs".
	FsName string
	// Debug logs every FUSE request and reply.
	Debug bool
	// Atime lets the kernel update access times; off mounts noatime.
	Atime bool
	// PruneDelay is how long a checkout stays idle before the daemon asks the
	// kernel to drop its unused inodes; 0 means DefaultPruneDelay.
	PruneDelay time.Duration
}
