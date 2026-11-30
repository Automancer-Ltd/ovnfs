package nfs

import (
	"bytes"
	"path"
	"sync"
)

// AppleDouble sidecars, dropped with [Server.DropAppleDouble].
//
// The macOS NFS client keeps the extended attributes, resource fork and
// Finder info of a file on an NFSv3 mount, which has no xattrs, in an
// AppleDouble "._name" file beside it, and the kernel tags every file and
// directory a process creates with com.apple.provenance: each new entry costs
// a second CREATE with its WRITEs, SETATTRs and GETATTRs. Dropping them, the
// server answers those calls without the backend: it keeps the recent
// sidecars in memory, never on the host. CREATE hands out a sidecar handle,
// WRITE and SETATTR change the sidecar's bytes and READ returns them, LOOKUP
// finds a sidecar by the name it was created or renamed under while the file
// it describes is the one it was created for, and REMOVE and RENAME of one
// change only that name. A file's xattrs last until the daemon restarts or
// sidecarSizes newer sidecars replace its own.
//
// The client drops its cached names in a directory whenever the directory
// changes, and with them the sidecar's pages. copyfile, which std::fs::copy,
// uv and cp use, lists its destination's attributes and then removes each:
// when another file created in the directory in between made the client look
// the sidecar up and read it again, a lookup finding nothing, or bytes read as
// zeros, failed the copy with ENOATTR.
//
// The client still sends every call. Refusing the CREATE would spare the
// rest, but the kernel then fails setxattr, which ditto and xattr -w report,
// and tries the CREATE again on each later attribute write.

// sidecarBit marks the file ids of sidecar handles: 2^62 and a sequence
// number, above every id a backend issues (below 2^53), so other procedures
// find a sidecar handle stale.
const sidecarBit = 1 << 62

// sidecarSizes is how many sidecars each of the two generations [sidecars]
// keeps; an older sidecar reads as empty and its name finds nothing.
const sidecarSizes = 1 << 16

// maxSidecar is the largest sidecar whose bytes the server keeps: an
// AppleDouble file of xattrs takes 4 KiB, a resource fork more. A larger one
// keeps only its size and reads as zeros.
const maxSidecar = 64 << 10

// isSidecar reports an AppleDouble name, as overlay.AppleDouble does.
func isSidecar(name []byte) bool { return bytes.HasPrefix(name, []byte("._")) }

// sidecars numbers sidecar handles and keeps the recent ones' bytes and names.
type sidecars struct {
	mu    sync.Mutex
	seq   uint64
	files generations[uint64, *sidecar]
	names generations[sidecarKey, named]
}

// sidecar is what a client wrote to one sidecar: its size and its non-zero
// runs, about 200 bytes of an AppleDouble file's 4 KiB, which read as zeros
// elsewhere.
type sidecar struct {
	size uint64
	runs []run
	lost bool // grew past maxSidecar: reads as zeros
}

// run is bytes of a sidecar at an offset.
type run struct {
	off  uint64
	data []byte
}

// sidecarKey names a sidecar: its directory's file id and its name.
type sidecarKey struct {
	dir  uint64
	name string
}

// named is the sidecar a name was created for, and the file id of the file it
// describes then, so the name of a file since replaced finds nothing.
type named struct{ id, main uint64 }

// create numbers a new, empty sidecar named key, which describes the file
// with id main; 0 leaves it unnamed.
func (c *sidecars) create(key sidecarKey, main uint64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	id := sidecarBit | c.seq
	c.files.put(id, &sidecar{})
	if main != 0 {
		c.names.put(key, named{id, main})
	}
	return id
}

// find returns the sidecar named key and its size, while both are kept.
func (c *sidecars) find(key sidecarKey) (named, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.names.get(key)
	if !ok {
		return named{}, 0, false
	}
	f, ok := c.files.get(n.id)
	if !ok {
		c.names.remove(key)
		return named{}, 0, false
	}
	return n, f.size, true
}

// rename moves the name from to to; to the zero key only forgets from.
func (c *sidecars) rename(from, to sidecarKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.names.get(from)
	c.names.remove(from)
	if ok && to != (sidecarKey{}) {
		c.names.put(to, n)
	}
}

// size is sidecar id's size; 0 once it is no longer kept.
func (c *sidecars) size(id uint64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f, ok := c.files.get(id); ok {
		return f.size
	}
	return 0
}

// change applies edit to sidecar id, kept anew if it was no longer, and
// returns its size before and after.
func (c *sidecars) change(id uint64, edit func(*sidecar)) (old, size uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.files.get(id)
	if !ok {
		f = &sidecar{}
	}
	old = f.size
	edit(f)
	c.files.put(id, f)
	return old, f.size
}

