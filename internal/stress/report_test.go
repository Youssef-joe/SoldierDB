package stress

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const hostile = `<script>alert("x")</script> & </pre><img src=x onerror=alert(1)>`

// syntheticRun covers every chart type, a passing scenario, a failing one
// with a panic finding, and hostile strings in every free-text field.
func syntheticRun() *RunResult {
	ops := []OpStats{
		{Op: "get", Count: 120000, OpsPerSec: 40000, MeanNs: 2500, P50Ns: 1800, P90Ns: 4000, P99Ns: 15000, P999Ns: 90000, MaxNs: 2_000_000},
		{Op: "set " + hostile, Count: 3000, Errors: 2, OpsPerSec: 1000, MeanNs: 900000, P50Ns: 800000, P90Ns: 1_200_000, P99Ns: 4_000_000, P999Ns: 9_000_000, MaxNs: 30_000_000},
	}
	passing := ScenarioResult{
		Name: "kv-mixed-durable", Title: "Concurrent reads and writes", Proves: "Reads match writes.",
		Description: "Readers and writers.", Verified: []string{"values intact"}, Status: StatusPass,
		Config: []ConfigItem{{"Writers", "4"}}, FindingCounts: map[string]int{}, TotalOps: 123000, VerifiedReads: 99000,
		Headline: "41k ops/s", Ops: ops,
		Throughput: []ThroughputSeries{{Op: "get", PerSecond: []float64{39000, 41000, 40500}}, {Op: "set", PerSecond: []float64{900, 1100, 1000}}},
		DB:         &DBStats{TxID: 3000, Pages: 812, FreePages: 12, FileBytes: 812 * 4096},
	}
	failing := ScenarioResult{
		Name: "size-churn", Title: "Random sizes " + hostile, Proves: "Sizes work.", Description: "Churn " + hostile,
		Status: StatusFail, FindingCounts: map[string]int{FindingPanic: 3}, FindingsDropped: 1, TotalOps: 500,
		Headline: "2 of 500 writes ended in a panic",
		Notes:    []string{"note " + hostile},
		HeldUp:   []string{"recovered " + hostile},
		Findings: []Finding{
			{Kind: FindingPanic, Summary: "A write panicked " + hostile, Operation: "write #4: key 705 bytes + value 2994 bytes",
				Detail: "panic: pager: page data too large: 4929 " + hostile, Stack: "engine/pager.(*Pager).Put(…)\n\tengine/pager/pager.go:516",
				Reproduce: "go run ./cmd/soldierdb-stress -seed 42 -scenarios size-churn", CodeLocation: "engine/btree/tree.go " + hostile, KnownIssue: "#2"},
			{Kind: FindingPanic, Summary: "A write panicked " + hostile, Operation: "write #9: key 1 bytes + value 3000 bytes"},
		},
		Ops:        ops[:1],
		PageGrowth: []PageSample{{Seconds: 0, Pages: 2}, {Seconds: 1, Pages: 300, FreePages: 20, LiveBytes: 400000}, {Seconds: 2, Pages: 310, FreePages: 25, LiveBytes: 410000}},
	}
	crash := ScenarioResult{
		Name: "crash-recovery", Title: "Kill and recover", Status: StatusPass, FindingCounts: map[string]int{},
		Crash: &CrashSummary{Cycles: 3, Recovered: 3, KillDelaysMs: []int64{100, 300, 200}, CommitsPerCycle: []int64{4, 9, 7}},
	}
	scaling := ScenarioResult{
		Name: "reader-scaling", Title: "Scaling", Performance: true, Status: StatusPass, FindingCounts: map[string]int{},
		Scaling: []ScalingPoint{
			{Readers: 1, OpsPerSec: 500000, P99Ns: 3000}, {Readers: 2, OpsPerSec: 900000, P99Ns: 3500},
			{Readers: 1, WithWriter: true, OpsPerSec: 20000, P99Ns: 9_000_000}, {Readers: 2, WithWriter: true, OpsPerSec: 30000, P99Ns: 9_500_000},
		},
	}
	commit := ScenarioResult{
		Name: "commit-cost", Title: "Commit cost", Performance: true, Status: StatusPass, FindingCounts: map[string]int{},
		CommitCost: []CommitCostPoint{
			{Durable: true, BatchSize: 1, CommitsPerSec: 170, KeysPerSec: 170}, {Durable: false, BatchSize: 1, CommitsPerSec: 30000, KeysPerSec: 30000},
			{Durable: true, BatchSize: 10, CommitsPerSec: 160, KeysPerSec: 1600}, {Durable: false, BatchSize: 10, CommitsPerSec: 9000, KeysPerSec: 90000},
			{Durable: true, BatchSize: 100, CommitsPerSec: 90, KeysPerSec: 9000}, {Durable: false, BatchSize: 100, CommitsPerSec: 900, KeysPerSec: 90000},
		},
	}
	empty := ScenarioResult{Name: "empty", Title: "No data", Status: StatusSkipped, FindingCounts: map[string]int{},
		Throughput: []ThroughputSeries{{Op: "none"}}, PageGrowth: []PageSample{}}
	return &RunResult{
		Meta: RunMeta{
			StartedAt: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC), DurationSeconds: 61, Seed: 42, Profile: "quick",
			GitCommit: "abc123", GitBranch: "feat/stress-test", GoVersion: "go1.26", OS: "darwin", Arch: "arm64",
			CPUModel: "Test CPU " + hostile, Cores: 8, ReproduceCmd: "go run ./cmd/soldierdb-stress -seed 42 " + hostile,
		},
		Scenarios: []ScenarioResult{passing, failing, crash, scaling, commit, empty},
	}
}

