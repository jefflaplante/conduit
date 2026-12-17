package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPostPluginsRedraw(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		_ = json.NewEncoder(w).Encode(map[string]any{"drawn": 3, "fresh": 1, "failed": []string{"plugin.acme.broken"}})
	}))
	defer srv.Close()

	ans, status, err := postPluginsRedraw(srv.URL, "tok", []byte(`{"plugin":"acme","page":""}`))
	if err != nil || status != http.StatusOK {
		t.Fatalf("post: %d %v", status, err)
	}
	if gotAuth != "Bearer tok" || gotBody != `{"plugin":"acme","page":""}` {
		t.Fatalf("sent auth %q body %q", gotAuth, gotBody)
	}
	if got, want := redrawSummary(ans), "3 tiles drawn, 1 already fresh, 1 showing an error: plugin.acme.broken"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}

func TestPostPluginsRedrawRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	ans, status, err := postPluginsRedraw(srv.URL, "bad", nil)
	if err != nil || status != http.StatusUnauthorized || ans.Error != "Unauthorized" {
		t.Fatalf("refusal: %d %+v %v", status, ans, err)
	}
}

func TestRedrawSummary(t *testing.T) {
	for want, a := range map[string]pluginsRedrawAnswer{
		"No plugin tiles to draw.":       {},
		"1 tile drawn":                   {Drawn: 1},
		"0 tiles drawn, 2 already fresh": {Fresh: 2},
	} {
		if got := redrawSummary(a); got != want {
			t.Errorf("summary(%+v) = %q, want %q", a, got, want)
		}
	}
}
