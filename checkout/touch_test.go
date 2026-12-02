package checkout

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/store"
)

const testTouchID = "opaque-step-route"

type receivedSplice struct {
	path           string
	flags          byte
	prefix, suffix uint32
	oldMid, newMid []byte
}

func readChanges(r io.Reader) ([]receivedSplice, error) {
	var size uint32
	if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
		return nil, err
	}
	if size > 16<<20 || size <= uint32(3+len(testTouchID)) {
		return nil, fmt.Errorf("invalid Changes payload length %d", size)
	}
	p := make([]byte, size)
	if _, err := io.ReadFull(r, p); err != nil {
		return nil, err
	}
	return decodeChanges(p)
}

func decodeChanges(p []byte) ([]receivedSplice, error) {
	if len(p) < 3+len(testTouchID) {
		return nil, errors.New("short Changes header")
	}
	if p[0] != 1 || p[1] != 2 || int(p[2]) != len(testTouchID) || string(p[3:3+len(testTouchID)]) != testTouchID {
		return nil, fmt.Errorf("invalid Changes header %x", p[:3+len(testTouchID)])
	}
	p = p[3+len(testTouchID):]
	var out []receivedSplice
	for len(p) > 0 {
		if len(p) < 21 || p[0] > 2 {
			return nil, errors.New("invalid splice header")
		}
		c := receivedSplice{flags: p[0], prefix: binary.LittleEndian.Uint32(p[5:]), suffix: binary.LittleEndian.Uint32(p[9:])}
		path, old, next := binary.LittleEndian.Uint32(p[1:]), binary.LittleEndian.Uint32(p[13:]), binary.LittleEndian.Uint32(p[17:])
		p = p[21:]
		if path == 0 || path > 64<<10 || uint64(path)+uint64(old)+uint64(next) > uint64(len(p)) {
			return nil, errors.New("invalid splice lengths")
		}
		c.path, c.oldMid, c.newMid = string(p[:path]), p[path:path+old], p[path+old:path+old+next]
		if !filepath.IsAbs(c.path) || strings.IndexByte(c.path, 0) >= 0 {
			return nil, fmt.Errorf("invalid absolute path %q", c.path)
		}
		if c.flags != 0 && (c.prefix != 0 || c.suffix != 0 || c.flags == 1 && old != 0 || c.flags == 2 && next != 0) {
			return nil, fmt.Errorf("invalid create/delete splice for %s", c.path)
		}
		if old > 0 && next > 0 && (c.oldMid[0] == c.newMid[0] || c.oldMid[old-1] == c.newMid[next-1]) {
			return nil, fmt.Errorf("untrimmed middles for %s", c.path)
		}
		out = append(out, c)
		p = p[path+old+next:]
	}
	return out, nil
}

func TestTouchPathEncoding(t *testing.T) {
	root := t.TempDir()
	paths := []string{filepath.Join(root, "first"), filepath.Join(root, "\xed\xa0\x80"), filepath.Join(root, "last")}
	changes := newChangeLog(&api.TouchRoute{Socket: "unused", ID: testTouchID}, true)
	next := leafBytes{store.File{Mode: store.ModeFile, ID: "new"}, []byte("text")}
	for _, p := range paths {
		changes.record(p, leafBytes{}, next)
	}
	var got []string
	for _, frame := range changes.frames {
		records, err := decodeChanges(frame[4:])
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			got = append(got, r.path)
		}
	}
	want := paths
	if runtime.GOOS == "windows" {
		want = []string{paths[0], paths[2]}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Changes paths = %q; want %q", got, want)
	}
}
