package smb

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"os"
	"testing"
	"time"
)

type openLeaseReply struct {
	state, flags uint32
	parent       [16]byte
	epoch        uint16
}

func leaseCreateBody(name string, access, share, state uint32, key, parent [16]byte, epoch uint16) []byte {
	b := wireCreateBody(name, 1, 0x40)
	b[3] = 255
	binary.LittleEndian.PutUint32(b[24:], access)
	binary.LittleEndian.PutUint32(b[32:], share)
	for (64+len(b))%8 != 0 {
		b = append(b, 0)
	}
	data := make([]byte, 52)
	copy(data, key[:])
	binary.LittleEndian.PutUint32(data[16:], state)
	binary.LittleEndian.PutUint32(data[20:], 4)
	copy(data[32:], parent[:])
	binary.LittleEndian.PutUint16(data[48:], epoch)
	context := appendCreateContexts([]createContext{{"RqLs", data}})
	binary.LittleEndian.PutUint32(b[48:], uint32(64+len(b)))
	binary.LittleEndian.PutUint32(b[52:], uint32(len(context)))
	return append(b, context...)
}

func leaseResponse(t *testing.T, r wireReply) (wireID, openLeaseReply) {
	t.Helper()
	if r.status != wireSuccess || len(r.body) < 88 {
		t.Fatalf("lease CREATE: status %#x, body length %d", r.status, len(r.body))
	}
	var id wireID
	copy(id[:], r.body[64:80])
	off, size := uint64(binary.LittleEndian.Uint32(r.body[80:])), uint64(binary.LittleEndian.Uint32(r.body[84:]))
	if off < 152 || size < 16 || off+size > uint64(len(r.raw)) {
		t.Fatal("missing or malformed lease response contexts")
	}
	data := r.raw[off : off+size]
	for {
		if len(data) < 16 {
			t.Fatal("short lease response context")
		}
		next := int(binary.LittleEndian.Uint32(data))
		span := len(data)
		if next != 0 {
			if next < 16 || next > span {
				t.Fatal("invalid lease response context chain")
			}
			span = next
		}
		no, nl := int(binary.LittleEndian.Uint16(data[4:])), int(binary.LittleEndian.Uint16(data[6:]))
		do, dl := int(binary.LittleEndian.Uint16(data[10:])), int(binary.LittleEndian.Uint32(data[12:]))
		if no < 16 || no+nl > span || do < 16 || do+dl > span {
			t.Fatal("invalid lease response context bounds")
		}
		if string(data[no:no+nl]) == "RqLs" {
			if dl != 52 {
				t.Fatalf("v2 lease response length %d", dl)
			}
			d := data[do : do+dl]
			var lease openLeaseReply
			lease.state = binary.LittleEndian.Uint32(d[16:])
			lease.flags = binary.LittleEndian.Uint32(d[20:])
			copy(lease.parent[:], d[32:48])
			lease.epoch = binary.LittleEndian.Uint16(d[48:])
			return id, lease
		}
		if next == 0 {
			t.Fatal("CREATE omitted requested lease response")
		}
		data = data[next:]
	}
}

