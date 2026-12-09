package stress

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

const (
	crashOpCommit = iota
	crashOpRecover
)

var crashOpNames = []string{"child commit (fsync)", "reopen + verify after kill"}

const (
	crashLastCommitKey = "last-commit"
	crashValuePadding  = 300
	// crashChildLifetime stops an orphaned child if the parent dies without
	// killing it.
	crashChildLifetime = 10 * time.Minute
)

func crashScenario() Scenario {
	return Scenario{
		Name:   "crash-recovery",
		Title:  "Recovery after the process is killed",
		Proves: "When the program is killed mid-write, nothing confirmed is lost and no transaction is left half-written.",
		Description: "A separate copy of this tool writes to the database in a loop with fsync on. Every transaction stamps the same " +
			"number on a whole group of keys, and only after the commit has returned does the program print that number as confirmed. " +
			"The test then kills it without warning (SIGKILL) at a random moment, opens the file and checks what survived, many times over " +
			"on the same file. SIGKILL ends the process abruptly, but the operating system keeps whatever the process already handed to it, " +
			"so this tests a program crash, not a power cut or a disk failure. For the same reason it does not test fsync or the order " +
			"of the writes in a commit: it would pass with fsync switched off. What it does test is that a commit never overwrites pages " +
			"the previous state still needs (copy-on-write) and that the switch to the new state happens in one step (the meta page).",
		Verified: []string{
			"The file opens after every kill.",
			"All keys carry the same transaction number: no transaction is ever half-applied.",
			"That number is at least the last confirmed one (nothing confirmed is lost) and at most one higher (the commit in flight may or may not have landed).",
			"A full scan returns every key exactly once, in order, with intact values.",
		},
		Budget: func(profile Profile) time.Duration {
			if profile.CrashCycles == 0 {
				return profile.Duration + 10*time.Second
			}
			perCycle := (profile.CrashMinDelay+profile.CrashMaxDelay)/2 + 300*time.Millisecond
			return time.Duration(profile.CrashCycles) * perCycle
		},
		Headline: func(result *ScenarioResult) string {
			if result.Crash == nil {
				return ""
			}
			return fmt.Sprintf("%d of %d kills recovered cleanly", result.Crash.Recovered, result.Crash.Cycles)
		},
		Run: runCrash,
	}
}

func crashKey(index int) []byte { return []byte(fmt.Sprintf("k%03d", index)) }

// RunCrashChild is the child side of crash-recovery. It commits transactions
// in a loop and prints "<number> <commit nanoseconds>" after each commit has
// returned, until it is killed.
func RunCrashChild(path string, keys int, out io.Writer) error {
	database, err := db.Open(path)
	if err != nil {
		return err
	}
	number := uint64(0)
	if value, err := database.Get([]byte(crashLastCommitKey)); err == nil {
		if number, err = DecodeValue([]byte(crashLastCommitKey), value); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(crashChildLifetime)
	for time.Now().Before(deadline) {
		number++
		start := time.Now()
		err := database.Update(func(tx *db.Tx) error {
			for index := range keys {
				key := crashKey(index)
				if err := tx.Set(key, EncodeValue(key, number, crashValuePadding)); err != nil {
					return err
				}
			}
			return tx.Set([]byte(crashLastCommitKey), EncodeValue([]byte(crashLastCommitKey), number, 0))
		})
		if err != nil {
			return err
		}
		// Printed only after Update returned: this line is the acknowledgement.
		if _, err := fmt.Fprintf(out, "%d %d\n", number, time.Since(start).Nanoseconds()); err != nil {
			return err
		}
	}
	return database.Close()
}

// crashCheck is the outcome of inspecting the file after one kill.
type crashCheck struct {
	committed uint64
	problems  []string
}

// verifyCrashState opens path and checks the crash-recovery invariants given
// the last acknowledged transaction number.
func verifyCrashState(path string, keys int, lastAck uint64) (crashCheck, error) {
	var check crashCheck
	database, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		return check, err
	}
	defer database.Close()
	pairs, err := database.Pairs(nil, nil)
	if err != nil {
		return check, err
	}

	if len(pairs) == 0 {
		check.committed = 0
	} else {
		check.committed, check.problems = checkCrashPairs(pairs, keys)
	}
	if check.committed < lastAck {
		check.problems = append(check.problems, fmt.Sprintf(
			"lost acknowledged data: the file holds transaction %d but transaction %d had been confirmed", check.committed, lastAck))
	}
	if check.committed > lastAck+1 {
		check.problems = append(check.problems, fmt.Sprintf(
			"the file holds transaction %d, but only %d had been confirmed and one more could have been in flight", check.committed, lastAck))
	}
	return check, nil
}

