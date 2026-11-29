//go:build unix

package checkout

import (
	"io/fs"
	"path/filepath"
	"syscall"
)

// freedBytes is the disk space deleting the trees at roots frees: the
// allocated blocks of every directory, and of every other file all of whose
// names are inside the trees. A file with a name elsewhere (a hard link out of
// the tree) keeps its blocks, so it counts nothing.
func freedBytes(roots []string) (uint64, error) {
	type inode struct{ dev, ino uint64 }
	type seen struct {
		names, links uint64
		bytes        uint64
	}
	files := make(map[inode]*seen)
	var total uint64
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				total += uint64(max(info.Size(), 0))
				return nil
			}
			size := uint64(st.Blocks) * 512
			if d.IsDir() {
				total += size
				return nil
			}
			key := inode{uint64(st.Dev), uint64(st.Ino)}
			f := files[key]
			if f == nil {
				f = &seen{links: uint64(st.Nlink), bytes: size}
				files[key] = f
			}
			f.names++
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	for _, f := range files {
		if f.names >= f.links {
			total += f.bytes
		}
	}
	return total, nil
}
