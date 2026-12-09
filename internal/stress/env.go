package stress

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// Env is what a scenario sees of the harness: its configuration, a private
// directory for database files, deterministic random sources, meters, and a
// place to report findings. All result updates go through Env so that a
// scenario abandoned by the watchdog cannot race with the report.
type Env struct {
	Profile Profile
	Seed    uint64
	// Dir is a fresh directory that belongs to this scenario alone.
	Dir string
	// Executable is the path of the stress binary, used to start crash
	// children. It is empty when no binary is available (for example in tests).
	Executable string
	// Reproduce is the command line that replays this scenario with the same
	// seed.
	Reproduce string

	name   string
	ctx    context.Context
	cancel context.CancelFunc

	verifiedReads atomic.Uint64

	mu        sync.Mutex
	result    *ScenarioResult
	abandoned bool
	panicked  bool
	meters    []*Meter
}

func newEnv(parent context.Context, scenario Scenario, result *ScenarioResult, runner *Runner, dir string) *Env {
	ctx, cancel := context.WithCancel(parent)
	return &Env{
		Profile:    runner.Profile,
		Seed:       runner.Seed,
		Dir:        dir,
		Executable: runner.Executable,
		Reproduce:  runner.reproduceCommand(scenario.Name),
		name:       scenario.Name,
		ctx:        ctx,
		cancel:     cancel,
		result:     result,
	}
}

// Context is cancelled when the scenario must stop early: after a panic or
// when the watchdog gives up on it.
func (env *Env) Context() context.Context { return env.ctx }

// Stopped reports whether the scenario has been told to stop early.
func (env *Env) Stopped() bool { return env.ctx.Err() != nil }

// Stop tells every worker of the scenario to finish.
func (env *Env) Stop() { env.cancel() }

// Panicked reports whether any worker or step of the scenario panicked.
func (env *Env) Panicked() bool {
	env.mu.Lock()
	defer env.mu.Unlock()
	return env.panicked
}

// RNG returns a deterministic generator for one stream of this scenario.
// Every worker uses its own stream, so a seed replays the same choices per
// worker even though the interleaving between workers differs.
func (env *Env) RNG(stream uint64) *rand.Rand {
	hasher := fnv.New64a()
	hasher.Write([]byte(env.name))
	return rand.New(rand.NewPCG(env.Seed, hasher.Sum64()^(stream*0x9E3779B97F4A7C15)))
}

// Path returns a file path inside the scenario directory.
func (env *Env) Path(name string) string { return filepath.Join(env.Dir, name) }

// NewMeter creates a meter for the given operation types. Its throughput is
// sampled once per second until FinishMeter is called.
func (env *Env) NewMeter(ops ...string) *Meter {
	meter := newMeter(ops)
	env.mu.Lock()
	env.meters = append(env.meters, meter)
	env.mu.Unlock()
	return meter
}

// FinishMeter stores the meter's operation statistics in the result. Every op
// name is prefixed with prefix, which multi-phase scenarios use to label
// phases. Throughput over time is kept only when keepSeries is set.
func (env *Env) FinishMeter(meter *Meter, prefix string, keepSeries bool) []OpStats {
	stats, series := meter.finish(prefix)
	env.Update(func(result *ScenarioResult) {
		result.Ops = append(result.Ops, stats...)
		if keepSeries {
			result.Throughput = append(result.Throughput, series...)
		}
	})
	return stats
}

// Update applies fn to the scenario result under the result lock. It does
// nothing once the watchdog has abandoned the scenario.
func (env *Env) Update(fn func(result *ScenarioResult)) {
	env.mu.Lock()
	defer env.mu.Unlock()
	if env.abandoned {
		return
	}
	fn(env.result)
}

// Configure records the scenario's configuration for the report.
func (env *Env) Configure(items ...ConfigItem) {
	env.Update(func(result *ScenarioResult) {
		result.Config = append(result.Config, items...)
	})
}

// Note adds an explanatory sentence to the scenario's section of the report.
func (env *Env) Note(format string, args ...any) {
	note := sanitizePaths(fmt.Sprintf(format, args...))
	env.Update(func(result *ScenarioResult) {
		result.Notes = append(result.Notes, note)
	})
}

// HeldUp records something the scenario demonstrated, for the report's
// "What held up well" block.
func (env *Env) HeldUp(format string, args ...any) {
	text := sanitizePaths(fmt.Sprintf(format, args...))
	env.Update(func(result *ScenarioResult) {
		result.HeldUp = append(result.HeldUp, text)
	})
}

// AddVerified counts values that were read and checked.
func (env *Env) AddVerified(count uint64) { env.verifiedReads.Add(count) }

// Report records a finding. Only the first maxStoredFindings are kept in
// full; the rest are counted.
func (env *Env) Report(finding Finding) {
	if finding.At.IsZero() {
		finding.At = time.Now()
	}
	if known, ok := matchKnownIssue(finding.Kind, finding.Detail); ok {
		finding.KnownIssue = known.Issue
		if finding.CodeLocation == "" {
			finding.CodeLocation = known.CodeLocation
		}
	}
	finding.Summary = sanitizePaths(finding.Summary)
	finding.Detail = sanitizePaths(finding.Detail)
	finding.Operation = sanitizePaths(finding.Operation)
	finding.Stack = sanitizePaths(finding.Stack)
	env.mu.Lock()
	defer env.mu.Unlock()
	if finding.Kind == FindingPanic {
		env.panicked = true
	}
	if env.abandoned {
		return
	}
	env.result.FindingCounts[finding.Kind]++
	if finding.KnownIssue != "" {
		env.result.KnownCounts[finding.KnownIssue]++
	}
	if len(env.result.Findings) >= maxStoredFindings {
		env.result.FindingsDropped++
		return
	}
	env.result.Findings = append(env.result.Findings, finding)
}

