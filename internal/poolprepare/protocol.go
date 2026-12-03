package poolprepare

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"
)

const ProtocolVersion = 1
const DefaultTestDuration = 15 * time.Minute

type BudgetMode string

const (
	TimeBudget BudgetMode = "time"
	ExitBudget BudgetMode = "exit_count"
)

// Budget applies to one complete run, including discovery, ordering and all
// probe steps. Exit budgets count distinct exits when communication starts.
type Budget struct {
	Mode     BudgetMode    `json:"mode"`
	Duration time.Duration `json:"duration_ns,omitempty"`
	Exits    int           `json:"exits,omitempty"`
}

type InsufficientAction string

const (
	PublishCurrent InsufficientAction = "publish_current"
	PublishEmpty   InsufficientAction = "publish_empty"
	FailDelivery   InsufficientAction = "fail"
)

type DeliveryPolicy struct {
	Minimum        int                `json:"minimum"`
	OnInsufficient InsufficientAction `json:"on_insufficient"`
}

// Step describes the communication method's own bounded attempts/fallback.
// The runner never invents a retry or accepts another method's verdict.
type Step struct {
	ID         string        `json:"id"`
	Timeout    time.Duration `json:"timeout_ns"`
	Attempts   int           `json:"attempts"`
	RetryDelay time.Duration `json:"retry_delay_ns,omitempty"`
	Fallback   string        `json:"fallback,omitempty"`
}

type SourceSpec struct {
	Kind            string `json:"kind"` // input or mihomo
	Provider        string `json:"provider,omitempty"`
	Group           string `json:"group,omitempty"`
	WeightGroup     string `json:"weight_group,omitempty"`
	HistoryProvider string `json:"history_provider,omitempty"`
}

type TestDefinition struct {
	ID          string         `json:"id"`
	Version     int            `json:"version"`
	Source      SourceSpec     `json:"source"`
	Delivery    DeliveryPolicy `json:"delivery"`
	Budget      Budget         `json:"budget"`
	ExitTimeout time.Duration  `json:"exit_timeout_ns"`
	Steps       []Step         `json:"steps"`
}

type Verdict string

const (
	Passed    Verdict = "passed"
	Failed    Verdict = "failed"
	TimedOut  Verdict = "timeout"
	Cancelled Verdict = "cancelled"
)

type DelayObservation struct {
	Time  time.Time `json:"time"`
	Delay uint16    `json:"delay"`
}

type URLHistory struct {
	Alive   bool               `json:"alive"`
	History []DelayObservation `json:"history"`
}

// Hints describe other observations, never this test's admission verdict.
// Nil fields and empty histories mean unknown, not success or failure.
type MihomoHints struct {
	Alive       *bool                 `json:"alive,omitempty"`
	History     []DelayObservation    `json:"history,omitempty"`
	Extra       map[string]URLHistory `json:"extra,omitempty"`
	Rank        string                `json:"rank,omitempty"`
	Weight      *float64              `json:"weight,omitempty"`
	WeightGroup string                `json:"weight_group,omitempty"`
	FetchedAt   time.Time             `json:"fetched_at,omitempty"`
}

type Candidate struct {
	ID         string         `json:"id"` // definition + dialer-chain fingerprint
	Name       string         `json:"name"`
	Names      []string       `json:"names"` // selectable aliases; tested once
	Definition map[string]any `json:"-"`
	History    *HistoryRecord `json:"history,omitempty"`
	Hints      MihomoHints    `json:"hints,omitempty"`
}

type ExitRef struct {
	ID    string   `json:"id"`
	Names []string `json:"names"`
}

type CandidateSnapshot struct {
	Source     string      `json:"source"`
	FetchedAt  time.Time   `json:"fetched_at"`
	Complete   bool        `json:"complete"`
	Candidates []Candidate `json:"-"`
}

type CandidateSource interface {
	Resolve(context.Context, []ExitRef) (CandidateSnapshot, error)
	Expand(context.Context, SourceSpec, []string) (CandidateSnapshot, error)
}

// ProbeTransport pins every request to the selected exit, without switching a
// shared live selector. The runner owns its lifetime and isolated Mihomo session.
type ProbeTransport interface {
	HTTPClient(Candidate) (*http.Client, error)
	DialContext(context.Context, Candidate, string) (net.Conn, error)
	Err() error
	Close() error
}

type TransportFactory interface {
	Open(context.Context, []Candidate) (ProbeTransport, error)
}

type ProbeResult struct {
	ID         string            `json:"id"`
	Verdict    Verdict           `json:"verdict"`
	CheckedAt  time.Time         `json:"checked_at"`
	Duration   time.Duration     `json:"duration_ns"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Evidence   json.RawMessage   `json:"evidence,omitempty"`
	Reason     string            `json:"reason,omitempty"`
}

type CommunicationTest interface {
	Definition() TestDefinition
	Order(context.Context, []Candidate) ([]Candidate, error)
	Probe(context.Context, Candidate, ProbeTransport) (ProbeResult, error)
}

type HistoryRecord struct {
	Names      []string          `json:"names"`
	Verdict    Verdict           `json:"verdict"`
	CheckedAt  time.Time         `json:"checked_at"`
	Duration   time.Duration     `json:"duration_ns"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// History is scheduling input only. No record can enter Qualified without a
// fresh Passed result in this run, regardless of age or previous delivery.
type HistorySnapshot struct {
	ProtocolVersion int                      `json:"protocol_version"`
	TestID          string                   `json:"test_id"`
	TestVersion     int                      `json:"test_version"`
	InputRevision   string                   `json:"input_revision"`
	UpdatedAt       time.Time                `json:"updated_at"`
	Records         map[string]HistoryRecord `json:"records"`
}

type BudgetUsage struct {
	Mode      BudgetMode    `json:"mode"`
	Elapsed   time.Duration `json:"elapsed_ns"`
	Started   int           `json:"started"`
	Completed int           `json:"completed"`
	Cancelled int           `json:"cancelled"`
}

type DeliveryDecision struct {
	Minimum    int                `json:"minimum"`
	Qualified  int                `json:"qualified"` // distinct exits, not aliases
	Sufficient bool               `json:"sufficient"`
	Publish    bool               `json:"publish"`
	Action     InsufficientAction `json:"action,omitempty"`
}

type RunResult struct {
	ProtocolVersion int                 `json:"protocol_version"`
	TestID          string              `json:"test_id"`
	TestVersion     int                 `json:"test_version"`
	Definition      TestDefinition      `json:"definition"`
	Sources         []CandidateSnapshot `json:"sources"`
	Results         []ProbeResult       `json:"results"`
	Qualified       []Candidate         `json:"-"`
	Usage           BudgetUsage         `json:"usage"`
	StopReason      string              `json:"stop_reason"`
	Delivery        DeliveryDecision    `json:"delivery"`
	HistoryTested   int                 `json:"history_tested"`
	HistoryPassed   int                 `json:"history_passed"`
	ExpandedTested  int                 `json:"expanded_tested"`
	ExpandedPassed  int                 `json:"expanded_passed"`
	History         HistorySnapshot     `json:"-"`
}
