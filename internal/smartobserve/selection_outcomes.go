package smartobserve

import (
	"math"
	"net/netip"
	"slices"
	"sort"
	"time"

	"localclash/internal/smartexternal"
)

var selectionHorizonSeconds = [...]int{30, 60}

type SelectionOutcomeReport struct {
	AppliedReceipts      int                       `json:"applied_receipts"`
	DuplicateReceipts    int                       `json:"duplicate_receipts"`
	ReceiptsWithoutScope int                       `json:"receipts_without_scope"`
	IncompleteBatches    int                       `json:"incomplete_or_conflicting_batches"`
	UnreadableParts      int                       `json:"unreadable_traffic_parts"`
	Horizons             []SelectionOutcomeHorizon `json:"horizons"`
	Rows                 []SelectionOutcomeRow     `json:"rows,omitempty"`
	Limitations          []string                  `json:"limitations"`
}

type SelectionOutcomeHorizon struct {
	Seconds       int                    `json:"seconds"`
	RankChanged   SelectionOutcomeTotals `json:"rank_changed"`
	RankUnchanged SelectionOutcomeTotals `json:"rank_unchanged"`
	RankUnknown   SelectionOutcomeTotals `json:"rank_unknown"`
}

type SelectionOutcomeTotals struct {
	PositiveShare *float64 `json:"positive_share_of_observed,omitempty"`
	Receipts      int      `json:"receipts"`
	Positive      int      `json:"positive_download"`
	Zero          int      `json:"zero_download"`
	Unknown       int      `json:"unknown_download"`
	Superseded    int      `json:"superseded"`
	EndTruncated  int      `json:"end_truncated"`
	ArchiveGap    int      `json:"archive_gap"`
	WindowCount   int      `json:"observed_windows"`
	DownloadBytes *uint64  `json:"observed_download_bytes"`
	UploadBytes   *uint64  `json:"observed_upload_bytes"`
}

type SelectionOutcomeRow struct {
	ReceiptID   string                   `json:"receipt_id"`
	At          time.Time                `json:"at"`
	Identity    smartexternal.Identity   `json:"identity"`
	SourceIP    string                   `json:"source_ip,omitempty"`
	Destination string                   `json:"destination,omitempty"`
	Network     string                   `json:"network,omitempty"`
	Chains      []string                 `json:"chains,omitempty"`
	RankChanged *bool                    `json:"rank_changed"`
	Horizons    []SelectionOutcomeWindow `json:"horizons"`
}

type SelectionOutcomeWindow struct {
	Seconds       int     `json:"seconds"`
	WindowCount   int     `json:"observed_windows"`
	DownloadBytes *uint64 `json:"observed_download_bytes"`
	UploadBytes   *uint64 `json:"observed_upload_bytes"`
	Superseded    bool    `json:"superseded"`
	EndTruncated  bool    `json:"end_truncated"`
	ArchiveGap    bool    `json:"archive_gap"`
}

func isAppliedSelection(e Event) bool {
	r := e.ExternalReward
	return e.Event == "external_reward_selected" && r != nil && r.Applied && r.WinnerRecheck == "relative_advantage" &&
		(r.SelectionComparison == nil || !r.SelectionComparison.Trial)
}

func appliedSelectionReceipts(events []Event) []Event {
	seen := make(map[string]Event, len(events))
	for _, e := range events {
		if !isAppliedSelection(e) {
			continue
		}
		// The parsed event digest is also used by the live store. Include its
		// omitted scope fields here when establishing distinct offline receipts.
		key := digest([]string{e.ID, e.CoreVersion, e.Network})
		if old, ok := seen[key]; !ok || e.ReceivedAt.Before(old.ReceivedAt) {
			seen[key] = e
		}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := seen[keys[i]], seen[keys[j]]
		if !a.At.Equal(b.At) {
			return a.At.Before(b.At)
		}
		return keys[i] < keys[j]
	})
	out := make([]Event, 0, len(keys))
	for _, key := range keys {
		out = append(out, seen[key])
	}
	return out
}

