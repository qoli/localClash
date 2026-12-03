package poolprepare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"localclash/internal/poolcontract"
	"localclash/internal/proxyprobe"
)

type JSONReader interface {
	ReadJSON(context.Context, string, any) error
}

// Source joins runtime observations to the owning subscription definitions.
// Runtime UUIDs and display names are never persisted as cross-run identity.
type Source struct {
	candidates  []Candidate
	byID        map[string]int
	byName      map[string]int
	spec        SourceSpec
	reader      JSONReader
	weights     map[string]float64
	ranks       map[string]string
	weightsRead bool
}

func NewCandidateSource(input poolcontract.Input, spec SourceSpec, reader JSONReader) (*Source, error) {
	if spec.Kind == "" {
		spec.Kind = "input"
	}
	if spec.Kind != "input" && spec.Kind != "mihomo" {
		return nil, errors.New("unsupported communication candidate source")
	}
	if spec.Kind == "mihomo" && reader == nil {
		return nil, errors.New("Mihomo candidate source requires a controller reader")
	}
	if spec.Kind == "input" && (spec.Provider != "" || spec.Group != "" || spec.WeightGroup != "" || spec.HistoryProvider != "") {
		return nil, errors.New("provider, group and weight scopes require the Mihomo candidate source")
	}
	names, err := proxyprobe.SelectableNames(input.Proxies)
	if err != nil {
		return nil, err
	}
	eligible := make(map[string]bool, len(names))
	for _, name := range names {
		eligible[name] = true
	}
	definitions := make(map[string]map[string]any, len(input.Proxies))
	for _, proxy := range input.Proxies {
		name, _ := proxy["name"].(string)
		definitions[name] = proxy
	}
	source := &Source{spec: spec, reader: reader, byID: make(map[string]int), byName: make(map[string]int)}
	for _, proxy := range input.Proxies {
		name, _ := proxy["name"].(string)
		kind, _ := proxy["type"].(string)
		if !eligible[name] || !leafType(kind) {
			continue
		}
		id, err := connectionFingerprint(proxy, definitions)
		if err != nil {
			return nil, err
		}
		index, found := source.byID[id]
		if !found {
			index = len(source.candidates)
			source.byID[id] = index
			source.candidates = append(source.candidates, Candidate{ID: id, Name: name, Definition: proxy})
		}
		source.candidates[index].Names = append(source.candidates[index].Names, name)
		source.byName[name] = index
	}
	return source, nil
}

func leafType(kind string) bool {
	switch strings.ToLower(kind) {
	case "direct", "reject", "reject-drop", "rejectdrop", "pass", "passrule", "dns", "compatible", "selector", "select", "url-test", "urltest", "smart", "fallback", "load-balance", "loadbalance", "relay":
		return false
	default:
		return true
	}
}

