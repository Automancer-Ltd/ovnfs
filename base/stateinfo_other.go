//go:build !windows

package base

import (
	"os"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

// newLocator needs no volume-specific setup for native inode numbers.
func newLocator(_ string) locator { return locator{} }

// lookupInfo and listedInfo return the native stat, which carries a State
// entry's inode, remembering its view path where needed for Locate.
func (l *locator) lookupInfo(info os.FileInfo, _, p string) os.FileInfo {
	l.seen(info, p)
	return info
}

func (l *locator) listedInfo(info os.FileInfo, _, dir string) os.FileInfo {
	l.listed(info, dir)
	return info
}

// inodeFits reports whether info's inode number can be a State identity.
func inodeFits(info os.FileInfo) bool {
	_, ok := ident.Of(info)
	return ok
}

// rememberFenced records a pre-fence cache-root entry's metadata when its State
// identity is immediately available without an extra syscall.
func (c *Caches) rememberFenced(p string, info os.FileInfo) os.FileInfo {
	if id, ok := ident.Of(info); ok {
		c.seen.put(id, p, info)
	}
	return info
}
