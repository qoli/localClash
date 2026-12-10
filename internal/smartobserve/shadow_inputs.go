package smartobserve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"localclash/internal/smartexternal"
)

// Host roles describe candidate workloads, not routing intent or proof of demand.
type HostRoleRule struct {
	ID     string `json:"id"`
	Host   string `json:"host"`
	Match  string `json:"match"`
	Role   string `json:"role"`
	Reason string `json:"reason"`
}

type HostRolePolicy struct {
	SchemaVersion int            `json:"schema_version"`
	Version       string         `json:"version"`
	Rules         []HostRoleRule `json:"rules"`
}

type HostRoleMatch struct {
	Host    string `json:"host"`
	Role    string `json:"role"`
	Basis   string `json:"basis"`
	RuleID  string `json:"rule_id,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Reason  string `json:"reason"`
}

func defaultHostRoles() HostRolePolicy {
	return HostRolePolicy{SchemaVersion: 1, Version: "candidate-host-roles-v1", Rules: []HostRoleRule{
		{"github-release-assets", "release-assets.githubusercontent.com", "exact", "artifact_download", "candidate software asset host; each request's size and demand remain unknown"},
		{"github-source-archive", "codeload.github.com", "exact", "artifact_download", "candidate source archive host; a host match does not prove a bulk request"},
		{"python-artifacts", "files.pythonhosted.org", "exact", "artifact_download", "candidate package asset host; actual delivered bytes determine the evidence"},
		{"youtube-media", "googlevideo.com", "suffix", "media_segment", "candidate media delivery; segment gaps are not evidence of a stall"},
		{"figma-static-assets", "static.figma.com", "exact", "startup_asset", "candidate startup asset host; short large bursts are retained"},
	}}
}

func observationHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(raw, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String(), nil
	}
	if host == "" || strings.TrimSpace(host) != host || strings.ContainsAny(host, "/*?: []\\") {
		return "", fmt.Errorf("invalid exact observation host %q", raw)
	}
	return host, nil
}

func validateHostRoles(p *HostRolePolicy) error {
	if p.SchemaVersion != 1 || strings.TrimSpace(p.Version) == "" || p.Rules == nil {
		return errors.New("host roles require schema_version 1 and a version")
	}
	ids, patterns := map[string]bool{}, map[string]bool{}
	for i := range p.Rules {
		r := &p.Rules[i]
		host, err := observationHost(r.Host)
		if err != nil {
			return err
		}
		r.Host = host
		if r.ID == "" || ids[r.ID] || r.Reason == "" || (r.Match != "exact" && r.Match != "suffix") {
			return errors.New("host role needs a unique id, exact/suffix match and reason")
		}
		switch r.Role {
		case "artifact_download", "media_segment", "startup_asset", "control", "mixed", "unknown":
		default:
			return fmt.Errorf("unsupported host role %q", r.Role)
		}
		key := r.Match + "/" + r.Host
		if patterns[key] {
			return fmt.Errorf("duplicate host role pattern %s", key)
		}
		ids[r.ID], patterns[key] = true, true
	}
	return nil
}

func (p HostRolePolicy) match(raw string) HostRoleMatch {
	host := strings.ToLower(strings.TrimSuffix(raw, "."))
	out := HostRoleMatch{Host: host, Role: "unknown", Basis: "unclassified", Reason: "host alone does not establish workload or application demand"}
	best, exact := -1, false
	for _, r := range p.Rules {
		matches := host == r.Host || r.Match == "suffix" && strings.HasSuffix(host, "."+r.Host)
		isExact := r.Match == "exact"
		if matches && (len(r.Host) > best || len(r.Host) == best && isExact && !exact) {
			best, exact = len(r.Host), isExact
			out = HostRoleMatch{Host: host, Role: r.Role, Basis: "candidate_host_hint", RuleID: r.ID, Pattern: r.Match + ":" + r.Host, Reason: r.Reason}
		}
	}
	return out
}

type DeliveryScope struct {
	smartexternal.Identity
	SourceIP      string   `json:"source_ip"`
	Service       string   `json:"service"`
	Network       string   `json:"network"`
	AddressFamily string   `json:"address_family"`
	Chains        []string `json:"chains"`
}

func (s DeliveryScope) key() string { return digest(s) }

type DemandBasis struct {
	Kind      string `json:"kind"`
	Reference string `json:"reference"`
}

// Content progress must come from an application/endpoint or verified operator
// observation. Router payload bytes cannot silently stand in for deduplicated
// HTTP content, ranges, retries or an application's remaining work.
type DeliveryDemand struct {
	SchemaVersion          int           `json:"schema_version"`
	Reporter               string        `json:"reporter"`
	TaskID                 string        `json:"task_id"`
	Scope                  DeliveryScope `json:"scope"`
	Host                   string        `json:"host"`
	StartedAt              time.Time     `json:"started_at"`
	Deadline               time.Time     `json:"deadline"`
	ObservedAt             time.Time     `json:"observed_at"`
	ReceivedAt             time.Time     `json:"received_at"`
	ExpectedContentBytes   *int64        `json:"expected_content_bytes"`
	ExpectedBasis          DemandBasis   `json:"expected_basis"`
	DemandBasis            DemandBasis   `json:"demand_basis"`
	DeadlineDemandBasis    DemandBasis   `json:"deadline_demand_basis"`
	DemandAtDeadline       string        `json:"demand_at_deadline"`
	ContentBytesByDeadline *int64        `json:"content_bytes_by_deadline"`
	ProgressBasis          DemandBasis   `json:"progress_basis"`
	PathAttribution        string        `json:"path_attribution"`
	PathBasis              DemandBasis   `json:"path_basis"`
	CompletedAt            *time.Time    `json:"completed_at,omitempty"`
	FinalContentBytes      *int64        `json:"final_content_bytes,omitempty"`
	RetryCount             *uint64       `json:"retry_count,omitempty"`
}

func (d DeliveryDemand) key() string {
	return digest([]string{d.Reporter, d.Scope.SourceIP, d.TaskID})
}

func (d DeliveryDemand) targetKey() string {
	return digest([]any{d.Host, d.StartedAt, d.Deadline, d.Scope.SourceIP, d.Scope.Service})
}

func validateDeliveryDemand(d *DeliveryDemand) error {
	if d.SchemaVersion != 1 || d.Reporter == "" || d.TaskID == "" || d.StartedAt.IsZero() || !d.Deadline.After(d.StartedAt) ||
		d.ObservedAt.Before(d.StartedAt) || d.ReceivedAt.IsZero() || d.ReceivedAt.Before(d.ObservedAt) {
		return errors.New("delivery demand lacks task identity, deadline or consistent observation/receipt clocks")
	}
	host, err := observationHost(d.Host)
	if err != nil {
		return err
	}
	d.Host = host
	s := &d.Scope
	ip, err := netip.ParseAddr(s.SourceIP)
	if err != nil || s.RuntimeID == "" || s.ConfigurationID == "" || s.CoreVersion == "" || s.Service == "" || len(s.Chains) == 0 ||
		(s.Network != "tcp" && s.Network != "udp") || (s.AddressFamily != "ipv4" && s.AddressFamily != "ipv6" && s.AddressFamily != "unknown") {
		return errors.New("delivery demand needs a complete source/service/protocol/chain/runtime scope")
	}
	s.SourceIP = ip.Unmap().String()
	for _, hop := range s.Chains {
		if hop == "" {
			return errors.New("delivery demand has an empty chain hop")
		}
	}
	for _, count := range []*int64{d.ExpectedContentBytes, d.ContentBytesByDeadline, d.FinalContentBytes} {
		if count != nil && *count < 0 {
			return errors.New("delivery content byte counts cannot be negative")
		}
	}
	if d.ExpectedContentBytes != nil && *d.ExpectedContentBytes == 0 {
		return errors.New("a delivery target must contain positive expected content bytes")
	}
	switch d.DemandAtDeadline {
	case "confirmed_active", "not_required", "unknown":
	default:
		return errors.New("demand_at_deadline requires confirmed_active, not_required or unknown")
	}
	if d.PathAttribution != "single_path_confirmed" && d.PathAttribution != "unknown" {
		return errors.New("path_attribution requires single_path_confirmed or unknown")
	}
	if d.ContentBytesByDeadline != nil && d.ObservedAt.Before(d.Deadline) {
		return errors.New("deadline content progress cannot be reported before the deadline")
	}
	if d.CompletedAt != nil && (d.CompletedAt.Before(d.StartedAt) || d.CompletedAt.After(d.ObservedAt)) {
		return errors.New("delivery completion is outside the observed task interval")
	}
	if d.FinalContentBytes != nil && d.ContentBytesByDeadline != nil && *d.FinalContentBytes < *d.ContentBytesByDeadline {
		return errors.New("final deduplicated content progress cannot be less than deadline progress")
	}
	if d.CompletedAt != nil && !d.CompletedAt.After(d.Deadline) && d.ExpectedContentBytes != nil && d.FinalContentBytes != nil && *d.FinalContentBytes >= *d.ExpectedContentBytes && d.ContentBytesByDeadline != nil && *d.ContentBytesByDeadline < *d.ExpectedContentBytes {
		return errors.New("early completion conflicts with a deadline content shortfall")
	}
	return nil
}

type deliveryDemandFile struct {
	SchemaVersion int              `json:"schema_version"`
	Records       []DeliveryDemand `json:"records"`
}

type shadowInputs struct {
	roles      HostRolePolicy
	roleHash   string
	roleSource string
	demands    []DeliveryDemand
	demandHash string
	resolver   serviceResolver
}

func decodeShadowInput(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("observation input must contain exactly one JSON document")
	}
	return nil
}

func loadShadowInputs(dir string) (shadowInputs, error) {
	in := shadowInputs{roles: defaultHostRoles(), roleSource: "builtin_candidate_hints"}
	raw, err := os.ReadFile(filepath.Join(dir, "host-roles.json"))
	if err == nil {
		in.roles = HostRolePolicy{}
		if err := decodeShadowInput(raw, &in.roles); err != nil {
			return in, fmt.Errorf("host roles: %w", err)
		}
		in.roleSource = "configured_host_roles"
	} else if !errors.Is(err, os.ErrNotExist) {
		return in, err
	}
	if err := validateHostRoles(&in.roles); err != nil {
		return in, err
	}
	in.roleHash = digest(in.roles)
	in.resolver, err = loadServiceResolver(dir)
	if err != nil {
		return in, err
	}
	raw, err = os.ReadFile(filepath.Join(dir, "delivery-demands.json"))
	if errors.Is(err, os.ErrNotExist) {
		return in, nil
	}
	if err != nil {
		return in, err
	}
	var file deliveryDemandFile
	if err := decodeShadowInput(raw, &file); err != nil {
		return in, fmt.Errorf("delivery demands: %w", err)
	}
	if file.SchemaVersion != 1 {
		return in, errors.New("delivery demands require schema_version 1")
	}
	for i := range file.Records {
		if err := validateDeliveryDemand(&file.Records[i]); err != nil {
			return in, fmt.Errorf("delivery demand %d: %w", i, err)
		}
	}
	in.demands, in.demandHash = file.Records, digest(file)
	return in, nil
}