type selectionScope struct {
	identity smartexternal.Identity
	source   netip.Addr
	host     string
	network  string
	chainKey string
}

func selectionScopeKey(identity smartexternal.Identity, source, host, network string, chains []string) (selectionScope, bool) {
	addr, err := netip.ParseAddr(source)
	if err != nil || addr.Zone() != "" || identity.CoreVersion == "" || identity.RuntimeID == "" || identity.ConfigurationID == "" ||
		host == "" || (network != "tcp" && network != "udp") || len(chains) == 0 || slices.Contains(chains, "") {
		return selectionScope{}, false
	}
	return selectionScope{identity, addr.Unmap(), host, network, digest(chains)}, true
}

type selectionTrafficRuntime struct{ version, id string }

// One manager batch can include connections from several configurations.
// Configuration is part of the traffic scope, not the batch identity.
type selectionTrafficBatchKey struct {
	runtime  selectionTrafficRuntime
	sequence uint64
}

type selectionTrafficClock struct {
	start, end time.Time
	duration   string
}

type scopedSelectionTraffic struct {
	scope selectionScope
	win   TrafficWindow
}

type selectionTrafficBatch struct {
	at      time.Time
	count   uint64
	parts   map[uint64]string
	clocks  map[uint64]selectionTrafficClock
	windows []scopedSelectionTraffic
	invalid bool
}

type selectionWindowRange struct{ first, last time.Time }

type selectionOutcomeCollector struct {
	report      SelectionOutcomeReport
	rows        []SelectionOutcomeRow
	byScope     map[selectionScope][]int
	byRuntime   map[selectionTrafficRuntime]time.Time
	batches     map[selectionTrafficBatchKey]*selectionTrafficBatch
	scopeRanges map[selectionScope]selectionWindowRange
	gaps        []time.Time
	end         time.Time
	until       time.Time
}

func newSelectionOutcomeCollector(receipts []Event, duplicates int, gaps []time.Time, archiveEnd, until time.Time) *selectionOutcomeCollector {
	c := &selectionOutcomeCollector{
		byScope: map[selectionScope][]int{}, byRuntime: map[selectionTrafficRuntime]time.Time{},
		batches: map[selectionTrafficBatchKey]*selectionTrafficBatch{}, scopeRanges: map[selectionScope]selectionWindowRange{},
		gaps: slices.Clone(gaps), end: archiveEnd, until: until,
	}
	if !until.IsZero() && (c.end.IsZero() || until.Before(c.end)) {
		c.end = until
	}
	slices.SortFunc(c.gaps, time.Time.Compare)
	c.report = SelectionOutcomeReport{AppliedReceipts: len(receipts), DuplicateReceipts: duplicates, Limitations: []string{
		"traffic totals cover all observed flows with the same runtime, configuration, core, source, destination, protocol and exact chain",
		"each horizon counts complete sample intervals near one second and stops at the next applied selection in the same scope or the archive cutoff",
		"null totals indicate unknown delivery; zero totals come from observed windows",
		"pre-dial rank and scope-level delivery leave the native winner and causal application improvement unknown",
	}}
	for _, seconds := range selectionHorizonSeconds {
		c.report.Horizons = append(c.report.Horizons, SelectionOutcomeHorizon{Seconds: seconds})
	}
	for i, e := range receipts {
		r := e.ExternalReward
		id := smartexternal.Identity{CoreVersion: e.CoreVersion, RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID}
		row := SelectionOutcomeRow{ReceiptID: e.ID, At: e.At, Identity: id, SourceIP: e.SourceIP, Destination: e.Destination, Network: e.Network, Chains: r.Chains}
		if r.SelectionComparison != nil {
			row.RankChanged = &r.SelectionComparison.RankChanged
		}
		for _, seconds := range selectionHorizonSeconds {
			row.Horizons = append(row.Horizons, SelectionOutcomeWindow{Seconds: seconds, EndTruncated: c.end.Before(row.At.Add(time.Duration(seconds) * time.Second))})
		}
		c.rows = append(c.rows, row)
		k, ok := selectionScopeKey(id, e.SourceIP, e.Destination, e.Network, r.Chains)
		if !ok {
			c.report.ReceiptsWithoutScope++
			continue
		}
		c.byScope[k] = append(c.byScope[k], i)
		runtime := selectionTrafficRuntime{id.CoreVersion, id.RuntimeID}
		if first, ok := c.byRuntime[runtime]; !ok || e.At.Before(first) {
			c.byRuntime[runtime] = e.At
		}
		span, ok := c.scopeRanges[k]
		if !ok {
			span.first = e.At
		}
		span.last = e.At.Add(time.Duration(selectionHorizonSeconds[len(selectionHorizonSeconds)-1]) * time.Second)
		c.scopeRanges[k] = span
	}
	return c
}

