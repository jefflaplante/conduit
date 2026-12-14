package monitoring

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHistogram_BucketsSumAndCount(t *testing.T) {
	h := newHistogram(CountBuckets(1, 5, 10))
	for _, v := range []int64{0, 1, 2, 5, 6, 10, 11, 100, -3} {
		h.Observe(v)
	}
	s := h.Snapshot()
	// le=1: 0, 1 and the negative value (counted as 0); le=5: +2, 5;
	// le=10: +6, 10; above: 11, 100.
	want := []uint64{3, 5, 7}
	for i, w := range want {
		if s.Cumulative[i] != w {
			t.Errorf("cumulative[%d] = %d, want %d (%v)", i, s.Cumulative[i], w, s.Cumulative)
		}
	}
	if s.Count != 9 {
		t.Errorf("count = %d, want 9", s.Count)
	}
	if s.Sum != 135 {
		t.Errorf("sum = %v, want 135", s.Sum)
	}
}

func TestHistogram_DurationsAreExposedInSeconds(t *testing.T) {
	h := newHistogram(DurationBuckets(10*time.Millisecond, time.Second))
	h.ObserveDuration(10 * time.Millisecond) // on the bound: inside it
	h.ObserveDuration(250 * time.Millisecond)
	h.ObserveDuration(3 * time.Second)
	s := h.Snapshot()
	if s.Bounds[0] != 0.01 || s.Bounds[1] != 1 {
		t.Fatalf("bounds = %v", s.Bounds)
	}
	if s.Cumulative[0] != 1 || s.Cumulative[1] != 2 || s.Count != 3 {
		t.Fatalf("buckets = %v count %d", s.Cumulative, s.Count)
	}
	if math.Abs(s.Sum-3.26) > 1e-9 {
		t.Fatalf("sum = %v, want 3.26", s.Sum)
	}
}

func TestHistogram_Quantile(t *testing.T) {
	h := newHistogram(CountBuckets(10, 20, 40))
	for i := 0; i < 50; i++ {
		h.Observe(5) // le=10
	}
	for i := 0; i < 50; i++ {
		h.Observe(15) // le=20
	}
	s := h.Snapshot()
	if got := s.Quantile(0.5); got != 10 {
		t.Errorf("p50 = %v, want 10 (the top of the first bucket)", got)
	}
	if got := s.Quantile(0.75); got != 15 {
		t.Errorf("p75 = %v, want 15 (half way through the second bucket)", got)
	}
	if got := s.Quantile(1); got != 20 {
		t.Errorf("p100 = %v, want 20", got)
	}
	h.Observe(1000) // above every bound: reported as the last bound
	if got := h.Snapshot().Quantile(1); got != 40 {
		t.Errorf("p100 with an overflow = %v, want 40", got)
	}
	if got := (HistogramSnapshot{}).Quantile(0.5); got != 0 {
		t.Errorf("empty quantile = %v", got)
	}
}

func TestHistogram_ConcurrentObserve(t *testing.T) {
	h := newHistogram(CountBuckets(1, 2, 3))
	const workers, each = 8, 5000
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				h.Observe(2)
			}
		}()
	}
	wg.Wait()
	s := h.Snapshot()
	if s.Count != workers*each || s.Sum != 2*workers*each || s.Cumulative[0] != 0 || s.Cumulative[1] != workers*each {
		t.Fatalf("count %d sum %v buckets %v", s.Count, s.Sum, s.Cumulative)
	}
}

func TestCounter(t *testing.T) {
	var c Counter
	c.Inc()
	c.Add(4)
	c.Add(-10) // never goes down
	if c.Value() != 5 {
		t.Fatalf("counter = %d, want 5", c.Value())
	}
}

func TestVec_IndexOutsideTheSetRecordsNoSeries(t *testing.T) {
	r := NewRegistry()
	cv := r.NewCounterVec("conduit_test_total", "test", OutcomeLabel)
	hv := r.NewHistogramVec("conduit_test_seconds", "test", DurationBuckets(time.Second), OutcomeLabel)
	cv.At(-1).Inc()
	cv.At(99).Inc()
	hv.At(99).Observe(1)
	if len(r.Snapshot()) != 0 {
		t.Fatalf("an index outside the label set was recorded: %v", r.Snapshot())
	}
}

