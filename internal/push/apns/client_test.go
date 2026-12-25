package apns

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testTeam = "ABCDE12345"
	testKey  = "KEY1234567"
)

func newTestKey(t *testing.T) *Key {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return NewKey(priv, testKey, testTeam)
}

func writeP8(t *testing.T, priv any, mode os.FileMode) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "k.p8")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadKey(t *testing.T) {
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if _, err := LoadKey(writeP8(t, p256, 0o600), testKey, testTeam); err != nil {
		t.Fatalf("P-256 0600: %v", err)
	}
	if _, err := LoadKey(writeP8(t, p256, 0o640), testKey, testTeam); err == nil || !strings.Contains(err.Error(), "read by others") {
		t.Fatalf("group-readable key accepted: %v", err)
	}
	if _, err := LoadKey(writeP8(t, p384, 0o600), testKey, testTeam); err == nil {
		t.Fatal("P-384 key accepted")
	}
	if _, err := LoadKey(writeP8(t, p256, 0o600), "short", testTeam); err == nil {
		t.Fatal("bad key id accepted")
	}
	empty := filepath.Join(t.TempDir(), "e.p8")
	_ = os.WriteFile(empty, nil, 0o600)
	if _, err := LoadKey(empty, testKey, testTeam); err == nil {
		t.Fatal("empty file accepted")
	}
	k, _ := LoadKey(writeP8(t, p256, 0o600), testKey, testTeam)
	for _, s := range []string{fmt.Sprint(k), fmt.Sprintf("%v %+v %#v %s", k, k, k, k)} {
		if strings.Contains(s, "D:") || strings.Contains(s, testKey) {
			t.Fatalf("key printed: %s", s)
		}
	}
}

func TestSignToken(t *testing.T) {
	k := newTestKey(t)
	now := time.Unix(1_800_000_000, 0)
	tok, err := SignToken(k, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	dec := base64.RawURLEncoding
	var hdr map[string]string
	var cl map[string]any
	b, _ := dec.DecodeString(parts[0])
	_ = json.Unmarshal(b, &hdr)
	b, _ = dec.DecodeString(parts[1])
	_ = json.Unmarshal(b, &cl)
	if hdr["alg"] != "ES256" || hdr["kid"] != testKey || len(hdr) != 2 {
		t.Fatalf("header %v", hdr)
	}
	if cl["iss"] != testTeam || cl["iat"].(float64) != float64(now.Unix()) || len(cl) != 2 {
		t.Fatalf("claims %v", cl)
	}
	sig, _ := dec.DecodeString(parts[2])
	if len(sig) != 64 {
		t.Fatalf("signature is %d bytes, want raw r||s 64", len(sig))
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&k.priv.PublicKey, sum[:], r, s) {
		t.Fatal("signature does not verify")
	}
}

// fakeAPNs is an HTTP/2 TLS server that records requests.
type fakeAPNs struct {
	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []*http.Request
	bodies [][]byte
	answer func(r *http.Request) (int, string)
}

func newFake(t *testing.T) *fakeAPNs {
	f := &fakeAPNs{answer: func(*http.Request) (int, string) { return 200, "" }}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, r)
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		code, reason := f.answer(r)
		w.Header().Set("apns-id", r.Header.Get("apns-id"))
		w.WriteHeader(code)
		if reason != "" {
			fmt.Fprintf(w, `{"reason":%q,"timestamp":1800000000000}`, reason)
		}
	}))
	f.srv.EnableHTTP2 = true
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPNs) client(t *testing.T, opts ...Option) *Client {
	roots := x509.NewCertPool()
	roots.AddCert(f.srv.Certificate())
	return NewClient(Sandbox, newTestKey(t), append([]Option{WithBaseURL(f.srv.URL, roots)}, opts...)...)
}