// checkCrashPairs checks order, completeness and that every key carries the
// same transaction number, and returns that number.
func checkCrashPairs(pairs []kv.Pair, keys int) (uint64, []string) {
	var problems []string
	want := make([]string, 0, keys+1)
	for index := range keys {
		want = append(want, string(crashKey(index)))
	}
	want = append(want, crashLastCommitKey)
	sort.Strings(want)

	for index := 1; index < len(pairs); index++ {
		if pairs[index-1].Key >= pairs[index].Key {
			problems = append(problems, fmt.Sprintf("scan out of order: %q after %q", pairs[index].Key, pairs[index-1].Key))
			break
		}
	}
	if len(pairs) != len(want) {
		problems = append(problems, fmt.Sprintf("scan returned %d keys, want %d", len(pairs), len(want)))
	}

	versions := map[uint64]int{}
	for index, pair := range pairs {
		if index < len(want) && pair.Key != want[index] {
			problems = append(problems, fmt.Sprintf("key %d is %q, want %q", index, pair.Key, want[index]))
			break
		}
		version, err := DecodeValue([]byte(pair.Key), pair.Value)
		if err != nil {
			problems = append(problems, fmt.Sprintf("key %q: %v", pair.Key, err))
			continue
		}
		versions[version]++
	}
	if len(versions) > 1 {
		var parts []string
		for version, count := range versions {
			parts = append(parts, fmt.Sprintf("%d keys at transaction %d", count, version))
		}
		sort.Strings(parts)
		problems = append(problems, "torn transaction: "+strings.Join(parts, ", "))
	}
	// With a torn state report the oldest number, the most conservative view
	// of what is durable.
	var committed uint64
	first := true
	for version := range versions {
		if first || version < committed {
			committed = version
			first = false
		}
	}
	return committed, problems
}

