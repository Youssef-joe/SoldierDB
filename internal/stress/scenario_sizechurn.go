package stress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

const (
	churnOpSet = iota
	churnOpDelete
	churnOpBatch
	churnOpScan
)

var churnOpNames = []string{"set", "delete", "batch-tx", "scan"}

const (
	churnCompareEvery = 400
	churnMaxScanKeys  = 300
)

func sizeChurnScenario() Scenario {
	return Scenario{
		Name:   "size-churn",
		Title:  "Random key and value sizes",
		Proves: "Keys and values of every allowed size are stored correctly, and the file does not grow without bound.",
		Description: fmt.Sprintf("One writer keeps inserting, overwriting and deleting keys of 1 to %d bytes with values of 0 to %d bytes "+
			"(the full allowed range, with extra weight on the smallest and largest sizes) while readers scan the data. "+
			"An in-memory copy of the data is the reference. The file size is sampled over time: with a steady amount of live data "+
			"it should level off once freed pages are reused.", btree.MaxKeySize, btree.MaxInlineValue),
		Verified: []string{
			"Every write of a key and value within the size limits is stored (or rejected with an error) without a panic.",
			"The database matches the in-memory reference after every few hundred writes, at the end and after reopening.",
			"Scans return keys in strictly ascending order, only keys that were written, each with its own intact value.",
			"If a write does end in a panic, the file still holds exactly the last committed state when reopened.",
			"How the number of pages and free pages develops over time.",
		},
		Budget:   func(profile Profile) time.Duration { return profile.Duration + 20*time.Second },
		Headline: churnHeadline,
		Run:      runSizeChurn,
	}
}

// churnSplitIssue is the split overflow, the one panic this scenario ran into
// before it was fixed. It is described only while knownIssues lists it.
const churnSplitIssue = "#2"

// churnHeadline counts the split-overflow panics apart from all others, so
// that a new panic is not read as the known one.
func churnHeadline(result *ScenarioResult) string {
	panics := result.FindingCounts[FindingPanic]
	known := result.KnownCounts[churnSplitIssue]
	other := panics - known
	writes := uint64(0)
	for _, op := range result.Ops {
		if op.Op != churnOpNames[churnOpScan] {
			writes += op.Count
		}
	}
	writeText := formatCount(float64(writes))
	switch {
	case known > 0 && other > 0:
		return fmt.Sprintf("%d of %s writes ended in the known panic (%s); other panics: %d", known, writeText, churnSplitIssue, other)
	case known > 0:
		return fmt.Sprintf("%d of %s writes ended in a panic (known, %s)", known, writeText, churnSplitIssue)
	case other > 0:
		return fmt.Sprintf("panics that match no known issue: %d", other)
	}
	if len(result.PageGrowth) > 0 {
		last := result.PageGrowth[len(result.PageGrowth)-1]
		return fmt.Sprintf("file levels at %s pages", formatCount(float64(last.Pages)))
	}
	return ""
}

// biasedSize picks a size in [low, high], weighted towards both ends of the
// range, where size-dependent bugs live.
func biasedSize(rng *rand.Rand, low, high int) int {
	span := high - low + 1
	switch roll := rng.IntN(100); {
	case roll < 25:
		return low + rng.IntN(min(16, span))
	case roll < 60:
		return high - rng.IntN(min(64, span))
	default:
		return low + rng.IntN(span)
	}
}

// churnKeys derives the key pool. Each pool slot has a fixed size and fixed
// bytes, so overwrites and deletes hit the same keys again.
func churnKeys(env *Env, pool int) [][]byte {
	rng := env.RNG(999_999)
	keys := make([][]byte, pool)
	for slot := range pool {
		size := biasedSize(rng, 1, btree.MaxKeySize)
		keys[slot] = appendPattern(make([]byte, 0, size), splitmix(uint64(slot)), size)
	}
	return keys
}

// churnWrite is one key/value write of the writer.
type churnWrite struct {
	key   []byte
	value []byte
}

// churnFailure describes the first write that ended in a panic.
type churnFailure struct {
	writeNumber int
	op          string
	writes      []churnWrite
	live        []kv.Pair
	panicValue  string
}

type churnState struct {
	env    *Env
	path   string
	handle atomic.Pointer[db.DB]
	keys   [][]byte
	known  map[string]bool
	oracle *kv.MemoryStore

	liveKeys  atomic.Int64
	liveBytes atomic.Int64
	panics    int
	reopens   int
	first     *churnFailure
	writes    int
}

