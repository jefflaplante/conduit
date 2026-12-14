package gateway

import (
	"os"
	"testing"
)

// TestMain turns reply-delta coalescing off: the package's tests play
// turns delta by delta and read the frames at once. The coalescing itself
// is tested in ws_chat_sink_coalesce_test.go, which sets its own interval.
func TestMain(m *testing.M) {
	deltaCoalesce = 0
	os.Exit(m.Run())
}