func TestRegistry_RefusesBadMetrics(t *testing.T) {
	cases := map[string]func(r *Registry){
		"name without prefix": func(r *Registry) { r.NewCounter("requests_total", "x") },
		"upper case name":     func(r *Registry) { r.NewCounter("conduit_Requests_total", "x") },
		"no help":             func(r *Registry) { r.NewCounter("conduit_a_total", "") },
		"duplicate":           func(r *Registry) { r.NewCounter("conduit_a_total", "x"); r.NewCounter("conduit_a_total", "x") },
		"label key le":        func(r *Registry) { r.NewCounterVec("conduit_a_total", "x", LabelSet{Key: "le", Values: []string{"a"}}) },
		"empty label set":     func(r *Registry) { r.NewCounterVec("conduit_a_total", "x", LabelSet{Key: "kind"}) },
		"label value with a space": func(r *Registry) {
			r.NewCounterVec("conduit_a_total", "x", LabelSet{Key: "kind", Values: []string{"not ok"}})
		},
		"repeated label value": func(r *Registry) {
			r.NewCounterVec("conduit_a_total", "x", LabelSet{Key: "kind", Values: []string{"a", "a"}})
		},
		"no buckets":         func(r *Registry) { r.NewHistogram("conduit_a", "x", Buckets{}) },
		"descending buckets": func(r *Registry) { r.NewHistogram("conduit_a", "x", CountBuckets(2, 1)) },
	}
	for name, register := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("registered without a panic")
				}
			}()
			register(NewRegistry())
		})
	}
}

