package main

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"conduit/internal/members"
)

var inviteConfig = strings.Replace(memberLimitsConfig, `"port": 18789,`,
	`"port": 18789, "tls": {"enabled": true, "port": 18790, "hosts": ["conduit.example.com"]},`, 1)

var inviteURL = regexp.MustCompile(`aegis://invite\?\S+`)

func TestMemberInviteLink(t *testing.T) {
	root, run := memberCLI(t, inviteConfig)
	if _, err := run("add", "alice"); err != nil {
		t.Fatal(err)
	}
	invite := func(args ...string) url.Values {
		t.Helper()
		out, err := run(append([]string{"invite", "alice"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if strings.Contains(out, "conduit_v1_") {
			t.Errorf("a token in %s", out)
		}
		u, err := url.Parse(inviteURL.FindString(out))
		if err != nil || u.Host != "invite" {
			t.Fatalf("no link in %s", out)
		}
		return u.Query()
	}
	q := invite()
	if q.Get("u") != "https://conduit.example.com:18790" || len(q.Get("p")) != 64 || q.Has("t") {
		t.Errorf("link %v", q)
	}
	// Good once, for alice, with a token that does not expire.
	if inv, err := members.TakeInvite(root, q.Get("c"), time.Now()); err != nil || inv.Principal != "m_alice" || inv.TokenLifetime != 0 {
		t.Errorf("%+v %v", inv, err)
	}
	// Behind another port or name the certificate is somebody else's.
	if q := invite("--url", "https://home.example.com/", "--expires-in", "30d"); q.Get("u") != "https://home.example.com" || q.Has("p") {
		t.Errorf("another address: %v", q)
	}
	if q := invite("--url", "https://home.example.com", "--pin"); len(q.Get("p")) != 64 {
		t.Errorf("--pin: %v", q)
	}
	if q := invite("--url", "http://conduit.tailnet.example:18789", "--tailnet"); q.Get("t") != "1" || q.Has("p") {
		t.Errorf("--tailnet: %v", q)
	}
	for _, bad := range [][]string{
		{"--url", "http://conduit.example.com:18789"}, {"--url", "conduit.example.com"}, {"--url", "https://a:b@conduit.example.com"},
		{"--valid", "48h"}, {"--valid", "0s"}, {"--expires-in", "soon"},
	} {
		if out, err := run(append([]string{"invite", "alice"}, bad...)...); err == nil {
			t.Errorf("%v: %s", bad, out)
		}
	}
	if _, err := run("invite", "bob"); err == nil {
		t.Error("an invite for nobody")
	}
	if out, err := run("invite", "alice", "--cancel"); err != nil || !strings.Contains(out, "Withdrew 3") {
		t.Errorf("cancel: %s %v", out, err)
	}
}

func TestMemberInviteNeedsAnAddress(t *testing.T) {
	_, run := memberCLI(t, "")
	if _, err := run("add", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("invite", "alice"); err == nil || !strings.Contains(err.Error(), "--url") {
		t.Errorf("no address: %v", err)
	}
}