func leaseReceive(t *testing.T, c *wireClient) wireReply {
	t.Helper()
	if err := c.conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	raw, err := c.readFrame()
	if err != nil {
		t.Fatal(err)
	}
	r, err := decodeWireReply(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func leaseBreak(t *testing.T, c *wireClient, key [16]byte) uint16 {
	t.Helper()
	r := leaseReceive(t, c)
	if r.command != 18 || len(r.body) != 44 || binary.LittleEndian.Uint16(r.body) != 44 || !bytes.Equal(r.body[8:24], key[:]) {
		t.Fatalf("expected lease break for %x: command %d, body %x", key, r.command, r.body)
	}
	if binary.LittleEndian.Uint32(r.body[4:])&1 == 0 || binary.LittleEndian.Uint32(r.body[28:]) != 0 {
		t.Fatalf("expected acknowledged break to NONE: %x", r.body)
	}
	return binary.LittleEndian.Uint16(r.body[2:])
}

func leaseAcknowledge(c *wireClient, key [16]byte) {
	b := make([]byte, 36)
	binary.LittleEndian.PutUint16(b, 36)
	copy(b[8:], key[:])
	c.expectStatus(c.exchange(18, b), wireSuccess)
}

func leaseOpenID(t *testing.T, c *wireClient, r wireReply) wireID {
	t.Helper()
	c.expectStatus(r, wireSuccess)
	if len(r.body) < 88 {
		t.Fatal("short completed CREATE")
	}
	var id wireID
	copy(id[:], r.body[64:80])
	return id
}

// The caller cannot acknowledge a break of its own lease while it awaits its
// link's reply, so the link must not wait for it (each cargo link stalled 35 s).
func TestSMBLinkDoesNotWaitForTheCallersLease(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "source", "data") })
	c := guestClient(t, fixture)
	key := [16]byte{7}
	id, _ := leaseResponse(t, c.exchange(5, leaseCreateBody("source", 3, 7, 7, key, [16]byte{}, 0)))
	sendRaw(t, c, 17, linkBody(id, "linked", false))
	for broken, linked := false, false; !broken || !linked; {
		switch r := leaseReceive(t, c); r.command {
		case 18:
			broken = bytes.Equal(r.body[8:24], key[:])
		case 17:
			c.expectStatus(r, wireSuccess)
			linked = true
		}
	}
	leaseAcknowledge(c, key)
	c.expectStatus(c.close(id), wireSuccess)
}

// A link waits for another client's lease on its source to be broken.
func TestSMBLinkWaitsForOtherClientsLease(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "source", "data") })
	owner, linker := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{8}
	held, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("source", 3, 7, 3, key, [16]byte{}, 0)))
	// Attributes alone, as Linux's cifs opens a link source: the open leaves
	// the lease for the link to break.
	source := openAs(t, linker, "source", 0x80, 7)
	linker.expectStatus(linker.link(source, "linked", false), statusPending)
	leaseBreak(t, owner, key)
	leaseAcknowledge(owner, key)
	linker.expectStatus(leaseReceive(t, linker), wireSuccess)
	owner.expectStatus(owner.close(held), wireSuccess)
}

// Opening one name of a linked file breaks another client's lease on another.
func TestSMBLinkedNamesShareLeaseBreaks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		writeCache  bool
		disposition uint32
	}{
		{"open", false, 1},
		{"overwrite with write caching", true, 5}, // takes the namespace path
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := startSMBWith(t, func(s *Server) { s.WriteCache = tc.writeCache }, func(lower, upper string) { putDiskFile(t, lower, "source", "data") })
			owner, writer := guestClient(t, fixture), guestClient(t, fixture)
			linkSource(t, writer)
			key := [16]byte{9}
			held, granted := leaseResponse(t, owner.exchange(5, leaseCreateBody("source", 3, 7, 3, key, [16]byte{}, 0)))
			if granted.state&1 == 0 {
				t.Fatalf("no read lease to test with: %+v", granted)
			}
			_, pending := writer.create("linked", tc.disposition, 0x40)
			writer.expectStatus(pending, statusPending)
			leaseBreak(t, owner, key)
			leaseAcknowledge(owner, key)
			opened := leaseOpenID(t, writer, leaseReceive(t, writer))
			writer.expectStatus(writer.write(opened, 0, []byte("DATA")), wireSuccess)
			readEquals(t, owner, held, "DATA")
		})
	}
}

