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

func TestMatchKnownIssueNeedsKindAndText(t *testing.T) {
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
