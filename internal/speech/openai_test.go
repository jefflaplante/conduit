package speech

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenAISynthesizeSendsExpectedRequest(t *testing.T) {
	var got openAISpeechRequest
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("AUDIO"))
	}))
	defer srv.Close()

	s := NewOpenAISynthesizer(OpenAIOptions{APIKey: "k", BaseURL: srv.URL + "/v1/", Model: "m", Voice: "v"})
	audio, err := s.Synthesize(context.Background(), Request{Text: "hello", Speed: 1.1})
	if err != nil {
		t.Fatal(err)
	}
	defer audio.Body.Close()
	data, _ := io.ReadAll(audio.Body)

	if string(data) != "AUDIO" || audio.ContentType != "audio/mpeg" {
		t.Errorf("audio = %q (%s)", data, audio.ContentType)
	}
	if path != "/v1/audio/speech" {
		t.Errorf("path = %q", path)
	}
	if auth != "Bearer k" {
		t.Errorf("auth = %q", auth)
	}
	if got.Model != "m" || got.Voice != "v" || got.Input != "hello" || got.ResponseFormat != "mp3" || got.Speed != 1.1 {
		t.Errorf("request = %+v", got)
	}
}

func TestOpenAISynthesizeRequestOverridesAndErrors(t *testing.T) {
	var got openAISpeechRequest
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header with empty key")
		}
		if status != http.StatusOK {
			http.Error(w, "quota exceeded", status)
			return
		}
		_, _ = w.Write([]byte("x")) // no Content-Type set explicitly
	}))
	defer srv.Close()
	s := NewOpenAISynthesizer(OpenAIOptions{BaseURL: srv.URL})

	audio, err := s.Synthesize(context.Background(), Request{Text: "hi", Voice: "nova", Format: "wav"})
	if err != nil {
		t.Fatal(err)
	}
	audio.Body.Close()
	if got.Voice != "nova" || got.ResponseFormat != "wav" {
		t.Errorf("overrides not applied: %+v", got)
	}

	status = http.StatusTooManyRequests
	if _, err := s.Synthesize(context.Background(), Request{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "quota") {
		t.Errorf("provider error not surfaced: %v", err)
	}
	if _, err := s.Synthesize(context.Background(), Request{Text: "  "}); err == nil {
		t.Error("empty text accepted")
	}
	if _, err := s.Synthesize(context.Background(), Request{Text: "x", Format: "exe"}); err == nil {
		t.Error("bad format accepted")
	}
}

func TestContentTypeFor(t *testing.T) {
	for format, want := range map[string]string{"": "audio/mpeg", "mp3": "audio/mpeg", "wav": "audio/wav", "opus": "audio/ogg", "zzz": "application/octet-stream"} {
		if got := ContentTypeFor(format); got != want {
			t.Errorf("ContentTypeFor(%q) = %q, want %q", format, got, want)
		}
	}
}