// read returns up to count of sidecar id's bytes at off, and its size.
func (c *sidecars) read(id, off, count uint64) ([]byte, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.files.get(id)
	if !ok {
		return nil, 0
	}
	if off >= f.size {
		return nil, f.size
	}
	b := make([]byte, min(count, f.size-off))
	if !f.lost {
		for _, r := range f.runs {
			if r.off < off+uint64(len(b)) && off < r.off+uint64(len(r.data)) {
				if r.off >= off {
					copy(b[r.off-off:], r.data)
				} else {
					copy(b, r.data[off-r.off:])
				}
			}
		}
	}
	return b, f.size
}

// write puts data at off, growing f.
func (f *sidecar) write(off uint64, data []byte) {
	end := off + uint64(len(data))
	if f.lost || end > maxSidecar {
		f.lost, f.runs, f.size = true, nil, max(f.size, end)
		return
	}
	b := f.bytes(max(f.size, end))
	copy(b[off:], data)
	f.keep(b)
}

// truncate sets f's size, which zeros what it extends.
func (f *sidecar) truncate(size uint64) {
	switch {
	case size == 0:
		*f = sidecar{}
	case f.lost || size > maxSidecar:
		f.lost, f.runs, f.size = true, nil, size
	default:
		f.keep(f.bytes(size))
	}
}

// bytes is f's content cut or zero-extended to size.
func (f *sidecar) bytes(size uint64) []byte {
	b := make([]byte, size)
	for _, r := range f.runs {
		if r.off < size {
			copy(b[r.off:], r.data)
		}
	}
	return b
}

// keep makes b f's content, keeping its non-zero runs; runs closer than 16
// zero bytes join.
func (f *sidecar) keep(b []byte) {
	f.size, f.runs = uint64(len(b)), nil
	for i := 0; i < len(b); {
		if b[i] == 0 {
			i++
			continue
		}
		start, end := i, i+1
		for i = end; i < len(b) && i-end < 16; i++ {
			if b[i] != 0 {
				end = i + 1
			}
		}
		f.runs = append(f.runs, run{uint64(start), bytes.Clone(b[start:end])})
	}
}

// generations keeps the values of the newest sidecarSizes to twice as many
// keys stored: once the current generation is full, it becomes the previous
// one and the previous one is dropped. Its user holds the lock.
type generations[K comparable, V any] struct {
	cur, prev map[K]V
}

func (g *generations[K, V]) get(k K) (V, bool) {
	if v, ok := g.cur[k]; ok {
		return v, true
	}
	v, ok := g.prev[k]
	return v, ok
}

func (g *generations[K, V]) put(k K, v V) {
	if len(g.cur) >= sidecarSizes {
		g.prev, g.cur = g.cur, nil
	}
	if g.cur == nil {
		g.cur = make(map[K]V)
	}
	g.cur[k] = v
}

func (g *generations[K, V]) remove(k K) {
	delete(g.cur, k)
	delete(g.prev, k)
}

// sidecarAttrs describes sidecar id at size. Its timestamps are the server's
// start, so the client sees no change to it but its own writes.
func sidecarAttrs(id, size uint64) attrs {
	u := daemonIdentity()
	return attrs{typ: typeReg, mode: 0o644, nlink: 1, uid: uint32(u.uid), gid: uint32(u.gid), size: size, fileid: id, mtime: start}
}

// sidecarWcc3 appends the wcc_data of sidecar id resized from old to size.
func sidecarWcc3(e *encoder, id, old, size uint64) {
	pre, post := sidecarAttrs(id, old), sidecarAttrs(id, size)
	preAttrs3(e, &pre)
	e.bool(true)
	fattr3(e, &post)
}

