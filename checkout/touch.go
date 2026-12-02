package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/store"
)

const (
	touchMaxID      = 64
	touchMaxPath    = 64 << 10
	touchMaxContent = 4 << 20
	touchACK        = 1
	touchTimeout    = 500 * time.Millisecond
)

type touchConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// touchLog is best effort: one lazy local connection for a merge, disabled
// permanently after the first connection or protocol failure.
type touchLog struct {
	ctx   context.Context
	route *api.TouchRoute
	conn  touchConn
}

func newTouchLog(ctx context.Context, route *api.TouchRoute) touchLog {
	if route != nil && (route.Socket == "" || route.ID == "" || len(route.ID) > touchMaxID || !utf8.ValidString(route.ID)) {
		route = nil
	}
	return touchLog{ctx: ctx, route: route}
}

// Before is omitted for host paths, null for a missing overlay leaf, and
// a base64 string (possibly empty) for an existing overlay leaf.
type touchFrame struct {
	ID     string  `json:"id"`
	Path   string  `json:"path"`
	Before *[]byte `json:"before,omitempty"`
}

// overlayPreimage borrows the checkout bytes the merge has already read. The
// touch listener must not reread the mount: a pull holds its freeze lock.
type overlayPreimage struct {
	file store.File
	data []byte
}

func (t *touchLog) close() {
	t.route = nil
	if t.conn != nil {
		_ = t.conn.Close()
		t.conn = nil
	}
}

func (t *touchLog) path(name string) {
	t.send(name, nil)
}

func (t *touchLog) preimage(root, path string, before overlayPreimage) {
	if t.route == nil {
		return
	}
	var data []byte
	if before.file.ID != "" {
		data = before.data
		if !regular(before.file) || len(data) > touchMaxContent ||
			bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
			return
		}
		if data == nil {
			data = []byte{}
		}
	}
	t.send(filepath.Join(root, filepath.FromSlash(path)), &data)
}

func (t *touchLog) send(name string, before *[]byte) {
	if t.route == nil || len(name) > touchMaxPath || !filepath.IsAbs(name) ||
		strings.IndexByte(name, 0) >= 0 || !utf8.ValidString(name) {
		return
	}
	if t.ctx.Err() != nil {
		t.close()
		return
	}
	deadline := time.Now().Add(touchTimeout)
	if d, ok := t.ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if t.conn == nil {
		var err error
		t.conn, err = dialTouch(t.ctx, t.route.Socket, deadline)
		if err != nil {
			t.close()
			return
		}
	}
	if err := t.conn.SetDeadline(deadline); err != nil {
		t.close()
		return
	}
	if err := json.NewEncoder(t.conn).Encode(touchFrame{ID: t.route.ID, Path: name, Before: before}); err != nil {
		t.close()
		return
	}
	var ack [1]byte
	if _, err := io.ReadFull(t.conn, ack[:]); err != nil || ack[0] != touchACK {
		t.close()
	}
}
