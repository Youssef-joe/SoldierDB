package db

import (
	"errors"
	"fmt"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/pager"
)

// maxProblems bounds the output of Check for a badly damaged file.
const maxProblems = 100

// Check verifies the structure of the database file and returns a description
// of every problem it finds, up to a limit. A sound database gives an empty
// list. Pages are read from the file and not from the cache. Writers wait until
// the check is done; readers do not.
func (db *DB) Check() ([]string, error) {
	db.writer.Lock()
	defer db.writer.Unlock()
	if db.closed.Load() {
		return nil, ErrClosed
	}
	return db.check(), nil
}

func (db *DB) check() []string {
	var problems []string
	report := func(problem string) {
		if len(problems) < maxProblems {
			problems = append(problems, problem)
		}
	}
	pages := db.pager.PageCount()
	used := make(map[uint64]bool)
	use := func(pageNo uint64) error {
		if pageNo < 2 || pageNo >= pages {
			return fmt.Errorf("page number out of range (page count %d)", pages)
		}
		if used[pageNo] {
			return errors.New("page is used more than once")
		}
		used[pageNo] = true
		return nil
	}
	for _, pageNo := range db.pager.FreePages() {
		if err := use(pageNo); err != nil {
			report(fmt.Sprintf("free list: page %d: %v", pageNo, err))
		}
	}
	checker := btree.Checker{Read: db.pager.ReadStored, Use: use, Report: report}
	checker.Check(db.pager.Root())

	// Only meaningful for a sound tree: below a damaged page everything would
	// look lost.
	if len(problems) == 0 {
		for pageNo := uint64(2); pageNo < pages; pageNo++ {
			if !used[pageNo] {
				report(fmt.Sprintf("page %d: neither in the tree nor in the free list", pageNo))
			}
		}
	}
	return problems
}

// VacuumResult describes what Vacuum achieved.
type VacuumResult struct {
	PagesBefore uint64
	PagesAfter  uint64
}

// Reclaimed returns the number of bytes given back to the file system.
func (r VacuumResult) Reclaimed() int64 {
	return (int64(r.PagesBefore) - int64(r.PagesAfter)) * pager.PageSize
}

// Vacuum makes the file as small as its contents allow. It moves pages from the
// end of the file into free pages near the start and cuts off the tail.
//
// The usual alternative, writing a compact copy and renaming it over the
// original, needs room for a second copy, and the exclusive lock would have to
// move to the new file without a gap. Moving pages works inside the ordinary
// commit protocol: every round is a normal transaction, so a crash at any point
// leaves a complete database.
//
// Pages that an open snapshot still uses cannot be reused, so Vacuum achieves
// less while there are long-running readers.
func (db *DB) Vacuum() (result VacuumResult, err error) {
	db.writer.Lock()
	defer db.writer.Unlock()
	defer catch(&err)
	if db.closed.Load() {
		return result, ErrClosed
	}
	if err := db.checkpoint(); err != nil {
		return result, err
	}
	p := db.pager
	result.PagesBefore = p.PageCount()
	result.PagesAfter = result.PagesBefore

	// Moving a page also rewrites the path to it, which can take free pages past
	// the target. The next round moves those, so the size settles quickly. Stop
	// after two rounds without progress.
	best := result.PagesBefore
	for idle := 0; idle < 2; {
		moved, err := db.vacuumRound()
		if err != nil {
			return result, fmt.Errorf("db: vacuum: %w", err)
		}
		result.PagesAfter = p.PageCount()
		if result.PagesAfter < best {
			best, idle = result.PagesAfter, 0
		} else {
			idle++
		}
		if moved == 0 && idle > 0 {
			break
		}
	}
	return result, nil
}

func (db *DB) vacuumRound() (moved int, err error) {
	p := db.pager
	if err := p.Begin(); err != nil {
		return 0, err
	}
	defer p.Abort()
	target := p.PageCount() - uint64(len(p.FreePages()))
	if p.FreeCount() > 0 {
		tree := db.writeTree()
		moved = tree.Relocate(func(pageNo uint64) bool { return pageNo >= target })
		p.SetRoot(tree.Root())
	}
	return moved, p.CommitShrink()
}
