package voice

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNew(t *testing.T) {
	cfg := Config{Enabled: true}
	c := New(cfg)
	if c == nil {
		t.Fatal("New() returned nil")
	}
}

func TestEnabled(t *testing.T) {
	c := New(Config{Enabled: true})
	if !c.Enabled() {
		t.Error("Enabled() should be true")
	}

	c2 := New(Config{Enabled: false})
	if c2.Enabled() {
		t.Error("Enabled() should be false")
	}
}

func TestSynthesize_Disabled(t *testing.T) {
	c := New(Config{Enabled: false})
	_, err := c.Synthesize(context.Background(), "test")
	if err == nil {
		t.Error("Synthesize() should return error when disabled")
	}
}

func TestSynthesize_EmptyText(t *testing.T) {
	c := New(Config{Enabled: true, TTSProvider: ProviderOpenAI, OpenAIAPIKey: "test"})
	_, err := c.Synthesize(context.Background(), "")
	if err == nil {
		t.Error("Synthesize() should return error for empty text")
	}
}

func TestSynthesize_UnsupportedProvider(t *testing.T) {
	c := New(Config{Enabled: true, TTSProvider: Provider("invalid")})
	_, err := c.Synthesize(context.Background(), "test")
	if err == nil {
		t.Error("Synthesize() should return error for unsupported provider")
	}
}

func TestRecognize_Disabled(t *testing.T) {
	c := New(Config{Enabled: false})
	_, err := c.Recognize(context.Background(), []byte{})
	if err == nil {
		t.Error("Recognize() should return error when disabled")
	}
}

func TestRecognize_EmptyAudio(t *testing.T) {
	c := New(Config{Enabled: true, STTProvider: ProviderOpenAI})
	_, err := c.Recognize(context.Background(), []byte{})
	if err == nil {
		t.Error("Recognize() should return error for empty audio")
	}
}

func TestRecognize_UnsupportedProvider(t *testing.T) {
	c := New(Config{Enabled: true, STTProvider: Provider("invalid")})
	_, err := c.Recognize(context.Background(), []byte{1, 2, 3})
	if err == nil {
		t.Error("Recognize() should return error for unsupported provider")
	}
}

func TestIsWAV(t *testing.T) {
	if !isWAV([]byte("RIFF")) {
		t.Error("isWAV() should detect RIFF header")
	}
	if isWAV([]byte("OggS")) {
		t.Error("isWAV() should not detect OGG as WAV")
	}
}

func TestIsOGG(t *testing.T) {
	if !isOGG([]byte("OggS")) {
		t.Error("isOGG() should detect OGG header")
	}
	if isOGG([]byte("RIFF")) {
		t.Error("isOGG() should not detect WAV as OGG")
	}
}

func TestIsFLAC(t *testing.T) {
	if !isFLAC([]byte("fLaC")) {
		t.Error("isFLAC() should detect FLAC header")
	}
	if isFLAC([]byte("RIFF")) {
		t.Error("isFLAC() should not detect WAV as FLAC")
	}
}

func TestToBase64(t *testing.T) {
	data := []byte("test")
	b64 := ToBase64(data)
	if b64 == "" {
		t.Error("ToBase64() should not return empty string")
	}
}

func TestFromBase64(t *testing.T) {
	b64 := "dGVzdA==" // "test" in base64
	data, err := FromBase64(b64)
	if err != nil {
		t.Fatalf("FromBase64() error = %v", err)
	}
	if string(data) != "test" {
		t.Errorf("FromBase64() = %q, want %q", string(data), "test")
	}
}

func TestFromBase64_Invalid(t *testing.T) {
	_, err := FromBase64("!!!invalid!!!")
	if err == nil {
		t.Error("FromBase64() should return error for invalid input")
	}
}

func TestFormatAudioPrompt(t *testing.T) {
	prompt := FormatAudioPrompt([]byte{1, 2, 3}, "mp3")
	if prompt == "" {
		t.Error("FormatAudioPrompt() should not be empty")
	}
}

func TestHandleVoiceCommand_Status(t *testing.T) {
	c := New(Config{Enabled: true, TTSProvider: ProviderOpenAI, VoiceID: "alloy"})
	result, err := HandleVoiceCommand("status", "", c)
	if err != nil {
		t.Fatalf("HandleVoiceCommand() error = %v", err)
	}
	if result == "" {
		t.Error("HandleVoiceCommand status should not be empty")
	}
}

func TestHandleVoiceCommand_Disabled(t *testing.T) {
	c := New(Config{Enabled: false})
	result, err := HandleVoiceCommand("tts hello", "", c)
	if err != nil {
		t.Fatalf("HandleVoiceCommand() error = %v", err)
	}
	if result == "" {
		t.Error("HandleVoiceCommand() should return disabled message")
	}
}

func TestHandleVoiceCommand_None(t *testing.T) {
	result, err := HandleVoiceCommand("tts hello", "", nil)
	if err != nil {
		t.Fatalf("HandleVoiceCommand() error = %v", err)
	}
	if result == "" {
		t.Error("HandleVoiceCommand() with nil client should return disabled message")
	}
}

func TestProvider_Constants(t *testing.T) {
	if ProviderOpenAI != "openai" {
		t.Error("ProviderOpenAI should be 'openai'")
	}
	if ProviderElevenLabs != "elevenlabs" {
		t.Error("ProviderElevenLabs should be 'elevenlabs'")
	}
}

