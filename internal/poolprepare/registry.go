package poolprepare

import (
	"fmt"
	"localclash/internal/poolcontract"
	"time"
)

const automaticCFID = "network.smart.turnstile.v1"

// Registration supplies one implementation of the same protocol. Product
// communication requirements remain here; Mihomo owns runtime route quality.
func definitionFor(id string, opts Options) (CommunicationTest, error) {
	if id == automaticCFID {
		return cfTest{definition: TestDefinition{
			ID: id, Version: 1, Source: SourceSpec{Kind: "input"}, Budget: opts.Budget,
			Delivery:    DeliveryPolicy{Minimum: 1, OnInsufficient: PublishCurrent},
			ExitTimeout: 2*cfTimeout + time.Second, Steps: []Step{{ID: "turnstile_js", Timeout: cfTimeout, Attempts: 2}},
		}}, nil
	}
	pool, ok := poolcontract.Lookup(id)
	if !ok {
		return nil, fmt.Errorf("unsupported communication test %q", id)
	}
	source := opts.Source
	if source.Kind == "" {
		source.Kind = "input"
	}
	budget := opts.Budget
	if budget.Duration == 0 {
		budget.Duration = DefaultTestDuration
	}
	definition := TestDefinition{ID: id, Version: pool.QualificationVersion, Source: source, Budget: budget,
		Delivery: DeliveryPolicy{Minimum: 1, OnInsufficient: PublishCurrent}}
	if id == poolcontract.SMTPCapability {
		// Preserve the existing readiness floor, while publishing only measured
		// passes when the result is smaller. There is no unqualified/all fallback.
		definition.Delivery.Minimum = 8
		definition.ExitTimeout = smtpProbeTimeout
		definition.Steps = []Step{{ID: "smtp_starttls", Timeout: smtpProbeTimeout, Attempts: 1}}
		return smtpTest{definition: definition}, nil
	}
	if poolcontract.IsChatGPT(id) {
		// Enhanced mode has a different communication requirement and history key.
		definition.Version = 2 * pool.QualificationVersion
		if opts.EnhancedFilter {
			definition.Version++
		}
		definition.ExitTimeout = 2 * time.Minute
		definition.Steps = []Step{
			{ID: "oauth_ipv4_ipv6", Timeout: 5 * time.Second, Attempts: 2, RetryDelay: 500 * time.Millisecond, Fallback: "IPv4 admission required; explicit region rejection on either family vetoes"},
			{ID: "oauth_domain", Timeout: 5 * time.Second, Attempts: 2, RetryDelay: 500 * time.Millisecond},
			{ID: "statsig_domain", Timeout: 5 * time.Second, Attempts: 2, RetryDelay: 500 * time.Millisecond},
		}
		if opts.EnhancedFilter {
			definition.Steps = append(definition.Steps, Step{ID: "sse_websocket", Timeout: 16 * time.Second, Attempts: 3})
		}
		return newChatGPTTest(definition, opts)
	}
	return nil, fmt.Errorf("unregistered communication test %q", id)
}