// An open whose file's stripe precedes its name's, while that stripe is held,
// must give up its name's stripe and wait for both (see openRegistry.lockAlso).
func TestSMBLinkedNameOpenWaitsForFileStripe(t *testing.T) {
	fixture := startSMB(t, nil, nil)
	backend := fixture.server.FS.(*testBackend)
	g := &fixture.server.st.opens
	stripe := func(name string) uint64 { return maphash.String(nameSeed, name) % uint64(len(g.names)) }
	pick := func(prefix string, ok func(string) bool) string {
		for i := 0; ; i++ {
			if name := fmt.Sprintf("%s-%d", prefix, i); ok(name) {
				return name
			}
		}
	}
	// The seed is random per process; a source on the last stripe has no later one.
	source := pick("source", func(n string) bool { return stripe(fileStripe(backend.FileID(n))) < uint64(len(g.names)-1) })
	file := stripe(fileStripe(backend.FileID(source)))
	name := pick("linked", func(n string) bool { return stripe(n) > file })
	owner, writer := guestClient(t, fixture), guestClient(t, fixture)
	created, r := writer.create(source, 2, 0x40)
	writer.expectStatus(r, wireSuccess)
	writer.expectStatus(writer.link(created, name, false), wireSuccess)
	writer.expectStatus(writer.close(created), wireSuccess)
	held := openAs(t, owner, source, 0xc0010080, 1) // denies writing

	g.names[file].Lock()
	done := make(chan wireReply, 1)
	go func() {
		defer close(done) // a wire failure ends only this goroutine
		_, r := writer.create(name, 1, 0x40)
		done <- r
	}()
	select {
	case <-done:
		g.names[file].Unlock()
		t.Fatal("open finished while its file's stripe was held")
	case <-time.After(200 * time.Millisecond):
	}
	g.names[file].Unlock()
	r, ok := <-done
	if !ok {
		t.Fatal("open failed on the wire")
	}
	writer.expectStatus(r, statusSharingViolation)
	owner.expectStatus(owner.close(held), wireSuccess)
}

// Linking copies a lower file up; a write through the new name must reach a
// reader that opened the lower copy through the old one.
func TestSMBLinkedNamesRefreshReaders(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "source", "data") })
	reader, writer := guestClient(t, fixture), guestClient(t, fixture)
	held := openAs(t, reader, "source", 0x1, 7) // FILE_READ_DATA
	readEquals(t, reader, held, "data")
	source := openAs(t, writer, "source", 0x80, 7)
	writer.expectStatus(writer.link(source, "linked", false), wireSuccess)
	linked := mustOpen(t, writer, "linked", 1, 0x40)
	writer.expectStatus(writer.write(linked, 0, []byte("DATA")), wireSuccess)
	readEquals(t, reader, held, "DATA")
}

// An open of one name that denies writing refuses a write through another.
func TestSMBLinkedNamesShareSharingModes(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "source", "data") })
	owner, writer := guestClient(t, fixture), guestClient(t, fixture)
	linkSource(t, writer)
	held := openAs(t, owner, "source", 0xc0010080, 1)
	_, refused := writer.create("linked", 1, 0x40)
	writer.expectStatus(refused, statusSharingViolation)
	owner.expectStatus(owner.close(held), wireSuccess)
}

// Replacing a target the caller holds leased waits for that break, so the
// client can close its cached handle instead of the link failing on it.
func TestSMBLinkReplaceWaitsForCachedTarget(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) {
		putDiskFile(t, lower, "source", "source data")
		putDiskFile(t, lower, "taken", "taken data")
	})
	c := guestClient(t, fixture)
	key := [16]byte{10}
	taken, _ := leaseResponse(t, c.exchange(5, leaseCreateBody("taken", 3, 7, 3, key, [16]byte{}, 0)))
	source := mustOpen(t, c, "source", 1, 0x40)
	sendRaw(t, c, 17, linkBody(source, "taken", true))
	for linked := false; !linked; {
		switch r := leaseReceive(t, c); {
		case r.command == 18 && bytes.Equal(r.body[8:24], key[:]):
			sendRaw(t, c, 6, closeBody(taken)) // as a client closes a cached handle
		case r.command == 17 && r.status != statusPending:
			c.expectStatus(r, wireSuccess)
			linked = true
		}
	}
	replaced := mustOpen(t, c, "taken", 1, 0x40)
	readEquals(t, c, replaced, "source data")
}

// openAs opens name with the given access and share mode, without a lease.
func openAs(t *testing.T, c *wireClient, name string, access, share uint32) wireID {
	t.Helper()
	b := wireCreateBody(name, 1, 0x40)
	binary.LittleEndian.PutUint32(b[24:], access)
	binary.LittleEndian.PutUint32(b[32:], share)
	return leaseOpenID(t, c, c.exchange(5, b))
}

