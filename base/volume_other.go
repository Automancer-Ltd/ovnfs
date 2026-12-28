//go:build !linux

package base

import "os"

// volumeOf returns the volume directory p is on. Volumes of different devices
// cannot share reflink extents.
func volumeOf(p string) (volume, error) {
	device, err := volumeID(p)
	return volume{device: device}, err
}

// holds reports whether the entry at host, which info describes, is on v.
func (v volume) holds(_ string, info os.FileInfo) bool { return onVolume(info, v.device) }

// splitsInodes reports whether files on v report other devices than its
// directories do, which only an overlayfs has them do.
func (v volume) splitsInodes(string) bool { return false }