func runSizeChurn(env *Env) error {
	profile := env.Profile
	path := env.Path("size-churn.db")
	database, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		return err
	}
	state := &churnState{env: env, path: path, keys: churnKeys(env, profile.ChurnKeyPool), known: map[string]bool{}, oracle: kv.NewMemoryStore()}
	state.handle.Store(database)
	for _, key := range state.keys {
		state.known[string(key)] = true
	}
	env.Configure(
		ConfigItem{"Writers", "1"},
		ConfigItem{"Readers", strconv.Itoa(profile.ChurnReaders)},
		ConfigItem{"Key pool", fmt.Sprintf("%d keys of 1–%d bytes", profile.ChurnKeyPool, btree.MaxKeySize)},
		ConfigItem{"Value size", fmt.Sprintf("0–%d bytes", btree.MaxInlineValue)},
		ConfigItem{"Reference check", fmt.Sprintf("full comparison every %d writes", churnCompareEvery)},
		ConfigItem{"Durability", syncLabel(false)},
		ConfigItem{"Duration", formatDuration(profile.Duration)},
	)

	meter := env.NewMeter(churnOpNames...)
	var samples []PageSample
	writerRNG := env.RNG(0)
	workers := []Worker{
		func(ctx context.Context) { state.writer(ctx, writerRNG, meter.Worker()) },
		func(ctx context.Context) { samples = state.samplePages(ctx) },
	}
	for reader := range profile.ChurnReaders {
		rng := env.RNG(uint64(1000 + reader))
		workers = append(workers, func(ctx context.Context) { state.reader(ctx, rng, meter.Worker()) })
	}
	env.Phase(profile.Duration, workers...)
	env.FinishMeter(meter, "", true)
	env.Update(func(result *ScenarioResult) { result.PageGrowth = samples })
	state.describeGrowth(samples)

	if state.first != nil {
		state.reportMinimalRepro()
	}
	if state.panics > 0 {
		env.Configure(ConfigItem{"Panics during writes", fmt.Sprintf("%d (after each one the writer reopened the file and checked it; %d reopens)", state.panics, state.reopens)})
		env.Note("Writes that end in the split panic (#2) are not stored, so with many large entries the amount of live data stays smaller than the key pool would allow; the file-growth chart reflects that working set.")
	}

	current := state.handle.Load()
	expected := state.oracle.Scan("", "")
	pairs, ok := readAll(env, current, "at the end of the run")
	if ok {
		checkOrdered(env, "at the end of the run", pairs)
		compareContent(env, "the size churn", pairs, expected)
		env.AddVerified(uint64(len(pairs)))
	}
	reopened := verifyReopened(env, current, path, db.Options{NoSync: true}, expected)
	if state.panics > 0 && env.FindingsOfKind(FindingInvariant) == 0 && env.FindingsOfKind(FindingError) == 0 {
		env.HeldUp("After each of the %d write panics, the file reopened with exactly the last committed state: no partial write ever reached disk, and every check against the reference matched.", state.panics)
	}
	if reopened != nil {
		stats := dbStats(reopened, path)
		env.Update(func(result *ScenarioResult) { result.DB = stats })
		reopened.Close()
	}
	return nil
}

func (state *churnState) writer(ctx context.Context, rng *rand.Rand, meter *WorkerMeter) {
	for ctx.Err() == nil {
		state.writes++
		var ok bool
		switch roll := rng.IntN(100); {
		case roll < 55:
			ok = state.write(rng, meter, churnOpSet, 1)
		case roll < 80:
			ok = state.remove(rng, meter)
		default:
			ok = state.write(rng, meter, churnOpBatch, 2+rng.IntN(3))
		}
		if !ok {
			return
		}
		if state.writes%churnCompareEvery == 0 {
			state.compareWithOracle(fmt.Sprintf("write #%d", state.writes))
		}
	}
}

func (state *churnState) write(rng *rand.Rand, meter *WorkerMeter, op, count int) bool {
	writes := make([]churnWrite, count)
	for index := range writes {
		key := state.keys[rng.IntN(len(state.keys))]
		writes[index] = churnWrite{key: key, value: PatternValue(key, biasedSize(rng, 0, btree.MaxInlineValue))}
	}
	database := state.handle.Load()
	var err error
	start := time.Now()
	caught := protect(func() {
		err = database.Update(func(tx *db.Tx) error {
			for _, write := range writes {
				if err := tx.Set(write.key, write.value); err != nil {
					return err
				}
			}
			return nil
		})
	})
	meter.Since(op, start, err != nil || caught != nil)
	if caught != nil {
		return state.recoverFromPanic(caught, churnOpNames[op], writes)
	}
	if err != nil {
		state.env.Unexpected("Storing a key and value within the size limits returned an error.", fmt.Errorf("write #%d: %w (%s)", state.writes, err, describeWrites(writes)))
		return false
	}
	for _, write := range writes {
		state.setOracle(write.key, write.value)
	}
	return true
}

