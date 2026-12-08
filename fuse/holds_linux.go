package fuse

import (
	"sync"
	"sync/atomic"
	"time"

	gofuse "github.com/hanwen/go-fuse/v2/fuse"
	"github.com/stencil-hq/ovnfs/export"
)

// A checkout is in use while the kernel holds any of its inodes, any of its
// files or directories is open, or a call on it is running. The daemon sees
// each of these here, by export slot ([export.SlotOf]), which is how ovnfs ls
// tells active checkouts from quiescent ones (feature "ls.state"):
//
//   - lookups: the kernel takes one reference for every entry a LOOKUP,
//     CREATE, MKNOD, MKDIR, SYMLINK, LINK or READDIRPLUS reply hands it, and
//     gives them back with FORGET. A process's working directory, an open
//     file and a cached dentry all hold one, whether or not the process ever
//     calls the daemon again.
//   - handles: OPEN, CREATE and OPENDIR handles not yet released.
//   - inflight: requests on the slot's nodes being answered now. A request
//     counts from its start until after its reply's references are counted,
//     so no reference can slip in behind a reader that saw none.
//
// The kernel keeps the dentries of idle files cached after their last use,
// each holding a lookup, until memory pressure evicts them. An idle checkout
// would then never read quiescent. So once a checkout has been idle for the
// prune delay, the daemon asks the kernel to drop the inodes of it that
// nothing uses (FUSE_NOTIFY_PRUNE, FUSE protocol 7.45): the kernel skips
// every inode still referenced, so a working directory or an open file keeps
// its lookups and the checkout stays active. Without that notification the
// kernel drops nothing, and checkouts read active until memory pressure does.
//
// A name the kernel looked up and found absent gets no inode to forget: the
// kernel caches a negative dentry, which holds its parent directory, and
// pruning inodes cannot drop it. A tree with a parent that is held for that
// reason never reads quiescent: git's untracked scan probes many absent
// names, and a worker's stat of a missing path does the same. The slot
// therefore records each absent (parent, name) the kernel asked for, and an
// idle pass asks the kernel to drop that entry (FUSE_NOTIFY_INVAL_ENTRY)
// before pruning; the forgets it brings then release the parents.

// pruneBatch bounds the node ids of one prune notification.
const pruneBatch = 1024

// repruneEvery is how many prune delays pass before a checkout nothing
// changed in is pruned again.
const repruneEvery = 3

// negKey names one entry the kernel looked up and found absent.
type negKey struct {
	parent uint64
	name   string
}

// slotHolds counts what the kernel holds in one checkout slot.
type slotHolds struct {
	inflight atomic.Int64
	handles  atomic.Int64
	idleAt   atomic.Int64  // Unix nanoseconds when the last request on the slot ended
	changes  atomic.Uint64 // requests ended and forgets received, to prune only after a change

	mu       sync.Mutex
	nodes    map[uint64]uint64   // mu: kernel lookups per node id
	lookups  uint64              // mu: their sum
	negs     map[negKey]struct{} // mu: names the kernel holds as absent, pinning their parents
	broken   bool                // mu: a FORGET gave back more than was counted
	pruned   uint64              // mu: changes when the slot was last pruned
	prunedAt int64               // mu: Unix nanoseconds of that prune
}

// viewHolds holds every slot's counts, made on first use.
type viewHolds struct {
	slots [export.Slots]atomic.Pointer[slotHolds]
}

// at returns slot's counts, making them on first use; nil for slot 0, the
// export's virtual root, which no checkout owns.
func (v *viewHolds) at(slot uint16) *slotHolds {
	if slot == 0 || int(slot) >= len(v.slots) {
		return nil
	}
	if h := v.slots[slot].Load(); h != nil {
		return h
	}
	fresh := &slotHolds{nodes: make(map[uint64]uint64), negs: make(map[negKey]struct{})}
	if v.slots[slot].CompareAndSwap(nil, fresh) {
		return fresh
	}
	return v.slots[slot].Load()
}

// of returns the counts of the checkout node ino belongs to; nil for the root.
func (v *viewHolds) of(ino uint64) *slotHolds { return v.at(export.SlotOf(ino)) }

// enter counts a request on node ino as in flight; leave ends it.
func (x *exportFS) enter(ino uint64) *slotHolds {
	h := x.views.of(ino)
	if h != nil {
		h.inflight.Add(1)
	}
	return h
}

// leave ends a request enter counted; a nil h is the root's.
func (x *exportFS) leave(h *slotHolds) {
	if h != nil {
		h.idleAt.Store(time.Now().UnixNano())
		h.changes.Add(1)
		h.inflight.Add(-1)
	}
}

// held counts the kernel reference a successful entry reply for ino gives it.
func (x *exportFS) held(ino uint64) {
	if h := x.views.of(ino); h != nil {
		h.mu.Lock()
		h.nodes[ino]++
		h.lookups++
		h.mu.Unlock()
	}
}

