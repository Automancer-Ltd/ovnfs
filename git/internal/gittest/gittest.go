// Package gittest is for tests that compare ovnfs with the installed git.
package gittest

import (
	"fmt"
	"os/exec"
	"testing"
)

// Since reports whether the installed git is version major.minor or later.
// ovnfs follows the newest git, so a test whose answer changed in a release
// asks before it takes the installed one's word.
func Since(t testing.TB, major, minor int) bool {
	t.Helper()
	out, err := exec.Command("git", "version").Output()
	if err != nil {
		t.Fatalf("git version: %v", err)
	}
	var gotMajor, gotMinor int
	if _, err := fmt.Sscanf(string(out), "git version %d.%d", &gotMajor, &gotMinor); err != nil {
		t.Fatalf("git version printed %q: %v", out, err)
	}
	return gotMajor > major || gotMajor == major && gotMinor >= minor
}
