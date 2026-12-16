package smartobserve

import (
	"sort"
	"time"

	"localclash/internal/smartexternal"
)

const requestGroupGap = 30 * time.Second

// Each view regroups the same partitioned traffic. Adding the two views would
// double-count bytes. Fallbacks can identify the preferred proof but never
// contribute delivery to that proof.
type SelectionGroups struct {
	GapSeconds         int               `json:"request_gap_seconds"`
	All                SelectionGrouping `json:"applied"`
	RankChanged        SelectionGrouping `json:"rank_changed"`
	Fallbacks          int               `json:"ordinary_fallbacks"`
	UnmatchedFallbacks int               `json:"fallbacks_without_proof"`
	Proofs             []ProofSelections `json:"proofs,omitempty"`
	Limitations        []string          `json:"limitations"`
}

type SelectionGrouping struct {
	Receipts  int            `json:"receipts"`
	ByProof   DeliveryGroups `json:"by_proof"`
	ByRequest DeliveryGroups `json:"by_request"`
}

type DeliveryGroups struct {
	Groups    int               `json:"groups"`
	Unmatched int               `json:"ungrouped_receipts"`
	Largest   int               `json:"largest_group_receipts"`
	Horizons  []GroupedDelivery `json:"horizons"`
}

type GroupedDelivery struct {
	Seconds       int      `json:"seconds"`
	Positive      int      `json:"positive_download"`
	Zero          int      `json:"zero_download"`
	Unknown       int      `json:"unknown_download"`
	Partial       int      `json:"mixed_known_and_unknown"`
	PositiveShare *float64 `json:"positive_share_of_observed,omitempty"`
	DownloadBytes *uint64  `json:"observed_download_bytes"`
}

type ProofSelections struct {
	ProofID         string                 `json:"proof_id"`
	Identity        smartexternal.Identity `json:"identity"`
	Applied         int                    `json:"applied"`
	RankChanged     int                    `json:"rank_changed"`
	Fallbacks       int                    `json:"ordinary_fallbacks"`
	Requests        DeliveryGroups         `json:"requests"`
	ChangedRequests DeliveryGroups         `json:"rank_changed_requests"`
}

type proofKey struct {
	id    smartexternal.Identity
	proof string
}

// Join only an acknowledged, complete, original snapshot. A mutable entry ID
// by itself cannot distinguish two independent demonstrations on one route.
type proofIndex map[string]*RewardDecision

func publishedProofIndex(complete []RewardDecision, coverage []ReplaySnapshot) proofIndex {
	valid := map[string]bool{}
	for _, s := range coverage {
		if s.Complete && s.Mode == "apply" && s.SnapshotAppliedAtAck != nil && *s.SnapshotAppliedAtAck {
			valid[decisionKey(s.Identity, s.Revision, "")] = true
		}
	}
	index := proofIndex{}
	for i := range complete {
		d := &complete[i]
		if !d.InSnapshot || d.Points <= 0 || d.EntryID == "" || d.Bandwidth == nil || d.Bandwidth.ProofID == "" ||
			!valid[decisionKey(d.Identity, d.Revision, "")] {
			continue
		}
		key := decisionKey(d.Identity, d.Revision, d.EntryID)
		if _, exists := index[key]; exists {
			index[key] = nil
			continue
		}
		index[key] = d
	}
	return index
}

func (index proofIndex) match(e Event) (proofKey, bool) {
	r := e.ExternalReward
	id := smartexternal.Identity{CoreVersion: e.CoreVersion, RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID}
	entry := r.EntryID
	if len(r.Chains) == 0 {
		return proofKey{}, false
	}
	node := r.Chains[0]
	var preferred *smartexternal.PreferredEvidence
	if c := r.SelectionComparison; c != nil {
		preferred = c.PreferredEvidence
	}
	if r.WinnerRecheck == "preferred_dial_fallback" {
		if preferred == nil {
			return proofKey{}, false
		}
		entry, node = preferred.EntryID, r.SelectionComparison.PreferredNode
	}
	d := index[decisionKey(id, r.Revision, entry)]
	if d == nil || d.At.After(e.At) || d.Network != e.Network || len(d.Chains) == 0 || node == "" {
		return proofKey{}, false
	}
	// A current alias may differ from the proof's original chain. Require
	// an exact proof receipt and a verified endpoint for that exception.
	if d.Chains[0] != node && (!smartexternal.ValidEndpointID(d.EndpointID) || preferred == nil || preferred.Reuse == nil || preferred.Reuse.ProofID != d.Bandwidth.ProofID) {
		return proofKey{}, false
	}
	if preferred != nil && (preferred.EntryID != entry || preferred.Reuse != nil && preferred.Reuse.ProofID != d.Bandwidth.ProofID) {
		return proofKey{}, false
	}
	if d.EndpointID != "" && d.EvidenceOrigin != nil {
		id = *d.EvidenceOrigin
	}
	return proofKey{id, d.Bandwidth.ProofID}, true
}

