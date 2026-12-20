package smartobserve

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

func TestBandwidthPublisherSingleDeliveryFloorAndReplay(t *testing.T) {
	dir, archive := t.TempDir(), t.TempDir()
	at := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)
	e := shadowTestPart(t, 1, 0, 1, "release-assets.githubusercontent.com", "192.0.2.10", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, 2_000_000, 7))
	putStoredEvents(t, dir, e)
	// Offline inputs cannot disable production judges or fabricate delivery.
	if err := os.WriteFile(filepath.Join(dir, "host-roles.json"), []byte(`{"schema_version":1,"version":"empty","rules":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	controller := smartexternal.Status{SchemaVersion: 1, Model: smartexternal.RelativeModel, Mode: "apply", Applied: true,
		Identity: smartexternal.Identity{RuntimeID: "runtime", ConfigurationID: "configuration", CoreVersion: "test-core"}, SupportedModels: []string{smartexternal.RelativeModel}, SupportsRequestPolicy: true}
	snapshots := make(chan smartexternal.Snapshot, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != smartexternal.Path {
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		if r.Method == http.MethodPut {
			var snapshot smartexternal.Snapshot
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&snapshot); err != nil {
				t.Error(err)
			}
			controller.Revision = snapshot.Revision
			if snapshot.RequestPolicy != nil {
				controller.RequestPolicyVersion = snapshot.RequestPolicy.Version
			}
			snapshots <- snapshot
		}
		json.NewEncoder(w).Encode(controller)
	}))
	defer server.Close()
	client, err := mihomoapi.New(server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	pub := RewardPublisher{Mode: "apply"}
	for i, age := range []time.Duration{time.Second, 20 * time.Minute, 33 * time.Minute} {
		now := at.Add(age)
		status := pub.Publish(context.Background(), client, dir, now)
		if status.State != "published" || !status.Applied || status.ScoringModel != bandwidthModel || len(status.Decisions) != 1 || status.Manifest == nil || status.Manifest.ScoringModel != bandwidthModel || *status.Manifest.UnexplainedCurrentEntries != 0 {
			t.Fatalf("audit %d: %+v", i, status)
		}
		snapshot := <-snapshots
		if snapshot.RequestPolicy == nil || status.RequestPolicyVersion != smartexternal.RequestPolicyVersion || status.Manifest.RequestPolicyVersion != status.RequestPolicyVersion {
			t.Fatalf("missing acknowledged policy: snapshot %+v, status %q, manifest %+v", snapshot.RequestPolicy, status.RequestPolicyVersion, status.Manifest)
		}
		decision := status.Decisions[0]
		msg, err := decisionMessage(decision)
		if err != nil {
			t.Fatal(err)
		}
		writeArchive(t, archive, "mihomo-delivery.jsonl", map[string]any{"kind": "log", "received_at": now, "message": msg})
		if snapshot.Mode != "apply" || snapshot.Model != smartexternal.RelativeModel || decision.ScoringModel != bandwidthModel {
			t.Fatalf("wrong model %+v", decision)
		}
		if i == 2 {
			if len(snapshot.Entries) != 0 || decision.InSnapshot || decision.Bandwidth != nil {
				t.Fatalf("expired award survived %+v", decision)
			}
			continue
		}
		if len(snapshot.Entries) != 1 || decision.Bandwidth == nil || !decision.InSnapshot {
			t.Fatalf("missing proof: %+v", decision)
		}
		got := snapshot.Entries[0]
		if !got.EvidenceAt.Equal(at) || !got.ExpiresAt.Equal(at.Add(33*time.Minute)) || got.ConfirmationFlow != 7 || got.Points != decision.Points {
			t.Fatalf("changed trial or evidence: %+v", got)
		}
		if i == 0 {
			want := .12 * math.Log(2) / math.Log(20) * math.Exp2(-1.0/1200)
			if math.Abs(got.Points-want) > 1e-12 {
				t.Fatalf("single unopposed delivery %g, want %g", got.Points, want)
			}
		} else if got.RawPoints != 0 || got.Points != 0 || !slices.Contains(decision.Change.Reasons, "below_publication_floor") {
			t.Fatalf("weak award survived: %+v", decision)
		}
	}
	replay, err := ReplayRewards(archive, dir, ReplayOptions{IncludeRows: true})
	if err != nil || replay.CompleteDecisions != 3 || replay.ReconstructionMismatches != 0 || replay.ChangedScores != 0 {
		t.Fatalf("delivery replay: %v %+v", err, replay)
	}
}

func TestBandwidthPublisherCannotPromoteTinyComparisons(t *testing.T) {
	now := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)
	_, events := decisionInputs(t, now)
	for i := range events {
		events[i].Destination = "release-assets.githubusercontent.com"
		events[i].Traffic.Windows[0].Download /= 1000
	}
	dir := t.TempDir()
	putStoredEvents(t, dir, events...)
	r, err := new(AdviceEngine).Update(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.BandwidthRows) != 3 || !slices.ContainsFunc(r.RelativeRows, func(row AdviceRow) bool { return row.Points > 0 }) {
		t.Fatal("missing legacy positive comparison")
	}
	for _, row := range r.BandwidthRows {
		if row.RawPoints != 0 || row.Points != 0 || row.Bandwidth != nil {
			t.Fatalf("small traffic earned a reward: %+v", row)
		}
	}
}

func TestBandwidthPublisherRetainsBoundaryAfterControllerPrunesHold(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)
	e := shadowTestPart(t, 1, 0, 1, "release-assets.githubusercontent.com", "192.0.2.10", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, 20_000_000, 7))
	identity := smartexternal.Identity{RuntimeID: e.Traffic.RuntimeID, ConfigurationID: e.Traffic.ConfigurationID, CoreVersion: e.CoreVersion}
	rev := smartexternal.Revocation{SourceIP: e.SourceIP, AddressFamily: e.AddressFamily, Destination: e.Destination, Network: e.Network, Group: "smart", Node: "exit", At: at.Add(-500 * time.Millisecond), Until: at}
	payload, err := json.Marshal(map[string]any{"schema_version": 1, "event": "external_reward_revoked", "at": rev.At, "runtime_id": identity.RuntimeID, "configuration_id": identity.ConfigurationID, "core_version": identity.CoreVersion, "revocation": rev})
	if err != nil {
		t.Fatal(err)
	}
	withdrawal, err := Parse(ExternalRewardPrefix+string(payload), at, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	putStoredEvents(t, dir, e, *withdrawal)
	controller := smartexternal.Status{Identity: identity}
	r, err := new(AdviceEngine).UpdateForController(dir, rev.At.Add(33*time.Minute), controller)
	if err != nil || len(r.BandwidthRows) != 1 || r.BandwidthRows[0].Points != 0 || r.BandwidthRows[0].Bandwidth != nil {
		t.Fatalf("withdrawn proof resurfaced: %v %+v", err, r.BandwidthRows)
	}
}

func TestBandwidthPublicationFloorDistinguishesBriefSpikes(t *testing.T) {
	at := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		download int64
		positive bool
	}{
		{"isolated slow transfer spike", 1_441_653, false},
		{"short high-volume burst", 21_193_048, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := shadowTestPart(t, 1, 0, 1, "release-assets.githubusercontent.com", "192.0.2.10", "tcp", []string{"exit", "smart"}, shadowWindowAt(at, 1, tc.download, 7))
			dir := t.TempDir()
			putStoredEvents(t, dir, e)
			r, err := new(AdviceEngine).Update(dir, at.Add(30*time.Second))
			if err != nil || len(r.BandwidthRows) != 1 || r.BandwidthRows[0].Bandwidth == nil {
				t.Fatalf("missing evidence: %v %+v", err, r)
			}
			row := r.BandwidthRows[0]
			if (row.Points > 0) != tc.positive || (row.RawPoints > 0) != tc.positive {
				t.Fatalf("unexpected published score: %+v", row)
			}
		})
	}
}