func (c *selectionOutcomeCollector) addTraffic(e Event) {
	t := e.Traffic
	if t == nil || (!c.until.IsZero() && !e.ReceivedAt.Before(c.until)) {
		return
	}
	runtime := selectionTrafficRuntime{e.CoreVersion, t.RuntimeID}
	first, wanted := c.byRuntime[runtime]
	if !wanted || !e.At.After(first) {
		return
	}
	key := selectionTrafficBatchKey{runtime, t.BatchSequence}
	b := c.batches[key]
	if b == nil {
		b = &selectionTrafficBatch{at: e.At, count: t.PartCount, parts: map[uint64]string{}, clocks: map[uint64]selectionTrafficClock{}}
		c.batches[key] = b
	}
	if b.count != t.PartCount || t.PartIndex >= b.count || !e.At.Equal(b.at) {
		b.invalid = true
	}
	fingerprint := shadowEventFingerprint(e)
	if old, duplicate := b.parts[t.PartIndex]; duplicate {
		b.invalid = b.invalid || old != fingerprint
		return
	}
	b.parts[t.PartIndex] = fingerprint
	id := smartexternal.Identity{CoreVersion: e.CoreVersion, RuntimeID: t.RuntimeID, ConfigurationID: t.ConfigurationID}
	k, _ := selectionScopeKey(id, e.SourceIP, e.Destination, e.Network, t.Chains)
	span, interested := c.scopeRanges[k]
	for _, w := range t.Windows {
		clock := selectionTrafficClock{w.Start.UTC(), w.At.UTC(), w.Duration}
		if old, ok := b.clocks[w.Sequence]; (ok && old != clock) || w.At.After(e.At) || !w.At.After(w.Start) {
			b.invalid = true
		}
		b.clocks[w.Sequence] = clock
		if interested && w.At.After(span.first) && w.Start.Before(span.last) {
			b.windows = append(b.windows, scopedSelectionTraffic{k, w})
		}
	}
}

func (c *selectionOutcomeCollector) hasGap(from, through time.Time) bool {
	i := sort.Search(len(c.gaps), func(i int) bool { return !c.gaps[i].Before(from) })
	return i < len(c.gaps) && c.gaps[i].Before(through)
}

func isSelectionTrafficWindow(w TrafficWindow) bool {
	duration, wall := bandwidthTickDuration(w), w.At.Sub(w.Start)
	return duration >= 900*time.Millisecond && duration <= 1100*time.Millisecond &&
		wall >= 900*time.Millisecond && wall <= 1100*time.Millisecond
}

func (c *selectionOutcomeCollector) windowsByScope() map[selectionScope][]TrafficWindow {
	type cell struct {
		TrafficWindow
		conflict bool
	}
	bySequence := map[selectionScope]map[uint64]cell{}
	for _, b := range c.batches {
		if b.invalid || uint64(len(b.parts)) != b.count {
			c.report.IncompleteBatches++
			continue
		}
		for _, candidate := range b.windows {
			w := candidate.win
			if !isSelectionTrafficWindow(w) || c.hasGap(w.Start, w.At) {
				continue
			}
			w.Start, w.At = w.Start.UTC(), w.At.UTC()
			if bySequence[candidate.scope] == nil {
				bySequence[candidate.scope] = map[uint64]cell{}
			}
			cells := bySequence[candidate.scope]
			if old, exists := cells[w.Sequence]; exists {
				cells[w.Sequence] = cell{w, old.conflict || old.TrafficWindow != w}
			} else {
				cells[w.Sequence] = cell{TrafficWindow: w}
			}
		}
	}
	out := map[selectionScope][]TrafficWindow{}
	for k, cells := range bySequence {
		windows := make([]TrafficWindow, 0, len(cells))
		for _, cell := range cells {
			if !cell.conflict {
				windows = append(windows, cell.TrafficWindow)
			}
		}
		sort.Slice(windows, func(i, j int) bool { return windows[i].Start.Before(windows[j].Start) })
		out[k] = nonoverlappingSelectionWindows(windows)
	}
	return out
}