func (state *churnState) remove(rng *rand.Rand, meter *WorkerMeter) bool {
	key := state.keys[rng.IntN(len(state.keys))]
	database := state.handle.Load()
	var existed bool
	var err error
	start := time.Now()
	caught := protect(func() { existed, err = database.Delete(key) })
	meter.Since(churnOpDelete, start, err != nil || caught != nil)
	if caught != nil {
		return state.recoverFromPanic(caught, "delete", []churnWrite{{key: key}})
	}
	if err != nil {
		state.env.Unexpected("Deleting a key failed.", fmt.Errorf("write #%d: delete %d-byte key: %w", state.writes, len(key), err))
		return false
	}
	_, lookupErr := state.oracle.Get(string(key))
	wasPresent := lookupErr == nil
	if existed != wasPresent {
		state.env.Violation("Deleting a key reported the wrong answer about whether the key existed.",
			"write #%d: Delete of a %d-byte key returned existed=%v, reference says %v", state.writes, len(key), existed, wasPresent)
	}
	state.deleteOracle(key)
	return true
}

func (state *churnState) setOracle(key, value []byte) {
	if previous, err := state.oracle.Get(string(key)); err == nil {
		state.liveBytes.Add(-int64(len(key) + len(previous)))
	} else {
		state.liveKeys.Add(1)
	}
	state.oracle.Set(string(key), value)
	state.liveBytes.Add(int64(len(key) + len(value)))
}

func (state *churnState) deleteOracle(key []byte) {
	if previous, err := state.oracle.Get(string(key)); err == nil {
		state.liveBytes.Add(-int64(len(key) + len(previous)))
		state.liveKeys.Add(-1)
	}
	state.oracle.Delete(string(key))
}

func describeWrites(writes []churnWrite) string {
	var parts []string
	for _, write := range writes {
		if write.value == nil {
			parts = append(parts, fmt.Sprintf("delete key of %d bytes", len(write.key)))
			continue
		}
		parts = append(parts, fmt.Sprintf("key %d bytes + value %d bytes", len(write.key), len(write.value)))
	}
	return strings.Join(parts, "; ")
}

// recoverFromPanic records an engine panic, then replaces the handle, which
// the engine leaves unusable, with a freshly opened one and checks that the
// file still holds the last committed state. It returns false when the
// writer should stop.
func (state *churnState) recoverFromPanic(caught *PanicInfo, op string, writes []churnWrite) bool {
	state.panics++
	old := state.handle.Load()
	probe := "the same handle accepted a new write"
	probeKey := []byte{0}
	probeErr := error(nil)
	if probePanic := protect(func() { probeErr = old.Set(probeKey, nil) }); probePanic != nil {
		probe = "the same handle panicked again: " + probePanic.Value
	} else if probeErr != nil {
		probe = "the same handle now fails every write with: " + probeErr.Error()
	} else {
		// The probe really wrote; keep the reference in step.
		state.setOracle(probeKey, nil)
	}

	if state.first == nil {
		state.first = &churnFailure{
			writeNumber: state.writes,
			op:          op,
			writes:      writes,
			live:        state.oracle.Scan("", ""),
			panicValue:  caught.Value,
		}
	}
	detail := "panic: " + caught.Value
	state.env.Report(Finding{
		Kind:      FindingPanic,
		Summary:   churnPanicSummary(detail),
		Operation: fmt.Sprintf("write #%d of the single writer, %s: %s", state.writes, op, describeWrites(writes)),
		Detail: fmt.Sprintf("%s\nLimits: key %d bytes, value %d bytes, page %d bytes.\nAfterwards %s.\nLive data before the write: %d keys, %s.",
			detail, btree.MaxKeySize, btree.MaxInlineValue, btree.PageSize, probe, state.liveKeys.Load(), formatBytes(float64(state.liveBytes.Load()))),
		Stack:     caught.Stack,
		Reproduce: fmt.Sprintf("%s  (single writer, so the write sequence is deterministic; this occurrence is write #%d)", state.env.Reproduce, state.writes),
	})

	if err := closeWithin(old, 10*time.Second); err != nil {
		state.env.Unexpected("After the panic the database handle could not be closed.", err)
		return false
	}
	reopened, err := db.OpenWithOptions(state.path, db.Options{NoSync: true})
	if err != nil {
		state.env.Unexpected("After the panic the database file could not be opened again.", err)
		return false
	}
	state.reopens++
	state.handle.Store(reopened)
	state.compareWithOracle(fmt.Sprintf("the panic at write #%d and reopening the file", state.writes))
	return true
}

