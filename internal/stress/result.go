package stress

import "time"

// Status is the outcome of one scenario.
type Status string

const (
	StatusPass Status = "PASS"
	StatusFail Status = "FAIL"
	// StatusKnown means every finding of the scenario matches a known
	// upstream issue (see knownIssues). It fails the run only in strict
	// mode.
	StatusKnown   Status = "KNOWN"
	StatusSkipped Status = "SKIPPED"
)

// Finding kinds. Invariant findings mean the database returned wrong data;
// the others mean it misbehaved in a way that stopped or disturbed the run.
const (
	FindingInvariant = "invariant"
	FindingError     = "error"
	FindingPanic     = "panic"
	FindingHang      = "hang"
)

// maxStoredFindings bounds the findings kept per scenario. A broken invariant
// usually repeats thousands of times; the first few carry the information.
const maxStoredFindings = 20

// Finding is one problem observed during a scenario.
type Finding struct {
	Kind string `json:"kind"`
	// Summary is a plain-language sentence for a non-technical reader.
	Summary string `json:"summary"`
	// Detail is the technical description: error text, keys, sizes.
	Detail string `json:"detail,omitempty"`
	Stack  string `json:"stack,omitempty"`
	// Operation lists the parameters of the failing call (sizes, keys).
	Operation string `json:"operation,omitempty"`
	// Reproduce tells an engineer how to replay the failure.
	Reproduce string `json:"reproduce,omitempty"`
	// CodeLocation names the engine code most likely involved.
	CodeLocation string `json:"code_location,omitempty"`
	// KnownIssue is the upstream roadmap issue that already tracks the
	// problem, such as "#2", when there is one.
	KnownIssue string    `json:"known_issue,omitempty"`
	At         time.Time `json:"at"`
}

// ConfigItem is one labelled configuration value, kept as an ordered list so
// the report shows them in a meaningful order.
type ConfigItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// OpStats summarises one operation type. Latencies are in nanoseconds and
// time only the database call.
type OpStats struct {
	Op        string  `json:"op"`
	Count     uint64  `json:"count"`
	Errors    uint64  `json:"errors"`
	OpsPerSec float64 `json:"ops_per_sec"`
	MeanNs    float64 `json:"mean_ns"`
	P50Ns     uint64  `json:"p50_ns"`
	P90Ns     uint64  `json:"p90_ns"`
	P99Ns     uint64  `json:"p99_ns"`
	P999Ns    uint64  `json:"p999_ns"`
	MaxNs     uint64  `json:"max_ns"`
}

// ThroughputSeries holds completed operations per wall-clock second.
type ThroughputSeries struct {
	Op        string    `json:"op"`
	PerSecond []float64 `json:"per_second"`
}

// DBStats is the database state at the end of a scenario.
type DBStats struct {
	TxID      uint64 `json:"tx_id"`
	Pages     uint64 `json:"pages"`
	FreePages int    `json:"free_pages"`
	FileBytes int64  `json:"file_bytes"`
}

// ScalingPoint is one reader-scaling measurement.
type ScalingPoint struct {
	Readers    int     `json:"readers"`
	WithWriter bool    `json:"with_writer"`
	OpsPerSec  float64 `json:"ops_per_sec"`
	P99Ns      uint64  `json:"p99_ns"`
	// WriterCommitsPerSec is the background writer's rate, 0 without one.
	WriterCommitsPerSec float64 `json:"writer_commits_per_sec"`
}

// CommitCostPoint is one commit-cost measurement.
type CommitCostPoint struct {
	Durable       bool    `json:"durable"`
	BatchSize     int     `json:"batch_size"`
	CommitsPerSec float64 `json:"commits_per_sec"`
	KeysPerSec    float64 `json:"keys_per_sec"`
	P50Ns         uint64  `json:"p50_ns"`
	P99Ns         uint64  `json:"p99_ns"`
}

// PageSample records file growth at one moment of the size-churn scenario.
type PageSample struct {
	Seconds   float64 `json:"seconds"`
	Pages     uint64  `json:"pages"`
	FreePages int     `json:"free_pages"`
	LiveKeys  int     `json:"live_keys"`
	LiveBytes int64   `json:"live_bytes"`
}