func nonoverlappingSelectionWindows(windows []TrafficWindow) []TrafficWindow {
	var out []TrafficWindow
	for i := 0; i < len(windows); {
		j, end := i+1, windows[i].At
		for j < len(windows) && windows[j].Start.Before(end) {
			if windows[j].At.After(end) {
				end = windows[j].At
			}
			j++
		}
		if j == i+1 {
			out = append(out, windows[i])
		}
		i = j
	}
	return out
}

func (c *selectionOutcomeCollector) finish(includeRows bool) SelectionOutcomeReport {
	windows := c.windowsByScope()
	for key, ix := range c.byScope {
		for j, i := range ix {
			row := &c.rows[i]
			for h := range row.Horizons {
				w := &row.Horizons[h]
				end := row.At.Add(time.Duration(w.Seconds) * time.Second)
				if w.EndTruncated {
					end = c.end
				}
				if j+1 < len(ix) && c.rows[ix[j+1]].At.Before(end) {
					end, w.Superseded = c.rows[ix[j+1]].At, true
				}
				// Distinct receipts at the same scope and instant have no
				// ordering evidence. Withhold their shared intervals.
				if j > 0 && c.rows[ix[j-1]].At.Equal(row.At) {
					end, w.Superseded = row.At, true
				}
				w.ArchiveGap = c.hasGap(row.At, end)
				w.addWindows(windows[key], row.At, end)
			}
		}
	}
	for _, row := range c.rows {
		for i, w := range row.Horizons {
			summary := &c.report.Horizons[i]
			totals := &summary.RankUnknown
			if row.RankChanged != nil {
				totals = &summary.RankUnchanged
				if *row.RankChanged {
					totals = &summary.RankChanged
				}
			}
			totals.add(w)
		}
	}
	if includeRows {
		c.report.Rows = c.rows
	}
	return c.report
}

func (w *SelectionOutcomeWindow) addWindows(windows []TrafficWindow, since, until time.Time) {
	first := sort.Search(len(windows), func(i int) bool { return !windows[i].Start.Before(since) })
	for _, window := range windows[first:] {
		if window.At.After(until) {
			break
		}
		w.WindowCount++
		addSelectionBytes(&w.DownloadBytes, uint64(window.Download))
		addSelectionBytes(&w.UploadBytes, uint64(window.Upload))
	}
}

func (t *SelectionOutcomeTotals) add(w SelectionOutcomeWindow) {
	t.Receipts++
	t.WindowCount += w.WindowCount
	if w.Superseded {
		t.Superseded++
	}
	if w.EndTruncated {
		t.EndTruncated++
	}
	if w.ArchiveGap {
		t.ArchiveGap++
	}
	switch {
	case w.DownloadBytes == nil:
		t.Unknown++
	case *w.DownloadBytes == 0:
		t.Zero++
	default:
		t.Positive++
	}
	if w.DownloadBytes != nil {
		if t.PositiveShare == nil {
			t.PositiveShare = new(float64)
		}
		*t.PositiveShare = float64(t.Positive) / float64(t.Positive+t.Zero)
		addSelectionBytes(&t.DownloadBytes, *w.DownloadBytes)
		addSelectionBytes(&t.UploadBytes, *w.UploadBytes)
	}
}

func addSelectionBytes(total **uint64, n uint64) {
	if *total == nil {
		*total = new(uint64)
	}
	**total += min(n, math.MaxUint64-**total)
}
