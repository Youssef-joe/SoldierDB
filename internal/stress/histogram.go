package stress

import (
	"math"
	"math/bits"
)

// The histogram is log-linear in the style of HdrHistogram: every power of two
// is split into histSubBuckets equal slots. A recorded value therefore lands in
// a slot whose width is at most 1/64 of its own magnitude, so reporting the
// slot midpoint is within about 0.8% of the true value. Values below
// 2*histSubBuckets nanoseconds are stored exactly.
const (
	histSubBits    = 6
	histSubBuckets = 1 << histSubBits
	// histMaxValue caps recorded latencies at 60 s; anything slower is a hang
	// that the watchdog reports separately.
	histMaxValue = uint64(60e9)
)

var histBucketCount = histIndex(histMaxValue) + 1

// Histogram records latencies in nanoseconds. It is not safe for concurrent
// use: each worker owns one and the harness merges them after the workers
// have stopped, which keeps locks off the hot path.
type Histogram struct {
	counts []uint64
	total  uint64
	sum    float64
	min    uint64
	max    uint64
}

// NewHistogram returns an empty histogram.
func NewHistogram() *Histogram {
	return &Histogram{counts: make([]uint64, histBucketCount)}
}

func histIndex(value uint64) int {
	if value < 2*histSubBuckets {
		return int(value)
	}
	msb := bits.Len64(value) - 1
	shift := msb - histSubBits
	mantissa := value >> uint(shift)
	return shift*histSubBuckets + int(mantissa)
}

// histBucketBounds returns the smallest value and the width of bucket index.
func histBucketBounds(index int) (low, width uint64) {
	if index < 2*histSubBuckets {
		return uint64(index), 1
	}
	shift := index/histSubBuckets - 1
	mantissa := uint64(histSubBuckets + index%histSubBuckets)
	return mantissa << uint(shift), 1 << uint(shift)
}

// Record adds one latency observation in nanoseconds.
func (hist *Histogram) Record(nanos int64) {
	value := uint64(0)
	if nanos > 0 {
		value = uint64(nanos)
	}
	if value > histMaxValue {
		value = histMaxValue
	}
	hist.counts[histIndex(value)]++
	if hist.total == 0 || value < hist.min {
		hist.min = value
	}
	if value > hist.max {
		hist.max = value
	}
	hist.total++
	hist.sum += float64(value)
}

// Merge adds every observation of other into hist.
func (hist *Histogram) Merge(other *Histogram) {
	if other == nil || other.total == 0 {
		return
	}
	for index, count := range other.counts {
		hist.counts[index] += count
	}
	if hist.total == 0 || other.min < hist.min {
		hist.min = other.min
	}
	if other.max > hist.max {
		hist.max = other.max
	}
	hist.total += other.total
	hist.sum += other.sum
}

// Count returns the number of observations.
func (hist *Histogram) Count() uint64 { return hist.total }

// Max returns the largest observation, or 0 when empty.
func (hist *Histogram) Max() uint64 { return hist.max }

// Min returns the smallest observation, or 0 when empty.
func (hist *Histogram) Min() uint64 { return hist.min }

// Mean returns the average observation, or 0 when empty.
func (hist *Histogram) Mean() float64 {
	if hist.total == 0 {
		return 0
	}
	return hist.sum / float64(hist.total)
}

// Percentile returns the value at quantile (0..1), or 0 when empty. The
// answer is the midpoint of the bucket holding that rank, clamped to the exact
// minimum and maximum so p0 and p100 are exact.
func (hist *Histogram) Percentile(quantile float64) uint64 {
	if hist.total == 0 {
		return 0
	}
	rank := uint64(math.Ceil(quantile * float64(hist.total)))
	if rank < 1 {
		rank = 1
	}
	var seen uint64
	for index, count := range hist.counts {
		seen += count
		if seen < rank {
			continue
		}
		low, width := histBucketBounds(index)
		value := low + width/2
		if value < hist.min {
			value = hist.min
		}
		if value > hist.max {
			value = hist.max
		}
		return value
	}
	return hist.max
}
