package fuse

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/checkout"
	"github.com/stencil-hq/ovnfs/export"
	"github.com/stencil-hq/ovnfs/overlay"
)

// testSettle is the settle time and prune delay of the use fixtures: short,
// so a test waits a fraction of a second where a daemon waits ten.
const testSettle = 300 * time.Millisecond

// mountProbe is the daemon's checkout.ViewProbe for one mount.
type mountProbe struct{ srv *Server }

func (p mountProbe) Holds(_ string, slot uint16) (uint64, uint64, uint64, bool) {
	return p.srv.Holds(slot)
}
func (p mountProbe) Since() time.Time { return p.srv.Since() }

// newUseFixture is newFixture with use counting wired as the daemon wires
// it, on a short settle time.
func newUseFixture(t *testing.T, files map[string]string) (*fixture, string) {
	t.Helper()
	requireFUSE(t)
	lower := t.TempDir()
	for name, data := range files {
		p := filepath.Join(lower, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{state: t.TempDir(), mnt: t.TempDir()}
	var err error
	f.reg, err = checkout.Open(checkout.Config{State: f.state, Mount: t.TempDir(), Memory: overlay.NewMemory(64<<20, 1<<20, 0), BlobCache: 64 << 20, ViewSettle: testSettle, Retire: func(name string, slot uint16) {
		if f.export != nil {
			f.export.Retire(name, slot)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.reg.Close(); err != nil {
			t.Error(err)
		}
	})
	f.export = export.New(export.NewRouter(f.reg), f.state)
	for _, name := range []string{"alpha", "beta"} {
		if _, err := f.reg.New(context.Background(), api.NewArgs{Dir: lower, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	f.countingMount(t)
	if !f.srv.Prunes() {
		// Every case reads quiescent after a use, which needs the kernel to
		// drop idle inodes on request.
		t.Skip("this kernel lacks FUSE_NOTIFY_PRUNE (FUSE protocol 7.45)")
	}
	return f, lower
}

// countingMount mounts the export and makes the mount the registry's probe,
// as the daemon does after every start.
func (f *fixture) countingMount(t *testing.T) {
	t.Helper()
	srv, err := Mount(f.export, f.mnt, Options{PruneDelay: testSettle})
	if err != nil {
		t.Fatal(err)
	}
	f.srv = srv
	f.reg.SetViewProbe(mountProbe{srv})
	t.Cleanup(func() { f.unmount(t) })
}

// use reads checkout name's use from ls.
func (f *fixture) use(t *testing.T, name string) api.Use {
	t.Helper()
	ls, err := f.reg.Ls(context.Background(), api.LsArgs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range ls.Checkouts {
		if c.Name == name {
			if c.Use == nil {
				t.Fatalf("ls reports no use for %s", name)
			}
			return *c.Use
		}
	}
	t.Fatalf("ls lists no checkout %s", name)
	return api.Use{}
}

// waitUse waits up to five seconds for checkout name to read state.
func (f *fixture) waitUse(t *testing.T, name, state string) api.Use {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		u := f.use(t, name)
		if u.State == state {
			return u
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s reads %+v, want %s", name, u, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// holdsFor asserts checkout name reads state for every reading over d: the
// prune pass, which runs several times in it, must not change it.
func (f *fixture) holdsFor(t *testing.T, name, state string, d time.Duration) api.Use {
	t.Helper()
	var u api.Use
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if u = f.use(t, name); u.State != state {
			t.Fatalf("%s reads %+v, want %s throughout", name, u, state)
		}
	}
	return u
}

// tree hashes every entry below root, by relative path: content, mode and
// link target. A missing root is an empty tree.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == root {
			return filepath.SkipDir
		}
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		h := sha256.New()
		fmt.Fprintf(h, "%v|", info.Mode())
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			h.Write([]byte(target))
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			h.Write(data)
		}
		out[rel] = fmt.Sprintf("%x", h.Sum(nil))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// writeTree writes n files below dir through the mount.
func writeTree(t *testing.T, dir string, n int) {
	t.Helper()
	for i := range n {
		p := filepath.Join(dir, fmt.Sprintf("pkg%d", i%5), fmt.Sprintf("f%03d.js", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf("module.exports = %d\n%0512d", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// writeBig writes a file past the fixtures' memory file limit, so it lands
// on disk at once.
func writeBig(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, make([]byte, 3<<20), 0o644); err != nil {
		t.Fatal(err)
	}
}

// reclaim asks the registry to reclaim paths of name at gen.
func (f *fixture) reclaim(t *testing.T, name string, gen uint64, dry bool, paths ...string) api.ReclaimReply {
	t.Helper()
	r, err := f.reg.Reclaim(context.Background(), api.ReclaimArgs{Checkout: name, Paths: paths, IfGeneration: gen, DryRun: dry})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestUseOpenHandle: a checkout with an open file reads active, with the
// handle and the kernel's reference counted, for as long as the file is
// open; once it closes the checkout reads quiescent. Another checkout is
// unaffected throughout.
func TestUseOpenHandle(t *testing.T) {
	f, _ := newUseFixture(t, map[string]string{"a.txt": "hello"})
	f.waitUse(t, "alpha", api.UseQuiescent)
	fh, err := os.Open(f.path("alpha/a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	u := f.holdsFor(t, "alpha", api.UseActive, 4*testSettle)
	if u.OpenHandles == 0 || u.Lookups == 0 {
		t.Fatalf("open file reads %+v, want a handle and a lookup", u)
	}
	f.waitUse(t, "beta", api.UseQuiescent)
	if r := f.reclaim(t, "alpha", u.Generation, false, "node_modules"); r.Result != api.ReclaimRefused || r.State != api.UseActive {
		t.Fatalf("reclaim with a file open = %+v, want refused as active", r)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	q := f.waitUse(t, "alpha", api.UseQuiescent)
	if q.OpenHandles != 0 || q.Lookups != 0 || q.Inflight != 0 {
		t.Fatalf("closed file reads %+v, want every count zero", q)
	}
	if q.Generation < u.Generation {
		t.Fatalf("generation went down from %d to %d", u.Generation, q.Generation)
	}
}

// TestUseWorkingDirectory: a process whose working directory is in a
// checkout keeps it active without calling the daemon: the kernel's lookups
// of the directory stay above zero through every prune. When it exits the
// checkout reads quiescent.
func TestUseWorkingDirectory(t *testing.T) {
	f, _ := newUseFixture(t, map[string]string{"sub/deep/file": "x"})
	f.waitUse(t, "alpha", api.UseQuiescent)
	sh := exec.Command("sleep", "60")
	sh.Dir = f.path("alpha/sub/deep")
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	defer sh.Process.Kill()
	time.Sleep(2 * testSettle) // the process's own lookups and opens end
	u := f.holdsFor(t, "alpha", api.UseActive, 5*testSettle)
	if u.Lookups == 0 || u.OpenHandles != 0 {
		t.Fatalf("working directory reads %+v, want lookups and no handle", u)
	}
	if r := f.reclaim(t, "alpha", u.Generation, false, "node_modules"); r.Result != api.ReclaimRefused {
		t.Fatalf("reclaim under a working directory = %+v, want refused", r)
	}
	if err := sh.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	sh.Wait()
	f.waitUse(t, "alpha", api.UseQuiescent)
}

// TestUseMissingNames: names the kernel looks up and finds absent get
// negative dentries, which hold their parent directory. They must not keep
// the checkout active for good: the daemon drops them once the checkout is
// idle, so git's untracked scan and a stat of a missing path settle back to
// quiescent.
func TestUseMissingNames(t *testing.T) {
	f, _ := newUseFixture(t, map[string]string{"sub/deep/file": "x"})
	f.waitUse(t, "alpha", api.UseQuiescent)
	sub := f.path("alpha/sub")
	for i := range 50 {
		if _, err := os.Stat(filepath.Join(sub, fmt.Sprintf("missing-%d", i))); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stat missing-%d = %v, want no such file", i, err)
		}
	}
	// The negative dentries hold sub, so the checkout reads active now.
	u := f.use(t, "alpha")
	if u.State != api.UseActive || u.Lookups == 0 {
		t.Fatalf("after 50 missing names reads %+v, want active with a lookup held by their parent", u)
	}
	if r := f.reclaim(t, "alpha", u.Generation, false, "node_modules"); r.Result != api.ReclaimRefused {
		t.Fatalf("reclaim with missing names held = %+v, want refused", r)
	}
	q := f.waitUse(t, "alpha", api.UseQuiescent)
	if q.Lookups != 0 || q.OpenHandles != 0 || q.Inflight != 0 {
		t.Fatalf("after the missing names settle reads %+v, want every count zero", q)
	}
	// The daemon never re-pins them: it prunes only after a change.
	f.holdsFor(t, "alpha", api.UseQuiescent, 4*testSettle)
}

// TestUseUnknownAfterRestart: a new mount knows nothing of the references
// made through the one before, so every checkout reads unknown until the
// settle time passes, and reclaim refuses meanwhile.
func TestUseUnknownAfterRestart(t *testing.T) {
	f, _ := newUseFixture(t, map[string]string{"a.txt": "a"})
	writeTree(t, f.path("alpha/node_modules"), 10)
	f.waitUse(t, "alpha", api.UseQuiescent)
	f.unmount(t)
	start := time.Now()
	f.countingMount(t)
	for _, name := range []string{"alpha", "beta"} {
		if u := f.use(t, name); u.State != api.UseUnknown {
			t.Fatalf("%s right after the restart reads %+v, want unknown", name, u)
		}
	}
	gen := f.use(t, "alpha").Generation
	if r := f.reclaim(t, "alpha", gen, false, "node_modules"); r.Result != api.ReclaimRefused || r.State != api.UseUnknown {
		t.Fatalf("reclaim while unknown = %+v, want refused as unknown", r)
	}
	for time.Since(start) < testSettle*9/10 {
		for _, name := range []string{"alpha", "beta"} {
			if u := f.use(t, name); u.State != api.UseUnknown && time.Since(start) < testSettle*9/10 {
				t.Fatalf("%s %v after the restart reads %+v, want unknown", name, time.Since(start), u)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.waitUse(t, "alpha", api.UseQuiescent)
	f.waitUse(t, "beta", api.UseQuiescent)
	if got := len(tree(t, filepath.Join(f.state, "uppers", "alpha", "node_modules"))); got == 0 {
		t.Fatal("the refused reclaim removed node_modules")
	}
}

// TestReclaimStaleGeneration: any use between the reading and the reclaim,
// even a stat, moves the generation, and a reclaim at the old one refuses and
// changes nothing.
func TestReclaimStaleGeneration(t *testing.T) {
	f, _ := newUseFixture(t, nil)
	writeTree(t, f.path("alpha/node_modules"), 20)
	writeBig(t, f.path("alpha/node_modules/pkg0/big.wasm"))
	old := f.waitUse(t, "alpha", api.UseQuiescent)
	upper := filepath.Join(f.state, "uppers", "alpha")
	before, view := tree(t, upper), tree(t, f.path("alpha"))
	// Reading the tree through the mount was a use.
	now := f.waitUse(t, "alpha", api.UseQuiescent)
	if now.Generation <= old.Generation {
		t.Fatalf("generation %d did not move past %d after reads", now.Generation, old.Generation)
	}
	r := f.reclaim(t, "alpha", old.Generation, false, "node_modules")
	if r.Result != api.ReclaimRefused || r.Generation != now.Generation || len(r.Removed) != 0 {
		t.Fatalf("reclaim at a stale generation = %+v, want refused at %d", r, now.Generation)
	}
	if after := tree(t, upper); !maps.Equal(before, after) {
		t.Fatal("the refused reclaim changed the upper")
	}
	if after := tree(t, f.path("alpha")); !maps.Equal(view, after) {
		t.Fatal("the refused reclaim changed the checkout")
	}
	// A dry run spills memory files to the upper, as the reclaim would, and
	// changes nothing else; a second one changes nothing at all.
	var flushed map[string]string
	var answer api.ReclaimReply
	for i := range 2 {
		dry := f.reclaim(t, "alpha", f.waitUse(t, "alpha", api.UseQuiescent).Generation, true, "node_modules")
		if dry.Result != api.ReclaimDryRun || dry.ReclaimedBytes == 0 || len(dry.Removed) != 1 {
			t.Fatalf("dry run = %+v, want node_modules and its bytes", dry)
		}
		if i == 0 {
			flushed, answer = tree(t, upper), dry
			continue
		}
		if !maps.Equal(flushed, tree(t, upper)) {
			t.Fatal("a second dry run changed the upper")
		}
		if dry.ReclaimedBytes != answer.ReclaimedBytes {
			t.Fatalf("dry runs answered %d then %d bytes", answer.ReclaimedBytes, dry.ReclaimedBytes)
		}
	}
	if after := tree(t, f.path("alpha")); !maps.Equal(view, after) {
		t.Fatal("the dry runs changed the checkout")
	}
	real := f.reclaim(t, "alpha", f.waitUse(t, "alpha", api.UseQuiescent).Generation, false, "node_modules")
	if real.Result != api.Reclaimed || real.ReclaimedBytes != answer.ReclaimedBytes {
		t.Fatalf("reclaim = %+v, want the dry run's %d bytes", real, answer.ReclaimedBytes)
	}
}

// TestReclaimRacingOpen races reclaims with opens of a file in the tree.
// Either the open wins, the reclaim refuses and the tree is whole, or the
// reclaim wins and the open finds no such file: never a stale handle, an I/O
// error or part of the tree.
func TestReclaimRacingOpen(t *testing.T) {
	f, _ := newUseFixture(t, nil)
	dir := f.path("alpha/node_modules")
	const files = 30
	want := tree(t, t.TempDir())
	won := map[string]int{}
	for round := range 24 {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			writeTree(t, dir, files) // rebuilt, as an install would
		}
		if round == 0 {
			want = tree(t, dir)
		}
		gen := f.waitUse(t, "alpha", api.UseQuiescent).Generation
		opened := make(chan error, 1)
		go func() {
			time.Sleep(time.Duration(round%6) * 200 * time.Microsecond)
			_, err := os.ReadFile(filepath.Join(dir, "pkg3", "f003.js"))
			opened <- err
		}()
		time.Sleep(time.Duration(round%4) * 300 * time.Microsecond)
		r := f.reclaim(t, "alpha", gen, false, "node_modules")
		err := <-opened
		switch r.Result {
		case api.ReclaimRefused:
			won["open"]++
			if err != nil {
				t.Fatalf("round %d: reclaim refused, yet the open failed: %v", round, err)
			}
			if got := tree(t, dir); !maps.Equal(got, want) {
				t.Fatalf("round %d: reclaim refused, yet the tree changed: %d of %d entries", round, len(got), len(want))
			}
		case api.Reclaimed:
			if err == nil {
				won["open first"]++ // read fully before the reclaim's reading
			} else if errors.Is(err, fs.ErrNotExist) {
				won["reclaim"]++
			} else {
				t.Fatalf("round %d: open after the reclaim failed with %v, want no such file", round, err)
			}
			if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("round %d: after the reclaim node_modules is %v, want gone whole", round, err)
			}
		default:
			t.Fatalf("round %d: reclaim = %+v", round, r)
		}
	}
	t.Logf("outcomes: %v", won)
}

// TestReclaimLeavesSharedAndOthers: a reclaim removes only what the
// checkout's own upper holds. The folder's files, the shared captures and
// package copy under the state's bases, and another checkout stay byte for
// byte, and the checkout opens again with the folder's packages showing
// through.
func TestReclaimLeavesSharedAndOthers(t *testing.T) {
	f, lower := newUseFixture(t, map[string]string{
		"package.json":                   `{"name":"x"}`,
		"node_modules/shared/index.js":   "module.exports = 'shared'\n",
		"node_modules/shared/README":     "the package copy",
		"node_modules/.modules.yaml":     "layout: 5\n",
		"packages/app/node_modules/k.js": "k",
	})
	writeTree(t, f.path("alpha/node_modules/own"), 25)
	writeBig(t, f.path("alpha/node_modules/own/big.wasm"))
	if err := os.WriteFile(f.path("alpha/node_modules/shared/index.js"), []byte("module.exports = 'patched'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTree(t, f.path("beta/node_modules/own"), 7)
	folder, bases := tree(t, lower), tree(t, filepath.Join(f.state, "bases"))
	betaView, betaUpper := tree(t, f.path("beta")), tree(t, filepath.Join(f.state, "uppers", "beta"))
	gen := f.waitUse(t, "alpha", api.UseQuiescent).Generation
	r := f.reclaim(t, "alpha", gen, false, "node_modules", "packages/app/node_modules")
	if r.Result != api.Reclaimed || r.ReclaimedBytes == 0 || r.Generation <= gen {
		t.Fatalf("reclaim = %+v, want node_modules reclaimed and a higher generation", r)
	}
	if len(r.Removed) != 1 || r.Removed[0] != "node_modules" || len(r.Absent) != 1 {
		t.Fatalf("reclaim removed %v and found %v absent, want node_modules removed and packages/app/node_modules absent", r.Removed, r.Absent)
	}
	if got := tree(t, lower); !maps.Equal(got, folder) {
		t.Fatal("the reclaim changed the folder")
	}
	if got := tree(t, filepath.Join(f.state, "bases")); !maps.Equal(got, bases) {
		t.Fatal("the reclaim changed the shared captures or package copy")
	}
	if got := tree(t, f.path("beta")); !maps.Equal(got, betaView) {
		t.Fatal("the reclaim changed another checkout")
	}
	if got := tree(t, filepath.Join(f.state, "uppers", "beta")); !maps.Equal(got, betaUpper) {
		t.Fatal("the reclaim changed another checkout's upper")
	}
	// The folder's packages show through again; the checkout's own are gone.
	f.read(t, "alpha/node_modules/shared/index.js", "module.exports = 'shared'\n")
	if _, err := os.Stat(f.path("alpha/node_modules/own")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("own packages after the reclaim: %v, want gone", err)
	}
	f.read(t, "alpha/packages/app/node_modules/k.js", "k")
	// And the checkout takes writes again, as an install's.
	writeTree(t, f.path("alpha/node_modules/own"), 3)
	f.read(t, "alpha/node_modules/own/pkg1/f001.js", fmt.Sprintf("module.exports = %d\n%0512d", 1, 1))
}

// TestReclaimRefusesPathsOffTheList: only names on the reclaim list, inside
// the checkout, clear of git and overlay names.
func TestReclaimRefusesPathsOffTheList(t *testing.T) {
	f, _ := newUseFixture(t, nil)
	gen := f.waitUse(t, "alpha", api.UseQuiescent).Generation
	for _, p := range []string{"src", "/node_modules", "../node_modules", ".git/node_modules", "a/.wh.node_modules", "", "node_modules/../src"} {
		_, err := f.reg.Reclaim(context.Background(), api.ReclaimArgs{Checkout: "alpha", Paths: []string{p}, IfGeneration: gen})
		var e *checkout.Error
		if !errors.As(err, &e) || e.Code != "invalid" {
			t.Errorf("reclaim %q: %v, want invalid", p, err)
		}
	}
	_, err := f.reg.Reclaim(context.Background(), api.ReclaimArgs{Checkout: "alpha", Paths: []string{"node_modules", "node_modules/x/node_modules"}, IfGeneration: gen})
	if err == nil {
		t.Error("nested reclaim paths were accepted")
	}
	if _, err := f.reg.Reclaim(context.Background(), api.ReclaimArgs{Checkout: "alpha", Paths: []string{"node_modules"}}); err == nil {
		t.Error("a reclaim without a generation was accepted")
	}
}

// TestReclaimAllOrNothing: when one path cannot move, the paths moved
// before it move back, the checkout keeps working on its old overlay, and
// the reclaim reports an error with nothing removed.
func TestReclaimAllOrNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory mode that makes the second rename fail")
	}
	f, _ := newUseFixture(t, nil)
	writeTree(t, f.path("alpha/node_modules"), 12)
	writeTree(t, f.path("alpha/packages/app/node_modules"), 12)
	gen := f.waitUse(t, "alpha", api.UseQuiescent).Generation
	// A dry run spills memory files first, so the hashes below see the whole trees.
	f.reclaim(t, "alpha", gen, true, "node_modules", "packages/app/node_modules")
	upper := filepath.Join(f.state, "uppers", "alpha")
	before := tree(t, upper)
	locked := filepath.Join(upper, "packages", "app")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o755)
	_, err := f.reg.Reclaim(context.Background(), api.ReclaimArgs{Checkout: "alpha", Paths: []string{"node_modules", "packages/app/node_modules"}, IfGeneration: f.waitUse(t, "alpha", api.UseQuiescent).Generation})
	if err == nil {
		t.Fatal("reclaim succeeded although packages/app/node_modules could not move")
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if after := tree(t, upper); !maps.Equal(before, after) {
		t.Fatalf("the failed reclaim left the upper changed: %d entries, had %d", len(after), len(before))
	}
	f.read(t, "alpha/node_modules/pkg1/f001.js", fmt.Sprintf("module.exports = %d\n%0512d", 1, 1))
	f.read(t, "alpha/packages/app/node_modules/pkg2/f002.js", fmt.Sprintf("module.exports = %d\n%0512d", 2, 2))
	r := f.reclaim(t, "alpha", f.waitUse(t, "alpha", api.UseQuiescent).Generation, false, "node_modules", "packages/app/node_modules")
	if r.Result != api.Reclaimed || len(r.Removed) != 2 {
		t.Fatalf("reclaim once the directory is writable = %+v", r)
	}
}
