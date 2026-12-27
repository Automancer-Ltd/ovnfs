package base

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

// A snapshot locates every cache file a frontend looked up, however many: a
// FUSE kernel names a file by its node id alone for as long as it holds it,
// and opens it by that id after other lookups (#115).
func TestLocatesEveryLookedUpCacheFile(t *testing.T) {
	const files = 1<<15 + 1<<12 // more than a 32,768-slot table could hold
	repo, dir := repository(t)
	paths := make([]string, files)
	for i := range files {
		paths[i] = fmt.Sprintf("node_modules/p%d/f%d.js", i/100, i%100)
		writeTestFile(t, filepath.Join(dir, filepath.FromSlash(paths[i])), "x")
	}
	b, _ := createTestBase(t, repo, nil)
	c := b.TakeCaches("c1")
	c.Wait()
	view := b.Bottom(c).(bottom)
	ids := make([]ident.ID, files)
	for i, p := range paths {
		info, err := view.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		var ok bool
		if ids[i], ok = ident.Of(info); !ok || !c.byPath && ids[i].Space() != ident.State {
			t.Fatalf("%s: identity %v, %v; want a State one", p, ids[i], ok)
		}
	}
	lost := 0
	for i, p := range paths {
		if got, ok := view.Locate(ids[i]); !ok || got != p {
			lost++
		}
	}
	if lost > 0 {
		t.Errorf("%d of %d looked-up cache files no longer locate", lost, files)
	}
}
