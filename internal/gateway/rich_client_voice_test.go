package gateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/speech"
	"log/slog"
)

// slowSynthesizer drips audio chunks with pauses, mimicking a local CPU
// synthesizer that takes longer to produce a long reply than the server's
// WriteTimeout allows.
type slowSynthesizer struct {
	chunk  []byte
	pause  time.Duration
	chunks int
	calls  int
}

func (s *slowSynthesizer) Synthesize(ctx context.Context, req speech.Request) (*speech.Audio, error) {
	s.calls++
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i := 0; i < s.chunks; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.pause):
			}
			if _, err := pw.Write(s.chunk); err != nil {
				return
			}
		}
	}()
	return &speech.Audio{Body: pr, ContentType: "audio/mpeg"}, nil
}

func newVoiceSpeakServer(t *testing.T, synth speech.Synthesizer, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	return newVoiceServer(t, &Gateway{
		config:      &config.Config{},
		logger:      slog.New(slog.DiscardHandler),
		synthesizer: synth,
	}, writeTimeout)
}

func newVoiceServer(t *testing.T, g *Gateway, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/voice/speak", http.HandlerFunc(g.handleVoiceSpeak))
	mux.Handle("/api/voice/transcribe", http.HandlerFunc(g.handleVoiceTranscribe))
	// Configure before Start: the server goroutine reads srv.Config fields,
	// so writing WriteTimeout after Start races with it (caught by -race).
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.WriteTimeout = writeTimeout
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func voiceSpeakBody(t *testing.T, srv *httptest.Server, text string) (*http.Response, []byte) {
	t.Helper()
	body := bytes.NewBufferString(`{"text":` + quoteJSON(text) + `,"format":"mp3"}`)
	resp, err := srv.Client().Post(srv.URL+"/api/voice/speak", "application/json", body)
	if err != nil {
		t.Fatalf("POST /api/voice/speak: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, got
}

// quoteJSON encodes s as a JSON string without importing encoding/json in
// two places.
func quoteJSON(s string) string {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// The write deadline must not truncate a slow synthesis: with a 50ms
// server WriteTimeout and a synthesizer that drips for ~400ms, the client
// still receives the complete audio.
func TestVoiceSpeakSurvivesServerWriteTimeout(t *testing.T) {
	synth := &slowSynthesizer{chunk: bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, 64), pause: 50 * time.Millisecond, chunks: 8}
	srv := newVoiceSpeakServer(t, synth, 50*time.Millisecond)
	resp, got := voiceSpeakBody(t, srv, "a reply long enough to need real synthesis")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", resp.StatusCode, got)
	}
	want := bytes.Repeat(synth.chunk, synth.chunks)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes after a %v-limited server, want the full %d", len(got), 50*time.Millisecond, len(want))
	}
	if resp.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("Content-Type %q, want audio/mpeg", resp.Header.Get("Content-Type"))
	}
}

// Beyond the deadline extension, the handler keeps its validation: an
// unknown format is rejected before any synthesis happens.
func TestVoiceSpeakRejectsBadFormat(t *testing.T) {
	synth := &slowSynthesizer{}
	srv := newVoiceSpeakServer(t, synth, 0)
	body := bytes.NewBufferString(`{"text":"hello","format":"wma"}`)
	resp, err := srv.Client().Post(srv.URL+"/api/voice/speak", "application/json", body)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", resp.StatusCode)
	}
	if !strings.Contains(string(got), "unsupported format") {
		t.Fatalf("body %q, want unsupported-format error", got)
	}
	if synth.calls != 0 {
		t.Fatalf("synthesizer called %d times for an invalid request", synth.calls)
	}
}

// slowTranscriber answers after a pause longer than the server's
// WriteTimeout.
type slowTranscriber struct{ pause time.Duration }

func (s slowTranscriber) Transcribe(ctx context.Context, audio []byte, mimeType string) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(s.pause):
	}
	return " hello there ", nil
}

// A transcription slower than the server's WriteTimeout still reaches the
// client: the handler gives the answer its own write deadline.
func TestVoiceTranscribeSurvivesServerWriteTimeout(t *testing.T) {
	srv := newVoiceServer(t, &Gateway{
		config:      &config.Config{},
		logger:      slog.New(slog.DiscardHandler),
		transcriber: slowTranscriber{pause: 300 * time.Millisecond},
	}, 50*time.Millisecond)
	resp, err := srv.Client().Post(srv.URL+"/api/voice/transcribe", "audio/wav", bytes.NewReader([]byte("RIFF")))
	if err != nil {
		t.Fatalf("POST /api/voice/transcribe: %v", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), `"hello there"`) {
		t.Fatalf("status %d body %q, want 200 with the transcript", resp.StatusCode, got)
	}
}