// sidecarCall answers an NFSv3 call on a sidecar, by handle or by name, from
// a copy of its arguments; false leaves the call to its procedure.
func (s *Server) sidecarCall(proc uint32, d decoder, res *encoder) (status, bool) {
	c := &s.v3.sidecars
	switch proc {
	case v3GetAttr, v3SetAttr, v3Access, v3Read, v3Write, v3Commit:
		id, _, ok := d.fh(maxFH3)
		if !ok || id&sidecarBit == 0 {
			return 0, false
		}
		switch proc {
		case v3GetAttr:
			a := sidecarAttrs(id, c.size(id))
			fattr3(res, &a)
		case v3SetAttr:
			sa := decodeSattr3(&d)
			old, size := c.change(id, func(f *sidecar) {
				if sa.setSize {
					f.truncate(sa.size)
				}
			})
			sidecarWcc3(res, id, old, size)
		case v3Access:
			mask := d.u32()
			res.bool(false) // obj_attributes
			res.u32(mask)
		case v3Read:
			off, count := d.u64(), d.u32()
			data, size := c.read(id, off, min(uint64(count), maxIO))
			a := sidecarAttrs(id, size)
			res.bool(true)
			fattr3(res, &a)
			res.u32(uint32(len(data)))
			res.bool(off+uint64(len(data)) >= size)
			res.opaque(data)
		case v3Write:
			off := d.u64()
			d.u32() // count
			d.u32() // stable
			data := d.opaque(maxRecord)
			old, size := c.change(id, func(f *sidecar) { f.write(off, data) })
			sidecarWcc3(res, id, old, size)
			res.u32(uint32(len(data)))
			res.u32(fileSync3)
			res.fixed(s.verf[:])
		case v3Commit:
			size := c.size(id)
			sidecarWcc3(res, id, size, size)
			res.fixed(s.verf[:])
		}
		if d.err != nil {
			return stInval, true
		}
		return stOK, true
	case v3Lookup:
		dirID, dirGen, ok := d.fh(maxFH3)
		name := d.opaque(maxPath3)
		if d.err != nil || !isSidecar(name) {
			return 0, false
		}
		key := sidecarKey{dirID, string(name)}
		n, size, found := c.find(key)
		if !found {
			return stNoEnt, true
		}
		if p, st := s.path3(dirID, dirGen, ok); st != stOK || s.describedID(p, key.name) != n.main {
			c.rename(key, sidecarKey{})
			return stNoEnt, true
		}
		a := sidecarAttrs(n.id, size)
		res.fh(n.id, 0)
		res.bool(true) // a sidecar may shrink, which postAttrs3 would leave out
		fattr3(res, &a)
		res.bool(false) // dir_attributes
		return stOK, true
	case v3Create:
		dirID, dirGen, ok := d.fh(maxFH3)
		name := d.opaque(maxPath3)
		if d.err != nil || !isSidecar(name) {
			return 0, false
		}
		p, dir, st := s.sidecarDir(dirID, dirGen, ok)
		if st != stOK {
			return st, true
		}
		key := sidecarKey{dirID, string(name)}
		id := c.create(key, s.describedID(p, key.name))
		a := sidecarAttrs(id, 0)
		res.bool(true)
		res.fh(id, 0)
		res.bool(true)
		fattr3(res, &a)
		unchanged3(res, &dir)
		return stOK, true
	case v3Remove:
		dirID, dirGen, ok := d.fh(maxFH3)
		name := d.opaque(maxPath3)
		if d.err != nil || !isSidecar(name) {
			return 0, false
		}
		_, dir, st := s.sidecarDir(dirID, dirGen, ok)
		if st != stOK {
			return st, true
		}
		c.rename(sidecarKey{dirID, string(name)}, sidecarKey{})
		unchanged3(res, &dir)
		return stOK, true
	case v3Rename:
		fromID, fromGen, fromOK := d.fh(maxFH3)
		fromName := d.opaque(maxPath3)
		if d.err != nil || !isSidecar(fromName) {
			return 0, false
		}
		toID, toGen, toOK := d.fh(maxFH3)
		toName := d.opaque(maxPath3)
		if d.err != nil {
			return 0, false
		}
		_, from, st := s.sidecarDir(fromID, fromGen, fromOK)
		if st != stOK {
			return st, true
		}
		_, to, st := s.sidecarDir(toID, toGen, toOK)
		if st != stOK {
			return st, true
		}
		var toKey sidecarKey
		if isSidecar(toName) {
			toKey = sidecarKey{toID, string(toName)}
		}
		c.rename(sidecarKey{fromID, string(fromName)}, toKey)
		unchanged3(res, &from)
		unchanged3(res, &to)
		return stOK, true
	}
	return 0, false
}

// sidecarDir resolves and describes the directory a sidecar CREATE, REMOVE or
// RENAME names.
func (s *Server) sidecarDir(id, gen uint64, ok bool) (string, attrs, status) {
	p, st := s.path3(id, gen, ok)
	if st != stOK {
		return "", attrs{}, st
	}
	info, err := s.FS.Lstat(p)
	if err != nil {
		return "", attrs{}, statusOf(err)
	}
	if !info.IsDir() {
		return "", attrs{}, stNotDir
	}
	return p, attrsOf(id, info), stOK
}

// describedID is the file id of the file sidecar name in directory p
// describes, 0 when there is none.
func (s *Server) describedID(p, name string) uint64 {
	if len(name) == len("._") {
		return 0
	}
	child := path.Join(p, name[len("._"):])
	info, err := s.FS.Lstat(child)
	if err != nil {
		return 0
	}
	return s.FS.IDOf(child, info)
}

// unchanged3 appends the wcc_data of a directory a sidecar call left as it
// was: the same attributes before and after, so the client keeps its cached
// names.
func unchanged3(e *encoder, a *attrs) {
	preAttrs3(e, a)
	postAttrs3(e, a)
}
