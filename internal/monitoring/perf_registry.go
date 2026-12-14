package monitoring

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// Registry holds the performance metrics in the order they were registered
// and writes them in the Prometheus text format and as a compact JSON
// document. Metrics are registered when the registry is built and never
// after, so reading it takes no lock.
type Registry struct {
	metrics []registered
	names   map[string]struct{}
}

// MetricDesc describes one registered metric family: what a reader of
// /prometheus may see under its name. Label is nil for a metric without
// labels.
type MetricDesc struct {
	Name  string
	Help  string
	Type  string // "counter" or "histogram"
	Label *LabelSet
}

type registered struct {
	desc MetricDesc
	// exactly one of these is set
	counter      *Counter
	counterVec   *CounterVec
	histogram    *Histogram
	histogramVec *HistogramVec
}

// sparseFrom is the label-set size from which a counter family writes only
// the series that have counted something. Small families (outcomes, kinds)
// always write every series, so a rate() over them never starts from a
// missing sample; the frame-type family would otherwise add a few hundred
// zero lines to every scrape.
const sparseFrom = 9

var (
	metricNameRE = regexp.MustCompile(`^conduit_[a-z0-9_]+$`)
	labelTokenRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{names: map[string]struct{}{}} }

// register checks a family before adding it. A bad name, a duplicate or a
// label outside the plain lower-case token form is a programming error and
// panics when the registry is built (at start, and in every test).
func (r *Registry) register(m registered) {
	d := m.desc
	if !metricNameRE.MatchString(d.Name) {
		panic(fmt.Sprintf("monitoring: metric name %q is not conduit_[a-z0-9_]+", d.Name))
	}
	if _, dup := r.names[d.Name]; dup {
		panic(fmt.Sprintf("monitoring: metric %q registered twice", d.Name))
	}
	if d.Help == "" {
		panic(fmt.Sprintf("monitoring: metric %q has no help text", d.Name))
	}
	if l := d.Label; l != nil {
		if !labelTokenRE.MatchString(l.Key) || l.Key == "le" || len(l.Values) == 0 {
			panic(fmt.Sprintf("monitoring: metric %q has a bad label key %q", d.Name, l.Key))
		}
		seen := map[string]struct{}{}
		for _, v := range l.Values {
			if _, dup := seen[v]; dup || !labelTokenRE.MatchString(v) {
				panic(fmt.Sprintf("monitoring: metric %q has a bad or repeated label value %q", d.Name, v))
			}
			seen[v] = struct{}{}
		}
	}
	r.names[d.Name] = struct{}{}
	r.metrics = append(r.metrics, m)
}

func copyLabel(l LabelSet) *LabelSet {
	return &LabelSet{Key: l.Key, Values: append([]string(nil), l.Values...)}
}

// NewCounter registers a counter without labels.
func (r *Registry) NewCounter(name, help string) *Counter {
	c := &Counter{}
	r.register(registered{desc: MetricDesc{Name: name, Help: help, Type: "counter"}, counter: c})
	return c
}

// NewCounterVec registers a family of counters over label.
func (r *Registry) NewCounterVec(name, help string, label LabelSet) *CounterVec {
	l := copyLabel(label)
	v := &CounterVec{label: *l, counters: make([]Counter, len(l.Values))}
	r.register(registered{desc: MetricDesc{Name: name, Help: help, Type: "counter", Label: l}, counterVec: v})
	return v
}

// NewHistogram registers a histogram without labels.
func (r *Registry) NewHistogram(name, help string, b Buckets) *Histogram {
	if !b.valid() {
		panic(fmt.Sprintf("monitoring: metric %q has no ascending buckets", name))
	}
	h := newHistogram(b)
	r.register(registered{desc: MetricDesc{Name: name, Help: help, Type: "histogram"}, histogram: h})
	return h
}

// NewHistogramVec registers a family of histograms over label.
func (r *Registry) NewHistogramVec(name, help string, b Buckets, label LabelSet) *HistogramVec {
	if !b.valid() {
		panic(fmt.Sprintf("monitoring: metric %q has no ascending buckets", name))
	}
	l := copyLabel(label)
	v := &HistogramVec{label: *l, hists: make([]*Histogram, len(l.Values))}
	for i := range v.hists {
		v.hists[i] = newHistogram(b)
	}
	r.register(registered{desc: MetricDesc{Name: name, Help: help, Type: "histogram", Label: l}, histogramVec: v})
	return v
}

// Descs lists the registered families in registration order.
func (r *Registry) Descs() []MetricDesc {
	out := make([]MetricDesc, len(r.metrics))
	for i, m := range r.metrics {
		out[i] = m.desc
		if m.desc.Label != nil {
			out[i].Label = copyLabel(*m.desc.Label)
		}
	}
	return out
}

