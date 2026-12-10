package policy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/principal"
)

func TestObserve_RecordsPrincipal(t *testing.T) {
	member, _ := principal.Member("m_rex")
	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"owner", principal.With(interactive(), principal.Owner), "owner"},
		{"member", principal.With(interactive(), member), "m_rex"},
		{"missing", interactive(), "system"},
		{"no origin either", context.Background(), "system"},
	}
	for _, c := range cases {
		rec := &memRecorder{}
		New(testConfig(), rec).Observe(c.ctx, "Message", "", []Action{{MessageGroup, "x"}})
		if len(rec.recs) != 1 || rec.recs[0].Principal != c.want {
			t.Errorf("%s: records %+v, want principal %q", c.name, rec.recs, c.want)
		}
	}
}

func TestRecordJSONHasPrincipal(t *testing.T) {
	b, err := json.Marshal(Record{Principal: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"principal":"owner"`) {
		t.Fatalf("json = %s", b)
	}
}
