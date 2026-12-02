//go:build !windows

package checkout

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

func touchPeer(t *testing.T) *net.UnixListener {
	t.Helper()
	// Use a short directory name to keep within macOS's socket path limit.
	dir, err := os.MkdirTemp("", "ovt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "p"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

const testTouchID = "opaque-step-route"

func testTouchRoute(l *net.UnixListener) *api.TouchRoute {
	return &api.TouchRoute{Socket: l.Addr().String(), ID: testTouchID}
}

func noTouchConnection(t *testing.T, l *net.UnixListener) {
	t.Helper()
	if err := l.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	defer l.SetDeadline(time.Time{})
	conn, err := l.AcceptUnix()
	if err == nil {
		conn.Close()
		t.Fatal("unexpected touch connection")
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
}

type touchBefore struct {
	data   string
	absent bool
}

// runTouchPeer handles one connection, so a client that redials instead of
// reusing the channel cannot deliver the remaining notifications.
func runTouchPeer(t *testing.T, l *net.UnixListener, serve func(*bufio.Reader, io.Writer) error) func() {
	t.Helper()
	done := make(chan error, 1)
	if err := l.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := l.AcceptUnix()
		if err == nil {
			defer conn.Close()
			if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err == nil {
				err = serve(bufio.NewReader(conn), conn)
			}
		}
		done <- err
	}()
	return func() {
		t.Helper()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		noTouchConnection(t, l)
	}
}

type receivedTouch struct {
	ID     string          `json:"id"`
	Path   string          `json:"path"`
	Before json.RawMessage `json:"before"`
}

func readTouch(r *bufio.Reader) (receivedTouch, error) {
	var frame receivedTouch
	line, err := r.ReadBytes('\n')
	if err != nil {
		if err == io.EOF && len(line) != 0 {
			return frame, fmt.Errorf("unterminated touch frame: %q", line)
		}
		return frame, err
	}
	if err := json.Unmarshal(line, &frame); err != nil {
		return frame, err
	}
	if frame.ID != testTouchID || !filepath.IsAbs(frame.Path) {
		return frame, fmt.Errorf("invalid touch route or path: %+v", frame)
	}
	return frame, nil
}

// For an omitted preimage, recordTouches snapshots the host path before ACK.
// For a supplied preimage it never reads the mount.
func recordTouches(t *testing.T, l *net.UnixListener, preimages bool) func(string, map[string]touchBefore) {
	t.Helper()
	got := map[string]touchBefore{}
	finish := runTouchPeer(t, l, func(r *bufio.Reader, w io.Writer) error {
		for {
			frame, err := readTouch(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			var data []byte
			var absent bool
			if preimages {
				if string(frame.Before) == "null" {
					absent = true
				} else {
					var content string
					if err := json.Unmarshal(frame.Before, &content); err != nil {
						return fmt.Errorf("invalid preimage for %s: %w", frame.Path, err)
					}
					if data, err = base64.StdEncoding.DecodeString(content); err != nil {
						return err
					}
				}
			} else {
				if frame.Before != nil {
					return fmt.Errorf("host notification supplied a preimage for %s", frame.Path)
				}
				data, err = os.ReadFile(frame.Path)
				absent = errors.Is(err, os.ErrNotExist)
				if err != nil && !absent {
					return err
				}
			}
			if _, duplicate := got[frame.Path]; duplicate {
				return fmt.Errorf("duplicate notification for %s", frame.Path)
			}
			got[frame.Path] = touchBefore{data: string(data), absent: absent}
			if _, err := w.Write([]byte{1}); err != nil {
				return err
			}
		}
	})
	return func(root string, relative map[string]touchBefore) {
		t.Helper()
		finish()
		want := make(map[string]touchBefore, len(relative))
		for p, before := range relative {
			want[filepath.Join(root, p)] = before
		}
		if !maps.Equal(got, want) {
			t.Fatalf("touches = %+v; want %+v", got, want)
		}
	}
}

func TestApplyTouchNotifications(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"both.txt": "base\n", "remove.txt": "gone\n", "same.txt": "old\n"})
	f.newCheckout(dir, "c")
	f.put("c", "both.txt", "checkout\n")
	f.put("c", "new.txt", "new\n")
	f.put("c", "same.txt", "same\n")
	f.remove("c", "remove.txt")
	write(t, filepath.Join(dir, "both.txt"), "folder\n")
	write(t, filepath.Join(dir, "same.txt"), "same\n")

	l := touchPeer(t)
	args := api.ApplyArgs{Checkout: "c", Touch: testTouchRoute(l), DryRun: true}
	ctx := context.Background()
	if _, err := f.reg.Apply(ctx, args); err != nil {
		t.Fatal(err)
	}
	noTouchConnection(t, l)
	args.DryRun, args.Atomic = false, true
	if r, err := f.reg.Apply(ctx, args); err != nil || !r.Refused {
		t.Fatalf("atomic apply = %+v, %v", r, err)
	}
	noTouchConnection(t, l)
	args.Atomic = false
	check := recordTouches(t, l, false)
	r, err := f.reg.Apply(ctx, args)
	if err != nil || len(r.Conflicts) != 1 || !r.Conflicts[0].Markers {
		t.Fatalf("apply = %+v, %v", r, err)
	}
	check(r.Source, map[string]touchBefore{
		"both.txt": {data: "folder\n"}, "new.txt": {absent: true}, "remove.txt": {data: "gone\n"},
	})
}

func TestLandTouchNotifications(t *testing.T) {
	f := newLandFixture(t, "HEAD")
	tip := f.commit("one", map[string]string{"a.txt": "new\n", "new.txt": "added\n"})
	l := touchPeer(t)
	route := testTouchRoute(l)
	ctx := context.Background()
	if r, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "topic", Touch: route}); err != nil || r.Commit != tip {
		t.Fatalf("branch-only apply = %+v, %v", r, err)
	}
	noTouchConnection(t, l)
	args := api.LandArgs{Checkout: "work", Touch: route, DryRun: true}
	if _, err := f.reg.Land(ctx, args); err != nil {
		t.Fatal(err)
	}
	noTouchConnection(t, l)
	args.DryRun = false
	write(t, filepath.Join(f.dir, "a.txt"), "the user's\ntwo\nthree\n")
	if r, err := f.reg.Land(ctx, args); err != nil || !r.Refused {
		t.Fatalf("atomic land = %+v, %v", r, err)
	}
	noTouchConnection(t, l)
	write(t, filepath.Join(f.dir, "a.txt"), "one\ntwo\nthree\n")
	check := recordTouches(t, l, false)
	r, err := f.reg.Land(ctx, args)
	if err != nil || r.Commit != tip || r.Refused {
		t.Fatalf("land = %+v, %v", r, err)
	}
	check(r.Source, map[string]touchBefore{
		"a.txt": {data: "one\ntwo\nthree\n"}, "new.txt": {absent: true},
	})
}

