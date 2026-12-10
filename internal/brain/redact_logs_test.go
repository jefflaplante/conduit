package brain

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
)

// Review L4: a member's Brain never writes its keys into the (owner's)
// logs; the owner's Brain logs as before.
func TestRedactedLogs(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	member := newTestBrain(t, WithRedactedLogs())
	if err := member.Store(context.Background(), "secret.member.key", "v", TierLongTerm, "weird:x"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "secret.member.key") || !strings.Contains(buf.String(), "redacted") {
		t.Fatalf("member brain log = %q", buf.String())
	}
	buf.Reset()
	owner := newTestBrain(t)
	if err := owner.Store(context.Background(), "owner.key", "v", TierLongTerm, "weird:x"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"owner.key"`) {
		t.Fatalf("owner brain log = %q", buf.String())
	}
}
