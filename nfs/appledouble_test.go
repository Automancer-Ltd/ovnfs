package nfs

import (
	"bytes"
	"os"
	"testing"
)

// TestSidecarBytes checks that a dropped sidecar keeps what was written where
// it was written across gaps, zeros what a truncate extends, and past
// maxSidecar keeps only its size until truncated to nothing.
func TestSidecarBytes(t *testing.T) {
	var f sidecar
	f.write(10, []byte("head"))
	f.write(3000, []byte("tail\x00\x00x"))
	want := make([]byte, 3007)
	copy(want[10:], "head")
	copy(want[3000:], "tail\x00\x00x")
	if got := f.bytes(f.size); !bytes.Equal(got, want) {
		t.Fatalf("after two writes: %q", got)
	}
	f.truncate(12)
	f.truncate(20)
	if got := f.bytes(f.size); !bytes.Equal(got, append([]byte("\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00he"), make([]byte, 8)...)) {
		t.Fatalf("after truncating to 12 and extending to 20: %q", got)
	}
	f.write(maxSidecar, []byte("x"))
	if !f.lost || f.size != maxSidecar+1 || f.runs != nil {
		t.Fatalf("past maxSidecar: lost %v, size %d, %d runs", f.lost, f.size, len(f.runs))
	}
	f.truncate(0)
	f.write(0, []byte("again"))
	if f.lost || !bytes.Equal(f.bytes(f.size), []byte("again")) {
		t.Fatalf("after truncating a lost sidecar to nothing: lost %v, %q", f.lost, f.bytes(f.size))
	}
}

