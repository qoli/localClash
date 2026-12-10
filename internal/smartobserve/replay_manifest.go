package smartobserve

import (
	"reflect"
	"sort"
	"strconv"
)

type ReplaySnapshot struct {
	DecisionManifest
	SeenParts             int  `json:"seen_parts"`
	SeenCompleteDecisions int  `json:"seen_complete_decisions"`
	Complete              bool `json:"complete"`
	ManifestConflict      bool `json:"manifest_conflict"`
}

func replaySnapshotCoverage(manifests []DecisionManifest, parts []DecisionRecord, complete []RewardDecision) []ReplaySnapshot {
	rows := map[string]*ReplaySnapshot{}
	for _, m := range manifests {
		key := decisionKey(m.Identity, m.Revision, "")
		if old := rows[key]; old != nil {
			if !reflect.DeepEqual(old.DecisionManifest, m) {
				old.ManifestConflict = true
			}
			continue
		}
		rows[key] = &ReplaySnapshot{DecisionManifest: m}
	}
	seen := map[string]map[string]bool{}
	for _, r := range parts {
		key := decisionKey(r.Identity, r.Revision, "")
		if seen[key] == nil {
			seen[key] = map[string]bool{}
		}
		seen[key][r.DecisionID+"/"+strconv.Itoa(r.PartIndex)] = true
	}
	ids := map[string][]string{}
	current := map[string]int{}
	for _, d := range complete {
		key := decisionKey(d.Identity, d.Revision, "")
		ids[key] = append(ids[key], d.DecisionID)
		if d.InSnapshot {
			current[key]++
		}
	}
	var out []ReplaySnapshot
	for key, r := range rows {
		list := append([]string{}, ids[key]...)
		sort.Strings(list)
		r.SeenParts, r.SeenCompleteDecisions = len(seen[key]), len(list)
		r.Complete = !r.ManifestConflict && r.ExpectedParts == r.SeenParts && r.ExpectedDecisions == len(list) &&
			r.DecisionIDsSHA256 == digest(list) && r.InSnapshotDecisions == current[key]
		if r.RelativeAuditApplicable {
			r.Complete = r.Complete && r.IntentionallySkippedCurrentNeutral != nil && r.UnexplainedCurrentEntries != nil &&
				*r.UnexplainedCurrentEntries == 0 && r.AcceptedEntries == r.InSnapshotDecisions+*r.IntentionallySkippedCurrentNeutral
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return decisionKey(out[i].Identity, out[i].Revision, "") < decisionKey(out[j].Identity, out[j].Revision, "")
	})
	return out
}
