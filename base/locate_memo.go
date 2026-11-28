//go:build linux || windows

package base

import (
	"slices"
	"sync"
)

// memo remembers the view paths of State identities a snapshot handed out,
// by inode, for as long as the snapshot lives. A frontend holds an identity
// as long as it likes (a FUSE node id, from its lookup until the kernel
// forgets the entry) and resolves every request by it through here, so a
// forgotten one answers ESTALE. The table this replaces was direct-mapped,
// 1<<15 slots, and a lookup of one file forgot another: 16 parallel readers
// of a 34,890-file node_modules lost reads (stencil-hq/ovnfs#115).
//
// ponytail: it grows with every distinct inode the snapshot's checkouts look
// up (about 150 bytes a file) until the snapshot is released; evict on FUSE
// FORGET if a long-lived view's walk of a huge tree costs more memory than
// the reads it serves.
type memo struct {
	mu    sync.RWMutex
	paths map[uint64][]string // each name of ino: hard links
}

// put remembers that the entry with inode ino is at view path p. A path
// already remembered takes no write lock: every lookup of a cache path
// calls it.
func (m *memo) put(ino uint64, p string) {
	m.mu.RLock()
	known := slices.Contains(m.paths[ino], p)
	m.mu.RUnlock()
	if known {
		return
	}
	m.mu.Lock()
	if m.paths == nil {
		m.paths = make(map[uint64][]string)
	}
	m.paths[ino] = append(m.paths[ino], p)
	m.mu.Unlock()
}

// find tries each remembered name of ino until shown accepts one. shown
// looks paths up, which puts, so it runs with no lock held.
func (m *memo) find(ino uint64, shown func(string) bool) (string, bool) {
	m.mu.RLock()
	names := m.paths[ino]
	m.mu.RUnlock()
	for _, p := range names {
		if shown(p) {
			return p, true
		}
	}
	return "", false
}
