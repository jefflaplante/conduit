package entities

// Helpers for sources that live outside this package (the Home Assistant
// source). They apply the same bounds the registry applies, so a source
// can decide on the cleaned value (fall back to another name when one
// cleans to nothing) instead of finding out after Apply.

// CleanName cleans untrusted text the way the registry cleans entity,
// area and device names: no control, format or line-separator characters,
// single spaces, trimmed, at most 80 runes. The result may be empty.
func CleanName(s string) string { return cleanText(s, maxNameRunes) }

// CleanState cleans untrusted text the way the registry cleans a state
// (at most 64 runes). The result may be empty.
func CleanState(s string) string { return cleanText(s, maxStateRunes) }

// Number reads a finite number from the types a decoder or a caller hands
// in (float64, float32, int, int32, int64, uint8, json.Number). NaN,
// infinities and every other type are refused.
func Number(v any) (float64, bool) { return toFloat(v) }
