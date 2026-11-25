package stress

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

// maxMismatchDetails limits how many differing keys one comparison spells
// out; the total count is always reported.
const maxMismatchDetails = 5

// compareContent checks that actual holds exactly the pairs in expected. Both
// must be sorted by key. It reports one finding per comparison and returns
// the number of differing keys.
func compareContent(env *Env, stage string, actual, expected []kv.Pair) int {
	var details []string
	mismatches := 0
	note := func(format string, args ...any) {
		mismatches++
		if len(details) < maxMismatchDetails {
			details = append(details, fmt.Sprintf(format, args...))
		}
	}

	actualIndex, expectedIndex := 0, 0
	for actualIndex < len(actual) || expectedIndex < len(expected) {
		switch {
		case expectedIndex == len(expected):
			note("unexpected key %q (%d-byte value)", shorten(actual[actualIndex].Key), len(actual[actualIndex].Value))
			actualIndex++
		case actualIndex == len(actual):
			note("missing key %q", shorten(expected[expectedIndex].Key))
			expectedIndex++
		case actual[actualIndex].Key < expected[expectedIndex].Key:
			note("unexpected key %q (%d-byte value)", shorten(actual[actualIndex].Key), len(actual[actualIndex].Value))
			actualIndex++
		case actual[actualIndex].Key > expected[expectedIndex].Key:
			note("missing key %q", shorten(expected[expectedIndex].Key))
			expectedIndex++
		default:
			if !bytes.Equal(actual[actualIndex].Value, expected[expectedIndex].Value) {
				note("key %q has a %d-byte value, expected a different %d-byte value",
					shorten(actual[actualIndex].Key), len(actual[actualIndex].Value), len(expected[expectedIndex].Value))
			}
			actualIndex++
			expectedIndex++
		}
	}
	if mismatches > 0 {
		env.Violation(
			fmt.Sprintf("After %s the stored data did not match what was written: %d key(s) differ.", stage, mismatches),
			"%d of %d expected keys differ (%d keys stored). First differences:\n%s",
			mismatches, len(expected), len(actual), strings.Join(details, "\n"))
	}
	return mismatches
}

// readAll returns every pair through a fresh read transaction, or nil after
// reporting the error.
func readAll(env *Env, database *db.DB, stage string) ([]kv.Pair, bool) {
	pairs, err := database.Pairs(nil, nil)
	if err != nil {
		env.Unexpected(fmt.Sprintf("Reading back all data %s failed.", stage), err)
		return nil, false
	}
	return pairs, true
}

// checkOrdered reports keys that are not strictly ascending.
func checkOrdered(env *Env, stage string, pairs []kv.Pair) {
	for index := 1; index < len(pairs); index++ {
		if pairs[index-1].Key >= pairs[index].Key {
			env.Violation(
				fmt.Sprintf("A full scan %s returned keys out of order.", stage),
				"key %q came after %q", shorten(pairs[index].Key), shorten(pairs[index-1].Key))
			return
		}
	}
}

// verifyReopened closes database, opens the file again and compares its
// content with expected. It returns the reopened handle, or nil on failure.
func verifyReopened(env *Env, database *db.DB, path string, options db.Options, expected []kv.Pair) *db.DB {
	if err := closeWithin(database, 30*time.Second); err != nil {
		env.Unexpected("Closing the database failed.", err)
		return nil
	}
	reopened, err := db.OpenWithOptions(path, options)
	if err != nil {
		env.Unexpected("The database file could not be opened again after a clean close.", err)
		return nil
	}
	pairs, ok := readAll(env, reopened, "after reopening")
	if ok {
		checkOrdered(env, "after reopening", pairs)
		compareContent(env, "closing and reopening the file", pairs, expected)
		env.AddVerified(uint64(len(pairs)))
	}
	return reopened
}

// verifyOnDisk opens a second, independent handle on path and compares the
// committed content with expected. It is used after an engine panic, when the
// original handle may be unusable.
func verifyOnDisk(env *Env, path string, expected []kv.Pair) {
	second, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		env.Unexpected("After the failure the database file could not be opened.", err)
		return
	}
	defer second.Close()
	pairs, ok := readAll(env, second, "from disk after the failure")
	if !ok {
		return
	}
	checkOrdered(env, "from disk after the failure", pairs)
	if compareContent(env, "the failure (reading the file from a fresh handle)", pairs, expected) == 0 {
		env.Note("After the failure, a fresh handle on the file found exactly the last committed state (%d keys): the failed write left no partial trace on disk.", len(expected))
	}
	env.AddVerified(uint64(len(pairs)))
}

// shorten keeps long keys readable in findings.
func shorten(key string) string {
	if len(key) <= 48 {
		return key
	}
	return fmt.Sprintf("%s…(%d bytes)", key[:40], len(key))
}
