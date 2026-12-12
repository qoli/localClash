package smartobserve

import (
	"testing"

	"localclash/internal/smartexternal"
)

func TestDefaultRequestPurpose(t *testing.T) {
	policy := defaultRequestPolicy()
	if policy.Version != smartexternal.RequestPolicyVersion || len(policy.Rules) > smartexternal.MaxRequestPolicyRules {
		t.Fatalf("invalid request policy: %+v", policy)
	}
	for _, tc := range []struct {
		host, group, purpose string
		factor               float64
	}{
		{"productionresultssa12.blob.core.windows.net", "💻 GitHub", "download", 1},
		{"other-account.blob.core.windows.net", "💻 GitHub", "download", 1},
		{"other-account.blob.core.windows.net", "💼 Microsoft", "general", .5},
		{"notblob.core.windows.net", "💻 GitHub", "general", .5},
		{"files.pythonhosted.org", "📁 下载与媒体", "download", 1},
		{"rr1.googlevideo.com", "📺 YouTube", "media", 1},
		{"video.twimg.com", "📁 下载与媒体", "media", 1},
		{"api.telegram.org", "💬 通信服务", "communication", .25},
		{"flora-1.web.telegram.org", "💬 通信服务", "communication", .25},
		{"fluxerusercontent.com", "💬 通信服务", "general", .5},
		{"telegram.org", "💬 通信服务", "general", .5},
		{"api.github.com", "💻 GitHub", "latency", .25},
		{"static.figma.com", "🌍 非中國網站", "general", .5},
		{"192.0.2.5", "💬 通信服务", "general", .5},
	} {
		if purpose, factor := policy.Match(tc.host, []string{"Smart", tc.group}); purpose != tc.purpose || factor != tc.factor {
			t.Errorf("%q via %q: got %q %g, want %q %g", tc.host, tc.group, purpose, factor, tc.purpose, tc.factor)
		}
	}
}
