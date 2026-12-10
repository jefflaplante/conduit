package config

import (
	"strings"
	"testing"
)

func TestUnknownKeys(t *testing.T) {
	raw := []byte(`{
		"port": 19999,
		"maintenace": {"retention_days": 3},
		"maintenance": {"retention_days": 30, "backups": {"dir": "/srv/b", "keep_dayly": 2},
		                "scheduler": {"tasks": {"inventory": {"every": "24h", "evry": "1h"}}}},
		"Database": {"path": "gateway.db"}
	}`)
	got, err := UnknownKeys(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := "maintenace,maintenance.backups.keep_dayly,maintenance.scheduler.tasks.inventory.evry"
	if strings.Join(got, ",") != want {
		t.Fatalf("unknown = %v, want %s", got, want)
	}
	if _, err := UnknownKeys([]byte("{")); err == nil {
		t.Fatal("bad JSON accepted")
	}
}
