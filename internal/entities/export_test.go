package entities

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestCleanName(t *testing.T) {
	cases := map[string]string{
		"":                       "",
		"  Kitchen \t ceiling\n": "Kitchen ceiling",
		"Hall\u202eway\u200b":    "Hallway",
		"Line\u2028break":        "Line break",
		"\x00\x01":               "",
		strings.Repeat("a", 200): strings.Repeat("a", maxNameRunes),
		"bad \xff utf8":          "bad utf8",
	}
	for in, want := range cases {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanState(t *testing.T) {
	if got := CleanState(strings.Repeat("x", 100)); len([]rune(got)) != maxStateRunes {
		t.Errorf("CleanState did not clip to %d runes: %d", maxStateRunes, len([]rune(got)))
	}
	if got := CleanState(" 21.5 "); got != "21.5" {
		t.Errorf("CleanState trimmed wrongly: %q", got)
	}
}

func TestNumber(t *testing.T) {
	ok := []any{1.5, float32(2), 3, int32(4), int64(5), uint8(6), json.Number("7.25")}
	for _, v := range ok {
		if _, good := Number(v); !good {
			t.Errorf("Number(%#v) refused", v)
		}
	}
	bad := []any{nil, "1", true, math.NaN(), math.Inf(1), json.Number("x"), map[string]any{}}
	for _, v := range bad {
		if _, good := Number(v); good {
			t.Errorf("Number(%#v) accepted", v)
		}
	}
}

func TestErrCodeRequired(t *testing.T) {
	err := fmt.Errorf("alarm_control_panel.house: %w", ErrCodeRequired)
	if !errors.Is(err, ErrCodeRequired) || CodeOf(err) != CodeInvalid || errors.Is(err, ErrWrongCode) {
		t.Errorf("ErrCodeRequired wrapped: is=%v code=%s", errors.Is(err, ErrCodeRequired), CodeOf(err))
	}
}
