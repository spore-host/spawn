// Package leasejudge is how spawn judges its item in the shared-account
// lifecycle lease (github.com/spore-host/libs/lifecycle, spawn#1705): by the
// readers' timed rules of libs v0.56.0 and later (lifecycle InUse and
// IdleSince), the rules lagotto and spawn-ts judge by, with one addition for
// a fleet in which older spawn CLIs still mark.
//
// The reaper's account-idle sweep (lambda/ttl-reaper) judges with it before
// it claims a scope, and `spawn reaper teardown --if-idle-for`
// (pkg/reaperdeploy.LeaseIdleness) reads the same judgment.
//
// # The timed rules
//
// Writers only add and remove what keeps an item in use (a MarkActive pulse,
// a creator's mark, a hold, a lease) and stamp when; none of them sets an item
// IDLE. An item is in use while a live lease, a hold, a creator mark younger
// than MarkBound, or a MarkActive younger than MarkBound is on it, or while it
// is ACTIVE from a client that records no time (a spawn CLI older than this
// change, on libs v0.55.0). It has been idle since the latest of its last
// activity, each mark's time and its last MarkActive plus MarkBound, and a
// lease's heartbeat plus the lease's StaleAfter.
//
// # The addition: the stored idleSince of an IDLE item
//
// IdleSince here is the later of lifecycle's IdleSince and, for an item
// recorded IDLE or TEARDOWN, the idleSince stored in it. Two writes erase a
// time lifecycle's rule depends on, and the stored idleSince is what keeps it:
//
//   - A spawn CLI on libs v0.55.0 (v0.172.0 and older) marks with a
//     MarkActive that records no time: it sets ACTIVE, bumps the epoch and
//     removes idleSince, and leaves the times a newer writer stamped
//     (lastActivityAt, pulseAt, stampState, stampEpoch) as they were.
//     lifecycle.InUse takes the item for in use, since its stamps no longer
//     match, until the reaper's next idle Observe; that Observe stamps it
//     again, and from then lifecycle.IdleSince dates it from the older
//     lastActivityAt, from before that CLI's mark, and ignores the idleSince
//     the Observe has just set. A claim judged by lifecycle's rule alone could
//     then take a scope an older CLI marked minutes ago.
//   - An idle Observe removes a creator mark older than MarkBound (a creator
//     that died). Before it does, lifecycle.IdleSince is the mark's time plus
//     MarkBound; after, the mark's own time, MarkBound earlier.
//
// Every MarkActive, of any version, removes idleSince, and the next idle
// Observe sets it, so the stored idleSince is never earlier than the last
// mark. For an item written only by current clients it is at most one reaper
// run later than lifecycle's rule, as it stood before the reaper's own
// write; it is never earlier.
package leasejudge

import (
	"fmt"
	"time"

	"github.com/spore-host/libs/lifecycle"
)

// MarkBound is how long a MarkActive, or a creator's mark, keeps spawn's
// scope in use: lifecycle's default, the bound lagotto judges its own items
// with (its CreatorMarkBound) and the one spawn-ts's and spawn's creators,
// which MarkActive, are judged by.
const MarkBound = lifecycle.DefaultMarkBound

// Reader is what judging needs of a *lifecycle.Client: its clock and its
// StaleAfter, through lifecycle's own rules. None of these reads or writes
// the table.
type Reader interface {
	InUse(it lifecycle.Item, markBound time.Duration) bool
	IdleSince(it lifecycle.Item, markBound time.Duration) time.Time
	LeaseStale(it lifecycle.Item) bool
}

var _ Reader = (*lifecycle.Client)(nil)

// WhyInUse says why the item is in use (lifecycle InUse, with MarkBound), or
// "" when it is not.
func WhyInUse(r Reader, it lifecycle.Item) string {
	if !r.InUse(it, MarkBound) {
		return ""
	}
	switch {
	case it.Lease != nil && !r.LeaseStale(it):
		return fmt.Sprintf("a lease is held by %s (heartbeat %s)", it.Lease.Owner, stamp(it.Lease.Heartbeat))
	case len(it.Holds) > 0:
		return fmt.Sprintf("held by %v", it.Holds)
	case r.InUse(lifecycle.Item{Marks: it.Marks, ActiveAt: it.ActiveAt}, MarkBound):
		var at time.Time
		for _, m := range it.Marks {
			if m.At.After(at) {
				at = m.At
			}
		}
		if at.IsZero() {
			return fmt.Sprintf("a creator's mark with no time is on it, aged from the activation at %s (in use for %s from then)", stamp(it.ActiveAt), MarkBound)
		}
		return fmt.Sprintf("a creator's mark from %s is on it (in use for %s from then, or until it ends)", stamp(at), MarkBound)
	case r.InUse(lifecycle.Item{PulseAt: it.PulseAt}, MarkBound):
		return fmt.Sprintf("a creator marked it active at %s (in use for %s from then)", stamp(it.PulseAt), MarkBound)
	}
	return "an older spawn (libs v0.55.0) marked it ACTIVE, which records no time to age it by; the next idle observation ends it"
}

// IdleSince is when the item, not in use, stopped being in use: the later of
// lifecycle's IdleSince and, for an item recorded IDLE or TEARDOWN, its
// stored idleSince (see the package documentation). It is zero for an item
// in use, and for one with no time at all.
func IdleSince(r Reader, it lifecycle.Item) time.Time {
	if r.InUse(it, MarkBound) {
		return time.Time{}
	}
	since := r.IdleSince(it, MarkBound)
	if (it.State == lifecycle.StateIdle || it.State == lifecycle.StateTeardown) && it.IdleSince.After(since) {
		since = it.IdleSince
	}
	return since
}

// IdleFor is how long the item has been idle as of now (IdleSince): zero for
// one in use, and for one with no time to measure from, which is not taken
// for idle at all.
func IdleFor(r Reader, it lifecycle.Item, now time.Time) time.Duration {
	since := IdleSince(r, it)
	if since.IsZero() {
		return 0
	}
	if d := now.Sub(since); d > 0 {
		return d
	}
	return 0
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.UTC().Format(time.RFC3339)
}
