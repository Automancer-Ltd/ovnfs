package fuse

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckUserAllowOther(t *testing.T) {
	dir := t.TempDir()
	for conf, ok := range map[string]bool{
		"user_allow_other\n":                     true,
		"# mount_max = 1000\n  user_allow_other": true,
		"user_allow_other # trusted host\n":      true,
		"#user_allow_other\n":                    false,
		"# user_allow_other\nmount_max = 1000\n": false,
		"":                                       false,
	} {
		path := filepath.Join(dir, "fuse.conf")
		if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := checkUserAllowOther(path); (err == nil) != ok {
			t.Errorf("%q: %v", conf, err)
		} else if err != nil && !strings.Contains(err.Error(), "user_allow_other line in "+path) {
			t.Errorf("%q: error does not name the line: %v", conf, err)
		}
	}
	if err := checkUserAllowOther(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing fuse.conf allowed allow_other")
	}
}
