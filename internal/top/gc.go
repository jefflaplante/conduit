package top

import (
	"math"
	"runtime/metrics"
	"time"
)

type gcMark struct {
	at     time.Time
	cycles uint64
	rate   float64
}

// gcLocked reads the Go runtime's own figures. runtime/metrics does not
// stop the world, unlike ReadMemStats.
func (c *Collector) gcLocked(p *Process, now time.Time) {
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/sched/goroutines:goroutines"},
		{Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/sched/pauses/total/gc:seconds"},
	}
	metrics.Read(samples)
	num := func(i int) uint64 {
		if samples[i].Value.Kind() == metrics.KindUint64 {
			return samples[i].Value.Uint64()
		}
		return 0
	}
	p.HeapBytes = num(0)
	p.HeapSysBytes = num(1) - min(num(2), num(1))
	p.Goroutines = int(num(3))
	if samples[5].Value.Kind() == metrics.KindFloat64Histogram {
		p.GCPauseSeconds = histQuantile(samples[5].Value.Float64Histogram(), 0.95)
	}
	cycles := num(4)
	switch m := &c.gc; {
	case m.at.IsZero():
		up := now.Sub(c.started).Minutes()
		*m = gcMark{at: now, cycles: cycles}
		if up > 1 {
			m.rate = float64(cycles) / up
		}
	case now.Sub(m.at) >= time.Minute:
		*m = gcMark{at: now, cycles: cycles, rate: float64(cycles-m.cycles) / now.Sub(m.at).Minutes()}
	}
	p.GCPerMinute = c.gc.rate
}

// histQuantile is the upper edge of the bucket that holds quantile q.
func histQuantile(h *metrics.Float64Histogram, q float64) float64 {
	var total uint64
	for _, n := range h.Counts {
		total += n
	}
	if total == 0 {
		return 0
	}
	want, sum := uint64(math.Ceil(q*float64(total))), uint64(0)
	for i, n := range h.Counts {
		if sum += n; sum >= want {
			if v := h.Buckets[i+1]; !math.IsInf(v, 0) {
				return v
			}
			return h.Buckets[i]
		}
	}
	return 0
}
