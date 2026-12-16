package smartobserve

import (
	"sync"

	"localclash/internal/smartexternal"
)

// Runtime-local counters restart at one. They delimit which ticks can form a
// contiguous measurement, never the identity of an exit or its best proof.
func producerSegment(profile string, id smartexternal.Identity, endpoint string) string {
	if endpoint == "" {
		return profile
	}
	return digest([]string{profile, id.RuntimeID})
}

func exitKey(e smartexternal.Entry) string {
	if e.EndpointID != "" {
		return e.EndpointID
	}
	return e.Chains[0]
}

var endpointPolicy = sync.OnceValue(defaultRequestPolicy)

// Different exits may compete across Smart pools only for the same request
// purpose, source, service, host, transport, address family and measurement size.
func peerScope(e smartexternal.Entry, id smartexternal.Identity, host string, ticks int) string {
	if e.EndpointID != "" {
		purpose, _ := endpointPolicy().Match(e.Hosts[0], e.Chains[1:])
		return digest([]any{"endpoint-v1", purpose, e.SourceIP, e.Service, e.ServiceMapSHA256, e.Network, e.AddressFamily, e.Hosts[0], ticks})
	}
	if host == "" {
		return digest([]any{id, e.SourceIP, e.Service, e.ServiceMapSHA256, e.Network, e.AddressFamily, e.Chains[1:]})
	}
	return digest([]any{id, e.SourceIP, e.Service, e.ServiceMapSHA256, e.Network, e.AddressFamily, e.Chains[1:], host, ticks})
}

// Index once per scoring pass. A withdrawal follows a verified endpoint
// through reloads, but legacy evidence remains local to its original epoch.
func indexRevocations(all map[smartexternal.Identity][]smartexternal.Revocation) func(smartexternal.Identity, string) []smartexternal.Revocation {
	byEndpoint := make(map[string][]smartexternal.Revocation)
	for _, list := range all {
		for _, r := range list {
			if r.EndpointID != "" {
				byEndpoint[r.EndpointID] = append(byEndpoint[r.EndpointID], r)
			}
		}
	}
	return func(id smartexternal.Identity, endpoint string) []smartexternal.Revocation {
		if endpoint == "" {
			return all[id]
		}
		return byEndpoint[endpoint]
	}
}

// Publish a single row per stable scope. Keep raw observations and evidence
// provenance immutable. The current envelope is only for PUT, ACK and audit.
func (a *AdviceResult) forController(c smartexternal.Status) {
	a.EndpointMode = c.SupportsEndpointID
	project := func(rows []AdviceRow) []AdviceRow {
		if rows == nil {
			return nil
		}
		out := make([]AdviceRow, 0, len(rows))
		seen := make(map[string]int)
		for _, row := range rows {
			if !c.SupportsEndpointID {
				if row.EndpointID == "" {
					out = append(out, row)
				}
				continue
			}
			if !smartexternal.ValidEndpointID(row.EndpointID) {
				continue
			}
			origin := row.Identity
			row.EvidenceOrigin = &origin
			row.Identity = c.Identity
			if origin.RuntimeID != c.RuntimeID {
				row.ConfirmationFlow = 0
			}
			if prev, exists := seen[row.ID]; exists {
				if preferEndpointRow(row, out[prev]) {
					out[prev] = row
				}
			} else {
				seen[row.ID] = len(out)
				out = append(out, row)
			}
		}
		return out
	}
	a.Rows = project(a.Rows)
	a.RelativeRows = project(a.RelativeRows)
	a.BandwidthRows = project(a.BandwidthRows)
}

func preferEndpointRow(a, b AdviceRow) bool {
	if a.Points != b.Points {
		return a.Points > b.Points
	}
	if !a.EvidenceAt.Equal(b.EvidenceAt) {
		return a.EvidenceAt.After(b.EvidenceAt)
	}
	if a.ProofID != b.ProofID {
		return a.ProofID < b.ProofID
	}
	return a.EvidenceOrigin.RuntimeID < b.EvidenceOrigin.RuntimeID
}