func renderToString(t *testing.T, run *RunResult) string {
	t.Helper()
	var out bytes.Buffer
	if err := RenderReport(&out, run); err != nil {
		t.Fatalf("RenderReport: %v", err)
	}
	return out.String()
}

func TestReportIsWellFormedAndSelfContained(t *testing.T) {
	report := renderToString(t, syntheticRun())

	decoder := xml.NewDecoder(strings.NewReader(report))
	decoder.Strict = false
	decoder.AutoClose = xml.HTMLAutoClose
	decoder.Entity = xml.HTMLEntity
	for {
		_, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("report does not parse: %v", err)
		}
	}

	for _, forbidden := range []string{"http://", "https://", "<script", "<img", "NaN", "Inf", "+Inf"} {
		if strings.Contains(report, forbidden) {
			t.Errorf("report contains %q", forbidden)
		}
	}
	for _, section := range []string{
		"4 of 6 scenarios passed", "What held up well", "Key numbers", "Findings", "Known, tracked in #2", "observed 3 times",
		"Failing operation", "Likely code location", "Scenario details", "How the numbers were measured",
		"What this does and does not show", "Reproduce", "<svg", "Throughput over time", "File growth", "Commits per second",
		"Read throughput", "Latency", "Contents",
	} {
		if !strings.Contains(report, section) {
			t.Errorf("report lacks %q", section)
		}
	}
	if !strings.Contains(report, "&lt;script&gt;") {
		t.Error("hostile text was not escaped as expected")
	}
	if strings.Contains(report, "Where SoldierDB could be improved") {
		t.Error("report contains the dropped improvements section")
	}
}

func TestReportOmitsFindingsWhenEverythingPassed(t *testing.T) {
	run := syntheticRun()
	run.Scenarios = run.Scenarios[:1]
	report := renderToString(t, run)
	if strings.Contains(report, `id="findings"`) {
		t.Error("findings section rendered without findings")
	}
	if !strings.Contains(report, "1 of 1 scenarios passed") {
		t.Error("verdict missing")
	}
}

func TestRenderOnlyRoundTripReproducesReport(t *testing.T) {
	dir := t.TempDir()
	run := syntheticRun()
	jsonPath, htmlPath, err := WriteOutputs(dir, run)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadResults(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(t.TempDir())
	_, rebuiltPath, err := WriteOutputs(second, loaded)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := os.ReadFile(rebuiltPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, rebuilt) {
		t.Fatal("report rebuilt from results.json differs from the original")
	}
}

func TestLoadResultsRejectsMalformedFiles(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"broken.json":    `{"meta": `,
		"not-a-run.json": `{"something": "else"}`,
	}
	for name, content := range cases {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadResults(path); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestFormatHelpers(t *testing.T) {
	cases := map[string]string{
		formatCount(950):        "950",
		formatCount(1234):       "1.2k",
		formatCount(3_400_000):  "3.4M",
		formatNanos(850):        "850 ns",
		formatNanos(12_300):     "12.3 µs",
		formatNanos(3_400_000):  "3.4 ms",
		formatBytes(812 * 4096): "3.2 MiB",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
