package checkout

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/jj"
	"github.com/stencil-hq/ovnfs/overlay"
)

// A checkout's use (api.Use) joins what the registry sees, file calls holding
// its freeze lock shared and operations holding it exclusively, with what the
// file server sees ([ViewProbe]): handles, requests and the kernel's own
// references, which a process's working directory holds without calling the
// daemon at all. Every doubt reads unknown and every count reads active, so a
// quiescent reading never hides a use the daemon knows of. Reclaim reads it
// again under the checkout's exclusive freeze lock, which keeps any new file
// call out until the removal is done.

// DefaultViewSettle is how long after the file server starts serving every
// checkout reads unknown: longer than the kernel's cache lifetime (one
// second), so no reference made through an earlier mount can hide.
const DefaultViewSettle = 10 * time.Second

// DefaultReclaimable is the reclaim list when the daemon configures none:
// names of trees a checkout's own tools rebuild from its lockfiles.
var DefaultReclaimable = []string{"node_modules"}

// ViewProbe is a file server's account of what holds each checkout.
type ViewProbe interface {
	// Holds reports, for checkout name in export slot, the handles the server
	// holds open, its requests in flight and the references its clients hold
	// (the kernel's lookups); ok is false when it cannot vouch for them.
	Holds(name string, slot uint16) (handles, inflight, lookups uint64, ok bool)
	// Since is when the server started counting.
	Since() time.Time
}

// probeBox lets an interface value sit in an atomic pointer.
type probeBox struct{ ViewProbe }

// SetViewProbe makes p the file server whose counts make checkouts' use
// known. Without one, every checkout reads unknown.
func (r *Registry) SetViewProbe(p ViewProbe) {
	if p == nil {
		r.probe.Store(nil)
		return
	}
	r.probe.Store(&probeBox{p})
}

// settle is Config.ViewSettle or its default.
func (r *Registry) settle() time.Duration {
	if r.config.ViewSettle > 0 {
		return r.config.ViewSettle
	}
	return DefaultViewSettle
}

// useSeed starts a checkout's public generation (checkoutRecord.use).
func useSeed() uint64 { return uint64(time.Now().UnixMicro()) }

// useOf reads what holds h now. The generation is read first: a call that
// starts after it either shows in the counts or leaves a higher generation.
func (r *Registry) useOf(h *checkoutRecord) api.Use {
	u := api.Use{Generation: h.use.Load()}
	sessions := h.sessions.Load()
	busy := sessions > 0
	if !busy {
		// Free means no file call and no operation holds it.
		if h.freeze.TryLock() {
			h.freeze.Unlock()
		} else {
			busy = true
		}
	}
	u.Inflight = uint64(max(sessions, 0))
	if busy && u.Inflight == 0 {
		u.Inflight = 1 // an operation
	}
	known := r.serverHolds(h, &u)
	u.ObservedAt = time.Now().UTC()
	u.State = useState(u, known)
	return u
}

// serverHolds adds the file server's counts for h to u and reports whether
// they can be trusted: a server counts, has counted for the settle time, and
// vouches for this checkout.
func (r *Registry) serverHolds(h *checkoutRecord, u *api.Use) bool {
	box := r.probe.Load()
	if box == nil {
		return false
	}
	handles, inflight, lookups, ok := box.Holds(h.meta.Name, h.meta.Slot)
	u.OpenHandles, u.Lookups = handles, lookups
	u.Inflight += inflight
	return ok && time.Since(box.Since()) >= r.settle()
}

// useState classifies counts: unknown first, so a daemon that just started
// reads unknown whatever it saw, then active for any count above zero.
func useState(u api.Use, known bool) string {
	switch {
	case !known:
		return api.UseUnknown
	case u.OpenHandles > 0 || u.Inflight > 0 || u.Lookups > 0:
		return api.UseActive
	}
	return api.UseQuiescent
}

// ViewStates counts the live checkouts by use state, for status.
func (r *Registry) ViewStates() api.ViewStates {
	r.mu.RLock()
	live := make([]*checkoutRecord, 0, len(r.checkouts))
	for _, h := range r.checkouts {
		if !h.retired.Load() {
			live = append(live, h)
		}
	}
	r.mu.RUnlock()
	var v api.ViewStates
	for _, h := range live {
		switch r.useOf(h).State {
		case api.UseActive:
			v.Active++
		case api.UseQuiescent:
			v.Quiescent++
		default:
			v.Unknown++
		}
	}
	return v
}

