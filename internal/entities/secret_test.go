package entities

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const testSecret = "QZXW-7731"

// No way of printing or encoding a Secret, or a Request holding one, by
// value or by pointer, shows the value.
func TestSecretNeverPrinted(t *testing.T) {
	s := NewSecret(testSecret)
	req := Request{Origin: OriginTap, Conn: "c1", ConfirmToken: NewSecret("ct_" + testSecret), Code: s,
		Command: Command{Entity: "alarm_control_panel.house", Action: ActionDisarm}}
	var out []string
	for _, v := range []any{s, &s, req, &req} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			out = append(out, fmt.Sprintf(verb, v))
		}
		var buf bytes.Buffer
		slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "v", v, slog.Any("any", v))
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "v", v)
		out = append(out, buf.String())
	}
	for _, v := range []any{s, &s} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
		tb, _ := s.MarshalText()
		out = append(out, string(tb))
	}
	for _, o := range out {
		if strings.Contains(o, testSecret) {
			t.Fatalf("secret printed: %s", o)
		}
	}
	if !strings.Contains(fmt.Sprintf("%v", s), SecretPlaceholder) || s.Reveal() != testSecret || s.Len() != len(testSecret) || s.IsZero() {
		t.Fatal("secret accessors")
	}
}

func TestSecretUnmarshal(t *testing.T) {
	var v struct {
		Code Secret `json:"code"`
	}
	if err := json.Unmarshal([]byte(`{"code":"`+testSecret+`"}`), &v); err != nil || v.Code.Reveal() != testSecret {
		t.Fatalf("%v %v", err, v.Code.Reveal())
	}
	if err := json.Unmarshal([]byte(`{"code":null}`), &v); err != nil || !v.Code.IsZero() {
		t.Fatalf("null: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"code":42}`), &v); err == nil || strings.Contains(err.Error(), "42") {
		t.Fatalf("number: %v", err)
	}
}

func TestCommanderConfirmations(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	f.tap("c1", "cover.garage_door", ActionOpen, nil, "", "")
	if n := f.cmd.Confirmations("c1"); n != 1 {
		t.Fatalf("%d", n)
	}
	f.clock.Add(61e9)
	if n := f.cmd.Confirmations("c1"); n != 0 {
		t.Fatalf("expired counted: %d", n)
	}
}