func connectionFingerprint(proxy map[string]any, definitions map[string]map[string]any) (string, error) {
	leaf, err := proxyprobe.Fingerprint(proxy)
	if err != nil {
		return "", err
	}
	name, _ := proxy["dialer-proxy"].(string)
	if definitions[name] == nil {
		return leaf, nil
	}
	digest := sha256.New()
	_, _ = io.WriteString(digest, leaf)
	visited := make(map[string]bool)
	for name != "" && !visited[name] {
		helper := definitions[name]
		if helper == nil {
			break
		}
		visited[name] = true
		fingerprint, err := proxyprobe.Fingerprint(helper)
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(digest, fingerprint)
		name, _ = helper["dialer-proxy"].(string)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

type runtimeProxy struct {
	Name    string                `json:"name"`
	Type    string                `json:"type"`
	Alive   *bool                 `json:"alive"`
	History []DelayObservation    `json:"history"`
	Extra   map[string]URLHistory `json:"extra"`
	All     []string              `json:"all"`
}

func (s *Source) Resolve(ctx context.Context, refs []ExitRef) (CandidateSnapshot, error) {
	snapshot := CandidateSnapshot{Source: s.spec.Kind + ":history", FetchedAt: time.Now().UTC(), Complete: true}
	if s.spec.Provider != "" || s.spec.Group != "" {
		scoped, err := s.Expand(ctx, s.spec, nil)
		if err != nil {
			return snapshot, err
		}
		wanted := make(map[string]bool, len(refs))
		for _, ref := range refs {
			wanted[ref.ID] = true
		}
		for _, candidate := range scoped.Candidates {
			if wanted[candidate.ID] {
				snapshot.Candidates = append(snapshot.Candidates, candidate)
			}
		}
		return snapshot, nil
	}
	if err := s.readWeights(ctx); err != nil {
		return snapshot, err
	}
	var published map[string]runtimeProxy
	if s.spec.Kind == "mihomo" && s.spec.HistoryProvider != "" {
		var err error
		published, err = s.providerProxies(ctx, s.spec.HistoryProvider)
		if err != nil {
			return snapshot, err
		}
	}
	for _, ref := range refs {
		index, exists := s.byID[ref.ID]
		if !exists {
			continue
		} // deleted or changed subscription definition
		candidate := s.candidates[index]
		if s.spec.Kind == "mihomo" {
			var proxy runtimeProxy
			if published != nil {
				found := false
				for _, name := range candidate.Names {
					if value, exists := published[name]; exists {
						proxy, found = value, true
						break
					}
				}
				if !found {
					continue
				}
			} else {
				if err := s.reader.ReadJSON(ctx, "/proxies/"+url.PathEscape(candidate.Name), &proxy); err != nil {
					return snapshot, err
				}
			}
			if !leafType(proxy.Type) {
				return snapshot, fmt.Errorf("history candidate %q is no longer a leaf exit", candidate.Name)
			}
			candidate.Hints = s.hints(proxy, snapshot.FetchedAt)
		}
		snapshot.Candidates = append(snapshot.Candidates, candidate)
	}
	return snapshot, nil
}

func (s *Source) Expand(ctx context.Context, spec SourceSpec, seen []string) (CandidateSnapshot, error) {
	snapshot := CandidateSnapshot{Source: s.spec.Kind, FetchedAt: time.Now().UTC(), Complete: true}
	if err := s.readWeights(ctx); err != nil {
		return snapshot, err
	}
	used := make(map[string]bool, len(seen))
	for _, id := range seen {
		used[id] = true
	}
	var proxies map[string]runtimeProxy
	if s.spec.Kind == "mihomo" {
		proxies = make(map[string]runtimeProxy)
		if spec.Provider != "" {
			var err error
			proxies, err = s.providerProxies(ctx, spec.Provider)
			if err != nil {
				return snapshot, err
			}
		} else {
			var all struct {
				Proxies map[string]runtimeProxy `json:"proxies"`
			}
			if err := s.reader.ReadJSON(ctx, "/proxies", &all); err != nil {
				return snapshot, err
			}
			if all.Proxies == nil {
				return snapshot, errors.New("Mihomo snapshot has no proxy inventory")
			}
			proxies = all.Proxies
			if spec.Group != "" {
				group, exists := proxies[spec.Group]
				if !exists || group.All == nil {
					return snapshot, errors.New("Mihomo candidate group does not exist")
				}
				members := make(map[string]runtimeProxy)
				visited := make(map[string]bool)
				var visit func(string)
				visit = func(name string) {
					if visited[name] {
						return
					}
					visited[name] = true
					proxy, exists := proxies[name]
					if !exists {
						return
					}
					if proxy.All != nil {
						for _, child := range proxy.All {
							visit(child)
						}
						return
					}
					members[name] = proxy
				}
				for _, name := range group.All {
					visit(name)
				}
				proxies = members
			}
		}
	}
	for _, original := range s.candidates {
		if used[original.ID] {
			continue
		}
		candidate := original
		if s.spec.Kind == "mihomo" {
			var selected *runtimeProxy
			for _, name := range candidate.Names {
				if proxy, exists := proxies[name]; exists && leafType(proxy.Type) {
					selected = &proxy
					break
				}
			}
			if selected == nil {
				continue
			}
			candidate.Hints = s.hints(*selected, snapshot.FetchedAt)
		}
		snapshot.Candidates = append(snapshot.Candidates, candidate)
	}
	return snapshot, nil
}

func (s *Source) runtimeName(name string) string {
	if _, exists := s.byName[name]; exists {
		return name
	}
	if i := strings.LastIndex(name, " [Statsig "); i >= 0 && strings.HasSuffix(name, "]") {
		if _, exists := s.byName[name[:i]]; exists {
			return name[:i]
		}
	}
	return name
}

func (s *Source) providerProxies(ctx context.Context, name string) (map[string]runtimeProxy, error) {
	var response struct {
		Proxies []runtimeProxy `json:"proxies"`
	}
	if err := s.reader.ReadJSON(ctx, "/providers/proxies/"+url.PathEscape(name), &response); err != nil {
		return nil, err
	}
	if response.Proxies == nil {
		return nil, errors.New("Mihomo provider snapshot has no proxy list")
	}
	proxies := make(map[string]runtimeProxy, len(response.Proxies))
	for _, proxy := range response.Proxies {
		proxy.Name = s.runtimeName(proxy.Name)
		proxies[proxy.Name] = proxy
	}
	return proxies, nil
}

func (s *Source) readWeights(ctx context.Context) error {
	if s.weightsRead || s.spec.WeightGroup == "" {
		return nil
	}
	var response struct {
		Weights []struct {
			Name   string
			Weight float64
			Rank   string
		} `json:"weights"`
	}
	if err := s.reader.ReadJSON(ctx, "/group/"+url.PathEscape(s.spec.WeightGroup)+"/weights", &response); err != nil {
		return err
	}
	s.weights = make(map[string]float64, len(response.Weights))
	s.ranks = make(map[string]string, len(response.Weights))
	for _, item := range response.Weights {
		name := s.runtimeName(item.Name)
		s.weights[name] = item.Weight
		s.ranks[name] = item.Rank
	}
	s.weightsRead = true
	return nil
}

func (s *Source) hints(proxy runtimeProxy, fetched time.Time) MihomoHints {
	hints := MihomoHints{Alive: proxy.Alive, History: proxy.History, Extra: proxy.Extra, FetchedAt: fetched}
	if weight, exists := s.weights[proxy.Name]; exists {
		hints.Weight, hints.WeightGroup = &weight, s.spec.WeightGroup
		hints.Rank = s.ranks[proxy.Name]
	}
	return hints
}

// OrderByEvidence refines a method's stable ordering with observations about
// test cost. All candidates remain eligible, including unknown and failed ones.
func OrderByEvidence(candidates []Candidate) []Candidate {
	slices.SortStableFunc(candidates, compareCandidateEvidence)
	return candidates
}

func compareCandidateEvidence(a, b Candidate) int {
	state := func(c Candidate) int {
		if c.History != nil {
			if c.History.Verdict == Passed {
				return 0
			}
			if c.History.Verdict == Failed || c.History.Verdict == TimedOut {
				return 2
			}
		}
		return 1
	}
	if x, y := state(a), state(b); x != y {
		return x - y
	}
	if state(a) == 2 && !a.History.CheckedAt.Equal(b.History.CheckedAt) {
		if a.History.CheckedAt.Before(b.History.CheckedAt) {
			return -1
		}
		return 1
	}
	knownAlive := func(c Candidate) int {
		if len(c.Hints.History) == 0 || c.Hints.Alive == nil {
			return 1
		}
		if *c.Hints.Alive {
			return 0
		}
		return 2
	}
	if x, y := knownAlive(a), knownAlive(b); x != y {
		return x - y
	}
	// Missing observations form an explicit tier. Skipping a metric only for
	// pairs with missing data can create cycles with the next metric, violating
	// the sorting contract. Unknown exits remain eligible for fresh testing.
	if (a.Hints.Weight != nil) != (b.Hints.Weight != nil) {
		if a.Hints.Weight != nil {
			return -1
		}
		return 1
	}
	if a.Hints.Weight != nil && b.Hints.Weight != nil && *a.Hints.Weight != *b.Hints.Weight {
		if *a.Hints.Weight > *b.Hints.Weight {
			return -1
		}
		return 1
	}
	probeCost := func(c Candidate) time.Duration {
		if c.History == nil {
			return 0
		}
		return c.History.Duration
	}
	if x, y := probeCost(a), probeCost(b); x != y {
		if x == 0 {
			return 1
		}
		if y == 0 || x < y {
			return -1
		}
		return 1
	}
	lastDelay := func(c Candidate) uint16 {
		if len(c.Hints.History) == 0 {
			return 0
		}
		return c.Hints.History[len(c.Hints.History)-1].Delay
	}
	if x, y := lastDelay(a), lastDelay(b); x != y {
		if x == 0 {
			return 1
		}
		if y == 0 || x < y {
			return -1
		}
		return 1
	}
	return 0
}
