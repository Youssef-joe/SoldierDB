package stress

import (
	"testing"
	"time"
)

// tinyProfile keeps every scenario to a fraction of a second.
func tinyProfile() Profile {
	return Profile{
		Name:            "tiny",
		Duration:        300 * time.Millisecond,
		KVWriters:       2,
		KVReaders:       2,
		KVKeysPerWriter: 60,
		BankAccounts:    20,
		BankWriters:     2,
		BankReaders:     2,
		ChurnKeyPool:    40,
		ChurnReaders:    1,
		SQLWorkers:      2,
		SQLRowCap:       40,
		ScalingKeys:     200,
		ScalingReaders:  []int{1, 2},
		ScalingPhase:    60 * time.Millisecond,
		CommitPhase:     60 * time.Millisecond,
		CommitKeyPool:   200,
	}
}

func TestSmokeEveryScenarioExceptCrashRecovery(t *testing.T) {
	var scenarios []Scenario
	for _, scenario := range All() {
		if scenario.Name != "crash-recovery" {
			scenarios = append(scenarios, scenario)
		}
	}
	results := testRunner(t, tinyProfile()).Run(scenarios)
	if len(results) != len(scenarios) {
		t.Fatalf("got %d results, want %d", len(results), len(scenarios))
	}
	for _, result := range results {
		if result.TotalOps == 0 {
			t.Errorf("%s recorded no operations", result.Name)
		}
		if result.DurationSeconds <= 0 || result.Headline == "" {
			t.Errorf("%s: duration %v, headline %q", result.Name, result.DurationSeconds, result.Headline)
		}
		if result.Name == "size-churn" {
			// The engine may panic on large entries (known upstream defect);
			// the harness must turn that into findings, not crash or hang.
			for kind := range result.FindingCounts {
				if kind != FindingPanic {
					t.Errorf("size-churn reported %s findings: %+v", kind, result.Findings)
				}
			}
			if len(result.PageGrowth) == 0 {
				t.Error("size-churn recorded no page samples")
			}
			continue
		}
		if result.Status != StatusPass {
			t.Errorf("%s: status %s, findings %+v", result.Name, result.Status, result.Findings)
		}
	}
}
