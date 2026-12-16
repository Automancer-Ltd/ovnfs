//go:build !unix

package checkout

import (
	"io/fs"
	"path/filepath"
)

// freedBytes is the disk space deleting the trees at roots frees, by file
// size: this platform reports no allocated blocks or link counts here.
func freedBytes(roots []string) (uint64, error) {
	var total uint64
	for _, root := range roots {
		err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += uint64(max(info.Size(), 0))
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
