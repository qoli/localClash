package smartobserve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"localclash/internal/mihomoapi"
	"localclash/internal/smartexternal"
)

type PublishStatus struct {
	ScoringModel                      string                 `json:"scoring_model,omitempty"`
	RequestPolicyVersion              string                 `json:"request_policy_version,omitempty"`
	Manifest                          *DecisionManifest      `json:"-"`
	DecisionEntriesWithoutComparisons int                    `json:"decision_entries_without_comparisons,omitempty"`
	Decisions                         []DecisionRecord       `json:"-"`
	Model                             string                 `json:"model"`
	Mode                              string                 `json:"mode"`
	Applied                           bool                   `json:"applied"`
	At                                time.Time              `json:"at"`
	State                             string                 `json:"state"`
	Identity                          smartexternal.Identity `json:"identity"`
	Revision                          uint64                 `json:"accepted_revision"`
	Entries                           int                    `json:"published_entries"`
	LoadedBatches                     int                    `json:"loaded_batches"`
	LastSuccess                       *time.Time             `json:"last_success,omitempty"`
	Error                             string                 `json:"error,omitempty"`
}

type RewardPublisher struct {
	Live        *LiveWindow
	Diagnostics func() bool
	Mode        string
	PolicyHome  string
	Engine      AdviceEngine
	lastSuccess *time.Time
	decisions   decisionHistory
}

func decodeRewardStatus(response mihomoapi.Response) (smartexternal.Status, error) {
	var status smartexternal.Status
	if response.Truncated {
		return status, errors.New("external reward controller response is truncated")
	}
	data, err := json.Marshal(response.JSON)
	if err != nil {
		return status, err
	}
	if err = json.Unmarshal(data, &status); err != nil {
		return status, errors.New("invalid external reward controller response")
	}
	// Older Smart versions derive applied directly from the snapshot. With a
	// persistent switch the acknowledgement identifies its payload separately.
	validMode := (status.Model == smartexternal.Model && status.Mode == "observe") || (status.Model == smartexternal.RelativeModel && status.Mode == "apply")
	switch status.SnapshotMode {
	case "":
		validMode = validMode && status.Applied == (status.Mode == "apply")
	case "none":
		validMode = validMode && status.Revision == 0
	default:
		validMode = validMode && status.SnapshotMode == status.Mode
	}
	if status.SchemaVersion != 1 || !validMode || status.RuntimeID == "" || status.ConfigurationID == "" || status.CoreVersion == "" {
		return status, errors.New("controller returned an incompatible external reward contract")
	}
	return status, nil
}

func (p *RewardPublisher) status(now time.Time) PublishStatus {
	s := PublishStatus{Model: smartexternal.Model, Mode: "observe", At: now, State: "error", LastSuccess: p.lastSuccess}
	if p.Mode == "apply" {
		s.Model = smartexternal.RelativeModel
		s.Mode = "apply"
	}
	return s
}

func (p *RewardPublisher) Publish(ctx context.Context, client *mihomoapi.Client, dir string, now time.Time) PublishStatus {
	if p.PolicyHome == "" {
		return p.publish(ctx, client, dir, now)
	}
	var out PublishStatus
	if err := withRewardPolicyLock(p.PolicyHome, func() error {
		out = p.publish(ctx, client, dir, now)
		return nil
	}); err != nil {
		out = p.status(now)
		out.Error = err.Error()
	}
	return out
}