func (g *DeliveryGroups) add(ix []int, rows []SelectionOutcomeRow) {
	if len(ix) == 0 {
		return
	}
	g.Groups++
	g.Largest = max(g.Largest, len(ix))
	for h, win := range rows[ix[0]].Horizons {
		if h == len(g.Horizons) {
			g.Horizons = append(g.Horizons, GroupedDelivery{Seconds: win.Seconds})
		}
		total := &g.Horizons[h]
		var bytes *uint64
		var missing bool
		for _, i := range ix {
			b := rows[i].Horizons[h].DownloadBytes
			if b == nil {
				missing = true
				continue
			}
			addSelectionBytes(&bytes, *b)
		}
		if bytes == nil {
			total.Unknown++
			continue
		}
		if missing {
			total.Partial++
		}
		if *bytes > 0 {
			total.Positive++
		} else {
			total.Zero++
		}
		if total.PositiveShare == nil {
			total.PositiveShare = new(float64)
		}
		*total.PositiveShare = float64(total.Positive) / float64(total.Positive+total.Zero)
		addSelectionBytes(&total.DownloadBytes, *bytes)
	}
}

// Input indexes are in receipt order. Split on a gap in either the archive
// or activity, even when a group would otherwise span the same client/host.
func (c *selectionOutcomeCollector) requests(ix []int) DeliveryGroups {
	var groups DeliveryGroups
	byScope := map[selectionScope][]int{}
	for _, i := range ix {
		r := c.rows[i]
		key, ok := selectionScopeKey(r.Identity, r.SourceIP, r.Destination, r.Network, r.Chains)
		if !ok {
			groups.Unmatched++
			continue
		}
		current := byScope[key]
		if len(current) > 0 {
			prev := c.rows[current[len(current)-1]].At
			if r.At.Sub(prev) >= requestGroupGap || c.hasGap(prev, r.At) {
				groups.add(current, c.rows)
				current = current[:0]
			}
		}
		byScope[key] = append(current, i)
	}
	for _, group := range byScope {
		groups.add(group, c.rows)
	}
	return groups
}

func (c *selectionOutcomeCollector) groups(selections, fallbacks []Event, index proofIndex, details bool) *SelectionGroups {
	if len(selections)+len(fallbacks) == 0 {
		return nil
	}
	out := &SelectionGroups{GapSeconds: int(requestGroupGap / time.Second), Fallbacks: len(fallbacks), Limitations: []string{
		"proofs require matching acknowledged audit data; fallback winners supply no bytes to the original preference",
		"requests group adjacent receipts in each view by exact traffic scope until a 30s gap or archive gap",
		"each group has one vote per horizon; partial groups use observed windows only; these views overlap and do not measure causal gain",
	}}
	type bucket struct {
		applied, changed []int
		fallbacks        int
	}
	proofs := map[proofKey]*bucket{}
	get := func(k proofKey) *bucket {
		if proofs[k] == nil {
			proofs[k] = &bucket{}
		}
		return proofs[k]
	}
	var all, changed []int
	for i, e := range selections {
		all = append(all, i)
		rank := c.rows[i].RankChanged
		moved := rank != nil && *rank
		if moved {
			changed = append(changed, i)
		}
		if k, ok := index.match(e); ok {
			b := get(k)
			b.applied = append(b.applied, i)
			if moved {
				b.changed = append(b.changed, i)
			}
		} else {
			out.All.ByProof.Unmatched++
			if moved {
				out.RankChanged.ByProof.Unmatched++
			}
		}
	}
	for _, e := range fallbacks {
		if k, ok := index.match(e); ok {
			get(k).fallbacks++
		} else {
			out.UnmatchedFallbacks++
		}
	}
	out.All.Receipts, out.RankChanged.Receipts = len(all), len(changed)
	out.All.ByRequest, out.RankChanged.ByRequest = c.requests(all), c.requests(changed)
	for k, b := range proofs {
		out.All.ByProof.add(b.applied, c.rows)
		out.RankChanged.ByProof.add(b.changed, c.rows)
		if details {
			out.Proofs = append(out.Proofs, ProofSelections{ProofID: k.proof, Identity: k.id, Applied: len(b.applied), RankChanged: len(b.changed), Fallbacks: b.fallbacks, Requests: c.requests(b.applied), ChangedRequests: c.requests(b.changed)})
		}
	}
	if details {
		sort.Slice(out.Proofs, func(i, j int) bool {
			a, b := out.Proofs[i], out.Proofs[j]
			if a.RankChanged != b.RankChanged {
				return a.RankChanged > b.RankChanged
			}
			if a.ProofID != b.ProofID {
				return a.ProofID < b.ProofID
			}
			return decisionKey(a.Identity, 0, "") < decisionKey(b.Identity, 0, "")
		})
	}
	return out
}
