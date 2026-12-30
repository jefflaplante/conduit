package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One room of an invented house: ten feet square, up is north.
const drawing = "0\nSECTION\n2\nHEADER\n9\n$INSUNITS\n70\n2\n0\nENDSEC\n0\nSECTION\n2\nENTITIES\n" +
	"0\nLWPOLYLINE\n8\nPolycam-Floor_1-Floors\n90\n4\n70\n1\n10\n0\n20\n0\n10\n10\n20\n0\n10\n10\n20\n10\n10\n0\n20\n10\n" +
	"0\nMTEXT\n8\nPolycam-Floor_1-Labels-Rooms\n10\n5\n20\n5\n1\nDen\n0\nENDSEC\n0\nEOF\n"

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := root()
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestCommands(t *testing.T) {
	dir := t.TempDir()
	at := func(n string) string { return filepath.Join(dir, n) }
	if err := os.WriteFile(at("a.dxf"), []byte(drawing), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(t, "init", at("a.dxf"), "-o", at("f.json")); err != nil {
		t.Fatal(out, err)
	}
	// The owner's work in it is never overwritten.
	if _, err := run(t, "init", at("a.dxf"), "-o", at("f.json")); err == nil || !strings.Contains(err.Error(), "there already") {
		t.Errorf("a second init: %v", err)
	}
	out, err := run(t, "convert", at("a.dxf"), "--fixes", at("f.json"), "-o", at("h.json"), "--preview", at("h.html"))
	if err != nil || !strings.Contains(out, "1 rooms") || !strings.Contains(out, "conduit house import") {
		t.Fatal(out, err)
	}
	for _, n := range []string{"h.json", "h.html", "f.json"} {
		if i, err := os.Stat(at(n)); err != nil || i.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", n, i, err)
		}
	}
	if err := os.WriteFile(at("bad.json"), []byte(`{"flors":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "convert", at("a.dxf"), "--fixes", at("bad.json"), "-o", at("no.json")); err == nil || !strings.Contains(err.Error(), "bad.json") {
		t.Errorf("bad fixes: %v", err)
	}
	if _, err := os.Stat(at("no.json")); err == nil {
		t.Error("a failed run wrote a plan")
	}
}
