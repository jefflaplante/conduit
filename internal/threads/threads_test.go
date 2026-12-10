package threads

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{
		"main": true, "t-alpha": true, "t-0a1B_c-d": true,
		"": false, "t-": false, "alpha": false, "t-a b": false, "t-" + strings.Repeat("x", 65): false,
		"t-ä": false, "main:owner": false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
		}
	}
	if ValidClientID(MainID) {
		t.Error("main is not a client id")
	}
}

func TestCleanTitle(t *testing.T) {
	cases := map[string]string{
		"  Thread alpha  ":      "Thread alpha",
		"a\n\tb\x00c":           "a b c",
		"line break":            "line break",
		strings.Repeat("é", 90): strings.Repeat("é", MaxTitleRunes),
	}
	for in, want := range cases {
		got, ok := CleanTitle(in)
		if !ok || got != want {
			t.Errorf("CleanTitle(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := CleanTitle(" \n\t "); ok {
		t.Error("blank title accepted")
	}
	got, _ := CleanTitle(strings.Repeat("a", 79) + " b")
	if n := len([]rune(got)); n > MaxTitleRunes {
		t.Errorf("title of %d runes", n)
	}
}

func TestAcceptRename(t *testing.T) {
	auto := Thread{Title: "Thread 3", TitleAuto: true}
	manual := Thread{Title: "Rollout notes", TitleAuto: false}

	if title, a, ch := AcceptRename(auto, "From first message", true); !ch || title != "From first message" || !a {
		t.Errorf("auto title on an auto thread: %q %v %v", title, a, ch)
	}
	if _, _, ch := AcceptRename(manual, "From first message", true); ch {
		t.Error("an auto title replaced a manual one")
	}
	if title, a, ch := AcceptRename(auto, "Mine", false); !ch || title != "Mine" || a {
		t.Errorf("manual rename: %q %v %v", title, a, ch)
	}
	if title, a, ch := AcceptRename(manual, "Other", false); !ch || title != "Other" || a {
		t.Errorf("manual over manual: %q %v %v", title, a, ch)
	}
	if _, _, ch := AcceptRename(manual, "Rollout notes", false); ch {
		t.Error("same title reported as a change")
	}
}

func TestOrderOpen(t *testing.T) {
	cur := []Thread{{ID: "main", Main: true}, {ID: "t-a"}, {ID: "t-b"}, {ID: "t-c"},
		{ID: "t-x", ArchivedAt: time.Unix(1, 0)}}
	got := OrderOpen(cur, []string{"t-c", "t-x", "t-unknown", "main", "t-c", "t-a"})
	want := "main,t-c,t-a,t-b"
	if strings.Join(got, ",") != want {
		t.Errorf("order = %v, want %s", got, want)
	}
	if got := OrderOpen(cur, nil); strings.Join(got, ",") != "main,t-a,t-b,t-c" {
		t.Errorf("empty order = %v", got)
	}
}

func TestCode(t *testing.T) {
	for err, want := range map[error]string{
		nil: "", ErrNotFound: "not_found", ErrLimit: "thread_limit", ErrKeepCap: "keep_limit",
		ErrInvalid: "invalid_request", ErrMain: "invalid_request", ErrArchived: "archived",
		ErrConflict: "forbidden", fmt.Errorf("wrapped: %w", ErrLimit): "thread_limit",
		errors.New("disk"): "unavailable",
	} {
		if got := Code(err); got != want {
			t.Errorf("Code(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestRetentionPolicy(t *testing.T) {
	p := RetentionPolicy{DefaultDays: 90, MemberMaxDays: 30}
	if d := p.Effective(false, nil); d != 90 {
		t.Errorf("owner default = %d", d)
	}
	if d := p.Effective(true, nil); d != 30 {
		t.Errorf("member default bounded = %d", d)
	}
	forever := 0
	if d := p.Effective(true, &forever); d != 30 {
		t.Errorf("member forever bounded = %d", d)
	}
	if d := p.Effective(false, &forever); d != Forever {
		t.Errorf("owner forever = %d", d)
	}
	seven := 7
	if d := p.Effective(true, &seven); d != 7 {
		t.Errorf("member 7 = %d", d)
	}
	if err := p.Allowed(true, 90); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("member above bound: %v", err)
	}
	if err := p.Allowed(true, Forever); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("member forever above bound: %v", err)
	}
	if err := p.Allowed(true, 30); err != nil {
		t.Errorf("member at bound: %v", err)
	}
	if err := p.Allowed(false, 45); !errors.Is(err, ErrInvalid) {
		t.Errorf("value outside the set: %v", err)
	}
	unbounded := RetentionPolicy{DefaultDays: 90}
	if err := unbounded.Allowed(true, Forever); err != nil {
		t.Errorf("unbounded member forever: %v", err)
	}
}

func TestExpiry(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	at89 := Thread{ID: "t-a", ArchivedAt: now.Add(-89 * day), ArchivedBy: ArchivedByUser}
	at91 := Thread{ID: "t-b", ArchivedAt: now.Add(-91 * day), ArchivedBy: ArchivedByUser}
	if Due(at89, 90, now) {
		t.Error("archived 89 days ago is due at 90")
	}
	if !Due(at91, 90, now) {
		t.Error("archived 91 days ago is not due at 90")
	}
	if Due(at91, Forever, now) {
		t.Error("forever is due")
	}
	kept := at91
	kept.Keep = true
	if exp, st := Expiry(kept, 90, now); st != StateKept || !exp.IsZero() {
		t.Errorf("kept: %v %q", exp, st)
	}
	if _, st := Expiry(Thread{ID: "t-open"}, 90, now); st != StateOpen {
		t.Errorf("open: %q", st)
	}
	// A setting change moves expiry both ways.
	if exp, st := Expiry(at89, 365, now); st != StateScheduled || !exp.Equal(at89.ArchivedAt.Add(365*day)) {
		t.Errorf("longer: %v %q", exp, st)
	}
	if _, st := Expiry(at89, 30, now); st != StateWaiting {
		t.Errorf("shorter: %q", st)
	}
	if !ValidRetention(Forever) || ValidRetention(1) {
		t.Error("ValidRetention")
	}
}

func TestFitPage(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	walk := []Message{{ID: "m3", Content: "short"}, {ID: "m2", Content: big}, {ID: "m1", Content: "old"}}
	kept, more := FitPage(walk, 300)
	if len(kept) != 1 || !more {
		t.Fatalf("budget: kept %d, more %v", len(kept), more)
	}
	kept, more = FitPage(walk, MaxPageBytes)
	if len(kept) != 3 || more {
		t.Fatalf("roomy: kept %d more %v", len(kept), more)
	}
	if !kept[1].Truncated || kept[1].Length != len(big) || JSONStringLen(kept[1].Content) > MaxMessageBytes ||
		JSONStringLen(kept[1].Content) < MaxMessageBytes-8 {
		t.Errorf("big message: truncated=%v length=%d content=%d", kept[1].Truncated, kept[1].Length, len(kept[1].Content))
	}
	// The first message is always kept, however large.
	kept, _ = FitPage([]Message{{ID: "m", Content: big}}, 10)
	if len(kept) != 1 {
		t.Error("a page did not advance")
	}
}

func TestCutRuneBoundary(t *testing.T) {
	s := strings.Repeat("é", 10) // 2 bytes each
	c, cut := Cut(s, 5)
	if !cut || c != "éé" {
		t.Errorf("Cut = %q %v", c, cut)
	}
}

func TestPageRequestNormalize(t *testing.T) {
	r := PageRequest{Limit: 1000, MaxBytes: 50 << 20}.Normalize()
	if r.Limit != MaxPageLimit || r.MaxBytes != MaxPageBytes {
		t.Errorf("clamp: %+v", r)
	}
	r = PageRequest{}.Normalize()
	if r.Limit != DefaultPageLimit || r.MaxBytes != DefaultPageBytes {
		t.Errorf("defaults: %+v", r)
	}
}

func TestSnippet(t *testing.T) {
	long := strings.Repeat("lorem ipsum ", 50) + "the NEEDLE is here " + strings.Repeat("dolor sit ", 50)
	s := Snippet(long, "needle")
	if n := len([]rune(s)); n > SnippetRunes {
		t.Errorf("snippet of %d runes", n)
	}
	if !strings.Contains(s, "NEEDLE") {
		t.Errorf("snippet misses the match: %q", s)
	}
	if got := Snippet("a\nb", "z"); got != "a b" {
		t.Errorf("short snippet = %q", got)
	}
	if s := Snippet(strings.Repeat("ab ", 200), "zz"); len([]rune(s)) > SnippetRunes || !strings.HasPrefix(s, "ab") {
		t.Errorf("no match: %q", s)
	}
}

func TestMediaIDs(t *testing.T) {
	got := MediaIDs(" a1, ,b2,bad id", func(s string) bool { return !strings.Contains(s, " ") })
	if strings.Join(got, ",") != "a1,b2" {
		t.Errorf("MediaIDs = %v", got)
	}
	if MediaIDs("", nil) != nil {
		t.Error("empty")
	}
}

func TestApplyMetadata(t *testing.T) {
	var m Message
	applyMetadata(&m, `{"compaction_summary":"true","media_ids":"x1,x2"}`)
	if m.Kind != KindSummary || len(m.Media) != 2 {
		t.Errorf("metadata: %+v", m)
	}
	var n Message
	applyMetadata(&n, `not json`)
	if n.Kind != "" || n.Media != nil {
		t.Error("malformed metadata used")
	}
}

func TestArchivedCursor(t *testing.T) {
	c := ArchivedCursor{ArchivedAt: formatTime(time.Unix(100, 5)), ID: "t-a"}
	got, err := ParseArchivedCursor(c.Encode())
	if err != nil || got != c {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	for _, bad := range []string{"x", "2026|t-a", formatTime(time.Unix(1, 0)) + "|main", "|t-a"} {
		if _, err := ParseArchivedCursor(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestParseTime(t *testing.T) {
	want := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	if got := parseTime(formatTime(want)); !got.Equal(want) {
		t.Errorf("parse = %v", got)
	}
	if !parseTime("").IsZero() || !parseTime("junk").IsZero() {
		t.Error("bad input parsed")
	}
}

// encodeNoHTML is how thread frames are encoded.
func encodeNoHTML(t *testing.T, v interface{}) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// JSONStringLen agrees with encoding/json (HTML escaping off) on hostile
// text: HTML, quotes, backslashes, control characters, line separators,
// multi-byte and invalid UTF-8.
func TestJSONStringLenMatchesEncoder(t *testing.T) {
	cases := []string{
		"", "plain", `<script>alert("x")</script>&amp;`, strings.Repeat(`"\\`, 50),
		"tab\tnl\ncr\r\x00\x1f\x7f", "sep\u2028\u2029", "héllo wörld 日本語 🎉", "bad\xff\xfe utf8",
	}
	for _, c := range cases {
		if got, want := JSONStringLen(c), len(encodeNoHTML(t, c)); got != want {
			t.Errorf("JSONStringLen(%q) = %d, encoder %d", c, got, want)
		}
	}
	if !bytes.Contains(encodeNoHTML(t, "<a>&"), []byte("<a>&")) {
		t.Fatal("HTML is escaped")
	}
}

func TestCutEncodedAndEncodedSize(t *testing.T) {
	for _, unit := range []string{"<", `"`, "é", "日", "\x01", "🎉"} {
		s := strings.Repeat(unit, 5000)
		cut, ok := CutEncoded(s, 1000)
		if !ok || JSONStringLen(cut) > 1000 || JSONStringLen(cut) < 1000-12 || !utf8.ValidString(cut) {
			t.Errorf("unit %q: cut to %d encoded bytes", unit, JSONStringLen(cut))
		}
		m := Message{ID: "m1", Role: "user", Content: cut, Timestamp: time.Unix(1, 0), Media: []string{"abc"}}
		w := wireMessage{ID: m.ID, Role: m.Role, Content: m.Content, Timestamp: time.Unix(1, 0).UTC().Format(time.RFC3339),
			Media: []wireMedia{{ID: "abc"}}}
		if got, want := EncodedSize(m), len(encodeNoHTML(t, w))+1; got != want {
			t.Errorf("EncodedSize = %d, want %d", got, want)
		}
	}
}

// A page's messages fit the frame budget as encoded, whatever the text.
func TestFitPageEncodedBudget(t *testing.T) {
	var walk []Message
	for i := 0; i < 40; i++ {
		walk = append(walk, Message{ID: fmt.Sprintf("m%d", i), Role: "assistant",
			Content: strings.Repeat(`<b>"q"</b>\x01é`, 2000)})
	}
	for _, budget := range []int{64 << 10, 256 << 10, MaxPageBytes} {
		kept, more := FitPage(walk, budget)
		total := 0
		for _, m := range kept {
			total += EncodedSize(m)
		}
		if total > budget-FrameReserve && len(kept) > 1 {
			t.Errorf("budget %d: %d encoded bytes in %d messages", budget, total, len(kept))
		}
		if !more {
			t.Errorf("budget %d: nothing left out", budget)
		}
	}
}

// A huge message is read in ranges that join up to the whole text.
func TestRangeReadsWholeText(t *testing.T) {
	text := strings.Repeat(`<p class="x">日本 "quoted" \x02</p>`, 60000) + "bad\xff"
	clean := ClientText(text)
	var decoded string
	if err := json.Unmarshal(encodeNoHTML(t, text), &decoded); err != nil || decoded != clean {
		t.Fatal("ClientText differs from what a client decodes")
	}
	var got strings.Builder
	offset := 0
	for i := 0; i < 100; i++ {
		part, start, length, more := Range(text, offset, MaxGetBytes)
		if start != offset || length != len(clean) {
			t.Fatalf("range %d: start %d (want %d) length %d", i, start, offset, length)
		}
		if JSONStringLen(part) > MaxGetBytes-FrameReserve {
			t.Fatalf("range %d: %d encoded bytes", i, JSONStringLen(part))
		}
		got.WriteString(part)
		offset = start + len(part)
		if !more {
			break
		}
	}
	if got.String() != clean {
		t.Fatalf("ranges do not join up: %d of %d bytes", got.Len(), len(clean))
	}
	// An offset inside a rune moves to the next rune start.
	if _, start, _, _ := Range("日本", 1, 0); start != 3 {
		t.Errorf("start = %d", start)
	}
}

func TestNormalizeGrace(t *testing.T) {
	for _, c := range []struct {
		on       bool
		in, want int
	}{{false, 30, 0}, {true, 0, 60}, {true, -5, 60}, {true, 30, 30}, {true, 99999, 3600}} {
		if got := NormalizeGrace(c.on, c.in); got != c.want {
			t.Errorf("NormalizeGrace(%v, %d) = %d", c.on, c.in, got)
		}
	}
}
