// Package stress is a stress-test harness for SoldierDB. It runs concurrent
// workloads against the engine, checks every answer against an oracle or an
// invariant, measures throughput and latency, and renders the results as
// JSON and as a self-contained HTML report.
package stress

// All returns every scenario in the order they run: correctness first,
// performance last.
func All() []Scenario {
	return []Scenario{
		kvMixedScenario(true),
		kvMixedScenario(false),
		bankScenario(),
		sizeChurnScenario(),
		crashScenario(),
		sqlScenario(),
		readerScalingScenario(),
		commitCostScenario(),
	}
}
