package monitoring

import (
	"math"
	"sync/atomic"
	"time"
)

// Performance metrics primitives (docs/performance.md): counters and
// fixed-bucket histograms, alone or as a family over ONE label whose values
// are fixed when the family is made. Recording is a handful of atomic adds
// and takes no lock; nothing here allocates after construction. There is no
// exporter: the registry (perf_registry.go) writes them on /prometheus and
// /metrics, which is the only way they leave the process.

// Counter is a monotonically increasing count. The zero value is ready.
type Counter struct{ n atomic.Uint64 }

// Inc adds one.
func (c *Counter) Inc() { c.n.Add(1) }

// Add adds n; a negative n is ignored (a counter never goes down).
func (c *Counter) Add(n int64) {
	if n > 0 {
		c.n.Add(uint64(n))
	}
}

// Value returns the current count.
func (c *Counter) Value() uint64 { return c.n.Load() }

// Histogram counts observations into fixed buckets. Values are recorded as
// integers in a base unit (nanoseconds for a duration, otherwise bytes or a
// plain count) and divided by scale when written, so a duration histogram is
// exposed in seconds without floating point on the recording path.
type Histogram struct {
	bounds []int64         // upper bounds in the base unit, ascending
	counts []atomic.Uint64 // one per bound, plus the overflow bucket
	sum    atomic.Int64    // of the observed values, base unit
	scale  float64         // base units per exposed unit (1e9 for seconds)
}

func newHistogram(b Buckets) *Histogram {
	return &Histogram{
		bounds: append([]int64(nil), b.bounds...),
		counts: make([]atomic.Uint64, len(b.bounds)+1),
		scale:  b.scale,
	}
}

// Observe records one value in the base unit. Negative values count as 0.
func (h *Histogram) Observe(v int64) {
	if v < 0 {
		v = 0
	}
	i := 0
	for i < len(h.bounds) && v > h.bounds[i] {
		i++
	}
	h.counts[i].Add(1)
	h.sum.Add(v)
}

// ObserveDuration records d (for a histogram made with duration buckets).
func (h *Histogram) ObserveDuration(d time.Duration) { h.Observe(int64(d)) }

// ObserveSince records the time elapsed since start.
func (h *Histogram) ObserveSince(start time.Time) { h.Observe(int64(time.Since(start))) }

// HistogramSnapshot is a point-in-time copy of a Histogram in exposed
// units. Cumulative[i] counts the observations at or below Bounds[i]; Count
// is every observation (the +Inf bucket).
type HistogramSnapshot struct {
	Bounds     []float64
	Cumulative []uint64
	Count      uint64
	Sum        float64
}

// Snapshot copies the histogram. Count is derived from the buckets, so the
// +Inf bucket and the count always agree; a value recorded while the copy
// is taken may be in the buckets and not yet in the sum.
func (h *Histogram) Snapshot() HistogramSnapshot {
	s := HistogramSnapshot{
		Bounds:     make([]float64, len(h.bounds)),
		Cumulative: make([]uint64, len(h.bounds)),
	}
	var run uint64
	for i := range h.bounds {
		run += h.counts[i].Load()
		s.Bounds[i] = float64(h.bounds[i]) / h.scale
		s.Cumulative[i] = run
	}
	s.Count = run + h.counts[len(h.bounds)].Load()
	s.Sum = float64(h.sum.Load()) / h.scale
	return s
}

// Quantile estimates the q-quantile (0 < q <= 1) by linear interpolation
// inside the bucket that holds it, the way Prometheus' histogram_quantile
// does. Observations above the last bound are reported as the last bound.
// It returns 0 for an empty histogram.
func (s HistogramSnapshot) Quantile(q float64) float64 {
	if s.Count == 0 || len(s.Bounds) == 0 {
		return 0
	}
	if q <= 0 {
		q = math.SmallestNonzeroFloat64
	}
	if q > 1 {
		q = 1
	}
	rank := q * float64(s.Count)
	for i, cum := range s.Cumulative {
		if float64(cum) < rank {
			continue
		}
		lower, below := 0.0, uint64(0)
		if i > 0 {
			lower, below = s.Bounds[i-1], s.Cumulative[i-1]
		}
		in := cum - below
		if in == 0 {
			return s.Bounds[i]
		}
		return lower + (s.Bounds[i]-lower)*(rank-float64(below))/float64(in)
	}
	return s.Bounds[len(s.Bounds)-1]
}

// Buckets are a histogram's upper bounds with the unit they are exposed in.
type Buckets struct {
	bounds []int64
	scale  float64
}

// DurationBuckets are bounds for a histogram of durations, exposed in
// seconds. The bounds must be ascending.
func DurationBuckets(bounds ...time.Duration) Buckets {
	b := Buckets{scale: float64(time.Second)}
	for _, d := range bounds {
		b.bounds = append(b.bounds, int64(d))
	}
	return b
}

// CountBuckets are bounds for a histogram of plain numbers (bytes, frames,
// rows). The bounds must be ascending.
func CountBuckets(bounds ...int64) Buckets {
	return Buckets{bounds: append([]int64(nil), bounds...), scale: 1}
}

func (b Buckets) valid() bool {
	if len(b.bounds) == 0 || b.scale <= 0 {
		return false
	}
	for i := 1; i < len(b.bounds); i++ {
		if b.bounds[i] <= b.bounds[i-1] {
			return false
		}
	}
	return true
}

// LabelSet is the one label of a metric family: its key and every value it
// can take. A family is an array indexed by the value's position, so a value
// outside the set cannot be recorded at all.
type LabelSet struct {
	Key    string
	Values []string
}

// Index returns the position of value in the set, or -1.
func (l LabelSet) Index(value string) int {
	for i, v := range l.Values {
		if v == value {
			return i
		}
	}
	return -1
}

// CounterVec is a family of counters over one label.
type CounterVec struct {
	label    LabelSet
	counters []Counter
}

// At returns the counter for the label value at index i. An index outside
// the set returns a counter that is never exposed, so a caller's mistake
// cannot add a series.
func (v *CounterVec) At(i int) *Counter {
	if i < 0 || i >= len(v.counters) {
		return &discardCounter
	}
	return &v.counters[i]
}

// HistogramVec is a family of histograms over one label.
type HistogramVec struct {
	label LabelSet
	hists []*Histogram
}

// At returns the histogram for the label value at index i (see
// CounterVec.At for an index outside the set).
func (v *HistogramVec) At(i int) *Histogram {
	if i < 0 || i >= len(v.hists) {
		return discardHistogram
	}
	return v.hists[i]
}

var (
	discardCounter   Counter
	discardHistogram = newHistogram(CountBuckets(1))
)
