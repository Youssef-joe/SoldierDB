package stress

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

const (
	bankOpTransfer = iota
	bankOpTransferExplicit
	bankOpRejected
	bankOpSumScan
	bankOpSumGets
)

var bankOpNames = []string{"transfer (Update)", "transfer (Begin/Commit)", "rejected transfer", "sum via View+Scan", "sum via Begin(false)+Get"}

const (
	bankInitialBalance = 1000
	bankMaxTransfer    = 500
)

var errInsufficientFunds = errors.New("insufficient funds")

func bankScenario() Scenario {
	return Scenario{
		Name:   "bank-transfer",
		Title:  "Money transfers between accounts",
		Proves: "Readers never see a half-finished transaction: money is never created or lost, even mid-transfer.",
		Description: "A fixed amount of money is spread over many accounts. Writers keep moving random amounts between two accounts, " +
			"each move in a single transaction; some moves would overdraw an account and are cancelled after they have already " +
			"written half of the change. At the same time readers keep adding up every account. If a reader could ever see a " +
			"transaction half-applied, the total would be off.",
		Verified: []string{
			"Every total computed by a reader, inside one read transaction, equals the fixed starting total.",
			"No account balance is ever negative and no account goes missing.",
			"Cancelled transfers leave no trace.",
			"At the end every account holds exactly its starting balance plus all committed transfers, also after reopening the file.",
		},
		Budget: func(profile Profile) time.Duration { return profile.Duration + 5*time.Second },
		Headline: func(result *ScenarioResult) string {
			sums := uint64(0)
			for _, op := range result.Ops {
				if op.Op == bankOpNames[bankOpSumScan] || op.Op == bankOpNames[bankOpSumGets] {
					sums += op.Count
				}
			}
			if violations := result.InvariantViolations(); violations > 0 {
				return fmt.Sprintf("%s balance totals checked, %d differed", formatCount(float64(sums)), violations)
			}
			return fmt.Sprintf("%s balance totals checked, all exact", formatCount(float64(sums)))
		},
		Run: runBank,
	}
}

func bankKey(account int) []byte { return []byte(fmt.Sprintf("acct/%05d", account)) }

func encodeBalance(balance int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(balance))
}

func decodeBalance(value []byte) (int64, error) {
	if len(value) != 8 {
		return 0, fmt.Errorf("balance is %d bytes, want 8", len(value))
	}
	return int64(binary.BigEndian.Uint64(value)), nil
}

// bankLedger records the net change per account of the transfers one writer
// committed. Summed over writers it gives the exact final balances.
type bankLedger struct {
	delta []int64
}