// reclaimable is the set of names a reclaimed path may end in.
func (r *Registry) reclaimable() []string {
	if r.config.Reclaimable != nil {
		return r.config.Reclaimable
	}
	return DefaultReclaimable
}

// reclaimPaths checks and cleans the paths of a reclaim: relative, inside the
// checkout, clear of git, jj and overlay names, ending in a name on the
// reclaim list, and none inside another. They come back sorted.
func (r *Registry) reclaimPaths(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, failure("invalid", "reclaim needs at least one path")
	}
	allowed := r.reclaimable()
	var out []string
	for _, p := range in {
		c := path.Clean(strings.TrimSuffix(p, "/"))
		if p == "" || path.IsAbs(p) || c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.Contains(p, `\`) {
			return nil, failure("invalid", "reclaim path %q is not a path inside the checkout", p)
		}
		for _, part := range strings.Split(c, "/") {
			if part == ".git" || part == jj.Dir || strings.HasPrefix(part, ".wh.") {
				return nil, failure("invalid", "reclaim path %q names %s, which ovnfs never reclaims", p, part)
			}
		}
		if !slices.Contains(allowed, path.Base(c)) {
			return nil, failure("invalid", "reclaim path %q does not end in a name on the reclaim list (%s)", p, strings.Join(allowed, ", "))
		}
		out = append(out, c)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	for i := 1; i < len(out); i++ {
		for _, outer := range out[:i] {
			if strings.HasPrefix(out[i], outer+"/") {
				return nil, failure("invalid", "reclaim path %s is inside %s", out[i], outer)
			}
		}
	}
	return out, nil
}

// upperHolds reports whether upper holds checkout path p itself: every
// directory above it a real directory of the upper, never followed through a
// symlink, and p any entry. A whiteout or a path the upper lacks is not held.
func upperHolds(upper, p string) (bool, error) {
	parts := strings.Split(p, "/")
	at := upper
	for i, part := range parts {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if i < len(parts)-1 && !info.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

// Reclaim removes rebuildable paths from a checkout's upper (see
// api.ReclaimArgs). In order: take the checkout's freeze lock exclusively,
// so new file calls wait; check it is quiescent at the caller's generation,
// else refuse with nothing changed; move each path the upper holds to the
// trash with one rename, so a crash leaves each path whole or gone; reopen
// the checkout's overlay on the changed upper, which rebuilds its index and
// caches; raise the generation; release the lock. The trash reaper deletes
// the files later, at low priority.
func (r *Registry) Reclaim(ctx context.Context, args api.ReclaimArgs) (api.ReclaimReply, error) {
	if args.IfGeneration == 0 {
		return api.ReclaimReply{}, failure("invalid", "reclaim needs if_generation: the generation ls reported for the checkout")
	}
	paths, err := r.reclaimPaths(args.Paths)
	if err != nil {
		return api.ReclaimReply{}, err
	}
	resume, err := r.Quiesce(ctx)
	if err != nil {
		return api.ReclaimReply{}, err
	}
	defer resume()
	h, err := r.lookupCheckout(args.Checkout)
	if err != nil {
		return api.ReclaimReply{}, err
	}
	reply := api.ReclaimReply{Removed: []string{}, Absent: []string{}}
	refuse := func(state, reason string) (api.ReclaimReply, error) {
		reply.Result, reply.State, reply.Reason, reply.Generation = api.ReclaimRefused, state, reason, h.use.Load()
		reply.Removed, reply.Absent = []string{}, []string{}
		return reply, nil
	}
	// A checkout in use is refused at once, without waiting for its lock.
	if u := r.useOf(h); u.State != api.UseQuiescent {
		return refuse(u.State, "checkout is "+u.State)
	} else if u.Generation != args.IfGeneration {
		return refuse(u.State, fmt.Sprintf("generation is %d, not %d", u.Generation, args.IfGeneration))
	}
	if !h.freeze.TryLock() {
		return refuse(api.UseActive, "a file call or an operation holds the checkout")
	}
	locked := true
	defer func() {
		if locked {
			h.freeze.Unlock()
		}
	}()
	r.mu.RLock()
	err = r.stillLiveLocked(h)
	copied := slices.Collect(maps.Keys(h.meta.Copied))
	r.mu.RUnlock()
	if err != nil {
		return api.ReclaimReply{}, err
	}
	// Under the lock no file call starts; one the file server began before it
	// shows in its counts, and waits for the lock if it has not entered yet.
	u := api.Use{Generation: h.use.Load()}
	known := r.serverHolds(h, &u)
	if state := useState(u, known); state != api.UseQuiescent {
		return refuse(state, "checkout is "+state)
	}
	if u.Generation != args.IfGeneration {
		return refuse(api.UseQuiescent, fmt.Sprintf("generation is %d, not %d", u.Generation, args.IfGeneration))
	}
	for _, p := range paths {
		for _, dir := range copied {
			if dir == p || strings.HasPrefix(dir, p+"/") {
				return api.ReclaimReply{}, failure("invalid", "reclaim path %s holds %s, where the checkout keeps a submodule's git file", p, dir)
			}
		}
	}
	// The bytes are counted before memory files spill: those take no disk
	// space now, and a dry run must give the reclaim's own answer.
	var present []string
	for _, p := range paths {
		if ok, err := upperHolds(h.upper, p); err != nil {
			return api.ReclaimReply{}, coded(err)
		} else if ok {
			present = append(present, filepath.Join(h.upper, filepath.FromSlash(p)))
		}
	}
	freed, err := freedBytes(present)
	if err != nil {
		return api.ReclaimReply{}, coded(err)
	}
	// Memory files reach the upper first, so the upper holds the whole tree.
	// A dry run leaves them where they are: it changes nothing.
	if !args.DryRun {
		if err := h.fs.Flush(); err != nil {
			return api.ReclaimReply{}, coded(err)
		}
	}
	var held, roots []string
	for _, p := range paths {
		ok, err := upperHolds(h.upper, p)
		if err != nil {
			return api.ReclaimReply{}, coded(err)
		}
		if ok {
			held = append(held, p)
			roots = append(roots, filepath.Join(h.upper, filepath.FromSlash(p)))
		} else {
			reply.Absent = append(reply.Absent, p)
		}
	}
	reply.ReclaimedBytes, reply.State = freed, api.UseQuiescent
	if args.DryRun {
		reply.Result, reply.Generation, reply.Removed = api.ReclaimDryRun, u.Generation, append(reply.Removed, held...)
		return reply, nil
	}
	var moveErr error
	if len(held) > 0 {
		// As before a freeze: no descriptor of the old overlay stays open on the upper.
		h.fs.CloseFiles()
		trash := filepath.Join(r.config.State, trashDir)
		for i, p := range held {
			if moveErr = os.Rename(roots[i], filepath.Join(trash, "reclaim-"+h.meta.dir()+"-"+rand.Text())); moveErr != nil {
				moveErr = fmt.Errorf("reclaim %s: %w", p, moveErr)
				break
			}
			reply.Removed = append(reply.Removed, p)
		}
	}
	if len(reply.Removed) > 0 {
		r.mu.RLock()
		stack, bottom := h.fs.Stack(), h.base.view.Bottom(h.caches)
		r.mu.RUnlock()
		fresh, err := overlay.New(h.upper, stack, bottom, r.config.Memory)
		if err != nil {
			moveErr = errors.Join(moveErr, fmt.Errorf("reopen checkout %s: %w", h.meta.Name, err))
		} else {
			r.mu.Lock()
			h.fs = fresh
			r.mu.Unlock()
			// Files opened on the old overlay reopen on their next call.
			h.generation.Add(1)
		}
	}
	reply.Generation = h.use.Add(1)
	reply.Result = api.Reclaimed
	h.freeze.Unlock()
	locked = false
	if len(reply.Removed) > 0 {
		select {
		case r.trashWake <- nil:
		default:
		}
		if r.config.Invalidate != nil {
			r.config.Invalidate(h.meta.Name, nil, reply.Removed)
		}
		r.emit(Event{Name: "reclaimed", Payload: map[string]any{"name": h.meta.Name, "paths": reply.Removed, "bytes": reply.ReclaimedBytes}})
	}
	if moveErr != nil {
		return api.ReclaimReply{}, coded(moveErr)
	}
	return reply, nil
}