func TestPullFolderTouchPreimages(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{
		"both.txt": "base\n", "binary.txt": "before\x00", "empty.txt": "", "gone.txt": "before\n",
		"large.txt": strings.Repeat("x", 4<<20+1), "same.txt": "before\n",
	})
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink("empty.txt", link); err != nil {
		t.Fatal(err)
	}
	f.newCheckout(dir, "c")
	f.put("c", "both.txt", "checkout\n")
	f.put("c", "same.txt", "same\n")
	for _, p := range []string{"gone.txt", "link.txt"} {
		if err := os.Remove(filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"added.txt", "binary.txt", "both.txt", "empty.txt", "large.txt", "link.txt", "same.txt"} {
		write(t, filepath.Join(dir, p), "same\n")
	}
	l := touchPeer(t)
	args := api.PullArgs{Checkout: "c", Touch: testTouchRoute(l), DryRun: true}
	ctx := context.Background()
	if _, err := f.reg.PullFolder(ctx, args); err != nil {
		t.Fatal(err)
	}
	noTouchConnection(t, l)
	args.DryRun = false
	check := recordTouches(t, l, true)
	r, err := f.reg.PullFolder(ctx, args)
	if err != nil || len(r.Conflicts) != 1 || !r.Conflicts[0].Markers {
		t.Fatalf("pull = %+v, %v", r, err)
	}
	check(r.Source, map[string]touchBefore{
		"added.txt": {absent: true}, "both.txt": {data: "checkout\n"}, "empty.txt": {}, "gone.txt": {data: "before\n"},
	})
	for _, p := range []string{"binary.txt", "large.txt", "link.txt"} {
		if got := f.read("c", p); got != "same\n" {
			t.Errorf("unsupported preimage kept %s from being pulled (result: %d bytes)", p, len(got))
		}
	}
}