// Forget takes back the references the kernel returns for ino. A forget for
// more than was counted means the counts can no longer be trusted, which
// makes the slot's holds unknown for the rest of the mount.
func (x *exportFS) Forget(ino, nlookup uint64) {
	h := x.views.of(ino)
	if h == nil {
		return
	}
	h.mu.Lock()
	have := h.nodes[ino]
	if nlookup > have {
		h.broken = true
		nlookup = have
	}
	if have == nlookup {
		delete(h.nodes, ino)
	} else {
		h.nodes[ino] = have - nlookup
	}
	h.lookups -= nlookup
	h.mu.Unlock()
	h.changes.Add(1)
}

// missed records that the kernel looked name up in parent and found nothing.
// The negative dentry it keeps holds parent until the daemon asks the kernel
// to drop the entry on an idle pass (see pruneIdle).
func (h *slotHolds) missed(parent uint64, name string) {
	h.mu.Lock()
	h.negs[negKey{parent: parent, name: name}] = struct{}{}
	h.mu.Unlock()
}

// Holds reports what the kernel holds in the checkout of export slot: open
// handles, requests in flight and inodes it has not forgotten. ok is false
// once the counts cannot be trusted.
//
// The counts are read in the order a request moves them: in flight first,
// then handles, then lookups. A request either still shows in flight, or it
// ended after adding its handle and its references, which the later reads
// then see.
func (s *Server) Holds(slot uint16) (handles, inflight, lookups uint64, ok bool) {
	h := s.fs.views.at(slot)
	if h == nil {
		return 0, 0, 0, false
	}
	inflight = uint64(max(h.inflight.Load(), 0))
	handles = uint64(max(h.handles.Load(), 0))
	h.mu.Lock()
	lookups, broken := h.lookups, h.broken
	h.mu.Unlock()
	return handles, inflight, lookups, !broken
}

// Prunes reports whether the kernel takes FUSE_NOTIFY_PRUNE, without which
// an idle checkout's cached inodes stay until memory pressure evicts them.
func (s *Server) Prunes() bool {
	return s.srv.KernelSettings().SupportsNotify(gofuse.NOTIFY_PRUNE) && !s.fs.noPrune.Load()
}

// Since is when the mount started serving: holds are counted from then.
func (s *Server) Since() time.Time { return s.since }

// pruneIdle asks the kernel, every half delay until stop closes, to drop the
// unused inodes of each checkout idle for delay that changed since its last
// prune, after asking it to drop the absent names the checkout still holds:
// a negative dentry has no inode to prune, but it keeps its parent. The
// forgets these notifications bring count as a change, so the next pass
// reaches the parent directories the last one freed. A checkout whose
// remaining inodes are all in use stops changing; it is pruned again only
// every repruneEvery delays, since what releases an inode, such as a
// process leaving its working directory, need not reach the daemon at all.
func (x *exportFS) pruneIdle(stop <-chan struct{}, delay time.Duration) {
	tick := time.NewTicker(max(delay/2, 50*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		if x.kernel == nil || x.noPrune.Load() {
			continue
		}
		now := time.Now().UnixNano()
		inval := !x.noInvalidate.Load() && x.kernel.KernelSettings().SupportsNotify(gofuse.NOTIFY_INVAL_ENTRY)
		if !inval && !x.noInvalidate.Load() {
			x.noInvalidate.Store(true)
		}
		for i := range x.views.slots {
			h := x.views.slots[i].Load()
			if h == nil || h.inflight.Load() > 0 || h.handles.Load() > 0 || now-h.idleAt.Load() < int64(delay) {
				continue
			}
			changes := h.changes.Load()
			h.mu.Lock()
			var negs []negKey
			switch {
			case len(h.negs) > 0 && inval:
				negs = make([]negKey, 0, len(h.negs))
				for k := range h.negs {
					negs = append(negs, k)
				}
				clear(h.negs)
			case len(h.negs) > 0:
				// No way to drop them; forget the records rather than grow.
				clear(h.negs)
			}
			if h.lookups == 0 && len(negs) == 0 {
				h.mu.Unlock()
				continue
			}
			if len(negs) == 0 && h.pruned == changes && now-h.prunedAt < repruneEvery*int64(delay) {
				h.mu.Unlock()
				continue
			}
			h.pruned, h.prunedAt = changes, now
			ids := make([]uint64, 0, len(h.nodes))
			for ino := range h.nodes {
				ids = append(ids, ino)
			}
			h.mu.Unlock()
			// Dropping the absent entries releases the parents they held, so
			// the following prune can forget those too. Their FORGETs arrive
			// later and prune the rest on the next pass.
			for _, n := range negs {
				if st := x.kernel.EntryNotify(n.parent, n.name); st == gofuse.ENOSYS {
					x.noInvalidate.Store(true)
					break
				}
			}
			for len(ids) > 0 {
				n := min(len(ids), pruneBatch)
				if st := x.kernel.PruneNotify(ids[:n]); st == gofuse.ENOSYS {
					x.noPrune.Store(true)
					break
				}
				ids = ids[n:]
			}
		}
	}
}
