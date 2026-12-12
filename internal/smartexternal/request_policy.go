package smartexternal

import (
	"slices"
	"strings"
)

const RequestPolicyVersion = "request_purpose_v1"
const MaxRequestPolicyRules = 128

// RequestPolicy scales the bonus at selection time using the requesting
// destination. It does not change the evidence attached to a reward entry.
type RequestPolicy struct {
	Version       string        `json:"version"`
	DefaultFactor float64       `json:"default_factor"`
	Rules         []RequestRule `json:"rules"`
}

type RequestRule struct {
	Host    string  `json:"host"`
	Match   string  `json:"match"`
	Group   string  `json:"group,omitempty"`
	Purpose string  `json:"purpose"`
	Factor  float64 `json:"factor"`
}

// Match expects a validated policy and the request's group path from Smart
// outward. The path excludes the exit node. A nil policy retains legacy scoring.
func (p *RequestPolicy) Match(host string, groups []string) (purpose string, factor float64) {
	if p == nil {
		return "", 1
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	var best *RequestRule
	bestGroup := len(groups)
	for i := range p.Rules {
		rule := &p.Rules[i]
		if host != rule.Host && (rule.Match != "suffix" || !strings.HasSuffix(host, "."+rule.Host)) {
			continue
		}
		group := len(groups)
		if rule.Group != "" {
			group = slices.Index(groups, rule.Group)
			if group < 0 {
				continue
			}
		}
		if best == nil || requestRulePrecedes(rule, group, best, bestGroup) {
			best, bestGroup = rule, group
		}
	}
	if best != nil {
		return best.Purpose, best.Factor
	}
	return "general", p.DefaultFactor
}

func requestRulePrecedes(rule *RequestRule, group int, best *RequestRule, bestGroup int) bool {
	if rule.Match != best.Match {
		return rule.Match == "exact"
	}
	if len(rule.Host) != len(best.Host) {
		return len(rule.Host) > len(best.Host)
	}
	return group < bestGroup
}
