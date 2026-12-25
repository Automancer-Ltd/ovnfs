package main

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Run the real ticker on a virtual clock. Sample and release both run on
// the loop's goroutine, with elapsed seconds measured from startup.
func checkIdleReleases(t *testing.T, seconds int, sample func(int) heapSample, release func(), want []int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		elapsed := func() int { return int(time.Since(start) / time.Second) }
		time.AfterFunc(time.Duration(seconds)*time.Second+time.Millisecond, cancel)
		var calls []int
		runIdleGC(ctx, func() heapSample { return sample(elapsed()) }, func() {
			calls = append(calls, elapsed())
			release()
		})
		if !slices.Equal(calls, want) {
			t.Fatalf("forced collections at %v seconds, want %v", calls, want)
		}
	})
}

func TestIdleReleaseBackoff(t *testing.T) {
	// Most of the excess stays trapped in fragmented spans.
	h := heapSample{live: 32 << 20, inUse: 128 << 20}
	checkIdleReleases(t, 1200, func(int) heapSample { return h }, func() {
		h.inUse -= 1 << 20
	}, []int{10, 30, 70, 150, 310, 610, 910})
}

func TestIdleReleaseBurst(t *testing.T) {
	// A busy interval cancels the five-minute delay. The collection at
	// 340 returns exactly 8 MiB, so the next quiet check is eligible too.
	h := heapSample{live: 32 << 20, inUse: 64 << 20}
	checkIdleReleases(t, 370, func(sec int) heapSample {
		if sec == 330 {
			h.allocs = 16 << 20
			h.free = 8 << 20
		}
		return h
	}, func() { h.free = 0 }, []int{10, 30, 70, 150, 310, 340, 350, 370})
}

func TestIdleReleaseGradualGrowth(t *testing.T) {
	// Moving bytes from occupied spans to free spans saves nothing. Later,
	// two small increases in backing should break the five-minute delay.
	h := heapSample{live: 64 << 20, inUse: 96 << 20}
	checkIdleReleases(t, 350, func(sec int) heapSample {
		if sec == 330 && h.allocs == 0 || sec == 340 && h.allocs == 8<<20 {
			h.allocs += 8 << 20
			h.inUse += 8 << 20
		}
		return h
	}, func() {
		h.free += h.inUse - h.live
		h.inUse = h.live
	}, []int{10, 30, 70, 150, 310, 340})
}

func TestIdleReleaseConcurrentBurst(t *testing.T) {
	// A burst while GC is running can mask the reduction in backed bytes.
	h := heapSample{live: 32 << 20, inUse: 64 << 20}
	checkIdleReleases(t, 20, func(int) heapSample { return h }, func() {
		h.allocs += 32 << 20
	}, []int{10, 20})
}

func TestIdleReleaseCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); releaseIdle(ctx) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("idle release still running after cancellation")
		}
	})
}