func (p *RewardPublisher) publish(ctx context.Context, client *mihomoapi.Client, dir string, now time.Time) PublishStatus {
	out := p.status(now)
	savedPolicy := false
	if p.PolicyHome != "" {
		configured, saved, err := readRewardPolicy(p.PolicyHome)
		if err != nil {
			out.Error = err.Error()
			return out
		}
		if saved {
			savedPolicy = true
			out.Model, out.Mode = smartexternal.Model, "observe"
			if configured {
				out.Model, out.Mode = smartexternal.RelativeModel, "apply"
			}
		}
	}
	response, err := client.Request(ctx, mihomoapi.RequestOptions{Method: http.MethodGet, Path: smartexternal.Path, Query: map[string]any{"summary": true}})
	if err != nil {
		if response.StatusCode == http.StatusNotFound {
			out.State = "unsupported"
		}
		out.Error = err.Error()
		return out
	}
	controller, err := decodeRewardStatus(response)
	if err != nil {
		out.State = "unsupported"
		out.Error = err.Error()
		return out
	}
	if out.Mode == "apply" {
		if !slices.Contains(controller.SupportedModels, smartexternal.RelativeModel) {
			out.State = "unsupported"
			out.Error = "controller lacks relative bandwidth selection"
			return out
		}
	}
	if savedPolicy {
		if err := syncLegacyRewardPolicy(ctx, client, &controller, out.Mode == "apply"); err != nil {
			out.Error = err.Error()
			return out
		}
	}
	out.Identity = controller.Identity
	var advice AdviceResult
	if p.Live != nil {
		advice, err = p.Live.Advice(now, &controller)
	} else {
		advice, err = p.Engine.UpdateForController(dir, now, controller)
	}
	if err != nil {
		out.Error = err.Error()
		return out
	}
	snapshot := advice.Snapshot(controller.Identity, controller.Revision)
	if out.Mode == "apply" {
		out.ScoringModel = advice.ScoringModel
		snapshot = advice.applySnapshot(controller.Identity, controller.Revision, advice.BandwidthRows)
	}
	snapshot.RequestPolicy = requestPolicyForSnapshot(snapshot.Mode, controller)
	response, err = client.Request(ctx, mihomoapi.RequestOptions{Method: http.MethodPut, Path: smartexternal.Path, Body: snapshot})
	if err != nil {
		out.Error = err.Error()
		return out
	}
	ack, err := acknowledgeRewardSnapshot(response, snapshot)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	p.lastSuccess = &now
	out.LastSuccess = &now
	out.State = "published"
	out.Applied = rewardRuntimeApplied(ack)
	out.Revision = ack.Revision
	out.RequestPolicyVersion = ack.RequestPolicyVersion
	out.Entries = len(snapshot.Entries)
	out.LoadedBatches = advice.LoadedBatches
	if p.Diagnostics != nil && !p.Diagnostics() {
		p.decisions = decisionHistory{}
		return out
	}
	out.Decisions = p.decisions.record(advice, snapshot)
	out.DecisionEntriesWithoutComparisons = p.decisions.withoutComparisons
	manifest := makeDecisionManifest(advice, snapshot, out.Decisions, &out.Applied, "controller_acknowledged_snapshot")
	out.Manifest = &manifest
	return out
}

func acknowledgeRewardSnapshot(response mihomoapi.Response, snapshot smartexternal.Snapshot) (smartexternal.Status, error) {
	ack, err := decodeRewardStatus(response)
	if err != nil || ack.Model != snapshot.Model || ack.Mode != snapshot.Mode || ack.Identity != snapshot.Identity || ack.Revision != snapshot.Revision {
		return ack, errors.New("external reward controller did not acknowledge the requested runtime and revision")
	}
	if snapshot.EndpointMode && !ack.SupportsEndpointID {
		return ack, errors.New("external reward controller did not acknowledge endpoint IDs")
	}
	if !ack.SupportsEvidenceScope && slices.ContainsFunc(snapshot.Entries, func(e smartexternal.Entry) bool { return e.EvidenceKind != "" }) {
		return ack, errors.New("external reward controller did not acknowledge scoped evidence support")
	}
	if !ack.SupportsProofID && slices.ContainsFunc(snapshot.Entries, func(e smartexternal.Entry) bool { return e.ProofID != "" }) {
		return ack, errors.New("external reward controller did not acknowledge bandwidth proof IDs")
	}
	var policyVersion string
	if snapshot.RequestPolicy != nil {
		policyVersion = snapshot.RequestPolicy.Version
	}
	if ack.RequestPolicyVersion != policyVersion || (policyVersion != "" && !ack.SupportsRequestPolicy) {
		return ack, errors.New("external reward controller did not acknowledge the request policy version")
	}
	return ack, nil
}

// Wakeups coalesce, not source logs. Each send builds a complete current view;
// control-plane errors never block archive writes or observation commits.
func RunRewardPublisher(ctx context.Context, dir, config, mode string, wake <-chan struct{}, report func(PublishStatus)) {
	publisher := &RewardPublisher{Mode: mode, PolicyHome: filepath.Dir(config)}
	publisher.Run(ctx, dir, config, wake, report)
}

func (publisher *RewardPublisher) Run(ctx context.Context, dir, config string, wake <-chan struct{}, report func(PublishStatus)) {
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-wake:
			if !ok {
				return
			}
			now := time.Now()
			client, err := mihomoapi.NewFromConfig(config)
			status := publisher.status(now)
			if err != nil {
				status.Error = "cannot read Mihomo controller configuration"
			} else {
				client.HTTPClient = &http.Client{Transport: transport}
				status = publisher.Publish(ctx, client, dir, now)
			}
			if ctx.Err() != nil {
				return
			}
			if publisher.Live == nil {
				if err := writeRewardStatus(dir, status); err != nil {
					status.State = "status_write_error"
					status.Error = fmt.Sprintf("save reward publication status: %v", err)
				}
			}
			if report != nil {
				report(status)
			}
		}
	}
}
func writeRewardStatus(dir string, status PublishStatus) error {
	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".external-rewards-status-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(append(data, '\n')); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(name, filepath.Join(dir, "external-rewards-status.json"))
}
