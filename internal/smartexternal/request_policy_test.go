package smartexternal

import "testing"

func TestRequestPolicyMatchPrecedence(t *testing.T) {
	policy := &RequestPolicy{DefaultFactor: .5, Rules: []RequestRule{
		{Host: "example.test", Match: "suffix", Purpose: "general", Factor: .8},
		{Host: "example.test", Match: "suffix", Group: "outer", Purpose: "latency", Factor: .25},
		{Host: "example.test", Match: "suffix", Group: "inner", Purpose: "communication", Factor: .25},
		{Host: "media.example.test", Match: "suffix", Purpose: "media", Factor: 1},
		{Host: "media.example.test", Match: "exact", Purpose: "download", Factor: 1},
	}}
	for _, tc := range []struct {
		name, host, purpose string
		groups              []string
		factor              float64
	}{
		{name: "exact before suffix", host: "MEDIA.EXAMPLE.TEST.", groups: []string{"inner"}, purpose: "download", factor: 1},
		{name: "longest suffix before group", host: "cdn.media.example.test", groups: []string{"inner"}, purpose: "media", factor: 1},
		{name: "group before unrestricted", host: "example.test", groups: []string{"outer"}, purpose: "latency", factor: .25},
		{name: "nearest group", host: "example.test", groups: []string{"inner", "outer"}, purpose: "communication", factor: .25},
		{name: "unrestricted fallback", host: "www.example.test", groups: []string{"other"}, purpose: "general", factor: .8},
		{name: "label boundary", host: "notexample.test", groups: []string{"inner"}, purpose: "general", factor: .5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if purpose, factor := policy.Match(tc.host, tc.groups); purpose != tc.purpose || factor != tc.factor {
				t.Fatalf("Match(%q, %v) = %q, %g, want %q, %g", tc.host, tc.groups, purpose, factor, tc.purpose, tc.factor)
			}
		})
	}
	var legacy *RequestPolicy
	if purpose, factor := legacy.Match("example.test", nil); purpose != "" || factor != 1 {
		t.Fatalf("legacy score changed: %q, %g", purpose, factor)
	}
}
