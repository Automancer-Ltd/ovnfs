package checkout

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/overlay"
	"github.com/stencil-hq/ovnfs/store"
)

const (
	touchMaxPath    = 64 << 10
	touchMaxContent = 4 << 20
	touchMaxPayload = 16 << 20
	touchMaxBatch   = 32 << 20
	touchMaxFiles   = 1024
	touchTimeout    = 500 * time.Millisecond
)

type touchConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// A changeLog retains just the encoded splices of one merge (at most 32 MiB
// and 1024 paths). Records that fit this best-effort budget are packed into
// wire frames of at most 16 MiB each. A nil log costs no extra file reads.
type changeLog struct {
	route  *api.TouchRoute
	frames [][]byte
	bytes  int
	files  int
}

func newChangeLog(route *api.TouchRoute, writes bool) *changeLog {
	if !writes || route == nil || route.Socket == "" || !api.ValidTouchID(route.ID) {
		return nil
	}
	return &changeLog{route: route}
}

// leafBytes describes the working bytes, even if the corresponding tree
// holds an LFS pointer. The zero leaf is absent, distinct from an empty file.
type leafBytes struct {
	file store.File
	data []byte
}

func (l *changeLog) tracks(old, next store.File) bool {
	return l != nil && l.files < touchMaxFiles && l.bytes < touchMaxBatch && (old.ID == "" || regular(old)) && (next.ID == "" || regular(next))
}

func changeText(b []byte) bool {
	return len(b) <= touchMaxContent && bytes.IndexByte(b, 0) < 0 && utf8.Valid(b)
}

// A sample can stop in the middle of the file's next code point.
func changeTextPrefix(b []byte) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	for i := max(0, len(b)-utf8.UTFMax+1); i < len(b); i++ {
		if !utf8.FullRune(b[i:]) {
			return utf8.Valid(b[:i])
		}
	}
	return utf8.Valid(b)
}

// readChangeText samples a regular host file without materializing a large
// file or one already known to be binary from its first block. Tracking is
// passive: a disappearing, changing or unreadable file just has no record.
func readChangeText(name string) ([]byte, bool) {
	f, length, _, err := store.OpenRegular(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	return readSizedText(f, length)
}

func readSizedText(f io.Reader, length int64) ([]byte, bool) {
	if length < 0 || length > touchMaxContent {
		return nil, false
	}
	size := int(length)
	n := min(size, 8192)
	data := make([]byte, n)
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, false
	}
	if n < size {
		if !changeTextPrefix(data) {
			return nil, false
		}
		data = slices.Grow(data, size-n)[:size]
		if _, err := io.ReadFull(f, data[n:]); err != nil {
			return nil, false
		}
	}
	var extra [1]byte
	if n, err := f.Read(extra[:]); n != 0 || err != io.EOF || !changeText(data) {
		return nil, false
	}
	return data, true
}

// placeAndRecordOverlay runs under the checkout's freeze lock. Placement is not
// atomic: even an error can leave a truncated file or an unlinked name.
// Never describe that outcome with the bytes the pull intended to place.
func (l *changeLog) placeAndRecordOverlay(fs *overlay.FS, root, p string, before, next leafBytes) error {
	err := placeOverlay(fs, p, next.file, next.data)
	if l == nil {
		return err
	}
	name := filepath.Join(root, filepath.FromSlash(p))
	if err == nil {
		l.record(name, before, next)
	} else if l.tracks(before.file, store.File{}) && changeText(before.data) {
		l.recordFailedOverlay(fs, p, name, before)
	}
	return err
}

func (l *changeLog) recordFailedOverlay(fs *overlay.FS, p, name string, before leafBytes) {
	// Only the writable upper can hold partially written bytes. Reading
	// through the overlay also sees memory files that never reached disk.
	info, ok := fs.UpperFile(p)
	if !ok {
		if before.file.ID != "" {
			if _, err := fs.Lstat(p); errors.Is(err, os.ErrNotExist) {
				l.append(name, before, leafBytes{})
			}
		}
		return
	}
	if info.Size() > touchMaxContent {
		return
	}
	f, err := fs.Open(p)
	if err != nil {
		return
	}
	defer f.Close()
	if data, ok := readSizedText(f, info.Size()); ok {
		l.appendText(name, before, data, false)
	}
}

func (l *changeLog) record(name string, old, next leafBytes) {
	if l.tracks(old.file, next.file) && changeText(old.data) && changeText(next.data) {
		l.append(name, old, next)
	}
}

// append copies only the differing middles into the frame, never retaining
// either whole file. Its callers have checked both leaves are absent or text.
func (l *changeLog) append(name string, old, next leafBytes) {
	l.appendText(name, old, next.data, next.file.ID == "")
}

func (l *changeLog) appendText(name string, old leafBytes, next []byte, deleted bool) {
	// Unix paths are bytes. Windows needs UTF-8 to reconstruct the path;
	// an unpaired surrogate would make the receiver reject the whole frame.
	if len(name) > touchMaxPath || !filepath.IsAbs(name) || strings.IndexByte(name, 0) >= 0 || (runtime.GOOS == "windows" && !utf8.ValidString(name)) {
		return
	}
	var flags byte
	if old.file.ID == "" {
		flags |= 1
	}
	if deleted {
		flags |= 2
	}
	a, b := old.data, next
	common := min(len(a), len(b))
	prefix, suffix := 0, 0
	for prefix < common && a[prefix] == b[prefix] {
		prefix++
	}
	if flags == 0 && prefix == len(a) && prefix == len(b) {
		return // mode-only change
	}
	for suffix < common-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	a, b = a[prefix:len(a)-suffix], b[prefix:len(b)-suffix]
	var p []byte
	if n := len(l.frames); n != 0 {
		p = l.frames[n-1]
	}
	add := 21 + len(name) + len(a) + len(b)
	if len(p)+add > 4+touchMaxPayload {
		p = nil // a record never straddles frames
	}
	if p == nil {
		add += 4 + 3 + len(l.route.ID)
	}
	if add > touchMaxBatch-l.bytes {
		return // a smaller subsequent edit may still fit
	}
	if p == nil {
		l.frames = append(l.frames, nil)
	}
	p = slices.Grow(p, add)
	if len(p) == 0 {
		p = append(p, 0, 0, 0, 0, 1, 2, byte(len(l.route.ID))) // length, version, Changes, ID length
		p = append(p, l.route.ID...)
	}
	p = append(p, flags)
	for _, n := range [...]int{len(name), prefix, suffix, len(a), len(b)} {
		p = binary.LittleEndian.AppendUint32(p, uint32(n))
	}
	p = append(p, name...)
	p = append(p, a...)
	l.frames[len(l.frames)-1] = append(p, b...)
	l.bytes += add
	l.files++
}

// flush runs before the RPC reply, after all merge locks, invalidation and
// write barriers. Even if a later path failed, earlier writes have committed.
func (l *changeLog) flush(ctx context.Context) {
	if l == nil || len(l.frames) == 0 {
		return
	}
	conn, err := dialTouch(context.WithoutCancel(ctx), l.route.Socket, time.Now().Add(touchTimeout))
	if err != nil {
		return
	}
	defer conn.Close()
	for _, frame := range l.frames {
		if err := conn.SetDeadline(time.Now().Add(touchTimeout)); err != nil {
			return
		}
		binary.LittleEndian.PutUint32(frame, uint32(len(frame)-4))
		if n, err := conn.Write(frame); err != nil || n != len(frame) {
			return
		}
		var ack [1]byte
		if _, err := io.ReadFull(conn, ack[:]); err != nil || ack[0] != 1 {
			return
		}
	}
}
