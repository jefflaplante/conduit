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
	// The second bucket of whole numbers holds 11..20; half way through it
	// is 15.5, and nothing above 15 was observed.
	if got := s.Quantile(0.75); got != 15 {
		t.Errorf("p75 = %v, want 15 (the largest value observed)", got)
	}
	if got := s.Quantile(1); got != 15 {
		t.Errorf("p100 = %v, want 15 (the largest value observed, not the bucket's bound)", got)
	}
	h.Observe(1000) // above every bound: reported as the last bound
	if got := h.Snapshot().Quantile(1); got != 40 {
		t.Errorf("p100 with an overflow = %v, want 40", got)
	}
	if got := (HistogramSnapshot{}).Quantile(0.5); got != 0 {
		t.Errorf("empty quantile = %v", got)
	}
}

// A duration bucket is interpolated from its lower bound: the estimate is
// inside the bucket and never above the largest observation.
func TestHistogram_QuantileOfDurations(t *testing.T) {
	h := newHistogram(DurationBuckets(time.Second, 2*time.Second, 4*time.Second))
	for i := 0; i < 4; i++ {
		h.ObserveDuration(3 * time.Second)
	}
	s := h.Snapshot()
	if got := s.Quantile(0.5); got != 3 {
		t.Errorf("p50 = %v, want 3 (half way from 2 to 4)", got)
	}
	if got := s.Quantile(0.99); got != 3 {
		t.Errorf("p99 = %v, want 3 (the largest value observed)", got)
	}
	if s.Max != 3 || s.Mean() != 3 {
		t.Errorf("max %v mean %v, want 3 and 3", s.Max, s.Mean())
	}
}

// A histogram of whole numbers with a bound for each small value reports
// those values exactly, where interpolating from the bound below would
// report a point between two of them.
func TestHistogram_QuantileOfWholeNumbers(t *testing.T) {
	ones := newHistogram(rowBuckets)
	for i := 0; i < 8; i++ {
		ones.Observe(1)
	}
	s := ones.Snapshot()
	for _, q := range []float64{0.01, 0.5, 0.95, 0.99, 1} {
		if got := s.Quantile(q); got != 1 {
			t.Errorf("pages of one row: q%v = %v, want 1", q, got)
		}
	}
	zeros := newHistogram(rowBuckets)
	zeros.Observe(0)
	zeros.Observe(0)
	if got := zeros.Snapshot().Quantile(0.5); got != 0 {
		t.Errorf("empty pages: p50 = %v, want 0", got)
	}
	// A wider bucket: (5, 10] holds 6..10, so the estimate starts at 6.
	wide := newHistogram(rowBuckets)
	for i := 0; i < 4; i++ {
		wide.Observe(10)
	}
	if got := wide.Snapshot().Quantile(0.01); got < 6 || got > 10 {
		t.Errorf("pages of ten rows: p1 = %v, want within 6..10", got)
	}
	// Without a bound at 0 the first bucket holds 0 as well.
	first := newHistogram(CountBuckets(4, 8))
	first.Observe(4)
	first.Observe(4)
	if got := first.Snapshot().Quantile(0.5); got != 2 {
		t.Errorf("first bucket: p50 = %v, want 2 (half way from 0 to 4)", got)
	}
}

func TestHistogram_MaxAndMean(t *testing.T) {
	h := newHistogram(CountBuckets(1, 5, 10))
	if s := h.Snapshot(); s.Max != 0 || s.Mean() != 0 {
		t.Fatalf("empty: max %v mean %v", s.Max, s.Mean())
	}
	for _, v := range []int64{3, 100, 7, -2} {
		h.Observe(v)
	}
	s := h.Snapshot()
	if s.Max != 100 {
		t.Errorf("max = %v, want 100", s.Max)
	}
	if s.Mean() != 27.5 {
		t.Errorf("mean = %v, want 27.5", s.Mean())
	}
}

