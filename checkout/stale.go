package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/git"
	"github.com/stencil-hq/ovnfs/source"
	"github.com/stencil-hq/ovnfs/store"
)

// staleMark records that an apply or land left a checkout holding nothing its
// folder lacks: its source changes are there, its commits on a branch there.
// Once Config.StalePurge has passed since, purgeStale removes the checkout,
// unless its source files or git HEAD changed in between; writes to cache,
// local and hidden paths, such as build output, do not count. The zero mark
// is no mark.
type staleMark struct {
	At   time.Time `json:"at"`
	Tree string    `json:"tree"`           // sourceDigest of the source leaves the folder took
	Head string    `json:"head,omitempty"` // the commit the private git directory had checked out; "" for none
}

// staleTick is how often purgeStaleLoop looks at stale checkouts: four times
// per ttl, but at least every ten minutes and at most every second.
func staleTick(ttl time.Duration) time.Duration {
	return max(min(ttl/4, 10*time.Minute), time.Second)
}

// sourceDigest fingerprints source leaves as compare tells them apart, so
// that trees without a change between them share it: empty directories do
// not count.
func sourceDigest(files map[string]store.File) string {
	h := sha256.New()
	var entry []byte
	for _, p := range source.SortedPaths(files) {
		f := files[p]
		if f.Mode == store.ModeDir {
			continue
		}
		entry = append(entry[:0], p...)
		entry = append(entry, 0)
		entry = strconv.AppendUint(entry, uint64(f.Mode), 8)
		entry = append(entry, ' ')
		entry = append(entry, f.ID...)
		entry = append(entry, 0)
		h.Write(entry)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// purgeAt is when purgeStale removes a checkout marked m: zero without a mark
// or with Config.StalePurge off.
func (r *Registry) purgeAt(m staleMark) time.Time {
	if m.At.IsZero() || r.config.StalePurge <= 0 {
		return time.Time{}
	}
	return m.At.Add(r.config.StalePurge)
}

// headOf returns the commit h's private git directory has checked out: "" for
// none, without git or on an unborn branch.
func (r *Registry) headOf(ctx context.Context, h *checkoutRecord) (string, error) {
	if !h.meta.Git {
		return "", nil
	}
	private, err := git.OpenPrivate(r.gitdirPath(h.meta.dir()))
	if err != nil {
		return "", err
	}
	return private.Head(ctx)
}

// markStale marks h stale once an apply or land left its folder holding all
// it has, as tree, its source leaves, and head, its HEAD, show them; both were
// read after seen, h's Touched then, so a change since moves Touched past it.
// A checkout holding commits no ref of its folder's repository reaches gets no
// mark, since rm would refuse it. It returns when purgeStale removes h: zero
// for never.
func (r *Registry) markStale(ctx context.Context, h *checkoutRecord, seen time.Time, tree map[string]store.File, head string) (time.Time, error) {
	mark := staleMark{At: time.Now().UTC(), Tree: sourceDigest(tree), Head: head}
	if repo := localRepo(h.base); h.meta.Git && repo != nil {
		held, err := repo.Unshared(ctx, h.meta.Name, r.gitdirPath(h.meta.dir()))
		if err != nil {
			return time.Time{}, coded(fmt.Errorf("checking checkout %s for commits only it keeps: %w", h.meta.Name, err))
		}
		if held.Commits != 0 {
			mark = staleMark{}
		}
	}
	r.mu.Lock()
	if err := r.stillLiveLocked(h); err != nil {
		r.mu.Unlock()
		return time.Time{}, err
	}
	var seq uint64 // request 0 is always committed
	if h.meta.Stale != mark {
		seq = r.requestCommitLocked()
	}
	h.meta.Stale, h.staleSeen = mark, seen
	r.mu.Unlock()
	if err := r.commitState(seq); err != nil {
		return time.Time{}, coded(err)
	}
	return r.purgeAt(mark), nil
}

// dropStale drops h's stale mark for why, unless an apply or land replaced
// mark meanwhile.
func (r *Registry) dropStale(h *checkoutRecord, mark staleMark, why string) error {
	r.mu.Lock()
	if r.stillLiveLocked(h) != nil || h.meta.Stale != mark {
		r.mu.Unlock()
		return nil
	}
	h.meta.Stale = staleMark{}
	seq := r.requestCommitLocked()
	r.mu.Unlock()
	r.logf("checkout %s is no longer stale: %s", h.meta.Name, why)
	return r.commitState(seq)
}

// lookStale drops h's stale mark, if still mark, once h no longer holds what
// it recorded (see staleHolds); until Touched moves past the last look that
// found the mark held (checkoutRecord.staleSeen), it does not look again.
func (r *Registry) lookStale(ctx context.Context, h *checkoutRecord, mark staleMark) error {
	r.mu.RLock()
	current, seen := h.meta.Stale, h.staleSeen
	r.mu.RUnlock()
	if current != mark || !r.touched(h).After(seen) {
		return nil
	}
	_, _, err := r.staleHolds(ctx, h, mark)
	return err
}

// staleHolds reports whether h still holds what mark, its stale mark,
// recorded, as of touched, its Touched read before looking, and drops a mark
// it no longer holds. A mark other than h's holds nothing, as does a removed h.
func (r *Registry) staleHolds(ctx context.Context, h *checkoutRecord, mark staleMark) (touched time.Time, holds bool, err error) {
	touched = r.touched(h)
	r.mu.RLock()
	current := h.meta.Stale
	r.mu.RUnlock()
	if current != mark || h.retired.Load() {
		return touched, false, nil
	}
	head, err := r.headOf(ctx, h)
	if err != nil {
		return touched, false, err
	}
	if head != mark.Head {
		return touched, false, r.dropStale(h, mark, "its git HEAD moved")
	}
	live, err := r.liveTree(h)
	if err != nil {
		return touched, false, err
	}
	if sourceDigest(live.files) != mark.Tree {
		return touched, false, r.dropStale(h, mark, "its source files changed")
	}
	r.mu.Lock()
	if h.meta.Stale == mark {
		h.staleSeen = touched
	}
	r.mu.Unlock()
	return touched, true, nil
}

// purgeStaleLoop runs purgeStale every staleTick until the registry closes.
func (r *Registry) purgeStaleLoop() {
	defer r.workers.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-r.stop
		cancel()
	}()
	ticker := time.NewTicker(staleTick(r.config.StalePurge))
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
		}
		r.purgeStale(ctx, time.Now())
	}
}