// churnPanicSummary describes a write panic. Only the split overflow gets
// the description of what is known to follow it; Report adds the issue and
// the code location from the same table. Any other panic is described
// without assumptions, with what the handle did afterwards in the detail.
func churnPanicSummary(detail string) string {
	if known, ok := matchKnownIssue(FindingPanic, detail); ok && known.Issue == churnSplitIssue {
		return "A write with key and value sizes inside the documented limits ended in a Go panic inside the engine instead of " +
			"being stored or rejected with an error. After the panic the same database handle refuses further writes until it is reopened; " +
			"the file itself kept the last committed state."
	}
	return "A write with key and value sizes inside the documented limits ended in a Go panic inside the engine instead of " +
		"being stored or rejected with an error. The panic matches no known issue. The details say what the same database handle " +
		"did afterwards."
}

func (state *churnState) compareWithOracle(stage string) {
	pairs, ok := readAll(state.env, state.handle.Load(), "during the run")
	if !ok {
		return
	}
	compareContent(state.env, stage, pairs, state.oracle.Scan("", ""))
	state.env.AddVerified(uint64(len(pairs)))
}

func (state *churnState) reader(ctx context.Context, rng *rand.Rand, meter *WorkerMeter) {
	var verified uint64
	defer func() { state.env.AddVerified(verified) }()
	type pair struct{ key, value []byte }
	scanned := make([]pair, 0, churnMaxScanKeys)
	for ctx.Err() == nil {
		var startKey []byte
		if rng.IntN(3) > 0 {
			startKey = state.keys[rng.IntN(len(state.keys))]
		}
		scanned = scanned[:0]
		database := state.handle.Load()
		start := time.Now()
		err := database.Scan(startKey, nil, func(key, value []byte) bool {
			scanned = append(scanned, pair{append([]byte(nil), key...), append([]byte(nil), value...)})
			return len(scanned) < churnMaxScanKeys
		})
		if errors.Is(err, db.ErrClosed) {
			// The writer is swapping in a reopened handle after a panic.
			continue
		}
		meter.Since(churnOpScan, start, err != nil)
		if err != nil {
			state.env.Unexpected("A scan failed.", err)
			return
		}
		for position, entry := range scanned {
			state.checkScanned(startKey, entry.key, entry.value)
			if position > 0 && bytes.Compare(scanned[position-1].key, entry.key) >= 0 {
				state.env.Violation("A scan returned keys out of order.",
					"%d-byte key came after a %d-byte key that sorts at or after it", len(entry.key), len(scanned[position-1].key))
			}
		}
		verified += uint64(len(scanned))
	}
}

func (state *churnState) checkScanned(startKey, key, value []byte) {
	if startKey != nil && bytes.Compare(key, startKey) < 0 {
		state.env.Violation("A scan returned a key before its start key.", "%d-byte key before the %d-byte start key", len(key), len(startKey))
	}
	if !state.known[string(key)] && !(len(key) == 1 && key[0] == 0) {
		state.env.Violation("A scan returned a key that was never written.", "unknown %d-byte key %q", len(key), shorten(string(key)))
		return
	}
	if !CheckPattern(key, value) {
		state.env.Violation("A scan returned a damaged value or a value that belongs to another key.",
			"%d-byte key with a %d-byte value that does not match its pattern", len(key), len(value))
	}
}

// samplePages records the file's page counts while the writer runs.
func (state *churnState) samplePages(ctx context.Context) []PageSample {
	interval := sampleInterval(state.env.Profile.Duration)
	started := time.Now()
	var samples []PageSample
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	record := func() {
		stats := state.handle.Load().Stats()
		samples = append(samples, PageSample{
			Seconds:   time.Since(started).Seconds(),
			Pages:     stats.Pages,
			FreePages: stats.FreePages,
			LiveKeys:  int(state.liveKeys.Load()),
			LiveBytes: state.liveBytes.Load(),
		})
	}
	record()
	for {
		select {
		case <-ctx.Done():
			record()
			return samples
		case <-ticker.C:
			record()
		}
	}
}

