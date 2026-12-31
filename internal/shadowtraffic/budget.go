package shadowtraffic

import "time"

// A host cap is a sub-limit of the shared UTC day, never extra credit.
// Release it in six four-hour tranches, carrying unused credit forward.
// A small limit may spend up to two slots early to allow a validation pair.
func (s *State) allowance(p Policy, host string, now time.Time) int64 {
	available := p.DailyBytes - s.Charged
	limit, capped := p.HostDailyBytes[host]
	if !capped {
		return available
	}
	released := min(limit, max(2*maxTransfer, limit*int64(now.UTC().Hour()/4+1)/6))
	// Old snapshots only had the shared debit. Count any unattributed bytes
	// against each cap until rollover, including after a rollback. Removing
	// a host from the policy does not remove its debit from the ledger.
	debit := s.Charged
	for h, used := range s.ChargedByHost {
		if h != host {
			debit -= used
		}
	}
	return min(available, released-debit)
}