// purgeStale looks at the checkouts marked stale (see staleMark) as of now,
// dropping the marks of those that changed, and removes, as rm does, those
// whose mark is Config.StalePurge old and still holds, unless they hold
// commits nothing else keeps, which drops the mark instead.
func (r *Registry) purgeStale(ctx context.Context, now time.Time) {
	type stale struct {
		h    *checkoutRecord
		mark staleMark
	}
	var all, due []stale
	r.mu.RLock()
	for _, h := range r.checkouts {
		if !h.retired.Load() && !h.meta.Stale.At.IsZero() {
			all = append(all, stale{h, h.meta.Stale})
		}
	}
	r.mu.RUnlock()
	for _, s := range all {
		if !now.Before(r.purgeAt(s.mark)) {
			due = append(due, s)
		} else if err := r.lookStale(ctx, s.h, s.mark); err != nil && ctx.Err() == nil {
			r.logf("looking at stale checkout %s: %v", s.h.meta.Name, err)
		}
	}
	if len(due) == 0 {
		return
	}
	// As for prune: writes clients still cache must count before the look.
	resume, err := r.Quiesce(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.logf("purging stale checkouts: %v", err)
		}
		return
	}
	defer resume()
	for _, s := range due {
		if err := r.purge(ctx, s.h, s.mark); err != nil && ctx.Err() == nil {
			r.logf("purging stale checkout %s: %v", s.h.meta.Name, err)
		}
	}
}

// purge removes h, marked stale with mark, if it still holds what the mark
// recorded. Holding h's merge lock, it waits out an apply, land or pull of h,
// which a new mark or a change then shows. It looks again however recent the
// last look: a pull's changes do not move Touched.
func (r *Registry) purge(ctx context.Context, h *checkoutRecord, mark staleMark) error {
	h.merge.Lock()
	defer h.merge.Unlock()
	touched, holds, err := r.staleHolds(ctx, h, mark)
	if err != nil || !holds {
		return err
	}
	name := h.meta.Name
	removed, err := r.remove(ctx, api.RmArgs{Checkout: name, IfID: api.CheckoutID(h.meta.ID), KeepCommits: true}, touched)
	switch e, ok := errors.AsType[*Error](err); {
	case ok && e.Code == "conflict":
		return r.dropStale(h, mark, e.Message)
	case ok && e.Code == "not_found":
		return nil // removed meanwhile
	case removed:
		r.logf("removed checkout %s: stale since %s, without a change to its source files or git HEAD", name, mark.At.Local().Format(time.DateTime))
	}
	// Not removed without an error: Touched moved since the look, which the
	// next one sees.
	return err
}