func TestRemotePullTouchPreimages(t *testing.T) {
	isolateGit(t)
	src, dst := newFixture(t), newFixture(t)
	dir := folder(t, map[string]string{"both.txt": "base\n", "direct.txt": "before\n", "empty.txt": ""})
	src.newCheckout(dir, "app")
	offer, remote := offerFixture(t, src, dst, "app")
	src.put("app", "both.txt", "local\n")
	dst.put(remote.Name, "both.txt", "remote\n")
	dst.put(remote.Name, "direct.txt", "after\n")
	dst.put(remote.Name, "added.txt", "new\n")
	dst.put(remote.Name, "empty.txt", "now filled\n")
	ctx := context.Background()
	pulled, err := dst.reg.RemoteChanges(ctx, remote.Name, offer.Tree)
	if err != nil {
		t.Fatal(err)
	}
	l := touchPeer(t)
	check := recordTouches(t, l, true)
	r, err := src.reg.MergePull(ctx, api.PullArgs{Checkout: "app", Touch: testTouchRoute(l)}, offer.Tree, pulled)
	if err != nil || len(r.Conflicts) != 1 || !r.Conflicts[0].Markers {
		t.Fatalf("remote pull = %+v, %v", r, err)
	}
	check(filepath.Join(src.mount, "app"), map[string]touchBefore{
		"added.txt": {absent: true}, "both.txt": {data: "local\n"}, "direct.txt": {data: "before\n"}, "empty.txt": {},
	})
}

func TestTouchPeerFailureDoesNotStopMerge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject bool
		dial   bool
	}{
		{name: "no ACK"},
		{name: "rejected route", reject: true},
		{name: "no listener", dial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateGit(t)
			f := newFixture(t)
			dir := folder(t, map[string]string{"a.txt": "old\n", "b.txt": "old\n"})
			f.newCheckout(dir, "c")
			l := touchPeer(t)
			route := testTouchRoute(l)
			if tc.dial {
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				finish := runTouchPeer(t, l, func(r *bufio.Reader, w io.Writer) error {
					frame, err := readTouch(r)
					if err != nil {
						return err
					}
					if filepath.Base(frame.Path) != "a.txt" || frame.Before != nil {
						return fmt.Errorf("unexpected first notification: %+v", frame)
					}
					if tc.reject {
						if _, err := w.Write([]byte{0}); err != nil {
							return err
						}
					}
					if more, err := io.ReadAll(r); err != nil || len(more) != 0 {
						return fmt.Errorf("peer should disconnect without more notifications: %q, %v", more, err)
					}
					return nil
				})
				defer finish()
			}
			f.put("c", "a.txt", "new\n")
			f.put("c", "b.txt", "new\n")
			if r, err := f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: "c", Touch: route}); err != nil || len(r.Applied) != 2 {
				t.Fatalf("apply despite touch error = %+v, %v", r, err)
			}
			for _, name := range []string{"a.txt", "b.txt"} {
				if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "new\n" {
					t.Errorf("%s after apply = %q, %v", name, data, err)
				}
			}
		})
	}
}
