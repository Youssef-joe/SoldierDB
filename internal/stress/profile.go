package stress

import (
	"fmt"
	"time"
)

// Profile sets how long and how large a run is. Sizes stay in the tens of
// thousands of keys so a run fits comfortably in a laptop's memory.
type Profile struct {
	Name string
	// Duration is the measured phase of each timed scenario.
	Duration time.Duration

	KVWriters       int
	KVReaders       int
	KVKeysPerWriter int

	BankAccounts int
	BankWriters  int
	BankReaders  int

	ChurnKeyPool int
	ChurnReaders int

	// CrashCycles is the number of kill/recover cycles; 0 means keep cycling
	// until Duration has passed.
	CrashCycles   int
	CrashMinDelay time.Duration
	CrashMaxDelay time.Duration
	CrashKeys     int

	SQLWorkers int
	SQLRowCap  int

	ScalingKeys    int
	ScalingReaders []int
	ScalingPhase   time.Duration

	CommitPhase   time.Duration
	CommitKeyPool int
}

// ProfileByName returns one of the built-in profiles. soakDuration is used by
// the soak profile only.
func ProfileByName(name string, soakDuration time.Duration) (Profile, error) {
	switch name {
	case "quick":
		return quickProfile(), nil
	case "standard":
		return standardProfile(), nil
	case "soak":
		return soakProfile(soakDuration), nil
	default:
		return Profile{}, fmt.Errorf("unknown profile %q (want quick, standard or soak)", name)
	}
}

// quickProfile is a smoke run of roughly 30 to 45 seconds.
func quickProfile() Profile {
	return Profile{
		Name:            "quick",
		Duration:        4 * time.Second,
		KVWriters:       4,
		KVReaders:       8,
		KVKeysPerWriter: 1500,
		BankAccounts:    200,
		BankWriters:     4,
		BankReaders:     6,
		ChurnKeyPool:    600,
		ChurnReaders:    3,
		CrashCycles:     10,
		CrashMinDelay:   50 * time.Millisecond,
		CrashMaxDelay:   600 * time.Millisecond,
		CrashKeys:       48,
		SQLWorkers:      4,
		SQLRowCap:       800,
		ScalingKeys:     5000,
		ScalingReaders:  []int{1, 2, 4, 8, 16},
		ScalingPhase:    500 * time.Millisecond,
		CommitPhase:     600 * time.Millisecond,
		CommitKeyPool:   5000,
	}
}

// standardProfile takes roughly four to six minutes.
func standardProfile() Profile {
	profile := quickProfile()
	profile.Name = "standard"
	profile.Duration = 30 * time.Second
	profile.KVKeysPerWriter = 5000
	profile.BankAccounts = 1000
	profile.ChurnKeyPool = 2000
	profile.CrashCycles = 40
	profile.CrashMinDelay = 100 * time.Millisecond
	profile.CrashMaxDelay = 2500 * time.Millisecond
	profile.CrashKeys = 64
	profile.SQLRowCap = 3000
	profile.ScalingKeys = 20000
	profile.ScalingPhase = 3500 * time.Millisecond
	profile.CommitPhase = 4 * time.Second
	profile.CommitKeyPool = 20000
	return profile
}

// soakProfile is the standard profile with every scenario stretched to
// duration. Multi-phase scenarios split it between their phases.
func soakProfile(duration time.Duration) Profile {
	if duration <= 0 {
		duration = 10 * time.Minute
	}
	profile := standardProfile()
	profile.Name = "soak"
	profile.Duration = duration
	profile.CrashCycles = 0
	phases := time.Duration(2 * len(profile.ScalingReaders))
	profile.ScalingPhase = duration / phases
	profile.CommitPhase = duration / 6
	return profile
}

// WithDuration returns the profile with every timed scenario set to duration,
// for a -duration flag given together with a non-soak profile.
func (p Profile) WithDuration(duration time.Duration) Profile {
	if p.Name == "soak" {
		return soakProfile(duration)
	}
	p.Duration = duration
	return p
}