// WritePrometheus writes every family in the Prometheus text exposition
// format (version 0.0.4): HELP and TYPE lines, then the samples; a
// histogram as cumulative _bucket{le=...} lines ending in +Inf, _sum and
// _count.
func (r *Registry) WritePrometheus(w io.Writer) error {
	bw := bufio.NewWriter(w)
	for _, m := range r.metrics {
		d := m.desc
		fmt.Fprintf(bw, "# HELP %s %s\n# TYPE %s %s\n", d.Name, d.Help, d.Name, d.Type)
		switch {
		case m.counter != nil:
			fmt.Fprintf(bw, "%s %d\n", d.Name, m.counter.Value())
		case m.counterVec != nil:
			sparse := len(d.Label.Values) >= sparseFrom
			for i, v := range d.Label.Values {
				n := m.counterVec.counters[i].Value()
				if sparse && n == 0 {
					continue
				}
				fmt.Fprintf(bw, "%s{%s=%q} %d\n", d.Name, d.Label.Key, v, n)
			}
		case m.histogram != nil:
			writeHistogram(bw, d.Name, "", m.histogram.Snapshot())
		case m.histogramVec != nil:
			for i, v := range d.Label.Values {
				writeHistogram(bw, d.Name, d.Label.Key+`="`+v+`"`, m.histogramVec.hists[i].Snapshot())
			}
		}
	}
	return bw.Flush()
}

func writeHistogram(w io.Writer, name, label string, s HistogramSnapshot) {
	sep := ""
	if label != "" {
		sep = ","
	}
	for i, b := range s.Bounds {
		fmt.Fprintf(w, "%s_bucket{%s%sle=%q} %d\n", name, label, sep, formatFloat(b), s.Cumulative[i])
	}
	fmt.Fprintf(w, "%s_bucket{%s%sle=\"+Inf\"} %d\n", name, label, sep, s.Count)
	if label != "" {
		label = "{" + label + "}"
	}
	fmt.Fprintf(w, "%s_sum%s %s\n", name, label, formatFloat(s.Sum))
	fmt.Fprintf(w, "%s_count%s %d\n", name, label, s.Count)
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// HistogramSummary is a histogram in the compact JSON form: no buckets.
// Count, Sum, Mean and Max are exact; the three quantiles are estimates
// (HistogramSnapshot.Quantile), no finer than the bucket they fall in. All
// are in the exposed unit.
type HistogramSummary struct {
	Count uint64  `json:"count"`
	Sum   float64 `json:"sum"`
	Mean  float64 `json:"mean"`
	Max   float64 `json:"max"`
	P50   float64 `json:"p50"`
	P95   float64 `json:"p95"`
	P99   float64 `json:"p99"`
}

func summarize(s HistogramSnapshot) HistogramSummary {
	return HistogramSummary{Count: s.Count, Sum: roundSig(s.Sum),
		Mean: roundSig(s.Mean()), Max: roundSig(s.Max),
		P50: roundSig(s.Quantile(0.5)), P95: roundSig(s.Quantile(0.95)), P99: roundSig(s.Quantile(0.99))}
}

// roundSig keeps six significant digits, enough for any of the above.
func roundSig(f float64) float64 {
	out, err := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 6, 64), 64)
	if err != nil {
		return f
	}
	return out
}

// Snapshot returns the compact JSON form, keyed by metric name without the
// conduit_ prefix: a counter is a number, a histogram a HistogramSummary,
// a family an object keyed by label value. Counters at zero and empty
// histograms are left out, so an idle gateway answers with an empty
// object.
func (r *Registry) Snapshot() map[string]interface{} {
	out := map[string]interface{}{}
	for _, m := range r.metrics {
		key := m.desc.Name[len("conduit_"):]
		switch {
		case m.counter != nil:
			if n := m.counter.Value(); n > 0 {
				out[key] = n
			}
		case m.counterVec != nil:
			fam := map[string]uint64{}
			for i, v := range m.desc.Label.Values {
				if n := m.counterVec.counters[i].Value(); n > 0 {
					fam[v] = n
				}
			}
			if len(fam) > 0 {
				out[key] = fam
			}
		case m.histogram != nil:
			if s := m.histogram.Snapshot(); s.Count > 0 {
				out[key] = summarize(s)
			}
		case m.histogramVec != nil:
			fam := map[string]HistogramSummary{}
			for i, v := range m.desc.Label.Values {
				if s := m.histogramVec.hists[i].Snapshot(); s.Count > 0 {
					fam[v] = summarize(s)
				}
			}
			if len(fam) > 0 {
				out[key] = fam
			}
		}
	}
	return out
}
