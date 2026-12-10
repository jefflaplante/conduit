package auth

import (
	"bytes"
	"testing"
)

func TestDeriveKey(t *testing.T) {
	a := NewTokenStorage(nil, "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	k1 := a.DeriveKey("purpose.one")
	if len(k1) != 32 {
		t.Fatalf("key length %d", len(k1))
	}
	if !bytes.Equal(k1, a.DeriveKey("purpose.one")) {
		t.Fatal("not stable")
	}
	if bytes.Equal(k1, a.DeriveKey("purpose.two")) {
		t.Fatal("purposes share a key")
	}
	b := NewTokenStorage(nil, "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100")
	if bytes.Equal(k1, b.DeriveKey("purpose.one")) {
		t.Fatal("different secrets share a key")
	}
	if bytes.Contains(k1, a.secret) {
		t.Fatal("key reveals the secret")
	}
	if (&TokenStorage{}).DeriveKey("x") != nil || (*TokenStorage)(nil).DeriveKey("x") != nil {
		t.Fatal("key without a secret")
	}
}
