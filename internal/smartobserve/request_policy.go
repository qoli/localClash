package smartobserve

import (
	"slices"

	"localclash/internal/smartexternal"
)

const githubRequestGroup = "💻 GitHub"

func defaultRequestPolicy() *smartexternal.RequestPolicy {
	policy := &smartexternal.RequestPolicy{Version: smartexternal.RequestPolicyVersion, DefaultFactor: .5}
	for _, hint := range defaultHostRoles().Rules {
		rule := smartexternal.RequestRule{Host: hint.Host, Match: hint.Match}
		switch {
		case hint.Role == "artifact_download":
			rule.Purpose, rule.Factor = "download", 1
		case hint.Role == "media_segment":
			rule.Purpose, rule.Factor = "media", 1
		case slices.Contains(hint.ScoringRoles, ScoreResponsiveness):
			rule.Purpose, rule.Factor = "latency", .25
		case slices.Contains(hint.ScoringRoles, ScoreStability):
			rule.Purpose, rule.Factor = "communication", .25
		default:
			continue
		}
		policy.Rules = append(policy.Rules, rule)
	}
	policy.Rules = append(policy.Rules,
		// The default GitHub business group supplies context for shared Azure Blob hosts.
		smartexternal.RequestRule{Host: "blob.core.windows.net", Match: "suffix", Group: githubRequestGroup, Purpose: "download", Factor: 1},
		smartexternal.RequestRule{Host: "video.twimg.com", Match: "exact", Purpose: "media", Factor: 1},
		smartexternal.RequestRule{Host: "api.telegram.org", Match: "exact", Purpose: "communication", Factor: .25},
		smartexternal.RequestRule{Host: "web.telegram.org", Match: "suffix", Purpose: "communication", Factor: .25},
	)
	return policy
}

func requestPolicyForSnapshot(mode string, controller smartexternal.Status) *smartexternal.RequestPolicy {
	if mode == "apply" && controller.SupportsRequestPolicy {
		return defaultRequestPolicy()
	}
	return nil
}
