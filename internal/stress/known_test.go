package stress

import (
	"context"
	"strings"
	"testing"
)

const (
	splitOverflowPanic = "panic: pager: page data too large: 4929"
	unrelatedPanic     = "panic: btree: unknown node type 0"
)

// withKnownIssues fills the table for one test. #2 and #5 are fixed, but they
// are real examples of how a finding is matched.
func withKnownIssues(t *testing.T) {
	t.Helper()
	saved := knownIssues
	t.Cleanup(func() { knownIssues = saved })
	knownIssues = []knownIssue{
		{Issue: "#2", Kind: FindingPanic, Match: "pager: page data too large", CodeLocation: "engine/btree/tree.go"},
		{Issue: "#5", Kind: FindingInvariant, Match: "pager: corrupt or incompatible database file: size ", CodeLocation: "engine/pager/pager.go"},
	}
}

func TestMatchKnownIssueNeedsKindAndText(t *testing.T) {
	withKnownIssues(t)
	known, ok := matchKnownIssue(FindingPanic, splitOverflowPanic)
	if !ok || known.Issue != "#2" {
		t.Fatalf("split overflow panic: got %q, %v; want #2", known.Issue, ok)
	}
	if known, ok := matchKnownIssue(FindingPanic, unrelatedPanic); ok {
		t.Errorf("unrelated panic matched %s", known.Issue)
	}
	// The same text in a finding of another kind is not the known panic.
	if known, ok := matchKnownIssue(FindingError, splitOverflowPanic); ok {
		t.Errorf("an error with the panic's text matched %s", known.Issue)
	}
	torn := "open: pager: corrupt or incompatible database file: size 12345"
	if known, ok := matchKnownIssue(FindingInvariant, torn); !ok || known.Issue != "#5" {
		t.Errorf("torn trailing page: got %q, %v; want #5", known.Issue, ok)
	}
	if known, ok := matchKnownIssue(FindingInvariant, "pager: corrupt or incompatible database file"); ok {
		t.Errorf("a corrupt file without a size problem matched %s", known.Issue)
	}
}

// reportPanics sends panic findings through an Env as size-churn does and
// returns the scenario result.
func reportPanics(t *testing.T, details ...string) ScenarioResult {
	t.Helper()
	result := &ScenarioResult{FindingCounts: map[string]int{}, KnownCounts: map[string]int{}}
	env := newEnv(context.Background(), Scenario{Name: "size-churn"}, result, testRunner(t, tinyProfile()), t.TempDir())
	for _, detail := range details {
		env.Report(Finding{Kind: FindingPanic, Summary: churnPanicSummary(detail), Detail: detail})
	}
	snapshot := env.snapshot()
	snapshot.Ops = []OpStats{{Op: churnOpNames[churnOpSet], Count: 1200}, {Op: churnOpNames[churnOpScan], Count: 50}}
	return snapshot
}

func TestSizeChurnLabelsOnlyTheSplitOverflowAsKnown(t *testing.T) {
	withKnownIssues(t)
	result := reportPanics(t, splitOverflowPanic, unrelatedPanic, splitOverflowPanic)
	if len(result.Findings) != 3 {
		t.Fatalf("got %d findings, want 3", len(result.Findings))
	}
	for index, want := range []string{"#2", "", "#2"} {
		finding := result.Findings[index]
		if finding.KnownIssue != want {
			t.Errorf("finding %d (%s): known issue %q, want %q", index, finding.Detail, finding.KnownIssue, want)
		}
		if located := finding.CodeLocation != ""; located != (want != "") {
			t.Errorf("finding %d (%s): code location %q", index, finding.Detail, finding.CodeLocation)
		}
	}
	if strings.Contains(result.Findings[1].Summary, "refuses further writes") {
		t.Errorf("unrelated panic got the split overflow's description: %s", result.Findings[1].Summary)
	}
	if result.KnownCounts["#2"] != 2 || result.FindingCounts[FindingPanic] != 3 {
		t.Errorf("counts: known %v, all %v; want 2 of 3", result.KnownCounts, result.FindingCounts)
	}
}

