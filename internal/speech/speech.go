// Package speech synthesizes voice audio for clients that ask the gateway
// to speak (the hybrid voice path). Standard-library only.
package speech

import (
	"context"
	"io"
)

// Request describes one utterance.
type Request struct {
	Text   string
	Voice  string  // provider voice id; empty = provider default
	Format string  // "mp3", "wav", "opus", "aac", "flac", "pcm"; empty = provider default
	Speed  float64 // 0 = provider default
}

// Audio is a synthesized stream. The caller must Close it.
type Audio struct {
	Body        io.ReadCloser
	ContentType string
}

// Synthesizer turns text into audio.
type Synthesizer interface {
	Synthesize(ctx context.Context, req Request) (*Audio, error)
}

// ContentTypeFor maps a format name to its MIME type.
func ContentTypeFor(format string) string {
	switch format {
	case "mp3", "":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "opus":
		return "audio/ogg"
	case "aac":
		return "audio/aac"
	case "flac":
		return "audio/flac"
	case "pcm":
		return "audio/pcm"
	}
	return "application/octet-stream"
}

// ValidFormat reports whether format is one Request.Format accepts.
func ValidFormat(format string) bool {
	switch format {
	case "", "mp3", "wav", "opus", "aac", "flac", "pcm":
		return true
	}
	return false
}
