package poolprepare

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"localclash/internal/proxyprobe"
)

type MihomoTransportFactory struct {
	CorePath      string
	RuntimeParent string
	Definitions   []map[string]any
}

func (f MihomoTransportFactory) Open(ctx context.Context, candidates []Candidate) (ProbeTransport, error) {
	names := make([]string, len(candidates))
	indices := make(map[string]int, len(candidates))
	for index, candidate := range candidates {
		names[index], indices[candidate.ID] = candidate.Name, index
	}
	session, err := proxyprobe.Start(ctx, proxyprobe.RequiredDefinitions(f.Definitions, names), names, proxyprobe.Options{
		CorePath: f.CorePath, RuntimeParent: f.RuntimeParent, RuntimePrefix: "communication-test-", ListenerPrefix: "communication-test",
	})
	if err != nil {
		return nil, err
	}
	return &mihomoTransport{session: session, indices: indices}, nil
}

type mihomoTransport struct {
	session *proxyprobe.Session
	indices map[string]int
}

func (t *mihomoTransport) HTTPClient(candidate Candidate) (*http.Client, error) {
	index, ok := t.indices[candidate.ID]
	if !ok {
		return nil, fmt.Errorf("communication transport has no exit %q", candidate.Name)
	}
	// Method steps and the runner's context own deadlines, including body reads.
	return t.session.HTTPClient(index, time.Duration(0), true)
}
func (t *mihomoTransport) DialContext(ctx context.Context, candidate Candidate, address string) (net.Conn, error) {
	index, ok := t.indices[candidate.ID]
	if !ok {
		return nil, fmt.Errorf("communication transport has no exit %q", candidate.Name)
	}
	return t.session.DialContext(ctx, index, address)
}
func (t *mihomoTransport) Err() error   { return t.session.Err() }
func (t *mihomoTransport) Close() error { t.session.Close(); return nil }
