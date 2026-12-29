package telegram

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"conduit/internal/protocol"
)

// mockBot implements botAPI for testing
type mockBot struct {
	sendMessageCalls []*bot.SendMessageParams
	sendPhotoCalls   []*bot.SendPhotoParams
	sendVoiceCalls   []*bot.SendVoiceParams
	sendAudioCalls   []*bot.SendAudioParams
	sendMessageResp  *models.Message
	sendPhotoResp    *models.Message
	sendMessageErr   error
	sendPhotoErr     error
	sendVoiceErr     error
	sendAudioErr     error
}

func (m *mockBot) Start(ctx context.Context)        {}
func (m *mockBot) StartWebhook(ctx context.Context) {}

func (m *mockBot) SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
	m.sendMessageCalls = append(m.sendMessageCalls, params)
	resp := m.sendMessageResp
	if resp == nil {
		resp = &models.Message{ID: 1}
	}
	return resp, m.sendMessageErr
}

func (m *mockBot) SendPhoto(ctx context.Context, params *bot.SendPhotoParams) (*models.Message, error) {
	m.sendPhotoCalls = append(m.sendPhotoCalls, params)
	resp := m.sendPhotoResp
	if resp == nil {
		resp = &models.Message{ID: 1}
	}
	return resp, m.sendPhotoErr
}

func (m *mockBot) SendVoice(ctx context.Context, params *bot.SendVoiceParams) (*models.Message, error) {
	m.sendVoiceCalls = append(m.sendVoiceCalls, params)
	if m.sendVoiceErr != nil {
		return nil, m.sendVoiceErr
	}
	return &models.Message{ID: 1}, nil
}

func (m *mockBot) SendAudio(ctx context.Context, params *bot.SendAudioParams) (*models.Message, error) {
	m.sendAudioCalls = append(m.sendAudioCalls, params)
	if m.sendAudioErr != nil {
		return nil, m.sendAudioErr
	}
	return &models.Message{ID: 1}, nil
}

func (m *mockBot) EditMessageText(ctx context.Context, params *bot.EditMessageTextParams) (*models.Message, error) {
	return &models.Message{ID: 1}, nil
}

func (m *mockBot) DeleteMessage(ctx context.Context, params *bot.DeleteMessageParams) (bool, error) {
	return true, nil
}

func (m *mockBot) GetMe(ctx context.Context) (*models.BotFullInfo, error) {
	return &models.BotFullInfo{ID: 1, Username: "testbot"}, nil
}

func (m *mockBot) AnswerCallbackQuery(ctx context.Context, params *bot.AnswerCallbackQueryParams) (bool, error) {
	return true, nil
}

func (m *mockBot) SendChatAction(ctx context.Context, params *bot.SendChatActionParams) (bool, error) {
	return true, nil
}

func (m *mockBot) SetMyCommands(ctx context.Context, params *bot.SetMyCommandsParams) (bool, error) {
	return true, nil
}

func (m *mockBot) GetFile(ctx context.Context, params *bot.GetFileParams) (*models.File, error) {
	return &models.File{}, nil
}

func (m *mockBot) FileDownloadLink(f *models.File) string {
	return ""
}

func newTestAdapter(mb *mockBot) *Adapter {
	ctx, cancel := context.WithCancel(context.Background())
	return &Adapter{
		id:     "test",
		name:   "test-adapter",
		bot:    mb,
		ctx:    ctx,
		cancel: cancel,
	}
}

func TestSendMessage_TextOnly(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID:   "12345",
		Text:     "hello world",
		Metadata: map[string]string{},
	})

	require.NoError(t, err)
	assert.Len(t, mb.sendPhotoCalls, 0, "should not call SendPhoto for text messages")
	assert.Len(t, mb.sendMessageCalls, 1, "should call SendMessage once")
	assert.Equal(t, int64(12345), mb.sendMessageCalls[0].ChatID)
}

func TestSendMessage_NilMetadata(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "hello",
	})

	require.NoError(t, err)
	assert.Len(t, mb.sendPhotoCalls, 0)
	assert.Len(t, mb.sendMessageCalls, 1)
}

func TestSendMessage_Photo(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	// Create a temp image file
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "test.png")
	imgData := []byte("fake-png-data")
	require.NoError(t, os.WriteFile(imgPath, imgData, 0644))

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "Check this out",
		Metadata: map[string]string{
			"image_path": imgPath,
		},
	})

	require.NoError(t, err)
	assert.Len(t, mb.sendMessageCalls, 0, "should not call SendMessage for photo")
	assert.Len(t, mb.sendPhotoCalls, 1, "should call SendPhoto once")

	call := mb.sendPhotoCalls[0]
	assert.Equal(t, int64(12345), call.ChatID)
	assert.Equal(t, "Check this out", call.Caption)
	assert.Equal(t, models.ParseModeMarkdownV1, call.ParseMode)

	// Verify the uploaded file data
	upload, ok := call.Photo.(*models.InputFileUpload)
	require.True(t, ok, "Photo should be an InputFileUpload")
	assert.Equal(t, "test.png", upload.Filename)
	data, err := io.ReadAll(upload.Data)
	require.NoError(t, err)
	assert.Equal(t, imgData, data)
}

func TestSendMessage_PhotoNoCaption(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "photo.jpg")
	require.NoError(t, os.WriteFile(imgPath, []byte("jpg-data"), 0644))

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "",
		Metadata: map[string]string{
			"image_path": imgPath,
		},
	})

	require.NoError(t, err)
	assert.Len(t, mb.sendPhotoCalls, 1)
	assert.Equal(t, "", mb.sendPhotoCalls[0].Caption)
}

