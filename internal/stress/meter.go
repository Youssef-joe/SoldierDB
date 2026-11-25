package stress

import (
	"sync"
	"sync/atomic"
	"time"
)

// Meter collects counts and latencies for a fixed set of operation types.
// Every worker gets its own WorkerMeter, so recording an operation touches
// only memory owned by that worker: two atomic adds and a histogram slot.
type Meter struct {
	ops     []string
	started time.Time

	mu      sync.Mutex
	workers []*WorkerMeter
	// lastTotals and series are only touched by the sampler and Finish.
	lastTotals []uint64
	series     [][]float64
	ended      time.Time
}

// WorkerMeter is the per-goroutine part of a Meter.
type WorkerMeter struct {
	slots []opSlot
}

type opSlot struct {
	// count and errors are atomics so the once-per-second sampler can read
	// them while the worker keeps running.
	count  atomic.Uint64
	errors atomic.Uint64
	hist   *Histogram
}

func newMeter(ops []string) *Meter {
	return &Meter{
		ops:        ops,
		started:    time.Now(),
		lastTotals: make([]uint64, len(ops)),
		series:     make([][]float64, len(ops)),
	}
}

// Worker registers a new worker and returns its meter.
func (m *Meter) Worker() *WorkerMeter {
	worker := &WorkerMeter{slots: make([]opSlot, len(m.ops))}
	for index := range worker.slots {
		worker.slots[index].hist = NewHistogram()
	}
	m.mu.Lock()
	m.workers = append(m.workers, worker)
	m.mu.Unlock()
	return worker
}

// Since records one operation of type op that started at start.
func (w *WorkerMeter) Since(op int, start time.Time, failed bool) {
	w.Observe(op, time.Since(start), failed)
}

// Observe records one operation of type op that took elapsed.
func (w *WorkerMeter) Observe(op int, elapsed time.Duration, failed bool) {
	slot := &w.slots[op]
	slot.hist.Record(int64(elapsed))
	slot.count.Add(1)
	if failed {
		slot.errors.Add(1)
	}
}

// totals sums the live counters of all workers per operation type.
func (m *Meter) totals() []uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.totalsLocked()
}

func (m *Meter) totalsLocked() []uint64 {
	sums := make([]uint64, len(m.ops))
	for _, worker := range m.workers {
		for index := range worker.slots {
			sums[index] += worker.slots[index].count.Load()
		}
	}
	return sums
}

// totalOps returns the number of operations recorded so far.
func (m *Meter) totalOps() uint64 {
	var sum uint64
	for _, count := range m.totals() {
		sum += count
	}
	return sum
}

// sample appends the operations completed since the previous sample.
func (m *Meter) sample(interval time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ended.IsZero() {
		return
	}
	current := m.totalsLocked()
	for index := range current {
		delta := float64(current[index]-m.lastTotals[index]) / interval.Seconds()
		m.series[index] = append(m.series[index], delta)
	}
	m.lastTotals = current
}

// finish stops sampling and summarises the meter. Call it only after every
// worker of this meter has returned, because it reads their histograms.
func (m *Meter) finish(prefix string) ([]OpStats, []ThroughputSeries) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ended.IsZero() {
		m.ended = time.Now()
	}
	elapsed := m.ended.Sub(m.started).Seconds()

	var stats []OpStats
	var series []ThroughputSeries
	for index, name := range m.ops {
		merged := NewHistogram()
		var errors uint64
		for _, worker := range m.workers {
			merged.Merge(worker.slots[index].hist)
			errors += worker.slots[index].errors.Load()
		}
		if merged.Count() == 0 {
			continue
		}
		opsPerSec := 0.0
		if elapsed > 0 {
			opsPerSec = float64(merged.Count()) / elapsed
		}
		stats = append(stats, OpStats{
			Op:        prefix + name,
			Count:     merged.Count(),
			Errors:    errors,
			OpsPerSec: opsPerSec,
			MeanNs:    merged.Mean(),
			P50Ns:     merged.Percentile(0.50),
			P90Ns:     merged.Percentile(0.90),
			P99Ns:     merged.Percentile(0.99),
			P999Ns:    merged.Percentile(0.999),
			MaxNs:     merged.Max(),
		})
		if len(m.series[index]) > 0 {
			series = append(series, ThroughputSeries{Op: prefix + name, PerSecond: append([]float64(nil), m.series[index]...)})
		}
	}
	return stats, series
}

// mergedHistogram returns all workers' latencies for op merged. Call it only
// after the workers have returned.
func (m *Meter) mergedHistogram(op int) *Histogram {
	m.mu.Lock()
	defer m.mu.Unlock()
	merged := NewHistogram()
	for _, worker := range m.workers {
		merged.Merge(worker.slots[op].hist)
	}
	return merged
}

// elapsedSeconds returns how long the meter ran, up to finish or now.
func (m *Meter) elapsedSeconds() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := m.ended
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(m.started).Seconds()
}