// linkSource gives "source" the second name "linked".
func linkSource(t *testing.T, c *wireClient) {
	t.Helper()
	source := mustOpen(t, c, "source", 1, 0x40)
	c.expectStatus(c.link(source, "linked", false), wireSuccess)
	c.expectStatus(c.close(source), wireSuccess)
}

// sendRaw writes one request without reading its reply, for exchanges whose
// replies interleave with lease breaks.
func sendRaw(t *testing.T, c *wireClient, command uint16, body []byte) {
	t.Helper()
	msg := c.packet(command, body, 0, c.tree, c.session)
	if len(c.key) != 0 {
		c.sign(msg)
	}
	if err := c.writeFrame(msg); err != nil {
		t.Fatal(err)
	}
}

// closeBody is a CLOSE request body.
func closeBody(id wireID) []byte {
	b := make([]byte, 24)
	binary.LittleEndian.PutUint16(b, 24)
	copy(b[8:], id[:])
	return b
}

// linkBody is a SET_INFO FILE_LINK_INFORMATION request body.
func linkBody(id wireID, target string, replace bool) []byte {
	data := make([]byte, 20)
	if replace {
		data[0] = 1
	}
	name := wireUTF16(target)
	binary.LittleEndian.PutUint32(data[16:], uint32(len(name)))
	body := make([]byte, 32)
	binary.LittleEndian.PutUint16(body, 33)
	body[2], body[3] = 1, 11
	binary.LittleEndian.PutUint32(body[4:], uint32(len(data)+len(name)))
	binary.LittleEndian.PutUint16(body[8:], 96)
	copy(body[16:], id[:])
	return append(append(body, data...), name...)
}

// A break may require a same-key reopen to write dirty cached data. It must not
// wait behind the conflicting CREATE, and the reopen must not promote the lease.
func TestSMBLeaseCreateAllowsReopenFlush(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "cached", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key, parent := [16]byte{1}, [16]byte{2}
	id, initial := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, parent, 11)))
	if initial.state != 3 || initial.flags != 4 || initial.parent != parent {
		t.Fatalf("initial lease: %+v", initial)
	}
	_, pending := other.create("cached", 1, 0x40)
	other.expectStatus(pending, statusPending)
	epoch := leaseBreak(t, owner, key)
	if epoch != initial.epoch+1 {
		t.Fatalf("break epoch %d, initial %d", epoch, initial.epoch)
	}
	reopened, breaking := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, [16]byte{99}, 900)))
	if breaking.state != 3 || breaking.flags != 6 || breaking.parent != parent || breaking.epoch != epoch {
		t.Fatalf("reopen changed pending lease: %+v, break epoch %d", breaking, epoch)
	}
	owner.expectStatus(owner.write(reopened, 0, []byte("flushed")), wireSuccess)
	owner.expectStatus(owner.close(reopened), wireSuccess)
	leaseAcknowledge(owner, key)
	final := leaseReceive(t, other)
	if final.command != 5 || final.flags&2 == 0 || binary.LittleEndian.Uint64(final.raw[32:]) != binary.LittleEndian.Uint64(pending.raw[32:]) {
		t.Fatal("CREATE did not retain its asynchronous identity")
	}
	opened := leaseOpenID(t, other, final)
	readEquals(t, other, opened, "flushed")
	other.expectStatus(other.close(opened), wireSuccess)
	owner.expectStatus(owner.close(id), wireSuccess)
}

// A locally closed HANDLE-cached open can disappear in response to the break,
// making an otherwise incompatible sharing request valid.
func TestSMBLeaseCreateRechecksSharingAfterCachedClose(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "cached", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{3}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 1, 1, 3, key, [16]byte{}, 0)))
	_, pending := other.create("cached", 1, 0x40)
	other.expectStatus(pending, statusPending)
	leaseBreak(t, owner, key)
	owner.expectStatus(owner.close(id), wireSuccess)
	opened := leaseOpenID(t, other, leaseReceive(t, other))
	other.expectStatus(other.write(opened, 0, []byte("after!")), wireSuccess)
	readEquals(t, other, opened, "after!")
	other.expectStatus(other.close(opened), wireSuccess)
}

