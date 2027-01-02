package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLANConfig(t *testing.T) {
	var c Config
	if !c.LAN.IsEnabled() {
		t.Error("not on by default")
	}
	if err := json.Unmarshal([]byte(`{"lan":{"enabled":false,"addresses":["192.0.2.10"]}}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.LAN.IsEnabled() || len(c.LAN.Addresses) != 1 {
		t.Errorf("%+v", c.LAN)
	}
	for _, path := range []string{"lan", "lan.enabled", "lan.addresses"} {
		if KeyRisk(strings.Split(path, ".")) == "" {
			t.Errorf("KeyRisk does not flag %s", path)
		}
	}
}

func TestLANAddressesAreValidated(t *testing.T) {
	problems := func(addrs ...string) error {
		var me multiError
		validateLAN(&me, LANConfig{Addresses: addrs})
		return me.toError()
	}
	if err := problems("192.0.2.10", "2001:db8::10", "gateway.example.com", "gateway"); err != nil {
		t.Errorf("good addresses refused: %v", err)
	}
	for _, bad := range []string{"", "127.0.0.1", "::1", "0.0.0.0", "169.254.1.1", "fe80::1", "224.0.0.1", "localhost",
		"http://192.0.2.10", "192.0.2.10:18789", "gate way", "a..b", "host/path", "user@host"} {
		if problems(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if problems(strings.Split(strings.Repeat("192.0.2.10,", 8)+"192.0.2.10", ",")...) == nil {
		t.Error("nine addresses accepted")
	}
}
