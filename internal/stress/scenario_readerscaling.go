package stress

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

const (
	perfValuePadding = 100
	perfPreloadBatch = 1000
)

func perfKey(index int) []byte { return []byte(fmt.Sprintf("key/%07d", index)) }

// preload fills a fresh database with count keys at version 1 without
// fsync, then reopens it with options for the measurement.
func preload(path string, count int, options db.Options) (*db.DB, error) {
	database, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		return nil, err
	}
	for start := 0; start < count; start += perfPreloadBatch {
		err := database.Update(func(tx *db.Tx) error {
			for index := start; index < min(start+perfPreloadBatch, count); index++ {
				key := perfKey(index)
				if err := tx.Set(key, EncodeValue(key, 1, perfValuePadding)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			database.Close()
			return nil, err
		}
	}
	if err := database.Close(); err != nil {
		return nil, err
	}
	return db.OpenWithOptions(path, options)
}

const (
	scalingOpGet = iota
	scalingOpWriterCommit
)

var scalingOpNames = []string{"get", "writer commit (fsync)"}

func readerScalingScenario() Scenario {
	return Scenario{
		Name:        "reader-scaling",
		Title:       "Read throughput as readers are added",
		Proves:      "Measures how many lookups per second the database serves as more readers are added, with and without a writer.",
		Performance: true,
		Description: "A fixed set of keys is loaded, then point lookups are measured with 1, 2, 4, 8 and 16 concurrent readers: " +
			"once with nobody writing, and once while one writer keeps committing with fsync on. Readers share the database through " +
			"a read lock, while every commit holds the write lock for its full duration, including the fsync.",
		Verified: []string{
			"Every value read is intact and belongs to its key (checked outside the timed call).",
			"Throughput and 99th-percentile latency for each reader count.",
		},
		Budget: func(profile Profile) time.Duration {
			return time.Duration(2*len(profile.ScalingReaders))*profile.ScalingPhase + 10*time.Second
		},
		Headline: func(result *ScenarioResult) string {
			best := ScalingPoint{}
			for _, point := range result.Scaling {
				if !point.WithWriter && point.OpsPerSec > best.OpsPerSec {
					best = point
				}
			}
			if best.Readers == 0 {
				return ""
			}
			return fmt.Sprintf("peak %s reads/s at %d readers", formatCount(best.OpsPerSec), best.Readers)
		},
		Run: runReaderScaling,
	}
}

func runReaderScaling(env *Env) error {
	profile := env.Profile
	path := env.Path("scaling.db")
	database, err := preload(path, profile.ScalingKeys, db.Options{})
	if err != nil {
		return fmt.Errorf("preload: %w", err)
	}
	var readerCounts []string
	for _, readers := range profile.ScalingReaders {
		readerCounts = append(readerCounts, strconv.Itoa(readers))
	}
	env.Configure(
		ConfigItem{"Keys", fmt.Sprintf("%d, values about %d bytes", profile.ScalingKeys, perfValuePadding/2+30)},
		ConfigItem{"Readers", strings.Join(readerCounts, ", ")},
		ConfigItem{"Writer", "none, then one writer committing single keys with fsync"},
		ConfigItem{"Time per measurement", formatDuration(profile.ScalingPhase)},
	)

	env.Note("Context: a commit holds the database write lock for its whole duration, including fsync, so readers wait while it runs. " +
		"Snapshot readers that run alongside the writer are on the roadmap (#23); this measurement gives a baseline for that work.")

	writerVersion := uint64(1)
	for _, withWriter := range []bool{false, true} {
		for _, readers := range profile.ScalingReaders {
			if env.Stopped() {
				break
			}
			readerText := plural(readers, "reader", "readers")
			label := readerText + ", no writer: "
			if withWriter {
				label = readerText + " + writer: "
			}
			meter := env.NewMeter(scalingOpNames...)
			var workers []Worker
			for reader := range readers {
				rng := env.RNG(uint64(readers*100 + reader))
				workers = append(workers, func(ctx context.Context) {
					scalingReader(ctx, env, database, profile.ScalingKeys, rng, meter.Worker())
				})
			}
			if withWriter {
				rng := env.RNG(uint64(readers*100 + 99))
				workers = append(workers, func(ctx context.Context) {
					writerVersion = scalingWriter(ctx, env, database, profile.ScalingKeys, writerVersion, rng, meter.Worker())
				})
			}
			env.Phase(profile.ScalingPhase, workers...)
			elapsed := meter.elapsedSeconds()
			reads := meter.mergedHistogram(scalingOpGet)
			commits := meter.mergedHistogram(scalingOpWriterCommit)
			env.FinishMeter(meter, label, false)
			point := ScalingPoint{Readers: readers, WithWriter: withWriter, P99Ns: reads.Percentile(0.99)}
			if elapsed > 0 {
				point.OpsPerSec = float64(reads.Count()) / elapsed
				point.WriterCommitsPerSec = float64(commits.Count()) / elapsed
			}
			env.Update(func(result *ScenarioResult) { result.Scaling = append(result.Scaling, point) })
		}
	}
	if env.Panicked() {
		closeWithin(database, 5*time.Second)
		return nil
	}
	stats := dbStats(database, path)
	env.Update(func(result *ScenarioResult) { result.DB = stats })
	return database.Close()
}

func scalingReader(ctx context.Context, env *Env, database *db.DB, keys int, rng *rand.Rand, meter *WorkerMeter) {
	var verified uint64
	defer func() { env.AddVerified(verified) }()
	for ctx.Err() == nil {
		key := perfKey(rng.IntN(keys))
		start := time.Now()
		value, err := database.Get(key)
		meter.Since(scalingOpGet, start, err != nil)
		if err != nil {
			env.Unexpected("A preloaded key could not be read.", fmt.Errorf("Get(%q): %w", key, err))
			return
		}
		if _, err := DecodeValue(key, value); err != nil {
			env.Violation("A reader received a damaged or mixed-up value.", "Get(%q): %v", key, err)
		}
		verified++
	}
}

// scalingWriter overwrites random keys one commit at a time and returns the
// next unused version so later phases keep versions increasing.
func scalingWriter(ctx context.Context, env *Env, database *db.DB, keys int, version uint64, rng *rand.Rand, meter *WorkerMeter) uint64 {
	for ctx.Err() == nil {
		version++
		key := perfKey(rng.IntN(keys))
		value := EncodeValue(key, version, perfValuePadding)
		start := time.Now()
		err := database.Set(key, value)
		meter.Since(scalingOpWriterCommit, start, err != nil)
		if err != nil {
			env.Unexpected("The background writer failed.", err)
			return version
		}
	}
	return version
}
