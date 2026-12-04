package scaler

// Capacity advertising (rfc GHA-041): a scale set tells its CI system how many
// runners it can really take, so a host whose room is booked stops being
// given jobs it would only queue, and the CI system sends them to another
// scale set of the same labels.

// FreeSlots returns how many more runners of need profile could book now,
// one after the other, by the same rules as TryBook: each must fit into
// allocatable - booked (and MemAvailable), and none may starve a waiting
// claim ahead of it (rfc GHA-011). -1 = unlimited (no ledger, or a runner
// without a min is never gated). Nothing is booked; capped at limit.
func (l *Ledger) FreeSlots(profile string, need Capacity, priority, limit int) int {
	if l == nil || need.zero() {
		return -1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	avail, haveAvail := int64(0), false
	if need.MemoryMB > 0 && l.memAvail != nil {
		avail, haveAvail = l.memAvail()
	}
	var extra Capacity // what the n runners counted so far would book
	n := 0
	for ; n < limit; n++ {
		with := extra.add(need)
		if len(with.short(l.alloc.sub(l.bookedLocked()))) > 0 {
			break
		}
		if haveAvail && avail < with.MemoryMB {
			break
		}
		if blocker, _ := l.blockedByLocked(profile, with, priority); blocker != "" {
			break
		}
		extra = with
	}
	return n
}

// advertised is what a pool offers its CI system: what it already holds
// (committed: runners plus jobs it was given that no runner started yet)
// plus what fits, within maxRunners. Never below committed: lower would only
// read as over capacity. fits < 0 (no admission) advertises maxRunners.
func advertised(committed, fits, maxRunners int) int {
	if fits < 0 {
		return max(maxRunners, committed)
	}
	return max(committed, min(maxRunners, committed+fits))
}

// Capacity implements ci.CapacityAdvertiser: how many jobs this pool should
// be given (rfc GHA-041). The CI driver asks after every event, before its
// next poll. Off (Advertise false): MaxRunners, as without this.
func (s *Scaler) Capacity() int {
	l := s.live()
	if !l.Advertise {
		return l.MaxRunners
	}
	s.mu.Lock()
	committed := max(len(s.runners), l.MinRunners+s.desired)
	s.mu.Unlock()
	n := advertised(committed, s.o.Ledger.FreeSlots(s.ledgerKey(), l.Need, l.Priority, l.MaxRunners), l.MaxRunners)
	s.o.Metrics.AdvertisedCapacity(n)
	return n
}
