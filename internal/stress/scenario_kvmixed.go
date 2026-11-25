package stress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

// Operation indices of the kv-mixed meter.
const (
	kvOpGet = iota
	kvOpScan
	kvOpSet
	kvOpDelete
	kvOpUpdateTx
	kvOpAbortedTx
	kvOpWriterGet
)

var kvOpNames = []string{"get", "scan", "set", "delete", "update-tx", "aborted-tx", "writer-get"}

const (
	kvMaxPadding  = 120
	kvMaxScanKeys = 200
	kvTxMinKeys   = 2
	kvTxMaxKeys   = 8
)

var errDeliberateAbort = errors.New("deliberate abort")

func kvMixedScenario(durable bool) Scenario {
	variant, syncText := "nosync", "with fsync switched off (NoSync)"
	if durable {
		variant, syncText = "durable", "with fsync on every commit"
	}
	return Scenario{
		Name:   "kv-mixed-" + variant,
		Group:  "kv-mixed",
		Title:  "Concurrent reads and writes (" + variant + ")",
		Proves: "Many programs reading and writing at the same time always get back exactly what was written.",
		Description: "Several writers and readers use the key-value store at the same time, " + syncText + ". " +
			"Every writer owns its own slice of keys and remembers exactly what it stored. Every stored value carries its own key, " +
			"a version number and a checksum, so readers can spot a damaged or mixed-up value without asking the writer.",
		Verified: []string{
			"Every value a reader sees is intact (checksum), belongs to the key it was read under, and is never older than a version the same reader saw before.",
			"Range scans return keys in strictly ascending order and only inside the requested range.",
			"Deletes report correctly whether the key existed.",
			"Multi-key transactions see their own uncommitted writes, and transactions that are cancelled leave no trace.",
			"At the end the whole database equals the writers' records, before and after closing and reopening the file.",
		},
		Budget: func(profile Profile) time.Duration { return profile.Duration + 5*time.Second },
		Headline: func(result *ScenarioResult) string {
			return fmt.Sprintf("%s ops/s, %s values verified", formatCount(opsPerSecond(result)), formatCount(float64(result.VerifiedReads)))
		},
		Run: func(env *Env) error { return runKVMixed(env, durable) },
	}
}

// kvWriterModel is one writer's exact record of its key range. Only the
// owning writer touches it while the phase runs.
type kvWriterModel struct {
	writer      int
	keys        [][]byte
	committed   []uint64
	present     []bool
	nextVersion uint64
}

func kvKey(writer, index int) []byte {
	return []byte(fmt.Sprintf("w%02d/k%06d", writer, index))
}

func newKVWriterModel(writer, keys int) *kvWriterModel {
	model := &kvWriterModel{
		writer:    writer,
		keys:      make([][]byte, keys),
		committed: make([]uint64, keys),
		present:   make([]bool, keys),
	}
	for index := range keys {
		model.keys[index] = kvKey(writer, index)
	}
	return model
}

// expectedValue is what the database must hold for key index, or nil when it
// must be absent.
func (model *kvWriterModel) expectedValue(index int) []byte {
	if !model.present[index] {
		return nil
	}
	return EncodeValue(model.keys[index], model.committed[index], kvMaxPadding)
}

// bumpVersion hands out a version that was never used before by this writer,
// so a value from a cancelled or failed transaction can never be mistaken for
// a committed one.
func (model *kvWriterModel) bumpVersion() uint64 {
	model.nextVersion++
	return model.nextVersion
}

