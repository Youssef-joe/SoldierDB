// Command soldierdb-stress stress-tests SoldierDB: it runs concurrent
// workloads, verifies every answer, measures throughput and latency, and
// writes results.json plus a self-contained report.html.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Youssef-joe/SoldierDB/internal/stress"
)

// Exit codes: 0 no scenario failed, 1 a scenario failed, 2 usage or harness
// error. A scenario that only ran into known issues fails the run with
// -strict and not without it.
const (
	exitPassed = 0
	exitFailed = 1
	exitUsage  = 2
)

// hiddenFlags are internal to the crash-recovery scenario and left out of
// the help text.
var hiddenFlags = map[string]bool{"crash-child": true, "crash-keys": true}

const reproduceBase = "go run ./cmd/soldierdb-stress"

type options struct {
	profile    string
	out        string
	seed       uint64
	seedSet    bool
	scenarios  string
	duration   time.Duration
	durationOK bool
	keep       bool
	strict     bool
	renderOnly string
	crashChild string
	crashKeys  int
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitPassed
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	if opts.crashChild != "" {
		return runCrashChild(opts, stdout, stderr)
	}
	if opts.renderOnly != "" {
		return renderOnly(opts, stdout, stderr)
	}
	return runStress(opts, stdout, stderr)
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	var opts options
	flags := flag.NewFlagSet("soldierdb-stress", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.profile, "profile", "quick", "run size: quick (about 40 s), standard (about 5 min) or soak (each scenario runs for -duration)")
	flags.StringVar(&opts.out, "out", "build/stress", "directory for results.json, report.html and the temporary database files")
	flags.Uint64Var(&opts.seed, "seed", 0, "random seed (default: derived from the current time; always printed)")
	flags.StringVar(&opts.scenarios, "scenarios", "", "comma-separated scenarios to run (default: all): "+strings.Join(stress.ScenarioNames(stress.All()), ", "))
	flags.DurationVar(&opts.duration, "duration", 10*time.Minute, "per-scenario duration for the soak profile; overrides the timed scenarios of other profiles when set")
	flags.BoolVar(&opts.keep, "keep", false, "keep the database files after the run")
	flags.BoolVar(&opts.strict, "strict", false, "fail the run on known issues too (default: only findings that match no known issue fail it)")
	flags.StringVar(&opts.renderOnly, "render-only", "", "rebuild the report from an existing results.json instead of running scenarios")
	flags.StringVar(&opts.crashChild, "crash-child", "", "internal: run as the crash-recovery child on this database file")
	flags.IntVar(&opts.crashKeys, "crash-keys", 0, "internal: keys per transaction in crash-child mode")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: soldierdb-stress [flags]")
		flags.VisitAll(func(entry *flag.Flag) {
			if hiddenFlags[entry.Name] {
				return
			}
			fmt.Fprintf(stderr, "  -%s\n    \t%s", entry.Name, entry.Usage)
			if entry.DefValue != "" && entry.DefValue != "false" && entry.DefValue != "0" {
				fmt.Fprintf(stderr, " (default %s)", entry.DefValue)
			}
			fmt.Fprintln(stderr)
		})
	}
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	flags.Visit(func(entry *flag.Flag) {
		switch entry.Name {
		case "seed":
			opts.seedSet = true
		case "duration":
			opts.durationOK = true
		}
	})
	if opts.durationOK && opts.duration <= 0 {
		return opts, errors.New("-duration must be positive")
	}
	if opts.crashChild != "" && opts.crashKeys <= 0 {
		return opts, errors.New("-crash-keys must be positive in crash-child mode")
	}
	return opts, nil
}

func runCrashChild(opts options, stdout, stderr io.Writer) int {
	if err := stress.RunCrashChild(opts.crashChild, opts.crashKeys, stdout); err != nil {
		fmt.Fprintln(stderr, "crash child:", err)
		return exitUsage
	}
	return exitPassed
}

func renderOnly(opts options, stdout, stderr io.Writer) int {
	results, err := stress.LoadResults(opts.renderOnly)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	if err := os.MkdirAll(opts.out, 0o755); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	jsonPath, htmlPath, err := stress.WriteOutputs(opts.out, results)
	if err != nil {
		fmt.Fprintln(stderr, "error: writing outputs:", err)
		return exitUsage
	}
	fmt.Fprintln(stdout, "results:", jsonPath)
	fmt.Fprintln(stdout, "report: ", htmlPath)
	return exitPassed
}

func runStress(opts options, stdout, stderr io.Writer) int {
	profile, err := stress.ProfileByName(opts.profile, opts.duration)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	if opts.durationOK && profile.Name != "soak" {
		profile = profile.WithDuration(opts.duration)
	}
	scenarios, err := stress.SelectScenarios(stress.All(), opts.scenarios)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	seed := opts.seed
	if !opts.seedSet {
		seed = uint64(time.Now().UnixNano())
	}

	if err := os.MkdirAll(opts.out, 0o755); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	// The database files live under the output directory so they sit on the
	// real disk and fsync numbers mean something.
	workDir, err := os.MkdirTemp(opts.out, "run-")
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return exitUsage
	}
	executable, err := os.Executable()
	if err != nil {
		// crash-recovery will report itself as skipped.
		executable = ""
	}

	started := time.Now()
	fmt.Fprintf(stderr, "soldierdb-stress: profile %s, seed %d, %d scenario(s)\n", profile.Name, seed, len(scenarios))
	runner := &stress.Runner{
		Profile:            profile,
		Seed:               seed,
		WorkDir:            workDir,
		Executable:         executable,
		Progress:           stderr,
		ProgressIsTerminal: isTerminal(stderr),
		ReproduceBase:      reproduceBase,
	}
	results := runner.Run(scenarios)

	meta := stress.CollectMeta(started, seed, profile.Name, os.Args)
	meta.DurationSeconds = time.Since(started).Seconds()
	meta.ReproduceCmd = reproduceCommand(opts, profile.Name, seed)
	run := &stress.RunResult{Meta: meta, Scenarios: results}
	jsonPath, htmlPath, err := stress.WriteOutputs(opts.out, run)
	if err != nil {
		fmt.Fprintln(stderr, "error: writing outputs:", err)
		return exitUsage
	}
	if opts.keep {
		fmt.Fprintln(stderr, "database files kept in", workDir)
	} else if err := os.RemoveAll(workDir); err != nil {
		fmt.Fprintln(stderr, "warning: could not remove", workDir+":", err)
	}

	fmt.Fprintf(stderr, "seed %d\n", seed)
	fmt.Fprintln(stdout, "results:", jsonPath)
	fmt.Fprintln(stdout, "report: ", htmlPath)
	if known := run.KnownOnly(); known > 0 && !opts.strict {
		fmt.Fprintf(stderr, "%d scenario(s) ran into known issues only; -strict fails the run on them\n", known)
	}
	if !run.Passed(opts.strict) {
		return exitFailed
	}
	return exitPassed
}

func reproduceCommand(opts options, profile string, seed uint64) string {
	command := fmt.Sprintf("%s -profile %s -seed %d", reproduceBase, profile, seed)
	if opts.scenarios != "" {
		command += " -scenarios " + opts.scenarios
	}
	if opts.durationOK {
		command += " -duration " + opts.duration.String()
	}
	return command
}

func isTerminal(writer io.Writer) bool {
	file, ok := writer.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
