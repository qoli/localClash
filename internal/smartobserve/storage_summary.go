package smartobserve

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// MinuteSummary is historical evidence, never an input to AdviceEngine. Bins
// are whole source-time minutes; partial-minute filters do not imply precision
// that the retained data no longer has. Counts are observations, not attempts.
type MinuteSummary struct {
	Minute             time.Time         `json:"minute"`
	RuntimeID          string            `json:"runtime_id,omitempty"`
	ConfigurationID    string            `json:"configuration_id,omitempty"`
	CoreVersion        string            `json:"core_version,omitempty"`
	SourceIP           string            `json:"source_ip,omitempty"`
	Service            string            `json:"service,omitempty"`
	ServiceBasis       string            `json:"service_basis,omitempty"`
	ServiceMapSHA256   string            `json:"service_map_sha256,omitempty"`
	Network            string            `json:"network,omitempty"`
	Chains             []string          `json:"chains,omitempty"`
	Group              string            `json:"group,omitempty"`
	Node               string            `json:"node,omitempty"`
	Target             string            `json:"target,omitempty"`
	Reason             string            `json:"reason,omitempty"`
	EventCounts        map[string]uint64 `json:"event_counts,omitempty"`
	Windows            uint64            `json:"sample_windows,omitempty"`
	Upload             int64             `json:"upload"`
	Download           int64             `json:"download"`
	ObservedDuration   string            `json:"observed_duration,omitempty"`
	NoDownloadDuration string            `json:"no_download_duration,omitempty"`
	PeakDownloadRate   float64           `json:"peak_download_bytes_per_second"`
	PeakAt             time.Time         `json:"peak_at,omitzero"`
	FirstEvidence      *Event            `json:"first_evidence,omitempty"`
	LastEvidence       *Event            `json:"last_evidence,omitempty"`
}

type rollupFile struct {
	SchemaVersion int             `json:"schema_version"`
	SegmentMinute time.Time       `json:"segment_minute"`
	Rows          []MinuteSummary `json:"rows"`
	TrafficGaps   []TrafficGap    `json:"traffic_gaps,omitempty"`
}