func TestSizeChurnHeadlineCountsKnownAndOtherPanicsApart(t *testing.T) {
	withKnownIssues(t)
	cases := []struct {
		details []string
		want    string
	}{
		{[]string{splitOverflowPanic, splitOverflowPanic}, "2 of 1.2k writes ended in a panic (known, #2)"},
		{[]string{unrelatedPanic, unrelatedPanic, unrelatedPanic}, "panics that match no known issue: 3"},
		{[]string{splitOverflowPanic, unrelatedPanic}, "1 of 1.2k writes ended in the known panic (#2); other panics: 1"},
	}
	for _, test := range cases {
		result := reportPanics(t, test.details...)
		if got := churnHeadline(&result); got != test.want {
			t.Errorf("%v: headline %q, want %q", test.details, got, test.want)
		}
	}
}

// findingScenario reports the given panic details and nothing else.
func findingScenario(name string, details ...string) Scenario {
	return Scenario{Name: name, Title: name, Run: func(env *Env) error {
		for _, detail := range details {
			env.Report(Finding{Kind: FindingPanic, Summary: "a panic", Detail: detail})
		}
		return nil
	}}
}

func TestScenarioWithOnlyKnownFindingsDoesNotFailTheRun(t *testing.T) {
	withKnownIssues(t)
	clean := Scenario{Name: "clean", Title: "clean", Run: func(env *Env) error { return nil }}
	results := testRunner(t, tinyProfile()).Run([]Scenario{
		clean,
		findingScenario("known-only", splitOverflowPanic, splitOverflowPanic),
		findingScenario("mixed", splitOverflowPanic, unrelatedPanic),
		findingScenario("new-only", unrelatedPanic),
	})
	want := []Status{StatusPass, StatusKnown, StatusFail, StatusFail}
	for index, result := range results {
		if result.Status != want[index] {
			t.Errorf("%s: status %s, want %s", result.Name, result.Status, want[index])
		}
	}

	knownRun := &RunResult{Scenarios: results[:2]}
	if !knownRun.Passed(false) {
		t.Error("a run with known issues only failed without -strict")
	}
	if knownRun.Passed(true) {
		t.Error("a run with known issues passed in strict mode")
	}
	if knownRun.KnownOnly() != 1 {
		t.Errorf("KnownOnly() = %d, want 1", knownRun.KnownOnly())
	}
	for _, strict := range []bool{false, true} {
		if (&RunResult{Scenarios: results}).Passed(strict) {
			t.Errorf("a run with a new finding passed (strict=%v)", strict)
		}
		if !(&RunResult{Scenarios: results[:1]}).Passed(strict) {
			t.Errorf("a clean run failed (strict=%v)", strict)
		}
	}
}

// Findings past the storage cap are counted too, so one unknown finding
// among many known ones still fails the scenario.
func TestKnownStatusCountsFindingsThatWereNotStored(t *testing.T) {
	withKnownIssues(t)
	details := make([]string, 0, maxStoredFindings+6)
	for len(details) < maxStoredFindings+5 {
		details = append(details, splitOverflowPanic)
	}
	results := testRunner(t, tinyProfile()).Run([]Scenario{
		findingScenario("known-many", details...),
		findingScenario("new-last", append(details, unrelatedPanic)...),
	})
	if results[0].Status != StatusKnown || results[0].FindingsDropped != 5 {
		t.Errorf("known-many: status %s, dropped %d; want KNOWN, 5", results[0].Status, results[0].FindingsDropped)
	}
	if results[1].Status != StatusFail {
		t.Errorf("new-last: status %s, want FAIL", results[1].Status)
	}
}

func TestReportShowsKnownOnlyRunAsKnown(t *testing.T) {
	run := syntheticRun()
	run.Scenarios = run.Scenarios[:2]
	run.Scenarios[1].Status = StatusKnown
	run.Scenarios[1].KnownCounts = map[string]int{"#2": 3}
	report := renderToString(t, run)
	for _, want := range []string{
		`class="verdict known"`, "1 of 2 scenarios passed", "No new issues were observed in this run.",
		"already tracked", `class="badge known">KNOWN<`, "Known, tracked in #2",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report lacks %q", want)
		}
	}
}
