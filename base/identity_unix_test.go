//go:build unix

package base

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

// statInfo is a file's metadata with another native stat record.
type statInfo struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (i statInfo) Sys() any { return &i.stat }

// TestLargeInodesAreIdentifiedByPath gives files whose inode numbers do not fit
// an identity, as an overlayfs with xino numbers its lower layers' files, one
// each that a client's handle resolves by: without any, listing their directory
// fails.
func TestLargeInodesAreIdentifiedByPath(t *testing.T) {
	repo, dir := repository(t)
	for _, name := range []string{"a", "b"} {
		writeTestFile(t, filepath.Join(dir, "node_modules", name), name)
	}
	b, _ := createTestBase(t, repo, nil)
	c := b.TakeCaches("c1")
	c.Wait()
	ids := map[ident.ID]string{}
	for _, name := range []string{"a", "b"} {
		host := filepath.Join(dir, "node_modules", name)
		info, err := os.Lstat(host)
		if err != nil {
			t.Fatal(err)
		}
		large := statInfo{FileInfo: info, stat: *info.Sys().(*syscall.Stat_t)}
		large.stat.Ino |= 1 << 63
		p := "node_modules/" + name
		looked, ok := ident.Of(c.lookupInfo(large, host, p))
		listed, listedOK := ident.Of(c.listedInfo(large, host, "node_modules"))
		if !ok || !listedOK || looked != listed {
			t.Fatalf("%s: looked up as %v, %v and listed as %v, %v", p, looked, ok, listed, listedOK)
		}
		if other, taken := ids[looked]; taken {
			t.Fatalf("%s and %s share identity %v", p, other, looked)
		}
		ids[looked] = p
		if got, ok := c.named(looked); !ok || got != p {
			t.Fatalf("%s resolves to %q, %v", p, got, ok)
		}
	}
}