// TestV3DropAppleDouble checks that a server dropping AppleDouble sidecars
// answers a macOS client's calls on one without the host, reads back what the
// client wrote, finds a sidecar by the name it was created or renamed under
// only while the file it describes is the one it was created for, and leaves
// other names alone; a default server stores the sidecar on the host.
func TestV3DropAppleDouble(t *testing.T) {
	createSidecar := func(t *testing.T, c *rpcClient, dir uint64) (status, uint64) {
		t.Helper()
		st, d := c.v3call(v3Create, func(e *encoder) {
			dirop(e, dir, "._f")
			e.u32(createUnchecked)
			noSattr(e)
		})
		if st != stOK {
			return st, 0
		}
		if !d.bool() {
			t.Fatal("CREATE returned no handle")
		}
		id, _, _ := d.fh(maxFH3)
		return st, id
	}
	lookup := func(t *testing.T, c *rpcClient, dir uint64, name string) (status, uint64, uint64) {
		t.Helper()
		st, d := c.v3call(v3Lookup, func(e *encoder) { dirop(e, dir, name) })
		if st != stOK {
			return st, 0, 0
		}
		id, _, _ := d.fh(maxFH3)
		a, ok := postOpOf(t, d)
		if !ok {
			t.Fatalf("LOOKUP %s returned no attributes", name)
		}
		return st, id, a.size
	}
	sizeOf := func(t *testing.T, c *rpcClient, id uint64) uint64 {
		t.Helper()
		st, d := c.v3call(v3GetAttr, func(e *encoder) { e.fh(id, 0) })
		if st != stOK {
			t.Fatalf("GETATTR: %d", st)
		}
		return fattr3Of(d).size
	}

	t.Run("dropped", func(t *testing.T) {
		fs := newTestFS(t)
		fs.write(t, "f", "x")
		c := dial(t, startServer(t, &Server{FS: fs, DropAppleDouble: true}))
		root := fs.FileID("")

		st, id := createSidecar(t, c, root)
		if st != stOK || id&sidecarBit == 0 {
			t.Fatalf("CREATE ._f: %d, id %#x", st, id)
		}
		// An AppleDouble file of xattrs: a header, then zeros, then the
		// resource fork's header, written in two halves.
		ad := make([]byte, 4096)
		copy(ad, "\x00\x05\x16\x07\x00\x02\x00\x00Mac OS X        ATTR com.apple.provenance")
		copy(ad[3812:], "This resource fork intentionally left blank   ")
		for half, want := range []struct{ pre, post uint64 }{{0, 2048}, {2048, 4096}} {
			st, d := c.v3call(v3Write, func(e *encoder) {
				e.fh(id, 0)
				e.u64(uint64(half) * 2048)
				e.u32(2048)
				e.u32(unstable3)
				e.opaque(ad[half*2048 : (half+1)*2048])
			})
			if st != stOK {
				t.Fatalf("WRITE: %d", st)
			}
			if !d.bool() || d.u64() != want.pre {
				t.Fatalf("WRITE pre-op size is not %d", want.pre)
			}
			d.u64() // mtime
			d.u64() // ctime
			if post, ok := postOpOf(t, d); !ok || post.size != want.post {
				t.Fatalf("WRITE post-op %+v, want size %d", post, want.post)
			}
		}
		if got := sizeOf(t, c, id); got != 4096 {
			t.Fatalf("size after WRITE %d, want 4096", got)
		}
		read := func(off uint64, count uint32) ([]byte, bool) {
			t.Helper()
			st, d := c.v3call(v3Read, func(e *encoder) { e.fh(id, 0); e.u64(off); e.u32(count) })
			if st != stOK {
				t.Fatalf("READ: %d", st)
			}
			postOpOf(t, d)
			n, eof, data := d.u32(), d.bool(), d.opaque(maxIO)
			if int(n) != len(data) {
				t.Fatalf("READ count %d of %d bytes", n, len(data))
			}
			return data, eof
		}
		if data, eof := read(0, 65536); !eof || !bytes.Equal(data, ad) {
			t.Fatalf("READ of the whole sidecar: eof %v, %d bytes, want what was written", eof, len(data))
		}
		if data, eof := read(3800, 50); eof || !bytes.Equal(data, ad[3800:3850]) {
			t.Fatalf("READ at 3800: eof %v, %q; want %q", eof, data, ad[3800:3850])
		}
		if st, got, size := lookup(t, c, root, "._f"); st != stOK || got != id || size != 4096 {
			t.Fatalf("LOOKUP ._f: %d, id %#x size %d; want the created sidecar %#x, size 4096", st, got, size, id)
		}
		if st, _ := c.v3call(v3SetAttr, func(e *encoder) {
			e.fh(id, 0)
			e.u32(0) // mode
			e.u32(0) // uid
			e.u32(0) // gid
			e.u32(1) // size
			e.u64(0)
			e.u32(0) // atime
			e.u32(0) // mtime
			e.u32(0) // guard
		}); st != stOK {
			t.Fatalf("SETATTR size 0: %d", st)
		}
		if got := sizeOf(t, c, id); got != 0 {
			t.Fatalf("size after truncate %d, want 0", got)
		}
		if st, _ := c.v3call(v3Readlink, func(e *encoder) { e.fh(id, 0) }); st != stStale {
			t.Fatalf("READLINK of a sidecar: %d, want STALE", st)
		}
		if st, got, size := lookup(t, c, root, "._f"); st != stOK || got != id || size != 0 {
			t.Fatalf("LOOKUP ._f after truncating: %d, id %#x size %d; want %#x, size 0", st, got, size, id)
		}
		if data, eof := read(0, 4096); !eof || len(data) != 0 {
			t.Fatalf("READ after truncating: eof %v, %d bytes", eof, len(data))
		}
		if st, _, _ := lookup(t, c, root, "._x"); st != stNoEnt {
			t.Fatalf("LOOKUP of a sidecar never created: %d, want NOENT", st)
		}

		// The client renames a file's sidecar after the file.
		if err := fs.Rename("f", "g"); err != nil {
			t.Fatal(err)
		}
		if st, _ := c.v3call(v3Rename, func(e *encoder) { dirop(e, root, "._f"); dirop(e, root, "._g") }); st != stOK {
			t.Fatalf("RENAME ._f: %d", st)
		}
		if st, _, _ := lookup(t, c, root, "._f"); st != stNoEnt {
			t.Fatalf("LOOKUP ._f after its rename: %d, want NOENT", st)
		}
		if st, got, _ := lookup(t, c, root, "._g"); st != stOK || got != id {
			t.Fatalf("LOOKUP ._g after the rename: %d, id %#x; want %#x", st, got, id)
		}
		if st, _ := c.v3call(v3Remove, func(e *encoder) { dirop(e, root, "._g") }); st != stOK {
			t.Fatalf("REMOVE ._g: %d", st)
		}
		if st, _, _ := lookup(t, c, root, "._g"); st != stNoEnt {
			t.Fatalf("LOOKUP ._g after its removal: %d, want NOENT", st)
		}
		for _, name := range []string{"._f", "._g"} {
			if _, err := os.Lstat(fs.host(name)); !os.IsNotExist(err) {
				t.Fatalf("%s on the host: %v", name, err)
			}
		}

		// A file replaced behind the client's back takes no old sidecar.
		if err := fs.Rename("g", "f"); err != nil {
			t.Fatal(err)
		}
		if st, _ := createSidecar(t, c, root); st != stOK {
			t.Fatalf("CREATE ._f for the renamed file: %d", st)
		}
		if err := fs.Remove("f"); err != nil {
			t.Fatal(err)
		}
		fs.write(t, "f", "new")
		if st, _, _ := lookup(t, c, root, "._f"); st != stNoEnt {
			t.Fatalf("LOOKUP ._f of a replaced file: %d, want NOENT", st)
		}
		if st, _ := c.v3call(v3Lookup, func(e *encoder) { dirop(e, root, "f") }); st != stOK {
			t.Fatalf("LOOKUP f: %d", st)
		}
	})

	t.Run("unnamed", func(t *testing.T) {
		fs := newTestFS(t)
		c := dial(t, startServer(t, &Server{FS: fs, DropAppleDouble: true}))
		root := fs.FileID("")
		if st, _ := createSidecar(t, c, root); st != stOK {
			t.Fatalf("CREATE ._f without f: %d", st)
		}
		fs.write(t, "f", "x")
		if st, _, _ := lookup(t, c, root, "._f"); st != stNoEnt {
			t.Fatalf("LOOKUP ._f created before its file: %d, want NOENT", st)
		}
	})

	t.Run("kept", func(t *testing.T) {
		fs := newTestFS(t)
		c := v3server(t, fs)
		if st, id := createSidecar(t, c, fs.FileID("")); st != stOK || id&sidecarBit != 0 {
			t.Fatalf("CREATE ._f: %d, id %#x", st, id)
		}
		if _, err := os.Lstat(fs.host("._f")); err != nil {
			t.Fatalf("._f not stored: %v", err)
		}
	})
}
