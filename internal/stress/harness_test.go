package stress

import (
	"context"
	"strings"
	"testing"
	"time"
)

func testRunner(t *testing.T, profile Profile) *Runner {
	t.Helper()
	return &Runner{Profile: profile, Seed: 7, WorkDir: t.TempDir()}
}

func TestRunnerReportsPanickingAndHangingScenariosAndCarriesOn(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	scenarios := []Scenario{
		{
			Name: "panics-in-worker",
			Run: func(env *Env) error {
				env.Phase(time.Second,
					func(ctx context.Context) { panic("boom in worker") },
					func(ctx context.Context) { <-ctx.Done() },
				)
				return nil
			},
		},
		{
			Name: "panics-in-verification",
			Run:  func(env *Env) error { panic("boom in verification") },
		},
		{
			Name: "hangs",
			Run: func(env *Env) error {
				<-release
				return nil
			},
		},
		{
			Name: "passes",
			Run: func(env *Env) error {
				meter := env.NewMeter("op")
				worker := meter.Worker()
				worker.Observe(0, time.Microsecond, false)
				env.FinishMeter(meter, "", false)
				return nil
			},
		},
	}
	runner := testRunner(t, Profile{Name: "test"})
	runner.Watchdog = 300 * time.Millisecond
	started := time.Now()
	results := runner.Run(scenarios)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("run took %s; the hanging scenario was not abandoned", elapsed)
	}
	if len(results) != len(scenarios) {
		t.Fatalf("got %d results, want %d", len(results), len(scenarios))
	}

	wantKinds := []string{FindingPanic, FindingPanic, FindingHang}
	for index, kind := range wantKinds {
		result := results[index]
		if result.Status != StatusFail {
			t.Errorf("%s: status %s, want FAIL", result.Name, result.Status)
		}
		if result.FindingCounts[kind] != 1 {
			t.Errorf("%s: finding counts %v, want one %s", result.Name, result.FindingCounts, kind)
		}
	}
	if stack := results[0].Findings[0].Stack; !strings.Contains(stack, "harness_test.go") {
		t.Errorf("panic stack does not point at the panicking code:\n%s", stack)
	}
	if results[3].Status != StatusPass || results[3].TotalOps != 1 {
		t.Errorf("scenario after the failures: status %s, ops %d; want PASS with 1 op", results[3].Status, results[3].TotalOps)
	}
}

func TestRunnerMarksSkippedScenarios(t *testing.T) {
	results := testRunner(t, Profile{Name: "test"}).Run([]Scenario{
		{Name: "skips", Run: func(env *Env) error { return Skip("not here") }},
	})
	if results[0].Status != StatusSkipped || len(results[0].Findings) != 0 {
		t.Fatalf("status %s, findings %v; want SKIPPED without findings", results[0].Status, results[0].Findings)
	}
}

func TestFindingsAreCappedButCounted(t *testing.T) {
	results := testRunner(t, Profile{Name: "test"}).Run([]Scenario{{
		Name: "many-violations",
		Run: func(env *Env) error {
			for index := range maxStoredFindings + 15 {
				env.Violation("same problem", "occurrence %d", index)
			}
			return nil
		},
	}})
	result := results[0]
	if len(result.Findings) != maxStoredFindings || result.FindingsDropped != 15 || result.InvariantViolations() != maxStoredFindings+15 {
		t.Fatalf("stored %d, dropped %d, counted %d", len(result.Findings), result.FindingsDropped, result.InvariantViolations())
	}
}

func TestSelectScenarios(t *testing.T) {
	all := All()
	selected, err := SelectScenarios(all, "kv-mixed, crash-recovery")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, scenario := range selected {
		names = append(names, scenario.Name)
	}
	if got := strings.Join(names, ","); got != "kv-mixed-durable,kv-mixed-nosync,crash-recovery" {
		t.Fatalf("selected %s", got)
	}
	if _, err := SelectScenarios(all, "no-such-scenario"); err == nil {
		t.Fatal("unknown scenario name accepted")
	}
}

func TestSanitizePathsHidesHomeAndRepositoryPaths(t *testing.T) {
	text := repoRoot + "engine/btree/tree.go:116 and " + modulePrefix + "engine/pager.(*Pager).Put"
	got := sanitizePaths(text)
	if got != "engine/btree/tree.go:116 and engine/pager.(*Pager).Put" {
		t.Fatalf("sanitizePaths = %q", got)
	}
}