func TestSendHeadersAndHTTP2(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	exp := time.Unix(1_800_000_600, 0)
	res, err := c.Send(context.Background(), Request{
		Token: "abcd", Topic: "com.example.aegis.ios", Priority: 10,
		Expiration: exp, CollapseID: "c0ffee", ID: "11111111-2222-4333-8444-555555555555",
		Payload: []byte(`{"aps":{}}`),
	})
	if err != nil || res.Status != 200 || Classify(res) != Accepted {
		t.Fatalf("send: %v %+v", err, res)
	}
	r := f.reqs[0]
	if r.ProtoMajor != 2 {
		t.Fatalf("protocol HTTP/%d, want 2", r.ProtoMajor)
	}
	want := map[string]string{
		"Apns-Topic": "com.example.aegis.ios", "Apns-Push-Type": "alert", "Apns-Priority": "10",
		"Apns-Expiration": "1800000600", "Apns-Collapse-Id": "c0ffee",
		"Apns-Id": "11111111-2222-4333-8444-555555555555",
	}
	for k, v := range want {
		if got := r.Header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if r.Method != http.MethodPost || r.URL.Path != "/3/device/abcd" {
		t.Errorf("%s %s", r.Method, r.URL.Path)
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "bearer ") {
		t.Errorf("authorization %q", r.Header.Get("Authorization"))
	}
	if string(f.bodies[0]) != `{"aps":{}}` {
		t.Errorf("body %s", f.bodies[0])
	}
}

func TestTokenReuseAndRefresh(t *testing.T) {
	f := newFake(t)
	now := time.Unix(1_800_000_000, 0)
	c := f.client(t, WithClock(func() time.Time { return now }))
	send := func() string {
		_, err := c.Send(context.Background(), Request{Token: "ab", Topic: "t"})
		if err != nil {
			t.Fatal(err)
		}
		return f.reqs[len(f.reqs)-1].Header.Get("Authorization")
	}
	a := send()
	now = now.Add(49 * time.Minute)
	if send() != a {
		t.Fatal("token re-signed before 50 minutes")
	}
	now = now.Add(2 * time.Minute)
	b := send()
	if b == a {
		t.Fatal("token not re-signed after 50 minutes")
	}
	now = now.Add(45 * time.Minute)
	c.HoldToken()
	now = now.Add(10 * time.Minute) // 55 minutes old, but held
	if send() != b {
		t.Fatal("token re-signed while held")
	}
}

func TestExpiredProviderTokenRetriesOnce(t *testing.T) {
	f := newFake(t)
	now := time.Unix(1_800_000_000, 0)
	c := f.client(t, WithClock(func() time.Time { return now }))
	f.answer = func(*http.Request) (int, string) { return 403, "ExpiredProviderToken" }
	_, _ = c.Send(context.Background(), Request{Token: "ab", Topic: "t"})
	if len(f.reqs) != 1 {
		t.Fatalf("fresh token retried: %d requests", len(f.reqs))
	}
	now = now.Add(30 * time.Minute)
	res, _ := c.Send(context.Background(), Request{Token: "ab", Topic: "t"})
	if len(f.reqs) != 3 || Classify(res) != ProviderFault {
		t.Fatalf("want one retry with a new token: %d requests, %v", len(f.reqs), Classify(res))
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		status int
		reason string
		want   Outcome
	}{
		{200, "", Accepted},
		{410, "Unregistered", DropDevice},
		{410, "ExpiredToken", DropDevice},
		{400, "BadDeviceToken", DropDevice},
		{400, "DeviceTokenNotForTopic", DropDevice},
		{400, "TopicDisallowed", DropDevice},
		{400, "BadCollapseId", Bug},
		{400, "PayloadEmpty", Bug},
		{403, "InvalidProviderToken", ProviderFault},
		{403, "BadEnvironmentKeyIdInToken", ProviderFault},
		{413, "PayloadTooLarge", Bug},
		{429, "TooManyRequests", DeviceBusy},
		{429, "TooManyProviderTokenUpdates", ProviderFault},
		{500, "InternalServerError", Retry},
		{503, "ServiceUnavailable", Retry},
	}
	for _, c := range cases {
		if got := Classify(Response{Status: c.status, Reason: c.reason}); got != c.want {
			t.Errorf("%d %s = %v, want %v", c.status, c.reason, got, c.want)
		}
	}
}

func TestGoneTimestamp(t *testing.T) {
	f := newFake(t)
	f.answer = func(*http.Request) (int, string) { return 410, "Unregistered" }
	res, err := f.client(t).Send(context.Background(), Request{Token: "ab", Topic: "t"})
	if err != nil || res.Reason != "Unregistered" || res.Timestamp.UnixMilli() != 1800000000000 {
		t.Fatalf("%v %+v", err, res)
	}
}