// Acknowledging a break does not itself close an incompatible live open.
func TestSMBLeaseCreatePreservesLiveSharingViolation(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "cached", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{8}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 1, 1, 3, key, [16]byte{}, 0)))
	_, pending := other.create("cached", 1, 0x40)
	other.expectStatus(pending, statusPending)
	leaseBreak(t, owner, key)
	leaseAcknowledge(owner, key)
	other.expectStatus(leaseReceive(t, other), statusSharingViolation)
	readEquals(t, owner, id, "before")
	owner.expectStatus(owner.close(id), wireSuccess)
	opened := mustOpen(t, other, "cached", 1, 0x40)
	other.expectStatus(other.close(opened), wireSuccess)
}

func TestSMBLeaseDeleteOnCloseWaitsForCacheAndLastHandle(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "cached", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{9}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, [16]byte{}, 0)))
	_, pending := other.create("cached", 1, 0x1040)
	other.expectStatus(pending, statusPending)
	leaseBreak(t, owner, key)
	reopened, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, [16]byte{}, 0)))
	owner.expectStatus(owner.write(reopened, 0, []byte("flushed")), wireSuccess)
	owner.expectStatus(owner.close(reopened), wireSuccess)
	leaseAcknowledge(owner, key)
	deleting := leaseOpenID(t, other, leaseReceive(t, other))
	_, denied := other.create("cached", 1, 0x40)
	other.expectStatus(denied, statusDeletePending)
	other.expectStatus(other.close(deleting), wireSuccess)
	readEquals(t, owner, id, "flushed")
	owner.expectStatus(owner.close(id), wireSuccess)
	_, absent := other.create("cached", 1, 0x40)
	other.expectStatus(absent, statusObjectNameNotFound)
}

func TestSMBLeaseKeyCannotAliasDifferentFiles(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) {
		putDiskFile(t, lower, "first", "one")
		putDiskFile(t, lower, "second", "two")
	})
	owner := guestClient(t, fixture)
	key := [16]byte{10}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("first", 3, 7, 7, key, [16]byte{}, 0)))
	owner.expectStatus(owner.exchange(5, leaseCreateBody("second", 3, 7, 7, key, [16]byte{}, 0)), statusInvalidParameter)
	readEquals(t, owner, id, "one")
	owner.expectStatus(owner.close(id), wireSuccess)
	second, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("second", 3, 7, 7, key, [16]byte{}, 0)))
	readEquals(t, owner, second, "two")
	owner.expectStatus(owner.close(second), wireSuccess)
}

func TestSMBLeaseCreateCancellationReleasesTransaction(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "cached", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{4}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, [16]byte{}, 0)))
	_, pending := other.create("cached", 1, 0x40)
	other.expectStatus(pending, statusPending)
	leaseBreak(t, owner, key)
	cancel := other.packet(12, []byte{4, 0, 0, 0}, 2, other.tree, other.session)
	binary.LittleEndian.PutUint64(cancel[32:], binary.LittleEndian.Uint64(pending.raw[32:]))
	if err := other.writeFrame(cancel); err != nil {
		t.Fatal(err)
	}
	other.expectStatus(leaseReceive(t, other), statusCancelled)
	unrelated := mustOpen(t, other, "unrelated", 2, 0x40)
	other.expectStatus(other.close(unrelated), wireSuccess)
	leaseAcknowledge(owner, key)
	owner.expectStatus(owner.close(id), wireSuccess)
	opened := mustOpen(t, other, "cached", 1, 0x40)
	other.expectStatus(other.close(opened), wireSuccess)
}