func TestSendMessage_PhotoWithReplyTo(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "reply.png")
	require.NoError(t, os.WriteFile(imgPath, []byte("data"), 0644))

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "replying with image",
		Metadata: map[string]string{
			"image_path":          imgPath,
			"reply_to_message_id": "42",
		},
	})

	require.NoError(t, err)
	require.Len(t, mb.sendPhotoCalls, 1)
	require.NotNil(t, mb.sendPhotoCalls[0].ReplyParameters)
	assert.Equal(t, 42, mb.sendPhotoCalls[0].ReplyParameters.MessageID)
}

func TestSendMessage_PhotoWithParseMode(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "styled.png")
	require.NoError(t, os.WriteFile(imgPath, []byte("data"), 0644))

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "<b>bold caption</b>",
		Metadata: map[string]string{
			"image_path": imgPath,
			"parse_mode": "HTML",
		},
	})

	require.NoError(t, err)
	require.Len(t, mb.sendPhotoCalls, 1)
	assert.Equal(t, models.ParseMode("HTML"), mb.sendPhotoCalls[0].ParseMode)
}

func TestSendMessage_PhotoMissingFile(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "caption",
		Metadata: map[string]string{
			"image_path": "/tmp/does-not-exist-12345.png",
		},
	})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read image file")
	assert.Len(t, mb.sendPhotoCalls, 0, "should not call SendPhoto when file is missing")
}

func TestSendMessage_PhotoSendError(t *testing.T) {
	mb := &mockBot{
		sendPhotoErr: fmt.Errorf("telegram API error"),
	}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "err.png")
	require.NoError(t, os.WriteFile(imgPath, []byte("data"), 0644))

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345",
		Text:   "caption",
		Metadata: map[string]string{
			"image_path": imgPath,
		},
	})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to send photo")
}

func TestSendMessage_InvalidChatID(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "not-a-number",
		Text:   "hello",
		Metadata: map[string]string{
			"image_path": "/tmp/img.png",
		},
	})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid chat ID")
}

func TestSendMessage_WithMediaProtocol(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID:   "12345",
		Text:     "Here is your voice message:\nMEDIA:voice:SGVsbG8gV29ybGQ=\nEnjoy!",
		Metadata: map[string]string{},
	})

	require.NoError(t, err)
	// Should have sent a voice message
	assert.Len(t, mb.sendVoiceCalls, 1)
	assert.Equal(t, int64(12345), mb.sendVoiceCalls[0].ChatID)
	// Should have sent the remaining text
	assert.Len(t, mb.sendMessageCalls, 1)
	assert.Contains(t, mb.sendMessageCalls[0].Text, "Here is your voice message:")
	assert.Contains(t, mb.sendMessageCalls[0].Text, "Enjoy!")
	// MEDIA line should be removed from text
	assert.NotContains(t, mb.sendMessageCalls[0].Text, "MEDIA:")
}

func TestSendMessage_MediaOnly(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID:   "12345",
		Text:     "MEDIA:voice:SGVsbG8gV29ybGQ=",
		Metadata: map[string]string{},
	})

	require.NoError(t, err)
	// Should have sent a voice message
	assert.Len(t, mb.sendVoiceCalls, 1)
	// Should NOT have sent a text message (no text remaining)
	assert.Len(t, mb.sendMessageCalls, 0)
}

func TestSendMessage_MediaWithCaption(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID:   "12345",
		Text:     "MEDIA:voice:SGVsbG8=|Voice memo for you",
		Metadata: map[string]string{},
	})

	require.NoError(t, err)
	require.Len(t, mb.sendVoiceCalls, 1)
	assert.Equal(t, "Voice memo for you", mb.sendVoiceCalls[0].Caption)
}

func TestSendMessage_TTSToolOutput(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()

	// Create a temporary audio file
	tmpDir := t.TempDir()
	audioPath := filepath.Join(tmpDir, "tts_test.ogg")
	require.NoError(t, os.WriteFile(audioPath, []byte("fake-ogg-data"), 0644))

	err := adapter.SendMessage(&protocol.OutgoingMessage{
		UserID:   "12345",
		Text:     fmt.Sprintf("Here's the audio:\nMEDIA: %s\nDone!", audioPath),
		Metadata: map[string]string{},
	})

	require.NoError(t, err)
	// Should have sent a voice message from the file path
	assert.Len(t, mb.sendVoiceCalls, 1)
	// Should have sent the remaining text
	assert.Len(t, mb.sendMessageCalls, 1)
	assert.Contains(t, mb.sendMessageCalls[0].Text, "Here's the audio:")
	assert.Contains(t, mb.sendMessageCalls[0].Text, "Done!")
}

// Metadata parse_mode "" sends the text as it is: a link keeps its
// underscores.
func TestSendMessage_PlainText(t *testing.T) {
	mb := &mockBot{}
	adapter := newTestAdapter(mb)
	defer adapter.cancel()
	text := "Open:\n\nhttps://accounts.example.com/auth?redirect_uri=x&code_challenge=y_z"
	require.NoError(t, adapter.SendMessage(&protocol.OutgoingMessage{
		UserID: "12345", Text: text, Metadata: map[string]string{"parse_mode": ""},
	}))
	require.Len(t, mb.sendMessageCalls, 1)
	assert.Equal(t, text, mb.sendMessageCalls[0].Text)
	assert.Empty(t, mb.sendMessageCalls[0].ParseMode)
}
