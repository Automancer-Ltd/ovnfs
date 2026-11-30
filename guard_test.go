package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// nopCloser is a start lock that holds nothing.
type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// TestGuardianRestartsOnlyADeadDaemon runs a guardian's decision after its
// daemon exited: it starts the next daemon only when the mount is left
// behind with nothing serving it, and not twice within guardRestartGap.
func TestGuardianRestartsOnlyADeadDaemon(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		unmounted bool          // the daemon unmounted, as stop and an idle exit do
		answers   int           // the admin socket listens from this check on; 0 never
		last      time.Duration // a guardian restarted a daemon this long ago; 0 never
		restart   bool
		logged    string
	}{
		{name: "stopped", unmounted: true},
		{name: "successor in grace", answers: 2},
		{name: "successor under the start lock", answers: 3},
		{name: "died", restart: true, logged: "ovnfs pid 4242 exited leaving /m mounted; starting another daemon"},
		{name: "died after an old restart", last: guardRestartGap + time.Second, restart: true, logged: "starting another daemon"},
		{name: "died again", last: time.Minute, logged: "not restarting it, since the last restart was 1m0s ago"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			record := filepath.Join(state, guardRestartFile)
			if tc.last != 0 {
				if err := os.WriteFile(record, []byte(now.Add(-tc.last).Format(time.RFC3339Nano)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			checks, started := 0, false
			var logged strings.Builder
			g := &guardian{
				pid: 4242, state: state, mount: "/m", grace: 200 * time.Millisecond,
				now:     func() time.Time { return now.Add(time.Duration(checks) * 100 * time.Millisecond) },
				logf:    func(format string, a ...any) { fmt.Fprintf(&logged, format+"\n", a...) },
				mounted: func() bool { return !tc.unmounted },
				accepting: func() bool {
					checks++
					return tc.answers != 0 && checks >= tc.answers
				},
				lock:  func() (io.Closer, error) { return nopCloser{}, nil },
				start: func() error { started = true; return nil },
			}
			if err := g.recover(); err != nil {
				t.Fatal(err)
			}
			if started != tc.restart {
				t.Fatalf("restarted %v, want %v; log %q", started, tc.restart, logged.String())
			}
			if !strings.Contains(logged.String(), tc.logged) || tc.logged == "" && logged.Len() > 0 {
				t.Fatalf("log %q, want %q", logged.String(), tc.logged)
			}
			data, err := os.ReadFile(record)
			if tc.restart {
				if err != nil || string(data) != now.Add(time.Duration(checks)*100*time.Millisecond).Format(time.RFC3339Nano) {
					t.Fatalf("restart record %q, %v", data, err)
				}
			} else if tc.last == 0 && err == nil {
				t.Fatalf("restart recorded without a restart: %q", data)
			}
		})
	}
}