func runBank(env *Env) error {
	profile := env.Profile
	path := env.Path("bank.db")
	options := db.Options{NoSync: true}
	database, err := db.OpenWithOptions(path, options)
	if err != nil {
		return err
	}
	accounts := profile.BankAccounts
	total := int64(accounts) * bankInitialBalance
	err = database.Update(func(tx *db.Tx) error {
		for account := range accounts {
			if err := tx.Set(bankKey(account), encodeBalance(bankInitialBalance)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("creating accounts: %w", err)
	}
	env.Configure(
		ConfigItem{"Accounts", strconv.Itoa(accounts)},
		ConfigItem{"Total balance", strconv.FormatInt(total, 10)},
		ConfigItem{"Writers", strconv.Itoa(profile.BankWriters)},
		ConfigItem{"Readers", strconv.Itoa(profile.BankReaders)},
		ConfigItem{"Durability", syncLabel(false) + "; atomicity does not depend on fsync, durability is covered by crash-recovery"},
		ConfigItem{"Duration", formatDuration(profile.Duration)},
	)

	meter := env.NewMeter(bankOpNames...)
	ledgers := make([]*bankLedger, profile.BankWriters)
	var workers []Worker
	for writer := range profile.BankWriters {
		ledgers[writer] = &bankLedger{delta: make([]int64, accounts)}
		ledger := ledgers[writer]
		rng := env.RNG(uint64(writer))
		workers = append(workers, func(ctx context.Context) {
			bankWriter(ctx, env, database, ledger, accounts, rng, meter.Worker())
		})
	}
	for reader := range profile.BankReaders {
		rng := env.RNG(uint64(1000 + reader))
		workers = append(workers, func(ctx context.Context) {
			bankReader(ctx, env, database, accounts, total, rng, meter.Worker())
		})
	}
	env.Phase(profile.Duration, workers...)
	env.FinishMeter(meter, "", true)

	expected := bankExpected(ledgers, accounts)
	if env.Panicked() {
		closeWithin(database, 5*time.Second)
		verifyOnDisk(env, path, expected)
		return nil
	}
	pairs, ok := readAll(env, database, "at the end of the run")
	if ok {
		compareContent(env, "all transfers", pairs, expected)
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

func bankExpected(ledgers []*bankLedger, accounts int) []kv.Pair {
	expected := make([]kv.Pair, accounts)
	for account := range accounts {
		balance := int64(bankInitialBalance)
		for _, ledger := range ledgers {
			balance += ledger.delta[account]
		}
		expected[account] = kv.Pair{Key: string(bankKey(account)), Value: encodeBalance(balance)}
	}
	return expected
}

// bankTransfer moves amount from one account to another inside tx. It writes
// the debit before checking the balance, so a rejected transfer has a
// buffered write that the rollback must discard.
func bankTransfer(tx *db.Tx, from, to int, amount int64) error {
	fromValue, err := tx.Get(bankKey(from))
	if err != nil {
		return err
	}
	toValue, err := tx.Get(bankKey(to))
	if err != nil {
		return err
	}
	fromBalance, err := decodeBalance(fromValue)
	if err != nil {
		return err
	}
	toBalance, err := decodeBalance(toValue)
	if err != nil {
		return err
	}
	if err := tx.Set(bankKey(from), encodeBalance(fromBalance-amount)); err != nil {
		return err
	}
	if fromBalance < amount {
		return errInsufficientFunds
	}
	return tx.Set(bankKey(to), encodeBalance(toBalance+amount))
}

func bankWriter(ctx context.Context, env *Env, database *db.DB, ledger *bankLedger, accounts int, rng *rand.Rand, meter *WorkerMeter) {
	for ctx.Err() == nil {
		from := rng.IntN(accounts)
		to := rng.IntN(accounts - 1)
		if to >= from {
			to++
		}
		amount := int64(1 + rng.IntN(bankMaxTransfer))
		overdraw := rng.IntN(10) == 0
		if overdraw {
			// Far more than any account can hold, so the transfer is always
			// rejected after the debit was buffered.
			amount = int64(accounts) * bankInitialBalance * 2
		}
		explicit := rng.IntN(5) < 2

		op := bankOpTransfer
		if explicit {
			op = bankOpTransferExplicit
		}
		if overdraw {
			op = bankOpRejected
		}
		start := time.Now()
		var err error
		if explicit {
			err = bankTransferExplicit(database, from, to, amount)
		} else {
			err = database.Update(func(tx *db.Tx) error { return bankTransfer(tx, from, to, amount) })
		}
		// A rejection for lack of funds is a normal business outcome: random
		// transfers can exceed the source balance even when not forced to.
		rejected := errors.Is(err, errInsufficientFunds)
		meter.Since(op, start, err != nil && !rejected)

		switch {
		case rejected:
		case overdraw:
			env.Unexpected("A transfer that had to be rejected was not.", fmt.Errorf("overdraw transfer returned %v", err))
			return
		case err != nil:
			env.Unexpected("A transfer failed.", err)
			return
		default:
			ledger.delta[from] -= amount
			ledger.delta[to] += amount
		}
	}
}

// bankTransferExplicit runs a transfer through Begin/Commit instead of
// Update. The deferred Rollback is a no-op after Commit, and it releases the
// lock if the transfer fails or panics.
func bankTransferExplicit(database *db.DB, from, to int, amount int64) error {
	tx, err := database.Begin(true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := bankTransfer(tx, from, to, amount); err != nil {
		return err
	}
	return tx.Commit()
}

type bankTotals struct {
	sum      int64
	count    int
	negative []string
	bad      error
}

func (totals *bankTotals) add(key, value []byte) {
	balance, err := decodeBalance(value)
	if err != nil {
		if totals.bad == nil {
			totals.bad = fmt.Errorf("%q: %w", key, err)
		}
		return
	}
	totals.sum += balance
	totals.count++
	if balance < 0 && len(totals.negative) < 3 {
		totals.negative = append(totals.negative, fmt.Sprintf("%s=%d", key, balance))
	}
}

func bankReader(ctx context.Context, env *Env, database *db.DB, accounts int, total int64, rng *rand.Rand, meter *WorkerMeter) {
	prefixStart, prefixEnd := []byte("acct/"), []byte("acct0")
	var verified uint64
	defer func() { env.AddVerified(verified) }()
	for ctx.Err() == nil {
		totals := &bankTotals{}
		var err error
		op := bankOpSumScan
		how := "View+Scan"
		start := time.Now()
		if rng.IntN(2) == 0 {
			err = database.View(func(tx *db.Tx) error {
				return tx.Scan(prefixStart, prefixEnd, func(key, value []byte) bool {
					totals.add(key, value)
					return true
				})
			})
		} else {
			op = bankOpSumGets
			how = "Begin(false)+Get"
			err = bankSumExplicit(database, accounts, totals)
		}
		meter.Since(op, start, err != nil)
		if err != nil {
			env.Unexpected("Reading all balances failed.", err)
			return
		}
		verified += uint64(totals.count)
		bankCheckTotals(env, totals, accounts, total, how)
	}
}

// bankSumExplicit reads every account with point lookups inside one explicit
// read-only transaction.
func bankSumExplicit(database *db.DB, accounts int, totals *bankTotals) error {
	tx, err := database.Begin(false)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for account := range accounts {
		key := bankKey(account)
		value, err := tx.Get(key)
		if err != nil {
			return fmt.Errorf("Get(%q): %w", key, err)
		}
		totals.add(key, value)
	}
	return nil
}

func bankCheckTotals(env *Env, totals *bankTotals, accounts int, total int64, how string) {
	if totals.bad != nil {
		env.Violation("A reader found a damaged account balance.", "%s: %v", how, totals.bad)
	}
	if totals.count != accounts {
		env.Violation("A reader did not find every account.", "%s saw %d accounts, want %d", how, totals.count, accounts)
	}
	if totals.sum != total && totals.bad == nil && totals.count == accounts {
		env.Violation("A reader's total over all accounts differed from the fixed total, which means it observed a partly applied transfer.",
			"%s summed %d, want %d (difference %+d)", how, totals.sum, total, totals.sum-total)
	}
	if len(totals.negative) > 0 {
		env.Violation("A reader saw a negative account balance.", "%s: %v", how, totals.negative)
	}
}
