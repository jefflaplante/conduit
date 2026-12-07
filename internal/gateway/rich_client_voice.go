package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"conduit/internal/media"
	"conduit/internal/speech"
	"conduit/internal/stt"
)

// Voice endpoints for rich clients. A client normally recognizes and
// speaks on-device; these are the server half of the hybrid path, used
// when the user prefers the gateway's models. Audio is processed in memory
// and never written to disk or to the transcript.

// initVoice keeps the transcriber the channels already use and builds the
// synthesizer when voice.tts is configured.
func (g *Gateway) initVoice(transcriber stt.Transcriber) {
	g.transcriber = transcriber

	tts := g.config.Voice.TTS
	if !tts.Enabled {
		return
	}
	switch provider := strings.ToLower(tts.Provider); provider {
	case "", "openai":
		g.synthesizer = speech.NewOpenAISynthesizer(speech.OpenAIOptions{
			APIKey:  tts.APIKey,
			BaseURL: tts.BaseURL,
			Model:   tts.Model,
			Voice:   tts.Voice,
			Format:  tts.Format,
			// A local model with streaming off answers only when the whole
			// utterance is done (conduit-voice-write-deadline-dw6x).
			HeaderTimeout: tts.GetResponseTimeout(),
		})
	default:
		g.logger.Error("voice.tts disabled: unknown provider", "provider", provider)
	}
}

// handleVoiceCapabilities tells a client which server-side voice paths
// exist so it can choose between them and on-device processing.
func (g *Gateway) handleVoiceCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	format := g.config.Voice.TTS.Format
	if format == "" {
		format = "mp3"
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"stt":             g.transcriber != nil,
		"tts":             g.synthesizer != nil,
		"tts_format":      format,
		"max_audio_bytes": g.config.Voice.GetMaxAudioBytes(),
		"max_text_chars":  g.config.Voice.TTS.GetMaxTextChars(),
		"surface":         g.surface != nil,
		// Whether this gateway takes image uploads and serves images.
		"media":           g.media != nil,
		"max_image_bytes": media.DefaultMaxBytes,
	})
}

// handleVoiceTranscribe accepts one utterance as the raw request body
// (Content-Type names the audio format) and returns {"text": "..."}.
func (g *Gateway) handleVoiceTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if g.transcriber == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "speech-to-text is not configured")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "audio/") {
		writeJSONError(w, http.StatusUnsupportedMediaType, "Content-Type must be an audio/* type")
		return
	}
	audio, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "audio exceeds the configured limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "could not read audio")
		return
	}
	if len(audio) == 0 {
		writeJSONError(w, http.StatusBadRequest, "empty audio")
		return
	}
	// The write deadline started when the request headers arrived, so a
	// slow upload plus the transcriber's own time limit can use up the
	// server's 60s WriteTimeout before the answer is written. Give the
	// answer its own budget, as handleVoiceSpeak does.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(voiceTranscribeBudget())); err != nil {
		g.logger.Warn("voice transcribe: cannot extend write deadline", "error", err)
	}
	text, err := g.transcriber.Transcribe(r.Context(), audio, mediaType)
	if err != nil {
		g.logger.Warn("voice transcription failed", "error", err, "bytes", len(audio))
		writeJSONError(w, http.StatusBadGateway, "transcription failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": strings.TrimSpace(text)})
}

// voiceTranscribeBudget is the write deadline handleVoiceTranscribe grants
// once the audio has been read. The transcriber bounds itself (30s today);
// this only has to outlast it.
func voiceTranscribeBudget() time.Duration {
	return 2 * time.Minute
}

// voiceSpeakBudget is the write deadline handleVoiceSpeak grants a
// synthesis. Local CPU synthesis of long replies can run minutes; the
// deadline must outlive it (bd-tgy6: same fix for long AI turns).
func voiceSpeakBudget() time.Duration {
	return 10 * time.Minute
}

// voiceSpeakRequest is the body of POST /api/voice/speak.
type voiceSpeakRequest struct {
	Text   string  `json:"text"`
	Voice  string  `json:"voice,omitempty"`
	Format string  `json:"format,omitempty"`
	Speed  float64 `json:"speed,omitempty"`
}

// handleVoiceSpeak synthesizes {"text": ...} and streams the audio back.
func (g *Gateway) handleVoiceSpeak(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if g.synthesizer == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "speech synthesis is not configured")
		return
	}
	var req voiceSpeakRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.Text = strings.TrimSpace(req.Text)
	if req.Text == "" {
		writeJSONError(w, http.StatusBadRequest, "text is required")
		return
	}
	if limit := g.config.Voice.TTS.GetMaxTextChars(); utf8.RuneCountInString(req.Text) > limit {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "text exceeds the configured limit")
		return
	}
	if !speech.ValidFormat(req.Format) {
		writeJSONError(w, http.StatusBadRequest, "unsupported format")
		return
	}
	if req.Speed != 0 && (req.Speed < 0.25 || req.Speed > 4) {
		writeJSONError(w, http.StatusBadRequest, "speed must be between 0.25 and 4")
		return
	}

	// Voice synthesis runs on local CPU and can take far longer than the
	// server's 60s WriteTimeout for long replies; the deadline covers the
	// entire streamed response. Without this, the server closes the
	// connection mid-flight, the client gets truncated audio it cannot
	// play, and falls back to on-device speech (bd-tgy6's failure mode,
	// on the voice path). The budget far exceeds any observed synthesis.
	if rc := http.NewResponseController(w); rc != nil {
		if err := rc.SetWriteDeadline(time.Now().Add(voiceSpeakBudget())); err != nil {
			g.logger.Warn("voice speak: cannot extend write deadline", "error", err)
		}
	}

	audio, err := g.synthesizer.Synthesize(r.Context(), speech.Request{
		Text: req.Text, Voice: req.Voice, Format: req.Format, Speed: req.Speed,
	})
	if err != nil {
		g.logger.Warn("voice synthesis failed", "error", err, "chars", len(req.Text))
		writeJSONError(w, http.StatusBadGateway, "synthesis failed")
		return
	}
	defer audio.Body.Close()

	w.Header().Set("Content-Type", audio.ContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 16*1024)
	for {
		n, readErr := audio.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return // client went away
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}
