package smartobserve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

type serviceDefinition struct {
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
}

type serviceResolver struct {
	definitions []serviceDefinition
	hash        string
}

func loadServiceResolver(dir string) (serviceResolver, error) {
	r := serviceResolver{}
	data, err := os.ReadFile(filepath.Join(dir, "services.json"))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r.definitions); err != nil {
		return r, fmt.Errorf("decode observation services: %w", err)
	}
	seen := map[string]bool{}
	for i := range r.definitions {
		d := &r.definitions[i]
		if strings.TrimSpace(d.Name) == "" || len(d.Domains) == 0 {
			return r, errors.New("observation service needs name and domains")
		}
		for j, domain := range d.Domains {
			domain = strings.ToLower(strings.TrimSuffix(domain, "."))
			if domain == "" || strings.ContainsAny(domain, "/*?: []") {
				return r, fmt.Errorf("invalid observation service domain %q", domain)
			}
			if seen[domain] {
				return r, fmt.Errorf("ambiguous observation service domain %q", domain)
			}
			seen[domain], d.Domains[j] = true, domain
		}
	}
	r.hash = digest(r.definitions)
	return r, nil
}

// Domain grouping describes a network service, not an inferred application.
// Cross-domain services can be named explicitly without changing routing.
func (r serviceResolver) resolve(host string) (string, string) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || strings.ContainsAny(host, "/*? []") {
		return "", "unknown"
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String(), "destination_ip"
	}
	name, longest := "", 0
	for _, d := range r.definitions {
		for _, domain := range d.Domains {
			if (host == domain || strings.HasSuffix(host, "."+domain)) && len(domain) > longest {
				name, longest = d.Name, len(domain)
			}
		}
	}
	if name != "" {
		return name, "configured_domains"
	}
	if domain, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return domain, "registrable_domain"
	}
	return host, "host"
}

type TrafficGap struct {
	RuntimeID     string `json:"runtime_id"`
	BatchSequence uint64 `json:"batch_sequence"`
	Reason        string `json:"reason"`
	Expected      uint64 `json:"expected,omitempty"`
	Observed      uint64 `json:"observed,omitempty"`
}

type ServiceRoute struct {
	Host        string   `json:"host"`
	Network     string   `json:"network"`
	Chains      []string `json:"chains"`
	Connections uint64   `json:"connections"`
	Upload      int64    `json:"upload"`
	Download    int64    `json:"download"`
}

type ServiceWindow struct {
	Sequence     uint64         `json:"sequence"`
	Start        time.Time      `json:"start"`
	At           time.Time      `json:"at"`
	Duration     string         `json:"duration"`
	Upload       int64          `json:"upload"`
	Download     int64          `json:"download"`
	UploadRate   float64        `json:"upload_bytes_per_second"`
	DownloadRate float64        `json:"download_bytes_per_second"`
	Connections  uint64         `json:"connections"`
	Routes       []ServiceRoute `json:"routes,omitempty"`
}

type ServiceBandwidth struct {
	SourceIP                                string          `json:"source_ip"`
	Service                                 string          `json:"service"`
	ServiceBasis                            string          `json:"service_basis"`
	ServiceMapSHA256                        string          `json:"service_map_sha256,omitempty"`
	RuntimeID                               string          `json:"runtime_id"`
	CoreVersion                             string          `json:"core_version"`
	FirstAt                                 time.Time       `json:"first_at"`
	LastAt                                  time.Time       `json:"last_at"`
	EvidenceAge                             string          `json:"evidence_age"`
	SampleWindows                           uint64          `json:"sample_windows"`
	Upload                                  int64           `json:"upload"`
	Download                                int64           `json:"download"`
	LastUploadRate                          float64         `json:"last_upload_bytes_per_second"`
	LastDownloadRate                        float64         `json:"last_download_bytes_per_second"`
	PeakUploadRate                          float64         `json:"peak_upload_bytes_per_second"`
	PeakDownloadRate                        float64         `json:"peak_download_bytes_per_second"`
	PeakAt                                  time.Time       `json:"peak_at"`
	RateBasis                               string          `json:"rate_basis"`
	ObservedDuration                        string          `json:"observed_duration"`
	NoDownloadDuration                      string          `json:"no_download_duration"`
	LongestNoDownloadDuration               string          `json:"longest_no_download_duration"`
	Windows                                 []ServiceWindow `json:"windows,omitempty"`
	lastSequence                            uint64
	duration, quiet, quietRun, longestQuiet time.Duration
}