// The values of one real run, against the sets the metrics use: the
// quantiles land next to what was measured.
func TestPerfBuckets_QuantilesNearTheValues(t *testing.T) {
	p := NewPerfMetrics()
	near := func(name string, h *Histogram, lo, hi float64) {
		t.Helper()
		s := h.Snapshot()
		for _, q := range []float64{0.5, 0.95, 0.99} {
			if got := s.Quantile(q); got < lo || got > hi {
				t.Errorf("%s: q%v = %v, want within %v..%v", name, q, got, lo, hi)
			}
		}
	}
	for i := 0; i < 4; i++ {
		p.WSTurnDuration.At(OutcomeOK).ObserveDuration(9990 * time.Millisecond)
		p.ProviderCallDuration.At(OutcomeOK).ObserveDuration(9990 * time.Millisecond)
		p.WSTurnFirstDelta.At(OutcomeOK).ObserveDuration(2600 * time.Microsecond)
		p.ProviderTTFT.At(OutcomeOK).ObserveDuration(1500 * time.Microsecond)
		p.ThreadHistoryQuery.At(OutcomeOK).ObserveDuration(300 * time.Microsecond)
		p.ThreadHistoryRows.Observe(1)
		p.ThreadSnapshotThreads.Observe(1)
		p.LiveMirrorRecipients.Observe(1)
		p.WSSendBufferDepth.Observe(1)
	}
	near("turn duration", p.WSTurnDuration.At(OutcomeOK), 7.5, 9.99)
	near("provider call", p.ProviderCallDuration.At(OutcomeOK), 7.5, 9.99)
	near("first delta", p.WSTurnFirstDelta.At(OutcomeOK), 0.0025, 0.0026)
	near("ttft", p.ProviderTTFT.At(OutcomeOK), 0.001, 0.0015)
	near("history query", p.ThreadHistoryQuery.At(OutcomeOK), 0.00025, 0.0003)
	near("history rows", p.ThreadHistoryRows, 1, 1)
	near("snapshot threads", p.ThreadSnapshotThreads, 1, 1)
	near("mirror recipients", p.LiveMirrorRecipients, 1, 1)
	near("send buffer depth", p.WSSendBufferDepth, 1, 1)
}

// Every histogram keeps to a modest number of buckets (each is a line per
// series on /prometheus and a comparison on the recording path), a count
// has a bound for each of 0, 1 and 2, and a duration that can be under a
// millisecond has bounds there.
func TestPerfBuckets_Shape(t *testing.T) {
	const most = 24
	p := NewPerfMetrics()
	for _, m := range p.registry.metrics {
		h := m.histogram
		if m.histogramVec != nil {
			h = m.histogramVec.hists[0]
		}
		if h == nil {
			continue
		}
		name := m.desc.Name
		if len(h.bounds) > most {
			t.Errorf("%s has %d buckets, more than %d", name, len(h.bounds), most)
		}
		switch {
		case strings.HasSuffix(name, "_bytes"):
			if !h.whole {
				t.Errorf("%s is not a histogram of whole numbers", name)
			}
		case !strings.HasSuffix(name, "_seconds"):
			if !h.whole || h.bounds[0] != 0 || h.bounds[1] != 1 || h.bounds[2] != 2 {
				t.Errorf("%s: a count needs bounds at 0, 1 and 2, has %v", name, h.bounds)
			}
		case name == "conduit_ws_turn_duration_seconds" || name == "conduit_provider_call_duration_seconds":
			if last := time.Duration(h.bounds[len(h.bounds)-1]); last < 5*time.Minute {
				t.Errorf("%s ends at %v, want minutes", name, last)
			}
		default:
			if first := time.Duration(h.bounds[0]); first > 100*time.Microsecond {
				t.Errorf("%s starts at %v, want 100µs or less", name, first)
			}
			if last := time.Duration(h.bounds[len(h.bounds)-1]); last < 2*time.Second {
				t.Errorf("%s ends at %v, want seconds", name, last)
			}
		}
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

// The largest value survives recordings that race to set it.
func TestHistogram_ConcurrentMax(t *testing.T) {
	h := newHistogram(CountBuckets(1, 2, 3))
	const workers, each = 8, 5000
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				h.Observe(int64(w*each + i))
			}
		}(w)
	}
	wg.Wait()
	if got := h.Snapshot().Max; got != workers*each-1 {
		t.Fatalf("max = %v, want %d", got, workers*each-1)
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
	if ok.Count != 4 || math.Abs(ok.Sum-1.6) > 1e-9 || ok.P50 <= 0.25 || ok.P50 > 0.4 || ok.P99 > 0.4 {
		t.Fatalf("histogram summary: %+v (%s)", ok, raw)
	}
	if ok.Mean != 0.4 || ok.Max != 0.4 {
		t.Fatalf("mean %v max %v, want 0.4 and 0.4 (%s)", ok.Mean, ok.Max, raw)
	}
	// The keys a reader of /metrics may rely on.
	var keys struct {
		First map[string]map[string]float64 `json:"ws_turn_first_delta_seconds"`
	}
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"count", "sum", "mean", "max", "p50", "p95", "p99"} {
		if _, has := keys.First["ok"][k]; !has {
			t.Errorf("histogram summary has no %q: %s", k, raw)
		}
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
	"outcome":     {"ok", "error", "cancelled"},
	"kind":        {"snapshot", "delta"},
	"result":      {"ok", "invalid", "not_allowed", "too_large", "rate_limited", "plugin_failed", "draining"},
	"peer_result": {"ok", "cached", "not_allowed", "not_found", "timeout", "too_large", "failed"},
	"cause":       {"ok", "rate_limited", "timeout", "auth", "offline", "server_error", "bad_picture", "other"},
	"class":       {"live", "background"},
	"type":        FrameTypes,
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

// The longest scan a recording makes: a value in the last bucket of the
// largest set.
func BenchmarkHistogramObserveLastBucket(b *testing.B) {
	h := newHistogram(latencyBuckets)
	v := int64(4 * time.Minute)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		h.Observe(v)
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
