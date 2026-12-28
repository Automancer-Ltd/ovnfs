package base

import (
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stencil-hq/ovnfs/internal/ident"
	"github.com/stencil-hq/ovnfs/internal/unixstat"
)

// seenBits sizes the per-snapshot table of pre-fence cache-root entries
// handed to clients (1<<seenBits slots): 256 KiB of slot pointers once used.
const seenBits = 15

// fencedMemo remembers the pre-fence path and metadata of cache entries a
// snapshot handed out. Files are keyed by hosted identity (a State inode or
// a Named file). Their table is direct-mapped and lock-free: a newer identity
// in the same slot replaces an older one, and multiple names of one identity
// chain in the slot.
//
// When the folder later changes or removes a cache entry, the fence hides it
// from lookups and listings so builds never consume newer host output (#58),
// while frontends that still hold its handle can read its pre-fence metadata
// or replace it cleanly on a truncating write instead of failing ESTALE.
type fencedMemo struct {
	slots atomic.Pointer[[1 << seenBits]atomic.Pointer[seenEntry]]
	dirs  fencedDirs
}

// fencedDirs keeps the directory skeleton a client has seen. A build may
// hold a directory open across a host clean, then enumerate it, remove it
// and recreate it. Losing even one ancestor to eviction would stale every
// handle below it. Only metadata is kept, for the life of this snapshot.
type fencedDirs struct {
	mu       sync.RWMutex
	children map[string]map[string]*fencedInfo
	paths    map[ident.ID]string
}

func (d *fencedDirs) put(id ident.ID, p string, info os.FileInfo) {
	d.mu.RLock()
	known := d.paths[id] == p
	d.mu.RUnlock()
	if known {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if prev := d.paths[id]; prev == p {
		return
	} else if prev != "" {
		// A directory can move within the fence, but cannot have two names.
		delete(d.children[parentOf(prev)], path.Base(prev))
	}
	if d.paths == nil {
		d.paths = make(map[ident.ID]string)
		d.children = make(map[string]map[string]*fencedInfo)
	}
	dir := parentOf(p)
	if d.children[dir] == nil {
		d.children[dir] = make(map[string]*fencedInfo)
	}
	snap := snapshotFenced(id, p, info)
	if old := d.children[dir][snap.name]; old != nil {
		delete(d.paths, old.id)
	}
	d.children[dir][snap.name] = &snap
	d.paths[id] = p
}

func (d *fencedDirs) lookup(p string) *fencedInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.children[parentOf(p)][path.Base(p)]
}

func (d *fencedDirs) locate(id ident.ID) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	p, ok := d.paths[id]
	return p, ok
}

// merge adds previously seen subdirectories missing from the sorted host
// listing. Usually all of them are still there and no merge is needed.
func (d *fencedDirs) merge(p string, items []os.FileInfo, live int) []os.FileInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	dirs := d.children[p]
	if len(dirs) == 0 || len(dirs) == live {
		return items
	}
	n := len(items)
	for name, info := range dirs {
		if _, ok := slices.BinarySearchFunc(items[:n], name, func(i os.FileInfo, name string) int {
			return strings.Compare(i.Name(), name)
		}); !ok {
			items = append(items, info)
		}
	}
	if len(items) != n {
		slices.SortFunc(items, func(a, b os.FileInfo) int { return strings.Compare(a.Name(), b.Name()) })
	}
	return items
}

// seenEntry is one observed non-directory entry below a cache root.
type seenEntry struct {
	key  uint64 // the identity
	path string
	info fencedInfo
	next *seenEntry
}

// fencedInfo is a self-contained snapshot of a fenced file's pre-fence
// metadata, carrying its identity and POSIX stat fields.
type fencedInfo struct {
	name  string
	size  int64
	mode  os.FileMode
	mtime time.Time
	stat  unixstat.Info
	id    ident.ID
}

func (i fencedInfo) Name() string       { return i.name }
func (i fencedInfo) Size() int64        { return i.size }
func (i fencedInfo) Mode() os.FileMode  { return i.mode }
func (i fencedInfo) ModTime() time.Time { return i.mtime }
func (i fencedInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fencedInfo) Sys() any           { return i.stat }
func (i fencedInfo) Identity() ident.ID { return i.id }

// snapshotFenced extracts a self-contained pre-fence FileInfo for entry p.
func snapshotFenced(id ident.ID, p string, info os.FileInfo) fencedInfo {
	st, ok := unixstat.Of(info)
	if !ok {
		st = unixstat.Info{Nlink: 1}
	} else if st.Nlink == 0 {
		st.Nlink = 1
	}
	return fencedInfo{
		name:  path.Base(p),
		size:  info.Size(),
		mode:  info.Mode(),
		mtime: info.ModTime(),
		stat:  st,
		id:    id,
	}
}

// slot returns the bucket for key; nil before the first put unless create is set.
func (m *fencedMemo) slot(key uint64, create bool) *atomic.Pointer[seenEntry] {
	slots := m.slots.Load()
	if slots == nil {
		if !create {
			return nil
		}
		m.slots.CompareAndSwap(nil, new([1 << seenBits]atomic.Pointer[seenEntry]))
		slots = m.slots.Load()
	}
	return &slots[(key*0x9e3779b97f4a7c15)>>(64-seenBits)]
}

// put remembers that id was served as cache entry p with info.
func (m *fencedMemo) put(id ident.ID, p string, info os.FileInfo) {
	if info.IsDir() {
		m.dirs.put(id, p, info)
		return
	}
	if !id.Hosted() {
		return
	}
	key := uint64(id)
	slot := m.slot(key, true)
	snap := snapshotFenced(id, p, info)
	for {
		old := slot.Load()
		var next *seenEntry
		if old != nil && old.key == key {
			for e := old; e != nil; e = e.next {
				if e.path == p {
					return
				}
			}
			next = old
		}
		if slot.CompareAndSwap(old, &seenEntry{key: key, path: p, info: snap, next: next}) {
			return
		}
	}
}

// get returns the first remembered name and pre-fence metadata of id accepted
// by match (or the head entry when match is nil).
func (m *fencedMemo) get(id ident.ID, match func(p string) bool) (string, os.FileInfo, bool) {
	if !id.Hosted() {
		return "", nil, false
	}
	key := uint64(id)
	slot := m.slot(key, false)
	if slot == nil {
		return "", nil, false
	}
	for e := slot.Load(); e != nil && e.key == key; e = e.next {
		if match == nil || match(e.path) {
			return e.path, e.info, true
		}
	}
	return "", nil, false
}
