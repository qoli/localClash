package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"localclash/internal/logarchive"
	"localclash/internal/smartexternal"
)

const ExternalRewardPrefix = "[SmartExternalReward] "

var externalRevocationBucket = []byte("external_reward_revocations")

type ExternalRewardObservation struct {
	DecisionEvidence     *RewardDecision                    `json:"decision_evidence,omitempty"`
	SelectionComparison  *smartexternal.SelectionComparison `json:"selection_comparison,omitempty"`
	Revision             uint64                             `json:"revision"`
	EntryID              string                             `json:"entry_id"`
	EffectivePoints      float64                            `json:"effective_points"`
	RequestPurpose       string                             `json:"request_purpose,omitempty"`
	RequestFactor        *float64                           `json:"request_factor,omitempty"`
	RequestPolicyVersion string                             `json:"request_policy_version,omitempty"`
	Eligibility          string                             `json:"eligibility"`
	Applied              bool                               `json:"applied"`
	WinnerRecheck        string                             `json:"winner_recheck"`
	Chains               []string                           `json:"chains,omitempty"`
}

func parseExternalReward(raw string, received time.Time, source string) (*Event, error) {
	var wire struct {
		Event
		ExternalRewardObservation
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return nil, fmt.Errorf("decode external reward observation: %w", err)
	}
	e := wire.Event
	var original struct {
		At string `json:"at"`
	}
	_ = json.Unmarshal([]byte(raw), &original)
	e.OriginalAt = original.At
	if e.Event != "external_reward_observed" && e.Event != "external_reward_selected" && e.Event != "external_reward_revoked" && e.Event != "external_reward_revalidated" {
		return nil, errors.New("unsupported external reward observation")
	}
	if (wire.Applied && e.Event != "external_reward_selected") || e.RuntimeID == "" || e.ConfigurationID == "" {
		return nil, errors.New("external reward observation has invalid scope or application flag")
	}
	if e.Revocation != nil && e.Revocation.EndpointID != "" && !smartexternal.ValidEndpointID(e.Revocation.EndpointID) {
		return nil, errors.New("invalid revocation endpoint ID")
	}
	e.ExternalReward = &wire.ExternalRewardObservation
	if (e.Event == "external_reward_revoked" || e.Event == "external_reward_revalidated") && e.Revocation == nil {
		return nil, errors.New("external reward withdrawal lacks scope")
	}
	var err error
	e, err = finish(e, received, source)
	if err != nil {
		return nil, err
	}
	e.ID = digest([]any{e.Event, e.RuntimeID, e.ConfigurationID, e.OriginalAt, e.Revocation, e.ExternalReward, e.SourceIP, e.Destination})
	return &e, nil
}
func revocationKey(identity smartexternal.Identity, r smartexternal.Revocation) string {
	if smartexternal.ValidEndpointID(r.EndpointID) {
		return digest([]any{r.EndpointID, r.SourceIP, r.AddressFamily, r.Destination, r.Network, r.FlowID})
	}
	return digest([]any{identity, r.SourceIP, r.AddressFamily, r.Destination, r.Network, r.Group, r.Node, r.FlowID})
}
func (s *store) indexExternalRevocation(e Event) error {
	key := []byte(indexTime(e.Revocation.At) + "/" + revocationKey(smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}, *e.Revocation))
	b := s.tx.Bucket(externalRevocationBucket)
	if oldID := b.Get(key); oldID != nil {
		var old Event
		if err := decodeStoredEvent(s.tx.Bucket(eventBucket).Get(oldID), &old); err != nil {
			return err
		}
		if e.At.Before(old.At) {
			return nil
		}
	}
	return b.Put(key, []byte(e.ID))
}
func (s *store) rewardRevocations(now time.Time) (map[smartexternal.Identity][]smartexternal.Revocation, error) {
	out := map[smartexternal.Identity][]smartexternal.Revocation{}
	if s.managed != nil {
		for _, child := range s.children {
			rows, err := child.rewardRevocations(now)
			if err != nil {
				return nil, err
			}
			for identity, entries := range rows {
				out[identity] = append(out[identity], entries...)
			}
		}
		return out, nil
	}
	b := s.tx.Bucket(externalRevocationBucket)
	if b == nil {
		return out, nil
	}
	c := b.Cursor()
	end := indexTime(now.Add(time.Nanosecond))
	// A tick can start before a withdrawal and end just after it. Keep
	// withdrawal boundaries through the same lookback as traffic batches.
	since := now.Add(-smartexternal.Lifetime - logarchive.SweepInterval)
	for k, v := c.Seek([]byte(indexTime(since))); k != nil && string(k) < end; k, v = c.Next() {
		if s.live != nil && !s.live(string(v)) {
			continue
		}
		var e Event
		if err := decodeStoredEvent(s.tx.Bucket(eventBucket).Get(v), &e); err != nil {
			return nil, err
		}
		if e.Revocation == nil {
			return nil, errors.New("external reward index lacks withdrawal evidence")
		}
		id := smartexternal.Identity{RuntimeID: e.RuntimeID, ConfigurationID: e.ConfigurationID, CoreVersion: e.CoreVersion}
		out[id] = append(out[id], *e.Revocation)
	}
	return out, nil
}
