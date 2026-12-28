package nfs

import (
	"os"

	"github.com/go-git/go-billy/v5"

	"github.com/stencil-hq/ovnfs/smb"
)

// Backend is the filesystem a Server exports. Paths are overlay-clean and
// relative, "" being the root; every method must be safe for concurrent use.
type Backend interface {
	billy.Filesystem
	billy.Change
	// Link makes newname another name of the file oldname. Errors keep their
	// errno (EXDEV, EMLINK, ENOTSUP, ...), which clients see as statuses.
	Link(oldname, newname string) error
	// SyncFile commits the data and metadata of the regular file named by
	// (id, gen). p is its last resolved path. writer, when non-nil, is an
	// open descriptor the caller holds for the duration of the call.
	SyncFile(p string, id, gen uint64, writer billy.File) error
	// FileID returns the id of the entry at p, Lstating it; 0 when p does not
	// exist or has no identity. File handles and fileids carry the id, so it
	// must follow the entry across renames. Callers holding a FileInfo for p
	// use IDOf instead.
	FileID(p string) uint64
	// IDOf returns, without a syscall, the id of the entry at p that info
	// (from this backend's Lstat, Stat or open-file Stat of p) describes; 0
	// when it cannot be determined.
	IDOf(p string, info os.FileInfo) uint64
	// ChildID returns, without a syscall or path join, the id of the entry
	// info, which this backend's ReadDir(dir) returned; READDIRPLUS and
	// NFSv4 READDIR use it for every entry they list.
	ChildID(dir string, info os.FileInfo) uint64
	// Generation returns the tag every handle issued now for id carries.
	// RetireHandle changes it, which makes earlier handles stale.
	Generation(id uint64) uint64
	// Path returns the current path of the file a handle (id, gen) names;
	// false, when the file is gone or gen is not id's current generation,
	// makes the handle stale.
	Path(id, gen uint64) (string, bool)
	// Relocate is Path without trusting an earlier answer the backend
	// remembers. The server calls it when the path Path returned no longer
	// holds the handle's file: a rename can move the file, or put another
	// in its place, between the two. (A client renaming a file over the name
	// of one it keeps open moves that one to a silly name first; its handle
	// must keep working there.)
	Relocate(id, gen uint64) (string, bool)
	// RetireHandle bumps id's generation so its handles go stale while its
	// path and fileid stay; clients then look the name up again. The server
	// calls it when a client caches attributes the file can no longer have.
	// It returns false when id is stale or names the export root.
	RetireHandle(id uint64) bool
	// Cacheable permits NFSv4 read delegations on p. It must return true only
	// when every change to p made outside this server reaches Server.Recall
	// or Server.RecallRange; for a directory, every change to its entries
	// too, so READDIRPLUS can page through a listing without stating each
	// entry again.
	Cacheable(p string) bool
	// Statfs reports the capacity FSSTAT and the NFSv4 space attributes show.
	Statfs() (smb.Statfs, error)
}

// LookupBackend is optionally implemented by a Backend that remembers where a
// lookup found an entry. Lookup is Lstat of p that also returns the id IDOf
// would; Path then resolves that id to p without resolving it afresh, until
// anything could have moved it. LOOKUP uses it: a client's next calls name
// the handle it just looked up (ACCESS, READDIR, READ, and LOOKUPs below a
// directory), and resolving each afresh cost more than the lookup itself.
type LookupBackend interface {
	Lookup(p string) (os.FileInfo, uint64, error)
}

// RemovedBackend is optionally implemented by a Backend that removes whole
// trees at once while clients hold handles in them. Removed reports whether
// the handle (id, gen) is stale because its tree was removed, with nothing at
// the tree's path since: NFSv3 then answers calls on names and attributes
// NOENT instead of STALE (see Server.removed3).
type RemovedBackend interface {
	Removed(id, gen uint64) bool
}

// VanishedBackend is optionally implemented by a Backend whose fenced cache
// entries can leave the view when the host changes or removes them while
// clients still hold their handles. VanishedInfo reports the pre-fence
// attributes handed out for (id, gen); TruncateVanished materializes a
// vanished regular file as an empty upper file under the same identity.
type VanishedBackend interface {
	VanishedInfo(id, gen uint64) (string, os.FileInfo, bool)
	TruncateVanished(id, gen uint64) (string, os.FileInfo, error)
}
