package smartobserve

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

type ReplayOptions struct {
	CompareCoverage bool
	Since           time.Time
	Until           time.Time
	Reconstruct     bool
	IncludeRows     bool
}

type ReplayRow struct {
	RewardDecision
	LookbackOnly         bool              `json:"lookback_only"`
	Snapshot             *DecisionManifest `json:"snapshot,omitempty"`
	CurrentRecomputed    float64           `json:"current_recomputed_points"`
	DecayFirst           float64           `json:"decay_first_points"`
	CurrentMultiplier    float64           `json:"current_multiplier"`
	DecayFirstMultiplier float64           `json:"decay_first_multiplier"`
	CurrentMatches       bool              `json:"current_matches_logged"`
	ComparablePeers      int               `json:"comparable_peers"`
	Selections           []Event           `json:"selection_receipts,omitempty"`
}

type ReplayResult struct {
	RepeatNativeHandoffs int                   `json:"repeat_native_handoffs,omitempty"`
	SelectionGroups      *SelectionGroups      `json:"selection_groups,omitempty"`
	PublishedCoverage    *PublishedCoverage    `json:"published_bandwidth_coverage,omitempty"`
	OrdinaryDials        map[string]*DialStats `json:"ordinary_dials,omitempty"`
	// Fallbacks have the actual exit's entry ID, which may be empty. Do not
	// require a join to its reward decision to expose the preferred proof.
	OrdinaryFallbacks []Event               `json:"ordinary_fallbacks,omitempty"`
	Exploration       map[string]*DialStats `json:"exploration,omitempty"`

	BandwidthCoverage        *BandwidthCoverage     `json:"bandwidth_coverage,omitempty"`
	RequestPolicyNative      map[string]int         `json:"request_policy_native_by_purpose,omitempty"`
	ObservedRankChangedAll   int                    `json:"observed_rank_changed_all"`
	LookbackDecisionsUsed    int                    `json:"lookback_decisions_used"`
	CompleteAuditSnapshots   int                    `json:"complete_audit_snapshots"`
	IncompleteAuditSnapshots int                    `json:"incomplete_audit_snapshots"`
	DecisionsWithoutManifest int                    `json:"decisions_without_manifest"`
	AuditSnapshots           []ReplaySnapshot       `json:"audit_snapshots,omitempty"`
	SkippedUncomparedEntries *int                   `json:"skipped_uncompared_entries"`
	SchemaVersion            int                    `json:"schema_version"`
	InputMode                string                 `json:"input_mode"`
	Since                    time.Time              `json:"since,omitzero"`
	Until                    time.Time              `json:"until,omitzero"`
	DecisionRecords          int                    `json:"decision_records"`
	CompleteDecisions        int                    `json:"complete_decisions"`
	IncompleteDecisions      int                    `json:"incomplete_decisions"`
	SelectedReceipts         int                    `json:"selected_receipts"`
	ReceiptsWithEvidence     int                    `json:"receipts_with_evidence"`
	MultiPeerDecisions       int                    `json:"multi_peer_decisions"`
	ChangedScores            int                    `json:"changed_scores"`
	ReconstructionMismatches int                    `json:"reconstruction_mismatches"`
	MaxScoreDifference       float64                `json:"max_score_difference"`
	ChangeReasons            map[string]int         `json:"change_reasons"`
	CurrentRankChanged       int                    `json:"observed_current_rank_changed"`
	CandidateWinnerChanges   *int                   `json:"candidate_winner_changes"`
	ArchiveGaps              int                    `json:"archive_gap_records"`
	TrafficParts             int                    `json:"traffic_parts"`
	SelectionOutcomes        SelectionOutcomeReport `json:"selection_outcomes"`
	RequestImpact            *RequestImpact         `json:"request_impact,omitempty"`
	Rows                     []ReplayRow            `json:"rows,omitempty"`
	Limitations              []string               `json:"limitations"`
}

