package main

import (
	"context"
	"runtime/debug"
	"runtime/metrics"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

// Only force a collection after a quiet interval with substantial excess.
const (
	idleCheck    = 10 * time.Second
	idleAlloc    = 16 << 20
	idleExcess   = 16 << 20
	idleReclaim  = 8 << 20 // minimum return to keep collecting every check
	idleMaxDelay = 5 * time.Minute
)

// heapMetrics are the runtime/metrics samples readHeap takes, in heapSample order.
var heapMetrics = [...]string{
	"/gc/heap/live:bytes",
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/heap/unused:bytes",
	"/memory/classes/heap/free:bytes",
	"/memory/classes/total:bytes",
	"/memory/classes/heap/released:bytes",
	"/gc/heap/allocs:bytes",
}

// heapSample is the Go runtime's memory as memory policy and status see it.
type heapSample struct {
	live   uint64 // heap the last collection found reachable
	inUse  uint64 // heap spans holding objects: live, garbage and fragmentation
	free   uint64 // free heap still backed by memory, not yet returned to the OS
	held   uint64 // all memory the runtime holds from the OS, heap or not, minus what it returned
	allocs uint64 // cumulative heap allocation
}

// readHeap samples the runtime's memory statistics without stopping the world.
func readHeap() heapSample {
	var s [len(heapMetrics)]metrics.Sample
	for i, name := range heapMetrics {
		s[i].Name = name
	}
	metrics.Read(s[:])
	v := func(i int) uint64 { return s[i].Value.Uint64() }
	return heapSample{live: v(0), inUse: v(1) + v(2), free: v(3), held: v(4) - v(5), allocs: v(6)}
}

// reportHeap fills the status fields that make the daemon's memory visible
// without a profile.
func reportHeap(s *api.Status) {
	h := readHeap()
	s.HeapLive, s.HeapInUse, s.GoHeld = int64(h.live), int64(h.inUse), int64(h.held)
	s.Footprint = footprint()
}

// backed is the heap still backed by the OS (HeapSys - HeapReleased).
// Moving bytes from in-use spans to free pages alone saves no memory.
func (h heapSample) backed() uint64 { return h.inUse + h.free }

func releaseIdle(ctx context.Context) {
	runIdleGC(ctx, readHeap, debug.FreeOSMemory)
}

// Keep sampling at idleCheck even while forced collections are backed off.
// A busy interval resets the delay, leaving the first quiet check eligible.
func runIdleGC(ctx context.Context, sample func() heapSample, release func()) {
	ticker := time.NewTicker(idleCheck)
	defer ticker.Stop()
	last := sample()
	floor := last.backed()
	delay := idleCheck
	var retry time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			h := sample()
			busy := h.allocs-last.allocs >= idleAlloc
			last = h

			// Also catch growth spread over several quiet intervals.
			floor = min(floor, h.backed())
			if busy || h.backed() >= floor+idleAlloc {
				delay = idleCheck
				retry = time.Time{}
			}
			if busy || now.Before(retry) || h.backed() <= h.live+idleExcess {
				continue
			}

			release()
			after := sample()
			last = after
			floor = after.backed()
			// Allocations during collection can mask a useful release.
			if h.backed() >= after.backed()+idleReclaim || after.allocs-h.allocs >= idleAlloc {
				delay = idleCheck
				continue
			}
			// Fragmentation can keep the excess high indefinitely.
			delay = min(2*delay, idleMaxDelay)
			retry = now.Add(delay)
		}
	}
}
