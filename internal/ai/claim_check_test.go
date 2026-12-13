package ai

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/sessions"
)

func TestUnbackedClaim(t *testing.T) {
	rm := ToolRecord{Tool: "Bash", Summary: "`rm chains/a.json`", Kind: ToolKindDelete, OK: true}
	rmFailed := ToolRecord{Tool: "Bash", Summary: "`rm chains/a.json`", Kind: ToolKindDelete, Err: "exit 1"}
	ls := ToolRecord{Tool: "Bash", Summary: "`ls chains`", Kind: ToolKindRead, OK: true}
	put := ToolRecord{Tool: "Widget", Summary: "put id=t1", Kind: ToolKindWrite, OK: true}

	cases := []struct {
		name    string
		content string
		recs    []ToolRecord
		flagged bool
	}{
		{"claim with no tool", "Done. I've deleted chains/a.json and removed the test tiles.", nil, true},
		{"bare participle", "✅ Deleted the chain file.", nil, true},
		{"passive", "The test tiles have been removed.", nil, true},
		{"state", "Checked: the file is now gone.", []ToolRecord{ls}, true},
		{"only a read ran", "I deleted the file.", []ToolRecord{ls}, true},
		{"the delete failed", "I removed the file.", []ToolRecord{rmFailed}, true},
		{"a write does not back a delete", "Removed the tile.", []ToolRecord{put}, true},
		{"backed delete", "I deleted the file.", []ToolRecord{rm}, false},
		{"backed write", "I've updated the tile.", []ToolRecord{put}, false},
		{"write claim, no tool", "I created the chain file for you.", nil, true},
		{"negated", "The file was not deleted: rm failed.", []ToolRecord{rmFailed}, false},
		{"offer", "Do you want me to delete the file?", nil, false},
		{"plain chat", "The weather looks fine today.", nil, false},
		{"quoted output only", "Output:\n```\nremoved 'a.json'\n```\nThat is what rm printed.", []ToolRecord{ls}, false},
	}
	for _, c := range cases {
		got := UnbackedClaim(c.content, c.recs)
		if (got != "") != c.flagged {
			t.Errorf("%s: UnbackedClaim = %q, want flagged=%v", c.name, got, c.flagged)
		}
	}
}

func TestStillUnbackedAcceptsCorrections(t *testing.T) {
	for _, s := range []string{
		"I said earlier that I deleted it, but I have not re-checked.",
		"Correction: the file was not removed. I deleted nothing; the rm call failed.",
		"I couldn't confirm it. Deleted is what I reported before.",
	} {
		if got := StillUnbacked(s, nil); got != "" {
			t.Errorf("StillUnbacked(%q) = %q, want accepted", s, got)
		}
	}
	if StillUnbacked("Yes, I deleted the file.", nil) == "" {
		t.Error("a repeated bare claim must stay flagged")
	}
}

func TestFormatLedgerAndHistoryLine(t *testing.T) {
	recs := []ToolRecord{
		{Tool: "Bash", Summary: "`rm a.json`", Kind: ToolKindDelete, OK: true},
		{Tool: "Widget", Summary: "remove id=t1", Kind: ToolKindDelete, Err: "not found"},
	}
	got := FormatLedger(recs)
	want := "Bash `rm a.json` ok; Widget remove id=t1 FAILED: not found"
	if got != want {
		t.Fatalf("FormatLedger = %q, want %q", got, want)
	}
	if HistoryRecordLine("", false) != "" {
		t.Error("no tools and no claim must add nothing to history")
	}
	if l := HistoryRecordLine("", true); !strings.Contains(l, "no tool call was made") {
		t.Errorf("unverified line = %q", l)
	}
	var many []ToolRecord
	for i := 0; i < 40; i++ {
		many = append(many, ToolRecord{Tool: "Read", Summary: strings.Repeat("x", 60), OK: true})
	}
	if n := len(FormatLedger(many)); n > ledgerMaxChars+8 {
		t.Errorf("ledger of 40 calls is %d bytes", n)
	}
}