func runKVMixed(env *Env, durable bool) error {
	profile := env.Profile
	path := env.Path("kv-mixed.db")
	options := db.Options{NoSync: !durable}
	database, err := db.OpenWithOptions(path, options)
	if err != nil {
		return err
	}
	env.Configure(
		ConfigItem{"Writers", strconv.Itoa(profile.KVWriters)},
		ConfigItem{"Readers", strconv.Itoa(profile.KVReaders)},
		ConfigItem{"Keys", fmt.Sprintf("%d (%d per writer)", profile.KVWriters*profile.KVKeysPerWriter, profile.KVKeysPerWriter)},
		ConfigItem{"Value size", fmt.Sprintf("%d–%d bytes", valueFixed+11, valueFixed+11+kvMaxPadding)},
		ConfigItem{"Transactions", fmt.Sprintf("%d–%d keys each", kvTxMinKeys, kvTxMaxKeys)},
		ConfigItem{"Durability", syncLabel(durable)},
		ConfigItem{"Duration", formatDuration(profile.Duration)},
	)

	meter := env.NewMeter(kvOpNames...)
	models := make([]*kvWriterModel, profile.KVWriters)
	var workers []Worker
	for writer := range profile.KVWriters {
		models[writer] = newKVWriterModel(writer, profile.KVKeysPerWriter)
		model := models[writer]
		rng := env.RNG(uint64(writer))
		workers = append(workers, func(ctx context.Context) {
			kvWriter(ctx, env, database, model, rng, meter.Worker())
		})
	}
	for reader := range profile.KVReaders {
		rng := env.RNG(uint64(1000 + reader))
		workers = append(workers, func(ctx context.Context) {
			kvReader(ctx, env, database, rng, meter.Worker())
		})
	}
	env.Phase(profile.Duration, workers...)
	env.FinishMeter(meter, "", true)

	expected := kvExpected(models)
	if env.Panicked() {
		closeWithin(database, 5*time.Second)
		verifyOnDisk(env, path, expected)
		return nil
	}

	pairs, ok := readAll(env, database, "at the end of the run")
	if ok {
		checkOrdered(env, "at the end of the run", pairs)
		compareContent(env, "the concurrent run", pairs, expected)
		env.AddVerified(uint64(len(pairs)))
	}
	reopened := verifyReopened(env, database, path, options, expected)
	if reopened != nil {
		stats := dbStats(reopened, path)
		env.Update(func(result *ScenarioResult) { result.DB = stats })
		reopened.Close()
	}
	return nil
}

func kvExpected(models []*kvWriterModel) []kv.Pair {
	var expected []kv.Pair
	for _, model := range models {
		for index := range model.keys {
			if value := model.expectedValue(index); value != nil {
				expected = append(expected, kv.Pair{Key: string(model.keys[index]), Value: value})
			}
		}
	}
	return expected
}

func kvWriter(ctx context.Context, env *Env, database *db.DB, model *kvWriterModel, rng *rand.Rand, meter *WorkerMeter) {
	for ctx.Err() == nil {
		choice := rng.IntN(100)
		var ok bool
		switch {
		case choice < 40:
			ok = kvWriterSet(env, database, model, rng, meter)
		case choice < 55:
			ok = kvWriterDelete(env, database, model, rng, meter)
		case choice < 75:
			ok = kvWriterTransaction(env, database, model, rng, meter)
		case choice < 80:
			ok = kvWriterAbortedTransaction(env, database, model, rng, meter)
		default:
			ok = kvWriterCheck(env, database, model, rng.IntN(len(model.keys)), meter)
		}
		if !ok {
			// After an unexpected error the writer's record may no longer match
			// the database, so it stops rather than pile up follow-on reports.
			return
		}
	}
}

func kvWriterSet(env *Env, database *db.DB, model *kvWriterModel, rng *rand.Rand, meter *WorkerMeter) bool {
	index := rng.IntN(len(model.keys))
	version := model.bumpVersion()
	value := EncodeValue(model.keys[index], version, kvMaxPadding)
	start := time.Now()
	err := database.Set(model.keys[index], value)
	meter.Since(kvOpSet, start, err != nil)
	if err != nil {
		env.Unexpected("Storing a value failed.", fmt.Errorf("Set(%q): %w", model.keys[index], err))
		return false
	}
	model.committed[index] = version
	model.present[index] = true
	return true
}

func kvWriterDelete(env *Env, database *db.DB, model *kvWriterModel, rng *rand.Rand, meter *WorkerMeter) bool {
	index := rng.IntN(len(model.keys))
	start := time.Now()
	existed, err := database.Delete(model.keys[index])
	meter.Since(kvOpDelete, start, err != nil)
	if err != nil {
		env.Unexpected("Deleting a value failed.", fmt.Errorf("Delete(%q): %w", model.keys[index], err))
		return false
	}
	if existed != model.present[index] {
		env.Violation("Deleting a key reported the wrong answer about whether the key existed.",
			"Delete(%q) returned existed=%v, writer's record says %v", model.keys[index], existed, model.present[index])
	}
	model.present[index] = false
	return true
}

