package main

import (
	"strings"
	"time"
)

// mountHolds is an in-process mount that counts what holds each checkout
// slot (the FUSE mount).
type mountHolds interface {
	Holds(slot uint16) (handles, inflight, lookups uint64, ok bool)
	Since() time.Time
}

// viewProbe gives the registry the mount's counts (checkout.ViewProbe). A
// checkout ever shared over a socket has clients the mount cannot count, so
// its holds are never vouched for.
type viewProbe struct {
	mount  mountHolds
	shares *shares
}

// Holds reports the mount's counts for the checkout in slot.
func (p viewProbe) Holds(name string, slot uint16) (handles, inflight, lookups uint64, ok bool) {
	handles, inflight, lookups, ok = p.mount.Holds(slot)
	if p.shares != nil && p.shares.everShared(name) {
		ok = false
	}
	return handles, inflight, lookups, ok
}

// Since is when the mount started counting.
func (p viewProbe) Since() time.Time { return p.mount.Since() }

// reclaimList parses the reclaim setting: names separated by commas.
func reclaimList(s string) []string {
	names := []string{}
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	return names
}
