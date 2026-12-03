// Package poolcontract defines the on-disk interface between the renderer and the pool worker.
package poolcontract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
)

const (
	SMTPCapability        = "smtp.gmail.starttls.v1"
	RetiredAutoCapability = "network.doh.qualified.v1"
	ChatGPTCapability     = "openai.chatgpt.oauth_statsig.v1"
	ChatGPTUSCapability   = "openai.chatgpt.oauth_statsig.us-first.v1"
	ChatGPTTWCapability   = "openai.chatgpt.oauth_statsig.tw-first.v1"
	HealthCheckURL        = "https://cp.cloudflare.com/generate_204"
	HealthCheckStatus     = 204
	RevisionKey           = "x-localclash-pool-revision"
	DisabledKey           = "x-localclash-pools-disabled"
	Directory             = "qualified-pools"
	RejectName            = "localClash 无合格出口"
)

// RetiredYouTubeBulkCapability is recognized only to retire older intent and
// selections. It must not be registered or sent to the qualification worker.
const RetiredYouTubeBulkCapability = "youtube.sustained-download.v1"

type Pool struct {
	Capability           string
	Provider             string
	QualificationVersion int
}

var registeredPools = []Pool{
	{Capability: ChatGPTCapability, Provider: "localclash-qualified-chatgpt", QualificationVersion: 5},
	{Capability: ChatGPTUSCapability, Provider: "localclash-qualified-chatgpt-us", QualificationVersion: 3},
	{Capability: ChatGPTTWCapability, Provider: "localclash-qualified-chatgpt-tw", QualificationVersion: 3},
	{Capability: SMTPCapability, Provider: "localclash-qualified-smtp", QualificationVersion: 4},
}

func All() []Pool { return slices.Clone(registeredPools) }

func Lookup(capability string) (Pool, bool) {
	for _, pool := range registeredPools {
		if pool.Capability == capability {
			return pool, true
		}
	}
	return Pool{}, false
}

func (pool Pool) Path(revision string) string {
	// Mihomo consumes file providers without interpreting our qualification
	// metadata. A new contract must therefore have a different physical path;
	// otherwise a render/start can expose old members before fresh testing.
	return filepath.Join(Directory, revision, fmt.Sprintf("%s.q%d.yaml", pool.Provider, pool.QualificationVersion))
}

func WorkerPath(workspace string) string {
	return filepath.Join(workspace, "bin", runtime.GOOS+"-"+runtime.GOARCH, "localclash-pools")
}

type Input struct {
	Version  int              `yaml:"version"`
	Revision string           `yaml:"revision"`
	Proxies  []map[string]any `yaml:"proxies"`
}

func NewInput(proxies []map[string]any) (Input, error) {
	if len(proxies) == 0 {
		return Input{}, fmt.Errorf("pool input has no subscription proxies")
	}
	data, err := json.Marshal(proxies)
	if err != nil {
		return Input{}, fmt.Errorf("encode pool input: %w", err)
	}
	digest := sha256.Sum256(data)
	return Input{Version: 1, Revision: hex.EncodeToString(digest[:]), Proxies: proxies}, nil
}

func FromSubscription(doc map[string]any) (Input, error) {
	raw, _ := doc["proxies"].([]any)
	proxies := make([]map[string]any, 0, len(raw))
	for i, value := range raw {
		proxy, ok := value.(map[string]any)
		if !ok {
			return Input{}, fmt.Errorf("pool input proxy %d is invalid", i+1)
		}
		proxies = append(proxies, proxy)
	}
	return NewInput(proxies)
}

func Reject() map[string]any {
	return map[string]any{"name": RejectName, "type": "reject"}
}