func TestSynthesize_OpenAIRequest(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			t.Errorf("path = %q, want /v1/audio/speech", r.URL.Path)
		}

		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}

		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}

		_, _ = w.Write([]byte("mp3-audio-bytes"))
	}))
	defer srv.Close()

	c := New(Config{
		Enabled:       true,
		TTSProvider:   ProviderOpenAI,
		OpenAIAPIKey:  "test-key",
		OpenAIBaseURL: srv.URL,
		VoiceID:       "alloy",
	})

	audio, err := c.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}

	if string(audio) != "mp3-audio-bytes" {
		t.Errorf("audio = %q", audio)
	}

	// The API field is response_format; "format" would be rejected with a 400.
	if gotBody["response_format"] != "mp3" {
		t.Errorf("response_format = %v, want mp3", gotBody["response_format"])
	}

	if _, ok := gotBody["format"]; ok {
		t.Error("request should not carry the unknown 'format' field")
	}

	if gotBody["input"] != "hello" || gotBody["voice"] != "alloy" {
		t.Errorf("request body = %v", gotBody)
	}
}

func TestSynthesize_ElevenLabsRequest(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("xi-api-key"); got != "el-key" {
			t.Errorf("xi-api-key = %q", got)
		}

		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}

		_, _ = w.Write([]byte("el-audio"))
	}))
	defer srv.Close()

	c := New(Config{
		Enabled:           true,
		TTSProvider:       ProviderElevenLabs,
		ElevenLabsAPIKey:  "el-key",
		ElevenLabsBaseURL: srv.URL,
		VoiceID:           "voice-1",
	})

	_, err := c.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}

	// The API field is similarity_boost; "similarity" is silently ignored.
	settings, ok := gotBody["voice_settings"].(map[string]any)
	if !ok {
		t.Fatalf("voice_settings missing: %v", gotBody)
	}

	if settings["similarity_boost"] == nil {
		t.Error("voice_settings.similarity_boost missing")
	}

	if _, ok := settings["similarity"]; ok {
		t.Error("voice_settings should not carry the ignored 'similarity' field")
	}
}

func TestRecognize_OpenAIRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("path = %q", r.URL.Path)
		}

		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)

			return
		}

		if r.MultipartForm.Value["model"][0] != "whisper-1" {
			t.Errorf("model = %v", r.MultipartForm.Value["model"])
		}

		files := r.MultipartForm.File["file"]
		if len(files) != 1 {
			t.Errorf("file fields = %d, want 1", len(files))

			return
		}

		f, err := files[0].Open()
		if err != nil {
			t.Errorf("open file: %v", err)

			return
		}

		defer func() { _ = f.Close() }()

		data, _ := io.ReadAll(f)
		if string(data) != "RIFF????WAVwav-audio" {
			t.Errorf("file content = %q", data)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"transcribed!"}`))
	}))
	defer srv.Close()

	c := New(Config{
		Enabled:       true,
		STTProvider:   ProviderOpenAI,
		OpenAIAPIKey:  "test-key",
		OpenAIBaseURL: srv.URL,
		STTLanguage:   "en",
	})

	// WAV magic bytes so the format detection picks wav.
	audio := append([]byte("RIFF????WAV"), []byte("wav-audio")...)

	text, err := c.Recognize(context.Background(), audio)
	if err != nil {
		t.Fatalf("Recognize() error = %v", err)
	}

	if text != "transcribed!" {
		t.Errorf("text = %q, want transcribed!", text)
	}
}

func TestSynthesize_TruncatesOnRuneBoundary(t *testing.T) {
	var gotText string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		gotText, _ = body["input"].(string)

		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()

	c := New(Config{
		Enabled:       true,
		TTSProvider:   ProviderOpenAI,
		OpenAIAPIKey:  "k",
		OpenAIBaseURL: srv.URL,
	})

	// 5000 multi-byte runes: a byte-indexed cut would split a rune.
	text := strings.Repeat("é", 5000)

	_, err := c.Synthesize(context.Background(), text)
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}

	if !utf8.ValidString(gotText) {
		t.Error("truncated text is not valid UTF-8")
	}

	if utf8.RuneCountInString(gotText) != 4003 {
		t.Errorf("truncated to %d runes, want 4003 (4000 + '...')", utf8.RuneCountInString(gotText))
	}
}

func TestHandleVoiceCommand_TTSArgsShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("audio"))
	}))
	defer srv.Close()

	c := New(Config{
		Enabled:       true,
		TTSProvider:   ProviderOpenAI,
		OpenAIAPIKey:  "k",
		OpenAIBaseURL: srv.URL,
	})

	// args carries the text.
	out, err := HandleVoiceCommand("tts", "hello world", c)
	if err != nil {
		t.Fatalf("HandleVoiceCommand() error = %v", err)
	}

	if out != "[Generated audio: 5 bytes]" {
		t.Errorf("out = %q", out)
	}

	// Legacy shape: text embedded in cmd.
	out, err = HandleVoiceCommand("speak hello", "", c)
	if err != nil {
		t.Fatalf("HandleVoiceCommand() error = %v", err)
	}

	if out != "[Generated audio: 5 bytes]" {
		t.Errorf("legacy shape out = %q", out)
	}

	// Neither: asking for text.
	out, err = HandleVoiceCommand("tts", "", c)
	if err != nil {
		t.Fatalf("HandleVoiceCommand() error = %v", err)
	}

	if out != "Please provide text to speak." {
		t.Errorf("out = %q", out)
	}
}