// Score replay consumes the recorded comparison set at exactly its original
// snapshot clock. It does not select an exit, publish, or reopen a live store.
func replayPoints(d RewardDecision) (current, alternative float64, peers int) {
	if d.ScoringModel == bandwidthModel {
		if !d.InSnapshot || d.Bandwidth == nil {
			return 0, 0, 0
		}
		// The decay-first experiment only applies to four-transfer decisions.
		points := d.Bandwidth.points(d.EvidenceAt, d.At)
		return points, points, 0
	}
	raw := 1.0
	bestEffective := 1.0
	var at time.Time
	for _, c := range d.Comparisons {
		if !c.Comparable {
			continue
		}
		peers++
		low, high := min(c.OwnRates[0], c.OwnRates[1]), max(c.PeerRates[0], c.PeerRates[1])
		v := 0.0
		if low > high && high > 0 {
			v = (low - high) / (low + high)
		}
		if v < raw {
			raw, at = v, c.EvidenceAt
		}
		q := 0.0
		if v > 0 && !c.EvidenceAt.After(d.At) && d.At.Before(c.EvidenceAt.Add(smartexternal.Lifetime)) {
			q = v * math.Exp2(-d.At.Sub(c.EvidenceAt).Seconds()/smartexternal.HalfLife.Seconds())
		}
		bestEffective = min(bestEffective, q)
	}
	if peers == 0 {
		return 0, 0, 0
	}
	if raw > 0 && !at.After(d.At) && d.At.Before(at.Add(smartexternal.Lifetime)) {
		current = raw * math.Exp2(-d.At.Sub(at).Seconds()/smartexternal.HalfLife.Seconds())
	}
	return current, bestEffective, peers
}

