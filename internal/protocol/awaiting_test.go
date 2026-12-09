package protocol

import (
	"strings"
	"testing"
)

func TestSplitAwaitingUser(t *testing.T) {
	cases := []struct {
		in, out string
		waiting bool
	}{
		{"Both are ready. Merge them?\n" + AwaitingUserMarker, "Both are ready. Merge them?", true},
		{"Pick one.\n\n" + AwaitingUserMarker + " \n", "Pick one.", true},
		{"Done. All green.", "Done. All green.", false},
		{"The marker " + AwaitingUserMarker + " in the middle means nothing.", "The marker " + AwaitingUserMarker + " in the middle means nothing.", false},
		{AwaitingUserMarker, "", true},
		{"", "", false},
	}
	for _, c := range cases {
		out, waiting := SplitAwaitingUser(c.in)
		if out != c.out || waiting != c.waiting {
			t.Errorf("SplitAwaitingUser(%q) = %q, %v; want %q, %v", c.in, out, waiting, c.out, c.waiting)
		}
	}
}

// However the reply is cut into pieces, the marker never reaches the
// client, and nothing else is lost.
func TestAwaitingUserFilterNeverShowsTheMarker(t *testing.T) {
	replies := []string{
		"Both are ready. Merge them?\n" + AwaitingUserMarker,
		"Both are ready. Merge them?\n" + AwaitingUserMarker + "\n",
		"A list [one] and a [[wiki]] link, then done.",
		"Ends with a bracket [",
		"Ends with [[awaiting",
	}
	for _, reply := range replies {
		want, _ := SplitAwaitingUser(reply)
		for size := 1; size <= 7; size++ {
			var f AwaitingUserFilter
			var shown strings.Builder
			for i := 0; i < len(reply); i += size {
				shown.WriteString(f.Push(reply[i:min(i+size, len(reply))]))
			}
			got := shown.String()
			if strings.Contains(got, AwaitingUserMarker) {
				t.Fatalf("size %d: the marker was shown: %q", size, got)
			}
			// What is shown is the reply up to a held tail: a prefix of
			// the reply, and at least everything before the tail.
			if !strings.HasPrefix(reply, got) {
				t.Fatalf("size %d: shown text %q is not a prefix of %q", size, got, reply)
			}
			if strings.HasSuffix(strings.TrimRight(reply, " \n"), AwaitingUserMarker) && strings.TrimRight(got, " \n") != want {
				t.Fatalf("size %d: shown %q, want %q", size, got, want)
			}
		}
	}
	// A tail that turned out not to be the marker comes out with what follows.
	var f AwaitingUserFilter
	if got := f.Push("see [[aw"); got != "see " {
		t.Fatalf("held too little or too much: %q", got)
	}
	if got := f.Push("esome]] page"); got != "[[awesome]] page" {
		t.Fatalf("released %q", got)
	}
}
