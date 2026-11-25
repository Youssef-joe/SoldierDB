package stress

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

var commitBatchSizes = []int{1, 10, 100}

func commitCostScenario() Scenario {
	return Scenario{
		Name:        "commit-cost",
		Title:       "Cost of a commit",
		Proves:      "Measures how many transactions per second one writer can commit, with and without fsync, for different batch sizes.",
		Performance: true,
		Description: "A single writer commits transactions of 1, 10 or 100 keys as fast as it can, once with fsync on every commit " +
			"(the durable default) and once with fsync switched off. fsync waits until the disk confirms the data is stored, " +
			"which is what makes a commit survive a power cut; it usually dominates the cost of a small transaction.",
		Verified: []string{
			"Commits per second, keys per second and commit latency for each combination.",
			"After each measurement the database holds exactly the last value written to every key.",
		},
		Budget: func(profile Profile) time.Duration {
			return time.Duration(2*len(commitBatchSizes))*profile.CommitPhase + 10*time.Second
		},
		Headline: func(result *ScenarioResult) string {
			for _, point := range result.CommitCost {
				if point.Durable && point.BatchSize == 1 {
					return fmt.Sprintf("%s durable commits/s", formatCount(point.CommitsPerSec))
				}
			}
			return ""
		},
		Run: runCommitCost,
	}
}

func runCommitCost(env *Env) error {
	profile := env.Profile
	env.Configure(
		ConfigItem{"Writers", "1"},
		ConfigItem{"Batch sizes", "1, 10, 100 keys per transaction"},
		ConfigItem{"Key pool", fmt.Sprintf("%d keys, values about %d bytes", profile.CommitKeyPool, perfValuePadding/2+30)},
		ConfigItem{"Time per measurement", formatDuration(profile.CommitPhase)},
	)
	env.Note("Context: each commit writes its pages, fsyncs, writes the meta page and fsyncs again (shadow paging). " +
		"A write-ahead log with group commit, measured against shadow paging, is on the roadmap (#16); these numbers give a baseline.")
	for _, durable := range []bool{true, false} {
		for _, batch := range commitBatchSizes {
			if env.Stopped() {
				return nil
			}
			if err := runCommitPoint(env, durable, batch); err != nil {
				return err
			}
		}
	}
	return nil
}

func runCommitPoint(env *Env, durable bool, batch int) error {
	profile := env.Profile
	mode := "fsync"
	if !durable {
		mode = "nosync"
	}
	path := env.Path(fmt.Sprintf("commit-%s-%d.db", mode, batch))
	options := db.Options{NoSync: !durable}
	database, err := db.OpenWithOptions(path, options)
	if err != nil {
		return err
	}
	meter := env.NewMeter("commit")
	versions := make([]uint64, profile.CommitKeyPool)
	nextVersion := uint64(0)
	rng := env.RNG(uint64(batch) * 2)
	worker := meter.Worker()
	env.Phase(profile.CommitPhase, func(ctx context.Context) {
		for ctx.Err() == nil {
			nextVersion++
			indexes := pickDistinct(rng, profile.CommitKeyPool, batch)
			start := time.Now()
			err := database.Update(func(tx *db.Tx) error {
				for _, index := range indexes {
					key := perfKey(index)
					if err := tx.Set(key, EncodeValue(key, nextVersion, perfValuePadding)); err != nil {
						return err
					}
				}
				return nil
			})
			worker.Since(0, start, err != nil)
			if err != nil {
				env.Unexpected("A commit failed.", err)
				return
			}
			for _, index := range indexes {
				versions[index] = nextVersion
			}
		}
	})
	elapsed := meter.elapsedSeconds()
	latency := meter.mergedHistogram(0)
	env.FinishMeter(meter, fmt.Sprintf("%s, %s: ", mode, plural(batch, "key", "keys")), false)
	point := CommitCostPoint{Durable: durable, BatchSize: batch, P50Ns: latency.Percentile(0.5), P99Ns: latency.Percentile(0.99)}
	if elapsed > 0 {
		point.CommitsPerSec = float64(latency.Count()) / elapsed
		point.KeysPerSec = point.CommitsPerSec * float64(batch)
	}
	env.Update(func(result *ScenarioResult) { result.CommitCost = append(result.CommitCost, point) })

	if env.Panicked() {
		closeWithin(database, 5*time.Second)
		return nil
	}
	var expected []kv.Pair
	for index, version := range versions {
		if version > 0 {
			key := perfKey(index)
			expected = append(expected, kv.Pair{Key: string(key), Value: EncodeValue(key, version, perfValuePadding)})
		}
	}
	if pairs, ok := readAll(env, database, "after the measurement"); ok {
		compareContent(env, fmt.Sprintf("the %s, %d-key measurement", mode, batch), pairs, expected)
		env.AddVerified(uint64(len(pairs)))
	}
	stats := dbStats(database, path)
	env.Update(func(result *ScenarioResult) { result.DB = stats })
	if err := database.Close(); err != nil && !errors.Is(err, db.ErrClosed) {
		return err
	}
	return nil
}
