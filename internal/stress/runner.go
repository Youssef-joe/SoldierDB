package stress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Scenario is one stress test.
type Scenario struct {
	Name string
	// Group lets the -scenarios flag select related scenarios together, for
	// example both kv-mixed variants.
	Group string
	Title string
	// Proves is one plain sentence for the summary table.
	Proves      string
	Description string
	Verified    []string
	Performance bool
	// Budget estimates how long the scenario takes with a profile. The
	// watchdog allows the budget plus a generous grace period.
	Budget func(Profile) time.Duration
	// Headline returns the one number shown in the summary table.
	Headline func(*ScenarioResult) string
	Run      func(env *Env) error
}

// Runner runs scenarios one after another.
type Runner struct {
	Profile    Profile
	Seed       uint64
	WorkDir    string
	Executable string
	// Progress receives the live status line; nil disables it.
	Progress io.Writer
	// ProgressIsTerminal redraws one line with \r instead of printing a new
	// line per update.
	ProgressIsTerminal bool
	// Watchdog overrides the per-scenario timeout when non-zero (tests).
	Watchdog time.Duration
	// ReproduceBase is the command prefix used in reproduce hints.
	ReproduceBase string
}

const progressInterval = time.Second

// Run runs every scenario and returns their results in order. It never
// returns early: a failing, panicking or hanging scenario is recorded and the
// next one starts.
func (runner *Runner) Run(scenarios []Scenario) []ScenarioResult {
	results := make([]ScenarioResult, 0, len(scenarios))
	for index, scenario := range scenarios {
		results = append(results, runner.runOne(scenario, index+1, len(scenarios)))
	}
	return results
}

func (runner *Runner) runOne(scenario Scenario, position, total int) ScenarioResult {
	result := &ScenarioResult{
		Name:          scenario.Name,
		Title:         scenario.Title,
		Proves:        scenario.Proves,
		Description:   scenario.Description,
		Verified:      scenario.Verified,
		Performance:   scenario.Performance,
		Status:        StatusPass,
		StartedAt:     time.Now(),
		FindingCounts: map[string]int{},
		KnownCounts:   map[string]int{},
	}

	dir := filepath.Join(runner.WorkDir, scenario.Name)
	env := newEnv(context.Background(), scenario, result, runner, dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		env.Unexpected("The test harness could not create a working directory.", err)
		return runner.finalize(scenario, env, result.StartedAt, nil)
	}

	budget := time.Minute
	if scenario.Budget != nil {
		budget = scenario.Budget(runner.Profile)
	}
	timeout := runner.Watchdog
	if timeout == 0 {
		timeout = budget + max(budget, 2*time.Minute)
	}

	stopProgress := runner.startProgress(env, scenario.Name, position, total, budget)
	done := make(chan error, 1)
	go func() {
		var runErr error
		if caught := protect(func() { runErr = scenario.Run(env) }); caught != nil {
			env.ReportPanic("scenario", caught, "")
		}
		done <- runErr
	}()

	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(timeout):
		env.Report(Finding{
			Kind:      FindingHang,
			Summary:   "The scenario did not finish within its time limit, so the watchdog stopped waiting for it. A common cause is a goroutine waiting on a database lock that is never released.",
			Detail:    fmt.Sprintf("no completion after %s (expected about %s)", timeout.Round(time.Second), budget.Round(time.Second)),
			Reproduce: env.Reproduce,
		})
		env.abandon()
	}
	env.Stop()
	stopProgress()
	return runner.finalize(scenario, env, result.StartedAt, runErr)
}

func (runner *Runner) finalize(scenario Scenario, env *Env, started time.Time, runErr error) ScenarioResult {
	if runErr != nil && !errors.Is(runErr, ErrSkipped) {
		env.Unexpected("The scenario stopped with an error before it could finish its checks.", runErr)
	}
	snapshot := env.snapshot()
	snapshot.DurationSeconds = time.Since(started).Seconds()
	for _, op := range snapshot.Ops {
		snapshot.TotalOps += op.Count
	}
	switch {
	case runErr != nil && errors.Is(runErr, ErrSkipped):
		snapshot.Status = StatusSkipped
		snapshot.Notes = append(snapshot.Notes, runErr.Error())
	case snapshot.onlyKnownFindings():
		snapshot.Status = StatusKnown
	case len(snapshot.FindingCounts) > 0:
		snapshot.Status = StatusFail
	default:
		snapshot.Status = StatusPass
	}
	if scenario.Headline != nil && snapshot.Status != StatusSkipped {
		snapshot.Headline = scenario.Headline(&snapshot)
	}
	runner.printOutcome(&snapshot)
	return snapshot
}

// startProgress prints a live status line until the returned function is
// called. It also drives the once-per-second throughput sampling.
func (runner *Runner) startProgress(env *Env, name string, position, total int, budget time.Duration) func() {
	started := time.Now()
	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				env.sampleMeters(progressInterval)
				if runner.Progress != nil && runner.ProgressIsTerminal {
					fmt.Fprintf(runner.Progress, "\r\033[K[%d/%d] %-18s %5.0fs / ~%-5s ops %-8s verified %-8s findings %d",
						position, total, name, time.Since(started).Seconds(), formatDuration(budget.Round(time.Second)),
						formatCount(float64(env.liveOps())), formatCount(float64(env.verifiedReads.Load())), env.findingCount())
				}
			}
		}
	}()
	if runner.Progress != nil && !runner.ProgressIsTerminal {
		fmt.Fprintf(runner.Progress, "[%d/%d] %s running (about %s)\n", position, total, name, formatDuration(budget.Round(time.Second)))
	}
	return func() {
		close(stop)
		<-finished
	}
}

func (runner *Runner) printOutcome(result *ScenarioResult) {
	if runner.Progress == nil {
		return
	}
	prefix := ""
	if runner.ProgressIsTerminal {
		prefix = "\r\033[K"
	}
	fmt.Fprintf(runner.Progress, "%s%-7s %-18s %6.1fs  ops %-8s %s\n", prefix, result.Status, result.Name,
		result.DurationSeconds, formatCount(float64(result.TotalOps)), result.Headline)
}

func (runner *Runner) reproduceCommand(scenario string) string {
	base := runner.ReproduceBase
	if base == "" {
		base = "soldierdb-stress"
	}
	return fmt.Sprintf("%s -profile %s -seed %d -scenarios %s", base, runner.Profile.Name, runner.Seed, scenario)
}

// SelectScenarios filters all by a comma-separated list of names or groups.
// An empty list selects everything.
func SelectScenarios(all []Scenario, list string) ([]Scenario, error) {
	list = strings.TrimSpace(list)
	if list == "" {
		return all, nil
	}
	wanted := map[string]bool{}
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		known := false
		for _, scenario := range all {
			if scenario.Name == name || scenario.Group == name {
				known = true
			}
		}
		if !known {
			return nil, fmt.Errorf("unknown scenario %q (known: %s)", name, strings.Join(ScenarioNames(all), ", "))
		}
		wanted[name] = true
	}
	var selected []Scenario
	for _, scenario := range all {
		if wanted[scenario.Name] || wanted[scenario.Group] {
			selected = append(selected, scenario)
		}
	}
	return selected, nil
}

// ScenarioNames lists scenario names and groups for help texts.
func ScenarioNames(all []Scenario) []string {
	seen := map[string]bool{}
	var names []string
	for _, scenario := range all {
		for _, name := range []string{scenario.Group, scenario.Name} {
			if name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}