// kvStaged is one write of a transaction before it commits.
type kvStaged struct {
	index   int
	version uint64
	deleted bool
}

func pickDistinct(rng *rand.Rand, limit, count int) []int {
	chosen := map[int]bool{}
	var picks []int
	for len(picks) < count && len(picks) < limit {
		index := rng.IntN(limit)
		if !chosen[index] {
			chosen[index] = true
			picks = append(picks, index)
		}
	}
	return picks
}

func kvStage(model *kvWriterModel, rng *rand.Rand) []kvStaged {
	count := kvTxMinKeys + rng.IntN(kvTxMaxKeys-kvTxMinKeys+1)
	var staged []kvStaged
	for _, index := range pickDistinct(rng, len(model.keys), count) {
		write := kvStaged{index: index, deleted: rng.IntN(4) == 0}
		if !write.deleted {
			write.version = model.bumpVersion()
		}
		staged = append(staged, write)
	}
	return staged
}

// applyStaged buffers the writes in tx and checks that the transaction sees
// its own writes before they commit.
func applyStaged(env *Env, tx *db.Tx, model *kvWriterModel, staged []kvStaged) error {
	for _, write := range staged {
		key := model.keys[write.index]
		if write.deleted {
			tx.Delete(key)
			if _, err := tx.Get(key); !errors.Is(err, db.ErrNotFound) {
				env.Violation("A transaction could still see a key it had just deleted.",
					"tx.Get(%q) after tx.Delete returned err=%v", key, err)
			}
			continue
		}
		value := EncodeValue(key, write.version, kvMaxPadding)
		if err := tx.Set(key, value); err != nil {
			return err
		}
		if got, err := tx.Get(key); err != nil || !bytes.Equal(got, value) {
			env.Violation("A transaction did not see its own uncommitted write.",
				"tx.Get(%q) after tx.Set returned %d bytes, err=%v", key, len(got), err)
		}
	}
	return nil
}

func kvWriterTransaction(env *Env, database *db.DB, model *kvWriterModel, rng *rand.Rand, meter *WorkerMeter) bool {
	staged := kvStage(model, rng)
	start := time.Now()
	err := database.Update(func(tx *db.Tx) error {
		return applyStaged(env, tx, model, staged)
	})
	meter.Since(kvOpUpdateTx, start, err != nil)
	if err != nil {
		env.Unexpected("A multi-key transaction failed to commit.", err)
		return false
	}
	for _, write := range staged {
		if write.deleted {
			model.present[write.index] = false
		} else {
			model.committed[write.index] = write.version
			model.present[write.index] = true
		}
	}
	return true
}

func kvWriterAbortedTransaction(env *Env, database *db.DB, model *kvWriterModel, rng *rand.Rand, meter *WorkerMeter) bool {
	staged := kvStage(model, rng)
	start := time.Now()
	err := database.Update(func(tx *db.Tx) error {
		if err := applyStaged(env, tx, model, staged); err != nil {
			return err
		}
		return errDeliberateAbort
	})
	meter.Since(kvOpAbortedTx, start, false)
	if !errors.Is(err, errDeliberateAbort) {
		env.Unexpected("A cancelled transaction returned an unexpected result.", fmt.Errorf("Update returned %v, want the callback's own error", err))
		return false
	}
	// The writer owns these keys, so after the rollback each must still hold
	// exactly the last committed value.
	for _, write := range staged {
		if !kvWriterCheck(env, database, model, write.index, nil) {
			return false
		}
	}
	return true
}

// kvWriterCheck reads one of the writer's own keys and compares it exactly
// with the writer's record. meter may be nil for untimed checks.
func kvWriterCheck(env *Env, database *db.DB, model *kvWriterModel, index int, meter *WorkerMeter) bool {
	key := model.keys[index]
	start := time.Now()
	got, err := database.Get(key)
	if meter != nil {
		meter.Since(kvOpWriterGet, start, err != nil && !errors.Is(err, db.ErrNotFound))
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		env.Unexpected("Reading a value back failed.", fmt.Errorf("Get(%q): %w", key, err))
		return false
	}
	want := model.expectedValue(index)
	env.AddVerified(1)
	switch {
	case want == nil && err == nil:
		env.Violation("A key that should not exist was found.",
			"Get(%q) returned a %d-byte value; the writer deleted it or a cancelled transaction wrote it", key, len(got))
	case want != nil && err != nil:
		env.Violation("A committed value was missing.",
			"Get(%q) returned not found; writer committed version %d", key, model.committed[index])
	case want != nil && !bytes.Equal(got, want):
		version, decodeErr := DecodeValue(key, got)
		env.Violation("A key held a different value than the one last committed.",
			"Get(%q) returned version %d (decode error: %v); writer committed version %d", key, version, decodeErr, model.committed[index])
	}
	return true
}