func TestChallengeFirstReply(t *testing.T) {
	defer SetClaimCheck(true)
	req := func() *GenerateRequest {
		return &GenerateRequest{Messages: []ChatMessage{{Role: "user", Content: "delete the test chain"}}}
	}

	// A false claim is sent back; the corrected reply is used and usage summed.
	p := NewMockProvider("mock")
	p.SetResponses([]MockResponse{{Content: "I have not deleted it yet; no tool was called.", Usage: Usage{PromptTokens: 7, CompletionTokens: 3}}})
	r := req()
	first := &GenerateResponse{Content: "Deleted chains/test.json.", Usage: Usage{PromptTokens: 5, CompletionTokens: 2}}
	got, challenged := challengeFirstReply(context.Background(), p, r, first, "test")
	if !challenged || got.Content != "I have not deleted it yet; no tool was called." {
		t.Fatalf("challenged=%v content=%q", challenged, got.Content)
	}
	if got.Usage.PromptTokens != 12 {
		t.Errorf("usage not summed: %+v", got.Usage)
	}
	if n := len(r.Messages); n != 3 || !r.Messages[2].Injected || !strings.Contains(r.Messages[2].Content, "Tool calls this turn: none") {
		t.Fatalf("request after challenge: %+v", r.Messages)
	}
	if unverifiedAfterChallenge(true, got.Content) != "" {
		t.Error("a corrected reply must not be marked")
	}

	// A reply that repeats the claim is marked.
	if unverifiedAfterChallenge(true, "Yes, I deleted chains/test.json.") == "" {
		t.Error("a repeated claim must be marked")
	}

	// No claim, tool calls, or the switch off: untouched, no provider call.
	p2 := NewMockProvider("mock")
	for _, resp := range []*GenerateResponse{
		{Content: "Sure, which file?"},
		{Content: "Deleted it.", ToolCalls: []ToolCall{{ID: "1", Name: "Bash"}}},
	} {
		if out, ch := challengeFirstReply(context.Background(), p2, req(), resp, "test"); ch || out != resp {
			t.Errorf("unexpected challenge for %+v", resp)
		}
	}
	SetClaimCheck(false)
	if _, ch := challengeFirstReply(context.Background(), p2, req(), first, "test"); ch {
		t.Error("challenge sent with the check off")
	}
	if len(p2.GetCalls()) != 0 {
		t.Errorf("provider called %d times", len(p2.GetCalls()))
	}
}

func TestHistoryShowsToolRecord(t *testing.T) {
	msgs := []sessions.Message{
		{Role: "user", Content: "delete it"},
		{Role: "assistant", Content: "Deleted.", Metadata: sessions.WithToolLedger(nil, "", true)},
		{Role: "user", Content: "is it gone?"},
		{Role: "assistant", Content: "Now it is.", Metadata: sessions.WithToolLedger(nil, "Bash `rm a.json` ok", false)},
		{Role: "user", Content: "thanks"},
		{Role: "assistant", Content: "Any time."},
	}
	// Mirror of the loop in buildChatMessagesWithSystemPrompt.
	pending := ""
	var out []string
	for _, m := range msgs {
		c := m.Content
		if m.Role == "assistant" {
			pending = ""
			if l, u, has := sessions.ToolLedgerOf(m); has {
				pending = HistoryRecordLine(l, u)
			}
		} else {
			c = withHistoryRecord(pending, c)
			pending = ""
		}
		out = append(out, c)
	}
	if !strings.HasPrefix(out[2], "[Gateway record of your previous reply: no tool call was made") || !strings.HasSuffix(out[2], "\n\nis it gone?") {
		t.Errorf("message after the false claim: %q", out[2])
	}
	if !strings.Contains(out[4], "Bash `rm a.json` ok") {
		t.Errorf("message after the real delete: %q", out[4])
	}
	if out[0] != "delete it" || withHistoryRecord(pending, "next") != "next" {
		t.Error("messages without a record must be unchanged")
	}
}
