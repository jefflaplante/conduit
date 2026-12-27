package prompteval

import (
	"math/rand"
	"sort"
)

// resamples is the number of bootstrap draws behind an interval.
const resamples = 4000

// interval is a difference (second capture minus first) and its 95% range.
type interval struct{ diff, low, high float64 }

// clear reports whether the range excludes no difference at all.
func (i interval) clear() bool { return i.low > 0 || i.high < 0 }

// pair holds one case's measurements with each of two captures.
type pair struct{ a, b []float64 }

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// compare is the mean over cases of (mean b - mean a). The range comes from
// resampling cases and, inside each, trials: the cases are a sample of what
// the owner asks, and one trial is a sample of what the model answers.
// Trials of one case are alike, so treating them as independent would make
// the range too narrow. The draws are seeded: one input, one answer.
func compare(pairs []pair) interval {
	if len(pairs) == 0 {
		return interval{}
	}
	var iv interval
	for _, p := range pairs {
		iv.diff += mean(p.b) - mean(p.a)
	}
	iv.diff /= float64(len(pairs))

	rng := rand.New(rand.NewSource(1))
	draw := func(v []float64) float64 {
		sum := 0.0
		for range v {
			sum += v[rng.Intn(len(v))]
		}
		return sum / float64(len(v))
	}
	diffs := make([]float64, resamples)
	for i := range diffs {
		sum := 0.0
		for range pairs {
			p := pairs[rng.Intn(len(pairs))]
			sum += draw(p.b) - draw(p.a)
		}
		diffs[i] = sum / float64(len(pairs))
	}
	sort.Float64s(diffs)
	iv.low, iv.high = diffs[resamples*25/1000], diffs[resamples*975/1000-1]
	return iv
}

// percentile of unsorted values; 0 for none.
func percentile(v []float64, q float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	i := int(q*float64(len(s)-1) + 0.5)
	return s[i]
}