func readReplayArchive(dir string, fn func(logarchive.Record, string) error) error {
	paths, err := filepath.Glob(filepath.Join(dir, "mihomo-*.jsonl"))
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	sort.Strings(paths)
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		reader := bufio.NewReader(f)
		var offset int64
		for {
			line, readErr := reader.ReadBytes('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				f.Close()
				return readErr
			}
			if len(line) == 0 {
				break
			}
			if line[len(line)-1] != '\n' {
				f.Close()
				return fmt.Errorf("incomplete offline archive tail: %s:%d", path, offset)
			}
			var record logarchive.Record
			if err := json.Unmarshal(line, &record); err != nil {
				f.Close()
				return fmt.Errorf("%s:%d: %w", path, offset, err)
			}
			if record.ReceivedAt.IsZero() {
				f.Close()
				return fmt.Errorf("archive lacks receipt time: %s:%d", path, offset)
			}
			if err := fn(record, fmt.Sprintf("%s:%d", path, offset)); err != nil {
				f.Close()
				return err
			}
			offset += int64(len(line))
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func ReplayRewards(dir, servicesDir string, options ReplayOptions) (ReplayResult, error) {
	return replayRewards(dir, servicesDir, options, nil)
}

func replayRewardsWithTraffic(dir, servicesDir string, options ReplayOptions, traffic []Event) (ReplayResult, error) {
	return replayRewards(dir, servicesDir, options, &traffic)
}

func replayRewards(dir, servicesDir string, options ReplayOptions, outcomeTraffic *[]Event) (ReplayResult, error) {
	out := ReplayResult{SchemaVersion: 1, InputMode: "recorded_snapshot_clock", Since: options.Since, Until: options.Until,
		ChangeReasons: map[string]int{}, Limitations: []string{
			"score differences are not actual native race winner changes or proof of application improvement",
			"candidate winner changes are unknown without complete native candidate weights and eligibility",
			"missing comparison parts and old receipts without decision evidence remain unknown",
			"input is an offline archive copy; this command writes no policy, controller, database or cursor"}}
	if options.CompareCoverage && (options.Reconstruct || options.Since.IsZero() || !options.Until.After(options.Since)) {
		return out, errors.New("coverage comparison requires recorded decisions, --since and a later --until")
	}
	readTraffic := options.Reconstruct || options.CompareCoverage
	if options.Reconstruct && (options.Since.IsZero() || options.Until.IsZero()) {
		return out, errors.New("reconstructed replay requires --since and --until to define its observation clock interval")
	}
	var decisions []DecisionRecord
	var windowParts []DecisionRecord
	var manifests []DecisionManifest
	var traffic []Event
	receipts := map[string][]Event{}
	var revocations []Event
	var applied []Event
	seenNative := map[string]bool{}
	var trials dialCollector
	ordinary := dialCollector{ordinary: true}
	var gaps []time.Time
	var archiveEnd time.Time
	inRange := func(at time.Time) bool {
		return (options.Since.IsZero() || !at.Before(options.Since)) && (options.Until.IsZero() || at.Before(options.Until))
	}
	inLookback := func(at time.Time) bool {
		return (options.Since.IsZero() || !at.Before(options.Since.Add(-smartexternal.Lifetime))) && (options.Until.IsZero() || at.Before(options.Until))
	}
	err := readReplayArchive(dir, func(record logarchive.Record, source string) error {
		if record.ReceivedAt.After(archiveEnd) {
			archiveEnd = record.ReceivedAt
		}
		if record.Kind == "gap" {
			gaps = append(gaps, record.ReceivedAt)
			if inRange(record.ReceivedAt) {
				out.ArchiveGaps++
			}
		}
		inputClock := readTraffic && record.ReceivedAt.Before(options.Until) && !record.ReceivedAt.Before(options.Since.Add(-smartexternal.Lifetime-logarchive.SweepInterval))
		if options.Reconstruct && !inputClock {
			return nil
		}
		if record.Kind != "log" {
			return nil
		}
		if !strings.Contains(record.Message, DecisionPrefix) && !strings.Contains(record.Message, DecisionManifestPrefix) && !strings.Contains(record.Message, ExternalRewardPrefix) &&
			!(inputClock && strings.Contains(record.Message, TrafficPrefix)) {
			return nil
		}
		e, err := Parse(record.Message, record.ReceivedAt, source, "")
		if err != nil {
			return err
		}
		if e == nil {
			return nil
		}
		if e.Decision != nil && !options.Reconstruct && inLookback(e.At) {
			decisions = append(decisions, *e.Decision)
			if inRange(e.At) {
				windowParts = append(windowParts, *e.Decision)
				out.DecisionRecords++
			}
		}
		if e.Manifest != nil && !options.Reconstruct && inLookback(e.At) {
			manifests = append(manifests, *e.Manifest)
		}
		// A native handoff is a ranking observation without a selected exit.
		// It cannot be joined to traffic or counted as an applied receipt.
		if e.Event == "external_reward_observed" && inRange(e.At) && !seenNative[e.ID] {
			if repeatNativeHandoff(*e) {
				seenNative[e.ID] = true
				out.RepeatNativeHandoffs++
			}
			if isRequestPolicyHandoff(*e) {
				seenNative[e.ID] = true
				if out.RequestPolicyNative == nil {
					out.RequestPolicyNative = map[string]int{}
				}
				out.RequestPolicyNative[e.ExternalReward.RequestPurpose]++
			}
		}
		if e.ExternalReward != nil && e.Event == "external_reward_selected" && inRange(e.At) {
			out.SelectedReceipts++
			trials.add(*e, false)
			ordinary.add(*e, true)
			key := decisionKey(smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}, e.ExternalReward.Revision, e.ExternalReward.EntryID)
			receipts[key] = append(receipts[key], *e)
			if c := e.ExternalReward.SelectionComparison; c != nil && c.RankChanged {
				out.ObservedRankChangedAll++
			}
			if isAppliedSelection(*e) {
				applied = append(applied, *e)
				if c := e.ExternalReward.SelectionComparison; c != nil && c.RankChanged {
					out.CurrentRankChanged++
				}
			}
		}
		if inputClock && e.Traffic != nil {
			traffic = append(traffic, *e)
			out.TrafficParts++
		}
		if readTraffic && e.Revocation != nil {
			revocations = append(revocations, *e)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	out.Exploration = trials.finish()
	out.OrdinaryDials = ordinary.finish()
	if options.IncludeRows {
		out.OrdinaryFallbacks = ordinary.fallbacks
	}
	selections := appliedSelectionReceipts(applied)
	outcomes := newSelectionOutcomeCollector(selections, len(applied)-len(selections), gaps, archiveEnd, options.Until)
	if readTraffic {
		outcomeTraffic = &traffic
	}
	if len(outcomes.byRuntime) != 0 {
		if outcomeTraffic != nil {
			for _, e := range *outcomeTraffic {
				outcomes.addTraffic(e)
			}
		} else if err := readReplayArchive(dir, func(record logarchive.Record, source string) error {
			if record.Kind != "log" || (!options.Until.IsZero() && !record.ReceivedAt.Before(options.Until)) || !strings.Contains(record.Message, TrafficPrefix) {
				return nil
			}
			e, err := Parse(record.Message, record.ReceivedAt, source, "")
			if err != nil {
				outcomes.report.UnreadableParts++
			} else if e != nil {
				outcomes.addTraffic(*e)
			}
			return nil
		}); err != nil {
			return out, err
		}
	}
	out.SelectionOutcomes = outcomes.finish(options.IncludeRows)
	summarizePreferredDelivery(out.OrdinaryDials, outcomes.rows)
	if options.Reconstruct {
		out.InputMode = "reconstructed_30s_receipt_clock"
		out.Limitations = append(out.Limitations,
			"reconstruction is an explicit what-if calculation; original publication clocks, committed input cuts and controller identities are not recoverable",
			"only parts received by each simulated tick are used; incomplete batches and future source windows stay excluded",
			"service mapping comes from the supplied observation directory and is not proven to equal historical mapping")
		resolver, err := loadServiceResolver(servicesDir)
		if err != nil {
			return out, err
		}
		var skipped int
		decisions, manifests, skipped = reconstructedDecisions(traffic, revocations, resolver, options)
		out.SkippedUncomparedEntries = &skipped
		out.DecisionRecords = len(decisions)
		windowParts = decisions
	}
	complete, _ := assembleDecisions(decisions)
	windowComplete, missing := assembleDecisions(windowParts)
	out.CompleteDecisions, out.IncompleteDecisions = len(windowComplete), missing
	coverage := replaySnapshotCoverage(manifests, decisions, complete)
	if !options.Reconstruct {
		out.PublishedCoverage = publishedCoverage(coverage, complete, options)
		out.SelectionGroups = outcomes.groups(selections, ordinary.fallbacks, publishedProofIndex(complete, coverage), options.IncludeRows)
	}
	if options.CompareCoverage {
		resolver, err := loadServiceResolver(servicesDir)
		if err != nil {
			return out, err
		}
		out.BandwidthCoverage, err = compareBandwidthCoverage(coverage, traffic, revocations, gaps, resolver, options)
		if err != nil {
			return out, err
		}
	}
	manifestByRevision := map[string]*DecisionManifest{}
	for i := range coverage {
		c := &coverage[i]
		manifestByRevision[decisionKey(c.Identity, c.Revision, "")] = &c.DecisionManifest
		if inRange(c.At) {
			if c.Complete {
				out.CompleteAuditSnapshots++
			} else {
				out.IncompleteAuditSnapshots++
			}
			if options.IncludeRows {
				out.AuditSnapshots = append(out.AuditSnapshots, *c)
			}
		}
	}
	for _, d := range complete {
		var selected []Event
		if !options.Reconstruct && d.InSnapshot {
			for _, e := range receipts[decisionKey(d.Identity, d.Revision, d.EntryID)] {
				if !d.At.After(e.At) {
					selected = append(selected, e)
				}
			}
		}
		out.ReceiptsWithEvidence += len(selected)
		lookback := !inRange(d.At)
		if lookback && len(selected) == 0 {
			continue
		}
		if lookback {
			out.LookbackDecisionsUsed++
		}
		current, alternative, peers := replayPoints(d)
		row := ReplayRow{RewardDecision: d, CurrentRecomputed: current, DecayFirst: alternative,
			CurrentMultiplier: 1 + current, DecayFirstMultiplier: 1 + alternative, CurrentMatches: current == d.Points, ComparablePeers: peers,
			LookbackOnly: lookback, Selections: selected, Snapshot: manifestByRevision[decisionKey(d.Identity, d.Revision, "")]}
		if lookback {
			if options.IncludeRows {
				out.Rows = append(out.Rows, row)
			}
			continue
		}
		if row.Snapshot == nil {
			out.DecisionsWithoutManifest++
		}
		if !row.CurrentMatches {
			out.ReconstructionMismatches++
		}
		if peers >= 2 {
			out.MultiPeerDecisions++
		}
		if current != alternative {
			out.ChangedScores++
		}
		out.MaxScoreDifference = max(out.MaxScoreDifference, math.Abs(current-alternative))
		for _, reason := range d.Change.Reasons {
			out.ChangeReasons[reason]++
		}
		if options.IncludeRows {
			out.Rows = append(out.Rows, row)
		}
	}
	out.RequestImpact = replayRequestImpact(selections, outcomes.rows)
	return out, nil
}

func reconstructedDecisions(events, revocationEvents []Event, resolver serviceResolver, options ReplayOptions) ([]DecisionRecord, []DecisionManifest, int) {
	sort.SliceStable(events, func(i, j int) bool { return events[i].ReceivedAt.Before(events[j].ReceivedAt) })
	sort.SliceStable(revocationEvents, func(i, j int) bool { return revocationEvents[i].ReceivedAt.Before(revocationEvents[j].ReceivedAt) })
	batches := map[string]map[uint64]Event{}
	histories := map[smartexternal.Identity]*decisionHistory{}
	revisions := map[smartexternal.Identity]uint64{}
	index, revIndex := 0, 0
	var revs []Event
	var out []DecisionRecord
	var manifests []DecisionManifest
	skipped := 0
	for tick := options.Since.UTC(); tick.Before(options.Until); tick = tick.Add(logarchive.SweepInterval) {
		for index < len(events) && !events[index].ReceivedAt.After(tick) {
			e := events[index]
			key := trafficBatchKey(e)
			if batches[key] == nil {
				batches[key] = map[uint64]Event{}
			}
			batches[key][e.Traffic.PartIndex] = e
			index++
		}
		for revIndex < len(revocationEvents) && !revocationEvents[revIndex].ReceivedAt.After(tick) {
			revs = append(revs, revocationEvents[revIndex])
			revIndex++
		}
		profiles := map[string][]Event{}
		cutoff := tick.Add(-smartexternal.Lifetime - logarchive.SweepInterval)
		for key, parts := range batches {
			var batch []Event
			recent := false
			for _, e := range parts {
				batch = append(batch, e)
				for _, w := range e.Traffic.Windows {
					if !w.At.Before(cutoff) {
						recent = true
					}
				}
			}
			if !recent {
				delete(batches, key)
				continue
			}
			sort.Slice(batch, func(i, j int) bool { return batch[i].Traffic.PartIndex < batch[j].Traffic.PartIndex })
			profiles[key] = batch
		}
		withdrawals := map[smartexternal.Identity][]smartexternal.Revocation{}
		latest := map[string]Event{}
		kept := revs[:0]
		for _, e := range revs {
			if e.Revocation.At.Before(tick.Add(-smartexternal.Lifetime)) {
				continue
			}
			kept = append(kept, e)
			if e.Revocation.At.After(tick) || e.At.After(tick) {
				continue
			}
			id := smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}
			key := indexTime(e.Revocation.At) + "/" + revocationKey(id, *e.Revocation)
			if prior, ok := latest[key]; !ok || !e.At.Before(prior.At) {
				latest[key] = e
			}
		}
		revs = kept
		for _, e := range latest {
			id := smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}
			withdrawals[id] = append(withdrawals[id], *e.Revocation)
		}
		advice := buildAdvice(profiles, resolver, tick, withdrawals)
		identities := map[smartexternal.Identity]bool{}
		for _, row := range advice.RelativeRows {
			identities[row.Identity] = true
		}
		for id := range histories {
			identities[id] = true
		}
		for id := range identities {
			if histories[id] == nil {
				histories[id] = &decisionHistory{}
			}
			snapshot := advice.RelativeSnapshot(id, revisions[id])
			records := histories[id].record(advice, snapshot)
			out = append(out, records...)
			manifests = append(manifests, makeDecisionManifest(advice, snapshot, records, nil, "reconstructed_receipt_clock"))
			skipped += histories[id].withoutComparisons
			revisions[id]++
		}
	}
	return out, manifests, skipped
}