func TestRegistry_PrometheusExposition(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("conduit_drops_total", "Dropped things")
	cv := r.NewCounterVec("conduit_frames_total", "Frames by kind", EntityFrameKindLabel)
	h := r.NewHistogram("conduit_depth", "Depth", CountBuckets(1, 4))
	hv := r.NewHistogramVec("conduit_op_seconds", "Op time by outcome", DurationBuckets(100*time.Millisecond, time.Second), OutcomeLabel)

	c.Add(3)
	cv.At(EntityFrameDelta).Add(2)
	h.Observe(0)
	h.Observe(3)
	h.Observe(9)
	hv.At(OutcomeOK).ObserveDuration(50 * time.Millisecond)
	hv.At(OutcomeOK).ObserveDuration(500 * time.Millisecond)

	var b bytes.Buffer
	if err := r.WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	want := `# HELP conduit_drops_total Dropped things
# TYPE conduit_drops_total counter
conduit_drops_total 3
# HELP conduit_frames_total Frames by kind
# TYPE conduit_frames_total counter
conduit_frames_total{kind="snapshot"} 0
conduit_frames_total{kind="delta"} 2
# HELP conduit_depth Depth
# TYPE conduit_depth histogram
conduit_depth_bucket{le="1"} 1
conduit_depth_bucket{le="4"} 2
conduit_depth_bucket{le="+Inf"} 3
conduit_depth_sum 12
conduit_depth_count 3
# HELP conduit_op_seconds Op time by outcome
# TYPE conduit_op_seconds histogram
conduit_op_seconds_bucket{outcome="ok",le="0.1"} 1
conduit_op_seconds_bucket{outcome="ok",le="1"} 2
conduit_op_seconds_bucket{outcome="ok",le="+Inf"} 2
conduit_op_seconds_sum{outcome="ok"} 0.55
conduit_op_seconds_count{outcome="ok"} 2
conduit_op_seconds_bucket{outcome="error",le="0.1"} 0
conduit_op_seconds_bucket{outcome="error",le="1"} 0
conduit_op_seconds_bucket{outcome="error",le="+Inf"} 0
conduit_op_seconds_sum{outcome="error"} 0
conduit_op_seconds_count{outcome="error"} 0
conduit_op_seconds_bucket{outcome="cancelled",le="0.1"} 0
conduit_op_seconds_bucket{outcome="cancelled",le="1"} 0
conduit_op_seconds_bucket{outcome="cancelled",le="+Inf"} 0
conduit_op_seconds_sum{outcome="cancelled"} 0
conduit_op_seconds_count{outcome="cancelled"} 0
`
	if b.String() != want {
		t.Fatalf("exposition:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A family over a large label set writes only the series that counted.
func TestRegistry_LargeFamilyIsSparse(t *testing.T) {
	p := NewPerfMetrics()
	p.WSFramesSent.At(FrameTypeIndex("stream_delta")).Add(7)
	var b bytes.Buffer
	if err := p.Registry().WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(l, "conduit_ws_frames_sent_total") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || lines[0] != `conduit_ws_frames_sent_total{type="stream_delta"} 7` {
		t.Fatalf("frame series = %q", lines)
	}
}

func TestRegistry_CompactJSON(t *testing.T) {
	p := NewPerfMetrics()
	if got := p.Registry().Snapshot(); len(got) != 0 {
		t.Fatalf("an idle set is not empty: %v", got)
	}
	p.WSDroppedDeltas.Add(2)
	p.WSFramesSent.At(FrameTypeIndex("stream_end")).Inc()
	for i := 0; i < 4; i++ {
		p.WSTurnFirstDelta.At(OutcomeOK).ObserveDuration(400 * time.Millisecond)
	}
	raw, err := json.Marshal(p.Registry().Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Dropped uint64                      `json:"ws_dropped_deltas_total"`
		Frames  map[string]uint64           `json:"ws_frames_sent_total"`
		First   map[string]HistogramSummary `json:"ws_turn_first_delta_seconds"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Dropped != 2 || got.Frames["stream_end"] != 1 || len(got.Frames) != 1 {
		t.Fatalf("counters: %s", raw)
	}
	ok := got.First["ok"]
	if ok.Count != 4 || math.Abs(ok.Sum-1.6) > 1e-9 || ok.P50 <= 0.25 || ok.P50 > 0.5 || ok.P99 > 0.5 {
		t.Fatalf("histogram summary: %+v (%s)", ok, raw)
	}
	if _, has := got.First["error"]; has {
		t.Fatalf("an empty series is in the compact form: %s", raw)
	}
}

func TestFrameTypeIndex_UnknownIsOther(t *testing.T) {
	other := FrameTypeLabel.Index(FrameTypeOther)
	if other < 0 {
		t.Fatal("no other frame type")
	}
	for _, v := range []string{"", "nonsense", "stream_delta\n", "STREAM_DELTA", "telegram_12345", "../../etc"} {
		if got := FrameTypeIndex(v); got != other {
			t.Errorf("FrameTypeIndex(%q) = %s, want other", v, FrameTypes[got])
		}
	}
	if FrameTypes[FrameTypeIndex("stream_delta")] != "stream_delta" {
		t.Fatal("a listed frame type is not itself")
	}
}

func TestOutcomeOf(t *testing.T) {
	if OutcomeOf(nil) != OutcomeOK {
		t.Fatal("nil is not ok")
	}
	if OutcomeLabel.Values[OutcomeOK] != "ok" || OutcomeLabel.Values[OutcomeError] != "error" || OutcomeLabel.Values[OutcomeCancelled] != "cancelled" {
		t.Fatalf("outcome indexes do not match the label values: %v", OutcomeLabel.Values)
	}
	if EntityFrameKindLabel.Values[EntityFrameSnapshot] != "snapshot" || EntityFrameKindLabel.Values[EntityFrameDelta] != "delta" {
		t.Fatalf("kind indexes do not match the label values: %v", EntityFrameKindLabel.Values)
	}
}

func TestMonoMs(t *testing.T) {
	a := MonoMs()
	if a < 1 {
		t.Fatalf("MonoMs = %d, want at least 1", a)
	}
	time.Sleep(3 * time.Millisecond)
	if b := MonoMs(); b <= a {
		t.Fatalf("MonoMs did not advance: %d then %d", a, b)
	}
}

// allowedLabels is every label key a performance metric may carry, with
// every value it may take. A new label, or a new value, has to be added
// here by hand: that is the review point for cardinality and for what a
// label can reveal. No key here names a session, a principal, a user, a
// thread, a client, a topic, an entity or a model.
var allowedLabels = map[string][]string{
	"outcome": {"ok", "error", "cancelled"},
	"kind":    {"snapshot", "delta"},
	"type":    FrameTypes,
}

// checkExposition lints text against one label table for every metric.
func checkExposition(text string, allowed map[string][]string) []string {
	return LintExposition(text, func(_, key string) ([]string, bool) {
		v, ok := allowed[key]
		return v, ok
	})
}

// Every label of every performance metric comes from the declared sets:
// first by what is registered, then by what is written once every series
// of every family has recorded something.
func TestPerfLabelHygiene(t *testing.T) {
	p := NewPerfMetrics()
	for _, d := range p.Registry().Descs() {
		if d.Label == nil {
			continue
		}
		values, ok := allowedLabels[d.Label.Key]
		if !ok {
			t.Errorf("%s: label key %q is not declared", d.Name, d.Label.Key)
			continue
		}
		if strings.Join(values, ",") != strings.Join(d.Label.Values, ",") {
			t.Errorf("%s: label %q values %v are not the declared %v", d.Name, d.Label.Key, d.Label.Values, values)
		}
	}
	for _, m := range p.registry.metrics {
		switch {
		case m.counter != nil:
			m.counter.Inc()
		case m.counterVec != nil:
			for i := range m.counterVec.counters {
				m.counterVec.At(i).Inc()
			}
		case m.histogram != nil:
			m.histogram.Observe(1)
		case m.histogramVec != nil:
			for i := range m.histogramVec.hists {
				m.histogramVec.At(i).Observe(1)
			}
		}
	}
	var b bytes.Buffer
	if err := p.Registry().WritePrometheus(&b); err != nil {
		t.Fatal(err)
	}
	for _, problem := range checkExposition(b.String(), allowedLabels) {
		t.Error(problem)
	}
	// Recording under made-up values adds nothing: there is no way to.
	before := b.Len()
	p.WSFramesSent.At(FrameTypeIndex("session_owner_laptop")).Inc()
	p.WSTurnDeltas.At(17).Observe(1)
	b.Reset()
	_ = p.Registry().WritePrometheus(&b)
	if b.Len() != before {
		t.Fatalf("a made-up label value changed the exposition's size (%d to %d)", before, b.Len())
	}
	if strings.Contains(b.String(), "session_owner_laptop") {
		t.Fatal("a made-up frame type reached the exposition")
	}
}

// The check itself catches what it is for.
func TestCheckExposition_CatchesUndeclaredLabels(t *testing.T) {
	bad := strings.Join([]string{
		`conduit_a_total{session="tui_alpha"} 1`,
		`conduit_a_total{outcome="timeout"} 1`,
		`conduit_a_bucket{outcome="ok",le="fast"} 1`,
		`conduit_a_total{outcome="ok"} many`,
	}, "\n")
	if got := checkExposition(bad, allowedLabels); len(got) != 4 {
		t.Fatalf("problems = %q, want 4", got)
	}
	good := "# HELP conduit_a_total x\nconduit_a_total{outcome=\"ok\"} 1\nconduit_a_bucket{outcome=\"ok\",le=\"+Inf\"} 2\nconduit_b 3\n"
	if got := checkExposition(good, allowedLabels); len(got) != 0 {
		t.Fatalf("a clean exposition has problems: %q", got)
	}
}

func BenchmarkHistogramObserve(b *testing.B) {
	h := newHistogram(sendDepthBuckets)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		h.Observe(int64(i & 63))
	}
}

func BenchmarkCounterVecInc(b *testing.B) {
	p := NewPerfMetrics()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		p.WSFramesSent.At(FrameTypeIndex("stream_delta")).Inc()
	}
}

func BenchmarkMonoMs(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = MonoMs()
	}
}