// sampleInterval aims for about 60 to 120 points per chart.
func sampleInterval(duration time.Duration) time.Duration {
	interval := duration / 100
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	return interval
}

// describeGrowth adds a plain-language note on whether the file levelled off.
func (state *churnState) describeGrowth(samples []PageSample) {
	if len(samples) < 4 {
		return
	}
	middle := samples[len(samples)/2]
	last := samples[len(samples)-1]
	growth := 0.0
	if middle.Pages > 0 {
		growth = float64(last.Pages)/float64(middle.Pages) - 1
	}
	livePages := float64(last.LiveBytes) / 4096
	state.env.Note("The file had %s pages halfway through and %s at the end (%s change over the second half); %s pages were free for reuse at the end. "+
		"The live data alone would fill about %s pages. The file shrinks only when VACUUM is run, which this scenario does not do.",
		formatCount(float64(middle.Pages)), formatCount(float64(last.Pages)), formatPercent(growth), formatCount(float64(last.FreePages)),
		formatCount(livePages))
}

// reportMinimalRepro searches for a small standalone reproduction of the
// first panic: the failing write applied to a fresh database that holds only
// the live keys sorted next to the failing key (the ones that share its leaf).
func (state *churnState) reportMinimalRepro() {
	failure := state.first
	failing := failure.writes[0].key
	position := sort.Search(len(failure.live), func(index int) bool {
		return failure.live[index].Key >= string(failing)
	})
	for _, radius := range []int{0, 1, 2, 3, 4, 6, 8, 16, 32, 64, len(failure.live)} {
		low := max(0, position-radius)
		high := min(len(failure.live), position+radius)
		neighbours := failure.live[low:high]
		reproduced, message := state.tryRepro(neighbours, failure.writes, radius)
		if !reproduced {
			continue
		}
		state.env.Note("Smallest reproduction found for the first panic: %s", message)
		state.attachRepro(message)
		return
	}
	state.env.Note("The first panic (write #%d) did not reproduce in a fresh database holding only its neighbouring keys; replaying the seed reproduces it.", failure.writeNumber)
}

// attachRepro adds the standalone reproduction to the first panic finding,
// so the report shows it next to the failing operation.
func (state *churnState) attachRepro(message string) {
	state.env.Update(func(result *ScenarioResult) {
		for index := range result.Findings {
			if result.Findings[index].Kind == FindingPanic {
				result.Findings[index].Reproduce += "\nStandalone, without the harness: " + message
				return
			}
		}
	})
}

func (state *churnState) tryRepro(neighbours []kv.Pair, writes []churnWrite, radius int) (bool, string) {
	path := state.env.Path(fmt.Sprintf("repro-%d.db", radius))
	database, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		return false, ""
	}
	defer database.Close()
	var sizes []string
	for _, pair := range neighbours {
		sizes = append(sizes, fmt.Sprintf("%d+%d", len(pair.Key), len(pair.Value)))
		var setErr error
		if caught := protect(func() { setErr = database.Set([]byte(pair.Key), pair.Value) }); caught != nil {
			return true, fmt.Sprintf("inserting %s one per transaction into an empty database (key+value bytes in key order: %s) panics at entry %d with %q",
				plural(len(sizes), "entry", "entries"), listSizes(sizes), len(sizes), caught.Value)
		}
		if setErr != nil {
			return false, ""
		}
	}
	caught := protect(func() {
		database.Update(func(tx *db.Tx) error {
			for _, write := range writes {
				if write.value == nil {
					tx.Delete(write.key)
					continue
				}
				if err := tx.Set(write.key, write.value); err != nil {
					return err
				}
			}
			return nil
		})
	})
	if caught == nil {
		return false, ""
	}
	if len(neighbours) == 0 {
		return true, fmt.Sprintf("on an empty database, one transaction writing %s panics with %q.", describeWrites(writes), caught.Value)
	}
	return true, fmt.Sprintf("a database holding %s (key+value bytes in key order: %s), then one transaction writing %s, panics with %q.",
		plural(len(neighbours), "entry", "entries"), listSizes(sizes), describeWrites(writes), caught.Value)
}

// listSizes joins entry sizes, eliding the middle of long lists.
func listSizes(sizes []string) string {
	if len(sizes) <= 16 {
		return strings.Join(sizes, ", ")
	}
	head := strings.Join(sizes[:8], ", ")
	tail := strings.Join(sizes[len(sizes)-8:], ", ")
	return fmt.Sprintf("%s, … %d more …, %s", head, len(sizes)-16, tail)
}

func plural(count int, one, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", count, many)
}
