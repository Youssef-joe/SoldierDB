package stress

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

const testCrashKeys = 5

// writeCrashState builds a database the way the crash child would leave it,
// with version per key overridable to simulate a torn transaction.
func writeCrashState(t *testing.T, version uint64, override map[string]uint64, skip string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "crash.db")
	database, err := db.OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	keys := []string{crashLastCommitKey}
	for index := range testCrashKeys {
		keys = append(keys, string(crashKey(index)))
	}
	err = database.Update(func(tx *db.Tx) error {
		for _, key := range keys {
			if key == skip {
				continue
			}
			keyVersion := version
			if replacement, ok := override[key]; ok {
				keyVersion = replacement
			}
			if err := tx.Set([]byte(key), EncodeValue([]byte(key), keyVersion, crashValuePadding)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVerifyCrashStateAcceptsAcknowledgedAndInFlightCommits(t *testing.T) {
	path := writeCrashState(t, 5, nil, "")
	for _, lastAck := range []uint64{5, 4} {
		check, err := verifyCrashState(path, testCrashKeys, lastAck)
		if err != nil {
			t.Fatal(err)
		}
		if check.committed != 5 || len(check.problems) != 0 {
			t.Fatalf("lastAck %d: committed %d, problems %v", lastAck, check.committed, check.problems)
		}
	}
}

func TestVerifyCrashStateDetectsLostAcknowledgedCommit(t *testing.T) {
	path := writeCrashState(t, 5, nil, "")
	check, err := verifyCrashState(path, testCrashKeys, 7)
	if err != nil {
		t.Fatal(err)
	}
	if !containsProblem(check.problems, "lost acknowledged data") {
		t.Fatalf("problems %v, want a lost-data report", check.problems)
	}
}

func TestVerifyCrashStateDetectsCommitBeyondInFlight(t *testing.T) {
	path := writeCrashState(t, 9, nil, "")
	check, err := verifyCrashState(path, testCrashKeys, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(check.problems) == 0 {
		t.Fatal("transaction 9 with only 5 acknowledged was accepted")
	}
}

func TestVerifyCrashStateDetectsTornTransaction(t *testing.T) {
	path := writeCrashState(t, 5, map[string]uint64{"k002": 4}, "")
	check, err := verifyCrashState(path, testCrashKeys, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !containsProblem(check.problems, "torn transaction") {
		t.Fatalf("problems %v, want a torn-transaction report", check.problems)
	}
	if check.committed != 4 {
		t.Fatalf("committed = %d, want the conservative 4", check.committed)
	}
}

func TestVerifyCrashStateDetectsMissingKey(t *testing.T) {
	path := writeCrashState(t, 5, nil, "k003")
	check, err := verifyCrashState(path, testCrashKeys, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(check.problems) == 0 {
		t.Fatal("a missing key went unnoticed")
	}
}

func TestVerifyCrashStateAcceptsEmptyFileBeforeFirstCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "never-written.db")
	check, err := verifyCrashState(path, testCrashKeys, 0)
	if err != nil {
		t.Fatal(err)
	}
	if check.committed != 0 || len(check.problems) != 0 {
		t.Fatalf("committed %d, problems %v", check.committed, check.problems)
	}
}

func containsProblem(problems []string, fragment string) bool {
	for _, problem := range problems {
		if strings.Contains(problem, fragment) {
			return true
		}
	}
	return false
}
