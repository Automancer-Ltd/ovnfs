package base

import "sync"

// volume is a filesystem, named by the device its directories report (see
// [volumeOf]). The zero volume stands for none.
type volume struct {
	device uint64
	// layers is set on an overlayfs (Linux). With its layers on several
	// filesystems, each file there reports a device of its layer's, which
	// layers holds once [volume.holds] has seen it.
	layers *sync.Map
}
