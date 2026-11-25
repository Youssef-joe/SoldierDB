package stress

import (
	"math"
	"math/rand/v2"
	"sort"
	"testing"
)

func referencePercentile(sorted []uint64, q float64) uint64 {
	rank := int(math.Ceil(q * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	return sorted[rank-1]
}

func TestHistogramPercentilesMatchSortedReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	hist := NewHistogram()
	var samples []uint64
	for range 200_000 {
		// Log-normal around 20 µs with a long tail, like real latencies.
		value := uint64(math.Exp(rng.NormFloat64()*1.5 + math.Log(20_000)))
		samples = append(samples, value)
		hist.Record(int64(value))
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })

	for _, q := range []float64{0.5, 0.9, 0.99, 0.999} {
		want := float64(referencePercentile(samples, q))
		got := float64(hist.Percentile(q))
		if relative := math.Abs(got-want) / want; relative > 0.02 {
			t.Errorf("p%v = %v, reference %v, relative error %.4f", q*100, got, want, relative)
		}
	}
	if hist.Max() != samples[len(samples)-1] {
		t.Errorf("max = %d, want %d", hist.Max(), samples[len(samples)-1])
	}
	if hist.Min() != samples[0] {
		t.Errorf("min = %d, want %d", hist.Min(), samples[0])
	}
	if hist.Count() != uint64(len(samples)) {
		t.Errorf("count = %d, want %d", hist.Count(), len(samples))
	}
}

func TestHistogramSmallValuesAreExact(t *testing.T) {
	hist := NewHistogram()
	for value := int64(1); value <= 100; value++ {
		hist.Record(value)
	}
	if got := hist.Percentile(0.5); got != 50 {
		t.Errorf("p50 = %d, want 50", got)
	}
	if got := hist.Percentile(1); got != 100 {
		t.Errorf("p100 = %d, want 100", got)
	}
}

func TestHistogramClampsOutOfRangeValues(t *testing.T) {
	hist := NewHistogram()
	hist.Record(-5)
	hist.Record(int64(2 * histMaxValue))
	if hist.Min() != 0 || hist.Max() != histMaxValue {
		t.Errorf("min/max = %d/%d, want 0/%d", hist.Min(), hist.Max(), histMaxValue)
	}
}

func TestHistogramMergeEqualsCombinedRecording(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	left, right, combined := NewHistogram(), NewHistogram(), NewHistogram()
	for index := range 10_000 {
		value := int64(rng.IntN(5_000_000) + 100)
		combined.Record(value)
		if index%3 == 0 {
			left.Record(value)
		} else {
			right.Record(value)
		}
	}
	left.Merge(right)
	for _, q := range []float64{0.1, 0.5, 0.99, 1} {
		if left.Percentile(q) != combined.Percentile(q) {
			t.Errorf("merged p%v = %d, combined %d", q*100, left.Percentile(q), combined.Percentile(q))
		}
	}
	if left.Count() != combined.Count() || left.Max() != combined.Max() || left.Min() != combined.Min() {
		t.Errorf("merged count/min/max differ from combined")
	}
	if math.Abs(left.Mean()-combined.Mean()) > 1e-6*combined.Mean() {
		t.Errorf("merged mean %v, combined %v", left.Mean(), combined.Mean())
	}
}

func TestHistogramEmpty(t *testing.T) {
	hist := NewHistogram()
	if hist.Count() != 0 || hist.Percentile(0.99) != 0 || hist.Mean() != 0 || hist.Max() != 0 {
		t.Errorf("empty histogram reports non-zero values")
	}
	other := NewHistogram()
	other.Record(1234)
	hist.Merge(NewHistogram())
	hist.Merge(nil)
	if hist.Count() != 0 {
		t.Errorf("merging empty histograms changed the count")
	}
	hist.Merge(other)
	if hist.Min() != 1234 || hist.Max() != 1234 {
		t.Errorf("merge into empty: min/max = %d/%d", hist.Min(), hist.Max())
	}
}

func TestHistogramBucketsAreContiguous(t *testing.T) {
	for index := 1; index < histBucketCount; index++ {
		prevLow, prevWidth := histBucketBounds(index - 1)
		low, _ := histBucketBounds(index)
		if prevLow+prevWidth != low {
			t.Fatalf("bucket %d starts at %d, previous ends at %d", index, low, prevLow+prevWidth)
		}
		if histIndex(low) != index {
			t.Fatalf("histIndex(%d) = %d, want %d", low, histIndex(low), index)
		}
	}
}