type summarySegment struct {
	File  string    `json:"file"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func foldSegments(dir, root string, catalog *store, segments []detailSegment, now time.Time) error {
	if len(segments) == 0 {
		return nil
	}
	minute := segments[0].Minute
	latest := segments[0].Latest
	for _, seg := range segments {
		if seg.Latest.After(latest) {
			latest = seg.Latest
		}
	}
	if !latest.After(now.Add(-SummaryWindow)) {
		return nil
	}
	resolver, err := loadServiceResolver(dir)
	if err != nil {
		return err
	}
	view := &store{managed: catalog.managed}
	var closers []*bolt.DB
	defer func() {
		for _, db := range closers {
			db.Close()
		}
	}()
	defer func() {
		for _, child := range view.children {
			child.tx.Rollback()
		}
	}()
	for _, seg := range segments {
		db, err := bolt.Open(filepath.Join(root, "details", seg.File), 0600, &bolt.Options{ReadOnly: true})
		if err != nil {
			return err
		}
		closers = append(closers, db)
		tx, err := db.Begin(false)
		if err != nil {
			return err
		}
		name := seg.File
		view.children = append(view.children, &store{tx: tx, live: func(id string) bool { return string(catalog.tx.Bucket(managedIDs).Get([]byte(id))) == name }})
	}
	rollup := rollupFile{SchemaVersion: 1, SegmentMinute: minute}
	rows := map[string]*MinuteSummary{}
	if err := view.visit(time.Time{}, time.Time{}, func(e Event) error {
		if e.Traffic != nil {
			return nil
		}
		reason := e.Reason
		if e.Event == "gap" || e.Event == "stream_state" {
			reason = strings.SplitN(strings.SplitN(reason, ";", 2)[0], ":", 2)[0]
		}
		key := digest([]any{e.At.Truncate(time.Minute), e.RuntimeID, e.ConfigurationID, e.CoreVersion, e.SourceIP, e.Group, e.Node, e.Target, e.Network, e.Event, reason})
		r := rows[key]
		if r == nil {
			r = &MinuteSummary{Minute: e.At.UTC().Truncate(time.Minute), RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion, SourceIP: e.SourceIP, Network: e.Network, Group: e.Group, Node: e.Node, Target: e.Target, Reason: reason, EventCounts: map[string]uint64{}}
			rows[key] = r
		}
		r.EventCounts[e.Event]++
		// Repeated routine windows and raw rotations need counts, not another
		// copy of each full flow. Signals/selection receipts retain examples.
		if (e.Decision != nil || e.Manifest != nil || e.Event == "throughput_signal" || e.Event == "no_reply" || e.Event == "cooldown" || strings.HasPrefix(e.Event, "external_reward_") || e.Event == "gap") && !strings.HasPrefix(reason, "capacity_evicted_segments") {
			copy := e
			if r.FirstEvidence == nil || e.At.Before(r.FirstEvidence.At) {
				r.FirstEvidence = &copy
			}
			if r.LastEvidence == nil || e.At.After(r.LastEvidence.At) {
				r.LastEvidence = &copy
			}
		}
		return nil
	}); err != nil {
		return err
	}
	type cell struct {
		e              Event
		w              TrafficWindow
		service, basis string
	}
	cells := map[string]*cell{}
	if err := view.visitTraffic(time.Time{}, time.Time{}, func(events []Event) error {
		if len(events) == 0 {
			return nil
		}
		if !completeRewardBatch(events) {
			t := events[0].Traffic
			rollup.TrafficGaps = append(rollup.TrafficGaps, TrafficGap{RuntimeID: t.RuntimeID, BatchSequence: t.BatchSequence, Reason: "incomplete_or_inconsistent_batch", Expected: t.PartCount, Observed: uint64(len(events))})
			return nil
		}
		for _, e := range events {
			service, basis := resolver.resolve(e.Destination)
			if e.SourceIP == "" || service == "" {
				rollup.TrafficGaps = append(rollup.TrafficGaps, TrafficGap{RuntimeID: e.Traffic.RuntimeID, BatchSequence: e.Traffic.BatchSequence, Reason: "unattributed_part"})
				continue
			}
			for _, w := range e.Traffic.Windows {
				key := digest([]any{e.Traffic.RuntimeID, e.Traffic.ConfigurationID, e.CoreVersion, e.SourceIP, service, e.Network, e.Traffic.Chains, w.Sequence})
				if old := cells[key]; old != nil {
					old.w.Download += w.Download
					old.w.Upload += w.Upload
				} else {
					cells[key] = &cell{e: e, w: w, service: service, basis: basis}
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, c := range cells {
		e, w := c.e, c.w
		key := digest([]any{w.At.UTC().Truncate(time.Minute), e.Traffic.RuntimeID, e.Traffic.ConfigurationID, e.CoreVersion, e.SourceIP, c.service, resolver.hash, e.Network, e.Traffic.Chains})
		r := rows[key]
		if r == nil {
			r = &MinuteSummary{Minute: w.At.UTC().Truncate(time.Minute), RuntimeID: e.Traffic.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID, CoreVersion: e.CoreVersion, SourceIP: e.SourceIP, Service: c.service, ServiceBasis: c.basis, ServiceMapSHA256: resolver.hash, Network: e.Network, Chains: e.Traffic.Chains}
			rows[key] = r
		}
		d, _ := time.ParseDuration(w.Duration)
		elapsed, _ := time.ParseDuration(r.ObservedDuration)
		quiet, _ := time.ParseDuration(r.NoDownloadDuration)
		r.Windows++
		r.Upload += w.Upload
		r.Download += w.Download
		r.ObservedDuration = (elapsed + d).String()
		if w.Download == 0 {
			quiet += d
		}
		r.NoDownloadDuration = quiet.String()
		rate := float64(w.Download) / d.Seconds()
		if r.PeakAt.IsZero() || rate > r.PeakDownloadRate || rate == r.PeakDownloadRate && w.At.After(r.PeakAt) {
			r.PeakDownloadRate, r.PeakAt = rate, w.At
		}
	}
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		rollup.Rows = append(rollup.Rows, *rows[key])
	}
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(writer).Encode(rollup); err != nil {
		writer.Close()
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	summaryDir := filepath.Join(root, "summaries")
	hourDir := filepath.Join(summaryDir, minute.Format("20060102T15Z"))
	if err := os.MkdirAll(hourDir, 0700); err != nil {
		return err
	}
	path := filepath.Join(hourDir, minute.Format("20060102T1504Z")+".json.gz")
	used, err := storageBytes(summaryDir)
	if err != nil {
		return err
	}
	// Atomic replacement's temporary file is part of this reservation too.
	reserved := storageCharge(int64(compressed.Len()))
	if used+reserved > catalog.managed.policy.SummaryBudget() {
		return capacityError(fmt.Sprintf("observation summary capacity exhausted; source detail was preserved (used %d bytes, new file reservation %d bytes, budget %d bytes)", used, reserved, catalog.managed.policy.SummaryBudget()))
	}
	if err := writeStorageBytes(path, compressed.Bytes()); err != nil {
		return err
	}
	segment := summarySegment{}
	segment.File, err = filepath.Rel(root, path)
	if err != nil {
		return err
	}
	for _, row := range rollup.Rows {
		if segment.Start.IsZero() || row.Minute.Before(segment.Start) {
			segment.Start = row.Minute
		}
		if row.Minute.Add(time.Minute).After(segment.End) {
			segment.End = row.Minute.Add(time.Minute)
		}
	}
	if segment.Start.IsZero() {
		segment.Start, segment.End = minute, minute.Add(time.Minute)
	}
	encoded, _ := json.Marshal(segment)
	return catalog.tx.Bucket(summaryBucket).Put([]byte(segment.File), encoded)
}

func queryMinuteSummaries(s *store, dir string, f Filter, now time.Time, result *Result) error {
	if _, err := os.Stat(filepath.Join(dir, "storage-layout.json")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if s.managed == nil {
		return nil
	}
	if s.tx.Bucket(summaryBucket) == nil {
		return errors.New("observation storage lacks summary catalog")
	}
	err := s.tx.Bucket(summaryBucket).ForEach(func(_, data []byte) error {
		var seg summarySegment
		if err := json.Unmarshal(data, &seg); err != nil {
			return err
		}
		if !seg.End.After(now.Add(-SummaryWindow)) || !f.Since.IsZero() && !seg.End.After(f.Since) || !f.Until.IsZero() && !seg.Start.Before(f.Until) {
			return nil
		}
		path := filepath.Join(dir, "bounded", seg.File)
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		reader, err := gzip.NewReader(file)
		if err != nil {
			file.Close()
			return err
		}
		var rollup rollupFile
		err = json.NewDecoder(reader).Decode(&rollup)
		err = errors.Join(err, reader.Close(), file.Close())
		if err != nil {
			return fmt.Errorf("read minute summary: %w", err)
		}
		if rollup.SchemaVersion != 1 {
			return errors.New("unsupported observation summary schema")
		}
		for _, r := range rollup.Rows {
			if r.Minute.Before(now.Add(-SummaryWindow).Truncate(time.Minute)) || !f.Since.IsZero() && !r.Minute.Add(time.Minute).After(f.Since) || !f.Until.IsZero() && !r.Minute.Before(f.Until) {
				continue
			}
			contains := func(v string) bool {
				for _, chain := range r.Chains {
					if v == chain {
						return true
					}
				}
				return false
			}
			if f.SourceIP != "" && f.SourceIP != r.SourceIP || f.Service != "" && f.Service != r.Service || f.Network != "" && f.Network != r.Network || f.CoreVersion != "" && f.CoreVersion != r.CoreVersion || f.Group != "" && f.Group != r.Group && !contains(f.Group) || f.Node != "" && f.Node != r.Node && !contains(f.Node) || f.Target != "" && f.Target != r.Target {
				continue
			}
			result.MinuteSummaries = append(result.MinuteSummaries, r)
		}
		result.SummaryTrafficGaps = append(result.SummaryTrafficGaps, rollup.TrafficGaps...)
		return nil
	})
	if err != nil {
		return err
	}
	result.Limitations = append(result.Limitations, "historical minute_summaries are whole-minute retained observations, not raw events or inputs to live scoring; old service mappings cannot be reclassified")
	return nil
}