// kvReaderState remembers the newest version each reader saw per key.
type kvReaderState struct {
	lastSeen map[string]uint64
}

func (state *kvReaderState) check(env *Env, key, value []byte, how string) {
	version, err := DecodeValue(key, value)
	if err != nil {
		env.Violation("A reader received a damaged or mixed-up value.", "%s %q: %v", how, key, err)
		return
	}
	if previous := state.lastSeen[string(key)]; version < previous {
		env.Violation("A reader observed an older version of a key after it had already seen a newer one.",
			"%s %q returned version %d after the same reader had seen version %d", how, key, version, previous)
		return
	}
	state.lastSeen[string(key)] = version
}

func kvReader(ctx context.Context, env *Env, database *db.DB, rng *rand.Rand, meter *WorkerMeter) {
	profile := env.Profile
	state := &kvReaderState{lastSeen: map[string]uint64{}}
	var verified uint64
	defer func() { env.AddVerified(verified) }()
	type pair struct{ key, value []byte }
	scanned := make([]pair, 0, kvMaxScanKeys)

	for ctx.Err() == nil {
		writer := rng.IntN(profile.KVWriters)
		index := rng.IntN(profile.KVKeysPerWriter)
		key := kvKey(writer, index)

		if rng.IntN(2) == 0 {
			start := time.Now()
			value, err := database.Get(key)
			meter.Since(kvOpGet, start, err != nil && !errors.Is(err, db.ErrNotFound))
			if err == nil {
				state.check(env, key, value, "Get")
				verified++
			} else if !errors.Is(err, db.ErrNotFound) {
				env.Unexpected("A read failed.", fmt.Errorf("Get(%q): %w", key, err))
				return
			}
			continue
		}

		// Ranges may cross from one writer's keys into the next.
		end := kvKey(writer, index+1+rng.IntN(kvMaxScanKeys))
		if rng.IntN(4) == 0 && writer+1 < profile.KVWriters {
			end = kvKey(writer+1, rng.IntN(kvMaxScanKeys))
		}
		scanned = scanned[:0]
		start := time.Now()
		err := database.Scan(key, end, func(foundKey, foundValue []byte) bool {
			// Copy only; checking happens after the timed call.
			scanned = append(scanned, pair{append([]byte(nil), foundKey...), append([]byte(nil), foundValue...)})
			return len(scanned) < kvMaxScanKeys
		})
		meter.Since(kvOpScan, start, err != nil)
		if err != nil {
			env.Unexpected("A range scan failed.", fmt.Errorf("Scan(%q, %q): %w", key, end, err))
			return
		}
		for position, entry := range scanned {
			if bytes.Compare(entry.key, key) < 0 || bytes.Compare(entry.key, end) >= 0 {
				env.Violation("A range scan returned a key outside the requested range.",
					"Scan(%q, %q) returned %q", key, end, entry.key)
			}
			if position > 0 && bytes.Compare(scanned[position-1].key, entry.key) >= 0 {
				env.Violation("A range scan returned keys out of order.",
					"Scan(%q, %q) returned %q after %q", key, end, entry.key, scanned[position-1].key)
			}
			state.check(env, entry.key, entry.value, "Scan")
		}
		verified += uint64(len(scanned))
	}
}

func syncLabel(durable bool) string {
	if durable {
		return "fsync on every commit"
	}
	return "NoSync (no fsync)"
}

// opsPerSecond sums the ops/s of every operation type of a result.
func opsPerSecond(result *ScenarioResult) float64 {
	total := 0.0
	for _, op := range result.Ops {
		total += op.OpsPerSec
	}
	return total
}