// CrashSummary describes the crash-recovery cycles.
type CrashSummary struct {
	Cycles           int     `json:"cycles"`
	Recovered        int     `json:"recovered"`
	KillDelaysMs     []int64 `json:"kill_delays_ms"`
	CommitsPerCycle  []int64 `json:"commits_per_cycle"`
	AcknowledgedLast uint64  `json:"acknowledged_last"`
	// UnacknowledgedSurvived counts kills where the commit in flight was
	// already on disk although the child never printed it. That is allowed.
	UnacknowledgedSurvived int `json:"unacknowledged_survived"`
}

// ScenarioResult is everything one scenario produced.
type ScenarioResult struct {
	Name        string       `json:"name"`
	Title       string       `json:"title"`
	Proves      string       `json:"proves"`
	Description string       `json:"description"`
	Verified    []string     `json:"verified"`
	Performance bool         `json:"performance_only"`
	Config      []ConfigItem `json:"config"`
	Notes       []string     `json:"notes,omitempty"`
	// HeldUp lists what a scenario demonstrated even when it also found
	// problems, for the report's "What held up well" block.
	HeldUp []string `json:"held_up,omitempty"`

	Status          Status    `json:"status"`
	StartedAt       time.Time `json:"started_at"`
	DurationSeconds float64   `json:"duration_seconds"`

	Findings        []Finding      `json:"findings"`
	FindingsDropped int            `json:"findings_dropped"`
	FindingCounts   map[string]int `json:"finding_counts"`
	// KnownCounts counts the findings that match a known upstream issue,
	// by issue. They are included in FindingCounts too.
	KnownCounts map[string]int `json:"known_issue_counts,omitempty"`

	TotalOps      uint64 `json:"total_ops"`
	VerifiedReads uint64 `json:"verified_reads"`
	Headline      string `json:"headline"`

	Ops        []OpStats          `json:"ops"`
	Throughput []ThroughputSeries `json:"throughput,omitempty"`
	DB         *DBStats           `json:"db_stats,omitempty"`

	Scaling    []ScalingPoint    `json:"scaling,omitempty"`
	CommitCost []CommitCostPoint `json:"commit_cost,omitempty"`
	PageGrowth []PageSample      `json:"page_growth,omitempty"`
	Crash      *CrashSummary     `json:"crash,omitempty"`
}

// InvariantViolations returns how many invariant findings were seen, including
// the ones not stored.
func (r *ScenarioResult) InvariantViolations() int {
	return r.FindingCounts[FindingInvariant]
}

// RunMeta describes the machine, code and command behind a run.
type RunMeta struct {
	StartedAt       time.Time `json:"started_at"`
	DurationSeconds float64   `json:"duration_seconds"`
	Seed            uint64    `json:"seed"`
	Profile         string    `json:"profile"`
	GitCommit       string    `json:"git_commit"`
	GitBranch       string    `json:"git_branch"`
	// GitDirty reports uncommitted changes under engine/.
	GitDirty     bool     `json:"git_dirty"`
	GoVersion    string   `json:"go_version"`
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	CPUModel     string   `json:"cpu_model"`
	Cores        int      `json:"cores"`
	CommandLine  []string `json:"command_line"`
	ReproduceCmd string   `json:"reproduce_command"`
}

// RunResult is the content of results.json.
type RunResult struct {
	Meta      RunMeta          `json:"meta"`
	Scenarios []ScenarioResult `json:"scenarios"`
}

// onlyKnownFindings reports whether the scenario has findings and all of
// them, including the ones not stored, match a known issue.
func (r *ScenarioResult) onlyKnownFindings() bool {
	findings, known := 0, 0
	for _, count := range r.FindingCounts {
		findings += count
	}
	for _, count := range r.KnownCounts {
		known += count
	}
	return findings > 0 && known == findings
}

// Passed reports whether no scenario failed. Scenarios that only ran into
// known issues count as failed when strict is set.
func (r *RunResult) Passed(strict bool) bool {
	for _, scenario := range r.Scenarios {
		if scenario.Status == StatusFail || (strict && scenario.Status == StatusKnown) {
			return false
		}
	}
	return true
}

// KnownOnly returns how many scenarios ran into known issues and nothing
// else.
func (r *RunResult) KnownOnly() int {
	count := 0
	for _, scenario := range r.Scenarios {
		if scenario.Status == StatusKnown {
			count++
		}
	}
	return count
}