func TestSMBLeaseCompoundCreateAllowsReopenFlush(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "cached", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{5}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, [16]byte{}, 0)))
	first := other.packet(5, wireCreateBody("cached", 1, 0x40), 0, other.tree, other.session)
	for len(first)%8 != 0 {
		first = append(first, 0)
	}
	binary.LittleEndian.PutUint32(first[20:], uint32(len(first)))
	closeBody := make([]byte, 24)
	binary.LittleEndian.PutUint16(closeBody, 24)
	for i := 8; i < len(closeBody); i++ {
		closeBody[i] = 0xff
	}
	second := other.packet(6, closeBody, wireRelated, ^uint32(0), ^uint64(0))
	if err := other.writeFrame(append(first, second...)); err != nil {
		t.Fatal(err)
	}
	leaseBreak(t, owner, key)
	reopened, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("cached", 3, 7, 7, key, [16]byte{}, 0)))
	owner.expectStatus(owner.write(reopened, 0, []byte("flushed")), wireSuccess)
	owner.expectStatus(owner.close(reopened), wireSuccess)
	leaseAcknowledge(owner, key)
	response := leaseReceive(t, other)
	other.expectStatus(response, wireSuccess)
	next := int(binary.LittleEndian.Uint32(response.raw[20:]))
	if response.command != 5 || next < 152 || next+64 > len(response.raw) {
		t.Fatal("missing related compound CLOSE response")
	}
	closed, err := decodeWireReply(response.raw[next:])
	if err != nil {
		t.Fatal(err)
	}
	other.expectStatus(closed, wireSuccess)
	if closed.command != 6 || binary.LittleEndian.Uint32(closed.raw[20:]) != 0 {
		t.Fatal("incorrect compound completion")
	}
	opened := mustOpen(t, other, "cached", 1, 0x40)
	readEquals(t, other, opened, "flushed")
	other.expectStatus(other.close(opened), wireSuccess)
	owner.expectStatus(owner.close(id), wireSuccess)
}

func TestSMBLeaseParentRenameWaitsForDescendantFlush(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "parent/child", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{6}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("parent/child", 3, 7, 7, key, [16]byte{}, 0)))
	directory := mustOpen(t, other, "parent", 1, 1)
	other.expectStatus(other.rename(directory, "renamed", false), statusPending)
	leaseBreak(t, owner, key)
	// The renaming open must be unlocked while its descendant callback runs.
	_, query := other.queryInfo(directory, 4)
	other.expectStatus(query, wireSuccess)
	if _, err := fixture.fs.Stat("parent/child"); err != nil {
		t.Fatalf("rename mutated source before descendant ACK: %v", err)
	}
	if _, err := fixture.fs.Stat("renamed"); !os.IsNotExist(err) {
		t.Fatalf("rename published target before descendant ACK: %v", err)
	}
	reopened, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("parent/child", 3, 7, 7, key, [16]byte{}, 0)))
	owner.expectStatus(owner.write(reopened, 0, []byte("flushed")), wireSuccess)
	owner.expectStatus(owner.close(reopened), wireSuccess)
	leaseAcknowledge(owner, key)
	other.expectStatus(leaseReceive(t, other), wireSuccess)
	opened := mustOpen(t, other, "renamed/child", 1, 0x40)
	readEquals(t, other, opened, "flushed")
	readEquals(t, owner, id, "flushed")
	other.expectStatus(other.close(opened), wireSuccess)
	other.expectStatus(other.close(directory), wireSuccess)
	owner.expectStatus(owner.close(id), wireSuccess)
}

func TestSMBLeaseDirectoryDispositionBreaksChildrenBeforeRecheck(t *testing.T) {
	fixture := startSMB(t, nil, func(lower, upper string) { putDiskFile(t, lower, "parent/child", "before") })
	owner, other := guestClient(t, fixture), guestClient(t, fixture)
	key := [16]byte{7}
	id, _ := leaseResponse(t, owner.exchange(5, leaseCreateBody("parent/child", 3, 7, 7, key, [16]byte{}, 0)))
	directory := mustOpen(t, other, "parent", 1, 1)
	other.expectStatus(other.disposition(directory, true), statusPending)
	leaseBreak(t, owner, key)
	owner.expectStatus(owner.write(id, 0, []byte("flushed")), wireSuccess)
	leaseAcknowledge(owner, key)
	other.expectStatus(leaseReceive(t, other), wireNotEmpty)
	readEquals(t, owner, id, "flushed")
	opened := mustOpen(t, other, "parent/child", 1, 0x40)
	other.expectStatus(other.close(opened), wireSuccess)
	other.expectStatus(other.close(directory), wireSuccess)
	owner.expectStatus(owner.close(id), wireSuccess)
}
