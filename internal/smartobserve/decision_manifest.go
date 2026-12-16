package smartobserve

import (
	"encoding/json"
	"errors"
	"sort"
	"time"

	"localclash/internal/smartexternal"
)

const DecisionManifestPrefix = "[LocalClashRewardSnapshot] "

// The ACK describes a snapshot, not whether any individual request consumed
// its score. Reconstructed clocks have no ACK and keep this state unknown.
type DecisionManifest struct {
	EndpointMode         bool      `json:"endpoint_mode,omitempty"`
	ScoringModel         string    `json:"scoring_model,omitempty"`
	RequestPolicyVersion string    `json:"request_policy_version,omitempty"`
	SchemaVersion        int       `json:"schema_version"`
	At                   time.Time `json:"at"`
	smartexternal.Identity
	Model                              string `json:"model"`
	Mode                               string `json:"mode"`
	BaseRevision                       uint64 `json:"base_revision"`
	Revision                           uint64 `json:"revision"`
	AcceptedEntries                    int    `json:"accepted_entries"`
	ExpectedDecisions                  int    `json:"expected_distinct_decisions"`
	ExpectedParts                      int    `json:"expected_parts"`
	DecisionIDsSHA256                  string `json:"decision_ids_sha256"`
	InSnapshotDecisions                int    `json:"in_snapshot_decisions"`
	IntentionallySkippedCurrentNeutral *int   `json:"intentionally_skipped_current_neutral"`
	UnexplainedCurrentEntries          *int   `json:"unexplained_current_entries"`
	RelativeAuditApplicable            bool   `json:"relative_audit_applicable"`
	SnapshotAppliedAtAck               *bool  `json:"snapshot_applied_at_ack"`
	PublicationBasis                   string `json:"publication_basis"`
}

func makeDecisionManifest(advice AdviceResult, snapshot smartexternal.Snapshot, records []DecisionRecord, applied *bool, basis string) DecisionManifest {
	m := DecisionManifest{EndpointMode: snapshot.EndpointMode, SchemaVersion: 1, At: snapshot.AsOf, Identity: snapshot.Identity, Model: snapshot.Model,
		Mode: snapshot.Mode, BaseRevision: snapshot.BaseRevision, Revision: snapshot.Revision, AcceptedEntries: len(snapshot.Entries),
		ExpectedParts: len(records), SnapshotAppliedAtAck: applied, PublicationBasis: basis,
		RelativeAuditApplicable: snapshot.Mode == "apply" && snapshot.Model == smartexternal.RelativeModel}
	if applied != nil && snapshot.RequestPolicy != nil {
		m.RequestPolicyVersion = snapshot.RequestPolicy.Version
	}
	ids, current := map[string]bool{}, map[string]bool{}
	for _, r := range records {
		ids[r.DecisionID] = true
		if r.InSnapshot {
			current[r.EntryID] = true
		}
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	m.DecisionIDsSHA256 = digest(sorted)
	m.ExpectedDecisions, m.InSnapshotDecisions = len(ids), len(current)
	if m.RelativeAuditApplicable {
		m.ScoringModel = advice.ScoringModel
		rows := map[string]AdviceRow{}
		for _, row := range advice.decisionRows() {
			if row.Identity == snapshot.Identity {
				rows[row.ID] = row
			}
		}
		neutral, unknown := 0, 0
		for _, entry := range snapshot.Entries {
			if current[entry.ID] {
				continue
			}
			if row, ok := rows[entry.ID]; ok && row.Points == 0 && len(row.Comparisons) == 0 {
				neutral++
			} else {
				unknown++
			}
		}
		m.IntentionallySkippedCurrentNeutral, m.UnexplainedCurrentEntries = &neutral, &unknown
	}
	return m
}

func parseDecisionManifest(raw string, received time.Time, source string) (*Event, error) {
	var m DecisionManifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	if m.SchemaVersion != 1 || m.At.IsZero() || m.RuntimeID == "" || m.ConfigurationID == "" || m.CoreVersion == "" ||
		m.ExpectedParts < 0 || m.ExpectedDecisions < 0 || m.AcceptedEntries < 0 || m.DecisionIDsSHA256 == "" {
		return nil, errors.New("invalid local reward snapshot manifest")
	}
	e, err := finish(Event{SchemaVersion: 1, Event: "reward_snapshot", At: m.At, RuntimeID: m.RuntimeID,
		ConfigurationID: m.ConfigurationID, CoreVersion: m.CoreVersion, Manifest: &m}, received, source)
	if err != nil {
		return nil, err
	}
	e.ID = digest([]any{"reward_snapshot", m.Identity, m.Revision, m.PublicationBasis})
	return &e, nil
}
