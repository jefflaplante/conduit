package ha

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"conduit/internal/entities"
)

const testToken = "tok-SYNTHETIC-1234567890"

func TestConfigValidate(t *testing.T) {
	good := Config{Enabled: true, URL: "https://ha.example.com:8123/", Token: testToken}
	if err := good.Validate(); err != nil {
		t.Fatalf("good config refused: %v", err)
	}
	if u, _ := good.BaseURL(); u != "https://ha.example.com:8123" {
		t.Errorf("BaseURL = %q", u)
	}
	if err := (Config{}).Validate(); err != nil {
		t.Errorf("disabled empty config refused: %v", err)
	}
	bad := map[string]Config{
		"no url":         {Enabled: true, Token: testToken},
		"ftp":            {Enabled: true, URL: "ftp://ha.example.com", Token: testToken},
		"no host":        {Enabled: true, URL: "http://", Token: testToken},
		"user info":      {Enabled: true, URL: "http://u:p@ha.example.com", Token: testToken},
		"query":          {Enabled: true, URL: "http://ha.example.com/?a=b", Token: testToken},
		"relative":       {Enabled: true, URL: "ha.example.com", Token: testToken},
		"no token":       {Enabled: true, URL: "http://ha.example.com", Token: "  "},
		"newline token":  {Enabled: true, URL: "http://ha.example.com", Token: "a\nb"},
		"zigbee":         {URL: "http://ha.example.com", Zigbee: "both"},
		"widen domain":   {Domains: []string{"media_player"}},
		"bad pattern":    {Exclude: []string{"sensor.[a]"}},
		"upper pattern":  {Exclude: []string{"Sensor.*"}},
		"empty pattern":  {Exclude: []string{""}},
		"negative max":   {MaxEntities: -1},
		"huge max":       {MaxEntities: maxMaxEntities + 1},
		"bad name":       {Name: "Home Assistant"},
		"disabled bad u": {URL: "gopher://x"},
	}
	for name, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (Config{Domains: []string{"light", "sensor"}, Exclude: []string{"sensor.*_linkquality"}}).Validate(); err != nil {
		t.Errorf("narrowed domains refused: %v", err)
	}
}

func TestConfigNeverShowsToken(t *testing.T) {
	c := Config{Enabled: true, URL: "http://ha.example.com", Token: testToken}
	var outs []string
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		outs = append(outs, fmt.Sprintf(f, c), fmt.Sprintf(f, &c))
	}
	outs = append(outs, fmt.Sprintf("%+v", struct{ HA Config }{c}), c.String(), c.GoString())
	b, err := json.Marshal(c)
	must(t, err)
	outs = append(outs, string(b))
	b, err = json.Marshal(struct {
		HA *Config `json:"home_assistant"`
	}{&c})
	must(t, err)
	outs = append(outs, string(b))
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("cfg", "ha", c)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("cfg", "ha", c)
	outs = append(outs, buf.String())
	for _, o := range outs {
		if strings.Contains(o, testToken) {
			t.Fatalf("token leaked: %s", o)
		}
	}
	if !strings.Contains(string(b), entities.SecretPlaceholder) {
		t.Errorf("MarshalJSON does not show the placeholder: %s", b)
	}
	if c.TokenSecret().Reveal() != testToken {
		t.Error("TokenSecret lost the token")
	}
	var back Config
	must(t, json.Unmarshal([]byte(`{"enabled":true,"url":"http://h.example.com","token":"x","zigbee":"home_assistant","max_entities":10}`), &back))
	if back.Token != "x" || back.Zigbee != ZigbeeViaHA || back.MaxEntities != 10 {
		t.Errorf("decode: %+v", back.redact())
	}
}