func runCrash(env *Env) error {
	if env.Executable == "" {
		return Skip("crash-recovery needs the soldierdb-stress binary to start child processes")
	}
	profile := env.Profile
	path := env.Path("crash.db")
	cycleText := strconv.Itoa(profile.CrashCycles)
	if profile.CrashCycles == 0 {
		cycleText = "as many as fit in " + formatDuration(profile.Duration)
	}
	env.Configure(
		ConfigItem{"Kill cycles", cycleText},
		ConfigItem{"Kill delay", fmt.Sprintf("random, %s–%s after start", profile.CrashMinDelay, profile.CrashMaxDelay)},
		ConfigItem{"Keys per transaction", fmt.Sprintf("%d plus a last-commit marker, values about %d bytes", profile.CrashKeys, crashValuePadding/2+20)},
		ConfigItem{"Durability", "fsync on every commit"},
		ConfigItem{"Signal", "SIGKILL (process crash; the OS page cache survives)"},
	)

	meter := env.NewMeter(crashOpNames...)
	childMeter := meter.Worker()
	parentMeter := meter.Worker()
	rng := env.RNG(0)
	summary := &CrashSummary{}
	lastAck := uint64(0)
	started := time.Now()

	for cycle := 0; ; cycle++ {
		if env.Stopped() {
			break
		}
		if profile.CrashCycles > 0 && cycle >= profile.CrashCycles {
			break
		}
		if profile.CrashCycles == 0 && time.Since(started) >= profile.Duration {
			break
		}
		span := int64(profile.CrashMaxDelay - profile.CrashMinDelay)
		delay := profile.CrashMinDelay + time.Duration(rng.Int64N(max(span, 1)))
		acked, commits, err := runCrashChild(env, path, delay, childMeter)
		if err != nil {
			env.Unexpected(fmt.Sprintf("Crash cycle %d could not run the writer process.", cycle+1), err)
			break
		}
		summary.Cycles++
		summary.KillDelaysMs = append(summary.KillDelaysMs, delay.Milliseconds())
		summary.CommitsPerCycle = append(summary.CommitsPerCycle, commits)
		if acked > lastAck {
			lastAck = acked
		}

		verifyStart := time.Now()
		check, err := verifyCrashState(path, profile.CrashKeys, lastAck)
		parentMeter.Since(crashOpRecover, verifyStart, err != nil)
		operation := fmt.Sprintf("kill cycle %d: SIGKILL %s after start, last confirmed transaction %d, %d keys per transaction",
			cycle+1, delay, lastAck, profile.CrashKeys)
		if err != nil {
			finding := Finding{
				Kind:         FindingInvariant,
				Summary:      "After the writer process was killed, the database file could not be opened or read.",
				Operation:    operation,
				Detail:       err.Error(),
				Reproduce:    env.Reproduce,
				CodeLocation: "engine/pager/pager.go OpenWithOptions, loadMeta and loadFreeList (recovery on open)",
			}
			// Report labels the torn trailing page (#5) from the error text.
			env.Report(finding)
			break
		}
		if len(check.problems) > 0 {
			env.Report(Finding{
				Kind:         FindingInvariant,
				Summary:      "After the writer process was killed, the reopened database did not hold one complete transaction.",
				Operation:    operation,
				Detail:       strings.Join(check.problems, "\n"),
				Reproduce:    env.Reproduce,
				CodeLocation: "engine/pager/pager.go Pager.Commit (data pages, fsync, meta page, fsync) and loadMeta (choosing the newest valid meta page)",
			})
			// Later cycles would write to the damaged file and report the
			// same corruption again, once per cycle.
			env.Note("The cycles stopped after the first failed check, at kill %d: the file was damaged from then on.", cycle+1)
			break
		}
		summary.Recovered++
		env.AddVerified(uint64(profile.CrashKeys + 1))
		if check.committed == lastAck+1 {
			summary.UnacknowledgedSurvived++
		}
		// The next child continues from what is on disk.
		lastAck = max(lastAck, check.committed)
	}
	summary.AcknowledgedLast = lastAck
	env.FinishMeter(meter, "", false)
	env.Update(func(result *ScenarioResult) { result.Crash = summary })
	if summary.Cycles > 0 {
		env.Note("In %d of %d kills the transaction that was in flight had already reached the file although it was never confirmed; that is allowed.",
			summary.UnacknowledgedSurvived, summary.Cycles)
	}

	database, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err == nil {
		stats := dbStats(database, path)
		env.Update(func(result *ScenarioResult) { result.DB = stats })
		database.Close()
	}
	return nil
}

// runCrashChild starts one child, kills it after delay and returns the last
// acknowledged transaction number and the number of acknowledgements.
func runCrashChild(env *Env, path string, delay time.Duration, meter *WorkerMeter) (uint64, int64, error) {
	command := exec.Command(env.Executable, "-crash-child", path, "-crash-keys", strconv.Itoa(env.Profile.CrashKeys))
	stdout, err := command.StdoutPipe()
	if err != nil {
		return 0, 0, err
	}
	var stderr limitedBuffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return 0, 0, err
	}

	var lastAck atomic.Uint64
	var commits int64
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 2 {
				continue
			}
			number, numberErr := strconv.ParseUint(fields[0], 10, 64)
			nanos, nanosErr := strconv.ParseInt(fields[1], 10, 64)
			if numberErr != nil || nanosErr != nil {
				continue
			}
			lastAck.Store(number)
			commits++
			meter.Observe(crashOpCommit, time.Duration(nanos), false)
		}
	}()

	timer := time.NewTimer(delay)
	defer timer.Stop()
	exitedEarly := false
	select {
	case <-timer.C:
	case <-readDone:
		exitedEarly = true
	case <-env.Context().Done():
	}
	command.Process.Kill()
	<-readDone
	waitErr := command.Wait()
	if exitedEarly {
		return 0, 0, fmt.Errorf("writer process exited before it was killed: %v; stderr: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return lastAck.Load(), commits, nil
}

// limitedBuffer keeps the first few KiB of a child's stderr.
type limitedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (buffer *limitedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	room := 4096 - buffer.buffer.Len()
	if room > 0 {
		buffer.buffer.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}

func (buffer *limitedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buffer.String()
}