// Violation reports wrong data returned by the database.
func (env *Env) Violation(summary, detailFormat string, args ...any) {
	env.Report(Finding{
		Kind:      FindingInvariant,
		Summary:   summary,
		Detail:    fmt.Sprintf(detailFormat, args...),
		Reproduce: env.Reproduce,
	})
}

// Unexpected reports an error the database should not have returned.
func (env *Env) Unexpected(summary string, err error) {
	env.Report(Finding{
		Kind:      FindingError,
		Summary:   summary,
		Detail:    err.Error(),
		Reproduce: env.Reproduce,
	})
}

// ReportPanic records a recovered panic and stops the scenario's workers.
func (env *Env) ReportPanic(where string, caught *PanicInfo, detail string) {
	text := fmt.Sprintf("%s panicked: %s", where, caught.Value)
	if detail != "" {
		text += "\n" + detail
	}
	env.Report(Finding{
		Kind:      FindingPanic,
		Summary:   "An operation ended in a Go panic instead of returning an error. The harness recovered it and stopped this scenario's workers; a program embedding the engine without a recover would stop at this point.",
		Detail:    text,
		Stack:     caught.Stack,
		Reproduce: env.Reproduce,
	})
	env.Stop()
}

// Worker is one concurrent activity of a phase. It must return promptly once
// ctx is done.
type Worker func(ctx context.Context)

// Phase runs workers concurrently for duration, or until the scenario is
// stopped, and waits for all of them. A panicking worker is reported and
// stops the whole scenario; the other workers then wind down through ctx.
func (env *Env) Phase(duration time.Duration, workers ...Worker) {
	ctx, cancel := context.WithTimeout(env.ctx, duration)
	defer cancel()
	var group sync.WaitGroup
	for index, worker := range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			if caught := protect(func() { worker(ctx) }); caught != nil {
				env.ReportPanic(fmt.Sprintf("worker %d", index), caught, "")
			}
		}()
	}
	group.Wait()
}

// ErrSkipped marks a scenario that could not run in this environment.
var ErrSkipped = errors.New("scenario skipped")

// Skip returns an error that marks the scenario as skipped with a reason.
func Skip(reason string) error { return fmt.Errorf("%w: %s", ErrSkipped, reason) }

// sampleMeters records one throughput sample for every unfinished meter.
func (env *Env) sampleMeters(interval time.Duration) {
	env.mu.Lock()
	meters := append([]*Meter(nil), env.meters...)
	env.mu.Unlock()
	for _, meter := range meters {
		meter.sample(interval)
	}
}

// liveOps returns the operations recorded so far by all meters.
func (env *Env) liveOps() uint64 {
	env.mu.Lock()
	meters := append([]*Meter(nil), env.meters...)
	env.mu.Unlock()
	var sum uint64
	for _, meter := range meters {
		sum += meter.totalOps()
	}
	return sum
}

// FindingsOfKind returns how many findings of kind were reported so far.
func (env *Env) FindingsOfKind(kind string) int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return env.result.FindingCounts[kind]
}

func (env *Env) findingCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	total := 0
	for _, count := range env.result.FindingCounts {
		total += count
	}
	return total
}

// abandon detaches the result from a scenario the watchdog gave up on, so the
// leaked goroutines can no longer change it.
func (env *Env) abandon() {
	env.mu.Lock()
	env.abandoned = true
	env.mu.Unlock()
	env.cancel()
}

// snapshot copies the result for the report.
func (env *Env) snapshot() ScenarioResult {
	env.mu.Lock()
	defer env.mu.Unlock()
	copied := *env.result
	copied.Findings = append([]Finding(nil), env.result.Findings...)
	copied.FindingCounts = make(map[string]int, len(env.result.FindingCounts))
	for kind, count := range env.result.FindingCounts {
		copied.FindingCounts[kind] = count
	}
	copied.KnownCounts = make(map[string]int, len(env.result.KnownCounts))
	for issue, count := range env.result.KnownCounts {
		copied.KnownCounts[issue] = count
	}
	copied.Ops = append([]OpStats(nil), env.result.Ops...)
	copied.VerifiedReads = env.verifiedReads.Load()
	return copied
}

// dbStats reads the final database statistics plus the file size.
func dbStats(database *db.DB, path string) *DBStats {
	stats := database.Stats()
	result := &DBStats{TxID: stats.TxID, Pages: stats.Pages, FreePages: stats.FreePages}
	if info, err := os.Stat(path); err == nil {
		result.FileBytes = info.Size()
	}
	return result
}

// closeWithin closes database but gives up after timeout. After an engine
// panic inside View or Update the database lock may never be released, and
// Close would then block forever.
func closeWithin(database *db.DB, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- database.Close() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("close did not return within %s; the database lock was never released", timeout)
	}
}