func matchesTraffic(e Event, f Filter, service string) bool {
	contains := func(s string) bool {
		for _, c := range e.Traffic.Chains {
			if c == s {
				return true
			}
		}
		return false
	}
	return (f.SourceIP == "" || e.SourceIP == f.SourceIP) && (f.Service == "" || service == f.Service) &&
		(f.Group == "" || contains(f.Group)) && (f.Node == "" || contains(f.Node)) &&
		(f.Target == "" || e.Destination == f.Target) && (f.Network == "" || e.Network == f.Network) && (f.CoreVersion == "" || e.CoreVersion == f.CoreVersion)
}

func queryServiceTraffic(s *store, dir string, f Filter, now time.Time, result *Result) error {
	resolver, err := loadServiceResolver(dir)
	if err != nil {
		return err
	}
	rows := map[string]*ServiceBandwidth{}
	rewards := newBandwidthRewards(now, result.RewardPolicy)
	previousBatch := map[string]uint64{}
	err = s.visitTraffic(f.Since, f.Until, func(parts []Event) error {
		if len(parts) == 0 {
			return nil
		}
		base := parts[0]
		t := base.Traffic
		if prev := previousBatch[t.RuntimeID]; prev != 0 && t.BatchSequence > prev+1 {
			result.TrafficGaps = append(result.TrafficGaps, TrafficGap{RuntimeID: t.RuntimeID, BatchSequence: t.BatchSequence, Reason: "missing_batches", Expected: t.BatchSequence - prev - 1})
		}
		previousBatch[t.RuntimeID] = t.BatchSequence
		complete := uint64(len(parts)) == t.PartCount
		// Use only the observed length for allocation. This validates part
		// indices and restores producer order across independent detail files.
		ordered := make([]*Event, len(parts))
		clocks := map[uint64]TrafficWindow{}
		for i := range parts {
			p := parts[i].Traffic
			if p.RuntimeID != t.RuntimeID || p.BatchSequence != t.BatchSequence || p.PartCount != t.PartCount ||
				parts[i].CoreVersion != base.CoreVersion || p.PartIndex >= uint64(len(ordered)) || ordered[p.PartIndex] != nil {
				complete = false
			} else {
				ordered[p.PartIndex] = &parts[i]
			}
			for _, w := range p.Windows {
				if old, ok := clocks[w.Sequence]; ok && (old.Duration != w.Duration || !old.Start.Equal(w.Start) || !old.At.Equal(w.At)) {
					complete = false
				}
				clocks[w.Sequence] = w
			}
		}
		if !complete {
			result.TrafficGaps = append(result.TrafficGaps, TrafficGap{RuntimeID: t.RuntimeID, BatchSequence: t.BatchSequence, Reason: "incomplete_or_inconsistent_batch", Expected: t.PartCount, Observed: uint64(len(parts))})
			// Keep raw evidence available, but never turn missing cells into zero.
			if f.IncludeEvents {
				for _, e := range parts {
					service, _ := resolver.resolve(e.Destination)
					if matchesTraffic(e, f, service) {
						result.Events = append(result.Events, e)
					}
				}
			}
			return nil
		}
		windows := map[string]map[uint64]*ServiceWindow{}
		rewardWindows := map[rewardWindowKey]*BandwidthRewardEvidence{}
		for _, part := range ordered {
			e := *part
			service, basis := resolver.resolve(e.Destination)
			if !matchesTraffic(e, f, service) {
				continue
			}
			if f.IncludeEvents {
				result.Events = append(result.Events, e)
			}
			if len(e.Traffic.Windows) == 0 {
				continue
			}
			if e.SourceIP == "" || service == "" {
				result.UnattributedTrafficParts++
				continue
			}
			key := digest([]string{t.RuntimeID, e.CoreVersion, e.SourceIP, service})
			if rows[key] == nil {
				rows[key] = &ServiceBandwidth{SourceIP: e.SourceIP, Service: service, ServiceBasis: basis, ServiceMapSHA256: resolver.hash, RuntimeID: t.RuntimeID, CoreVersion: e.CoreVersion, RateBasis: "aligned_sample_window"}
			}
			if rows[key].ServiceBasis != basis {
				rows[key].ServiceBasis = "mixed"
			}
			if windows[key] == nil {
				windows[key] = map[uint64]*ServiceWindow{}
			}
			for _, w := range e.Traffic.Windows {
				if !f.Since.IsZero() && w.At.Before(f.Since) || !f.Until.IsZero() && !w.At.Before(f.Until) {
					continue
				}
				rewards.add(rewardWindows, e, w, service, basis, resolver.hash)
				v := windows[key][w.Sequence]
				if v == nil {
					v = &ServiceWindow{Sequence: w.Sequence, Start: w.Start, At: w.At, Duration: w.Duration}
					windows[key][w.Sequence] = v
				}
				v.Upload += w.Upload
				v.Download += w.Download
				v.Connections += w.Connections
				if f.IncludeEvents {
					v.Routes = append(v.Routes, ServiceRoute{Host: e.Destination, Network: e.Network, Chains: e.Traffic.Chains, Connections: w.Connections, Upload: w.Upload, Download: w.Download})
				}
			}
		}
		rewards.observeBatch(rewardWindows)
		for key, bySequence := range windows {
			sequences := make([]uint64, 0, len(bySequence))
			for seq := range bySequence {
				sequences = append(sequences, seq)
			}
			sort.Slice(sequences, func(i, j int) bool { return sequences[i] < sequences[j] })
			r := rows[key]
			for _, seq := range sequences {
				w := bySequence[seq]
				d, _ := time.ParseDuration(w.Duration)
				w.UploadRate, w.DownloadRate = float64(w.Upload)/d.Seconds(), float64(w.Download)/d.Seconds()
				if r.SampleWindows == 0 {
					r.FirstAt = w.Start
				}
				r.SampleWindows++
				r.LastAt = w.At
				r.Upload += w.Upload
				r.Download += w.Download
				r.duration += d
				r.LastUploadRate, r.LastDownloadRate = w.UploadRate, w.DownloadRate
				if w.UploadRate > r.PeakUploadRate {
					r.PeakUploadRate = w.UploadRate
				}
				if w.DownloadRate > r.PeakDownloadRate || r.PeakAt.IsZero() {
					r.PeakDownloadRate = w.DownloadRate
					r.PeakAt = w.At
				}
				if seq != r.lastSequence+1 {
					r.quietRun = 0
				}
				if w.Download == 0 {
					r.quiet += d
					r.quietRun += d
					if r.quietRun > r.longestQuiet {
						r.longestQuiet = r.quietRun
					}
				} else {
					r.quietRun = 0
				}
				r.lastSequence = seq
				if f.IncludeEvents {
					r.Windows = append(r.Windows, *w)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	result.BandwidthRewards = rewards.rows()
	for _, r := range rows {
		if r.SampleWindows == 0 {
			continue
		}
		r.ObservedDuration, r.NoDownloadDuration, r.LongestNoDownloadDuration = r.duration.String(), r.quiet.String(), r.longestQuiet.String()
		r.EvidenceAge = now.Sub(r.LastAt).String()
		result.ServiceBandwidth = append(result.ServiceBandwidth, *r)
	}
	sort.Slice(result.ServiceBandwidth, func(i, j int) bool {
		a, b := result.ServiceBandwidth[i], result.ServiceBandwidth[j]
		return strings.Join([]string{a.SourceIP, a.Service, a.RuntimeID}, "\x00") < strings.Join([]string{b.SourceIP, b.Service, b.RuntimeID}, "\x00")
	})
	return nil
}
