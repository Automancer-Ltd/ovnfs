package checkout

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

// purgeAfter reopens f's registry with Config.StalePurge set to ttl.
func (f *fixture) purgeAfter(ttl time.Duration) {
	f.t.Helper()
	f.stalePurge = ttl
	f.reopen()
}

// TestStaleMarks checks which applies and lands mark a checkout stale: those
// leaving its folder holding all it has, and no other.
func TestStaleMarks(t *testing.T) {
	commit := func(f *landFixture) { f.commit("first", map[string]string{"a.txt": "ONE\ntwo\nthree\n"}) }
	apply := func(t *testing.T, f *landFixture, args api.ApplyArgs) time.Time {
		args.Checkout = "work"
		reply, err := f.reg.Apply(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		return reply.Purge
	}
	land := func(t *testing.T, f *landFixture, args api.LandArgs) time.Time {
		args.Checkout = "work"
		reply, err := f.reg.Land(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		return reply.Purge
	}
	for _, tt := range []struct {
		name  string
		run   func(t *testing.T, f *landFixture) time.Time
		stale bool
	}{
		{"apply", func(t *testing.T, f *landFixture) time.Time {
			f.put("work", "a.txt", "ONE\ntwo\nthree\n")
			return apply(t, f, api.ApplyArgs{})
		}, true},
		{"land", func(t *testing.T, f *landFixture) time.Time {
			commit(f)
			return land(t, f, api.LandArgs{})
		}, true},
		{"apply to a branch", func(t *testing.T, f *landFixture) time.Time {
			commit(f)
			return apply(t, f, api.ApplyArgs{Branch: "feature"})
		}, true},
		{"apply leaving commits only the checkout has", func(t *testing.T, f *landFixture) time.Time {
			commit(f)
			return apply(t, f, api.ApplyArgs{})
		}, false},
		{"apply to a branch leaving uncommitted changes", func(t *testing.T, f *landFixture) time.Time {
			commit(f)
			f.put("work", "wip.txt", "not committed\n")
			return apply(t, f, api.ApplyArgs{Branch: "feature"})
		}, false},
		{"land leaving uncommitted changes", func(t *testing.T, f *landFixture) time.Time {
			commit(f)
			f.put("work", "wip.txt", "not committed\n")
			return land(t, f, api.LandArgs{SkipDirty: true})
		}, false},
		{"apply leaving conflict markers", func(t *testing.T, f *landFixture) time.Time {
			write(t, filepath.Join(f.dir, "a.txt"), "one\ntwo\nthree, the user's\n")
			f.put("work", "a.txt", "one\ntwo\nthree, the checkout's\n")
			return apply(t, f, api.ApplyArgs{})
		}, false},
		{"dry run", func(t *testing.T, f *landFixture) time.Time {
			f.put("work", "a.txt", "ONE\ntwo\nthree\n")
			return apply(t, f, api.ApplyArgs{DryRun: true})
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLandFixture(t, "HEAD")
			f.purgeAfter(time.Hour)
			before := time.Now()
			purge := tt.run(t, f)
			listed := f.ls().Checkouts[0]
			switch {
			case tt.stale && (purge.Before(before.Add(time.Hour)) || !listed.Purge.Equal(purge) || listed.Stale.IsZero()):
				t.Fatalf("purge at %v, listed %+v; want stale, purged an hour on", purge, listed)
			case !tt.stale && (!purge.IsZero() || !listed.Stale.IsZero() || !listed.Purge.IsZero()):
				t.Fatalf("purge at %v, listed %+v; want no mark", purge, listed)
			}
		})
	}
}

// TestStalePurge checks that a stale checkout outlives a restart and writes to
// its build output, and that the purge removes it when due, not before.
func TestStalePurge(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	f.purgeAfter(time.Hour)
	f.newCheckout(folder(t, map[string]string{"a.txt": "base\n"}), "work")
	f.put("work", "a.txt", "edited\n")
	reply, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work"})
	if err != nil || reply.Purge.IsZero() {
		t.Fatalf("apply = %+v, %v; want a purge time", reply, err)
	}
	f.touch("work", "node_modules/pkg/index.js", "built\n")
	f.reopen()
	f.reg.purgeStale(ctx, reply.Purge.Add(-time.Minute))
	if c := f.ls().Checkouts; len(c) != 1 || !c[0].Purge.Equal(reply.Purge) {
		t.Fatalf("before the purge time: %+v, want purge at %v", c, reply.Purge)
	}
	f.reg.purgeStale(ctx, reply.Purge)
	if c := f.ls().Checkouts; len(c) != 0 {
		t.Fatalf("not purged when due: %+v", c)
	}
}

// TestStaleAfterLand checks that the purge keeps a landed checkout whose
// source files or git HEAD changed since, dropping its mark, also by a pull,
// which does not move Touched, and removes one that changed nothing but build
// output.
func TestStaleAfterLand(t *testing.T) {
	for _, tt := range []struct {
		name    string
		change  func(f *landFixture)
		removed bool
	}{
		{"nothing", func(*landFixture) {}, true},
		{"build output", func(f *landFixture) { f.touch("work", "node_modules/pkg/index.js", "built\n") }, true},
		{"source file", func(f *landFixture) { f.touch("work", "b.txt", "changed\n") }, false},
		{"git HEAD", func(f *landFixture) {
			gitRun(f.t, f.work, "--git-dir", f.gitdir("work"), "--work-tree", f.work, "commit", "--allow-empty", "-qm", "more")
		}, false},
		{"pull", func(f *landFixture) {
			write(f.t, filepath.Join(f.dir, "b.txt"), "the user's b\n")
			if pull, err := f.reg.PullFolder(f.t.Context(), api.PullArgs{Checkout: "work"}); err != nil || len(pull.Applied) != 1 {
				f.t.Fatalf("pull = %+v, %v; want b.txt", pull, err)
			}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLandFixture(t, "")
			f.purgeAfter(time.Hour)
			f.commit("first", map[string]string{"a.txt": "ONE\ntwo\nthree\n"})
			reply, err := f.reg.Land(t.Context(), api.LandArgs{Checkout: "work"})
			if err != nil || reply.Purge.IsZero() {
				t.Fatalf("land = %+v, %v; want a purge time", reply, err)
			}
			tt.change(f)
			f.reg.purgeStale(t.Context(), reply.Purge)
			c := f.ls().Checkouts
			if removed := len(c) == 0; removed != tt.removed {
				t.Fatalf("removed = %v, want %v", removed, tt.removed)
			}
			if !tt.removed && !c[0].Stale.IsZero() {
				t.Fatalf("kept the mark after the change: %+v", c[0])
			}
		})
	}
}
