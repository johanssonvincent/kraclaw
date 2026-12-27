package signal

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/channel"
)

// Compile-time conformance: Signal satisfies the channel interface.
var _ channel.Channel = (*Signal)(nil)

func TestOwnsJID(t *testing.T) {
	sg := &Signal{}

	tests := []struct {
		name string
		jid  string
		want bool
	}{
		{"signal jid", "signal:+15551234567", true},
		{"slack jid", "slack:C12345", false},
		{"empty jid", "", false},
		{"prefix only", "signal:", true},
		{"partial prefix", "signa", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sg.OwnsJID(tt.jid); got != tt.want {
				t.Errorf("OwnsJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	if got := (&Signal{}).Name(); got != "signal" {
		t.Errorf("Name() = %q, want %q", got, "signal")
	}
}

func TestIsConnectedAndDisconnect(t *testing.T) {
	t.Setenv("SIGNAL_API_URL", "http://127.0.0.1:8020")

	sg := New(channel.ChannelConfig{})

	if sg.IsConnected() {
		t.Error("new Signal should not be connected")
	}

	if err := sg.Disconnect(context.Background()); err != nil {
		t.Errorf("Disconnect() before Connect: %v", err)
	}
}

const signalWebhookPayload = `{"type":"message","timestamp":1730000000000,"envelope":{"type":"whispertext","source":"+15551234567","source_name":"Alice","data_message":{"body":"hello signal"}}}`

func webhookRequest(secret string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(signalWebhookPayload))
	req.Header.Set("Content-Type", "application/json")

	if secret != "" {
		req.Header.Set("X-Signal-Webhook-Secret", secret)
	}

	return req
}

func TestHandleWebhookSecretPrecondition(t *testing.T) {
	t.Setenv("SIGNAL_WEBHOOK_SECRET", "")

	sg := New(channel.ChannelConfig{})

	if err := sg.HandleWebhook(webhookRequest("whatever")); err == nil {
		t.Error("HandleWebhook() without a configured secret = nil error, want a not-configured error")
	}
}

func TestHandleWebhookWrongSecret(t *testing.T) {
	t.Setenv("SIGNAL_WEBHOOK_SECRET", "s3cret")

	sg := New(channel.ChannelConfig{})

	if err := sg.HandleWebhook(webhookRequest("wrong")); err == nil {
		t.Error("HandleWebhook() with a wrong secret = nil error, want an invalid-secret error")
	}
}

func TestHandleWebhookDispatchesMessage(t *testing.T) {
	t.Setenv("SIGNAL_WEBHOOK_SECRET", "s3cret")

	type got struct {
		jid     string
		content string
	}

	gotCh := make(chan got, 4)

	sg := New(channel.ChannelConfig{
		OnMessage: func(chatJID string, msg *channel.InboundMessage) {
			gotCh <- got{jid: chatJID, content: msg.Content}
		},
	})

	if err := sg.HandleWebhook(webhookRequest("s3cret")); err != nil {
		t.Fatalf("HandleWebhook() with the correct secret: %v", err)
	}

	select {
	case g := <-gotCh:
		if g.jid != "signal:+15551234567" {
			t.Errorf("chatJID = %q, want signal:+15551234567", g.jid)
		}

		if g.content != "hello signal" {
			t.Errorf("content = %q, want the message body", g.content)
		}
	default:
		t.Fatal("OnMessage was not called for a signed webhook")
	}
}

func TestHandleWebhookIgnoresNonMessage(t *testing.T) {
	t.Setenv("SIGNAL_WEBHOOK_SECRET", "s3cret")

	called := false

	sg := New(channel.ChannelConfig{
		OnMessage: func(string, *channel.InboundMessage) { called = true },
	})

	req := webhookRequest("s3cret")
	req.Body = io.NopCloser(strings.NewReader(`{"type":"message","timestamp":1,"envelope":{"type":"reaction"}}`))

	if err := sg.HandleWebhook(req); err != nil {
		t.Fatalf("HandleWebhook() for a non-whispertext envelope: %v", err)
	}

	if called {
		t.Error("OnMessage called for a non-whispertext envelope, want it skipped")
	}
}

func TestSendMessagePostsToRestAPI(t *testing.T) {
	var (
		body []byte
		path string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path

		body, _ = io.ReadAll(r.Body)

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("SIGNAL_API_URL", srv.URL)

	sg := New(channel.ChannelConfig{})

	if err := sg.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := sg.SendMessage(context.Background(), "signal:+15551234567", "hello signal"); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}

	if path != "/v2/messages/+15551234567" {
		t.Errorf("rest-api path = %q, want /v2/messages/+15551234567", path)
	}

	var payload signalPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("rest-api payload does not decode: %v (%s)", err, body)
	}

	if payload.Message != "hello signal" {
		t.Errorf("rest-api payload message = %q, want the text", payload.Message)
	}
}

func TestSendMessageNotConnected(t *testing.T) {
	t.Setenv("SIGNAL_API_URL", "http://127.0.0.1:8020")

	sg := New(channel.ChannelConfig{})

	if err := sg.SendMessage(context.Background(), "signal:+1555", "hi"); err == nil {
		t.Error("SendMessage() without Connect = nil error, want 'not connected'")
	}
}

func TestSendMessageNoPhoneNumber(t *testing.T) {
	t.Setenv("SIGNAL_API_URL", "http://127.0.0.1:8020")

	sg := New(channel.ChannelConfig{})

	if err := sg.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := sg.SendMessage(context.Background(), "signal:", "hi"); err == nil {
		t.Error("SendMessage() with empty phone = nil error, want 'no phone number'")
	}
}

func TestSetTypingIsNoOp(t *testing.T) {
	t.Setenv("SIGNAL_API_URL", "http://127.0.0.1:8020")

	sg := New(channel.ChannelConfig{})

	if err := sg.SetTyping(context.Background(), "signal:+1555", true); err != nil {
		t.Errorf("SetTyping(true) = %v, want nil", err)
	}
}

func TestRegistryFactoryContract(t *testing.T) {
	factory, ok := channel.DefaultRegistry.Get("signal")
	if !ok {
		t.Fatal("'signal' not registered in DefaultRegistry")
	}

	t.Setenv("SIGNAL_API_URL", "")

	ch, err := factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() without config: %v", err)
	}

	if ch != nil {
		t.Error("factory() without config returned a channel, want (nil, nil)")
	}

	t.Setenv("SIGNAL_API_URL", "http://127.0.0.1:8020")

	ch, err = factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() with config: %v", err)
	}

	if ch == nil {
		t.Error("factory() with config = nil, want a channel")
	}
}

// The webhook secret gates prompt injection into the agent (see HandleWebhook
// doc comment), so the comparison must not short-circuit on the first differing
// byte. This pins the accept/reject matrix the constant-time compare has to
// keep: exact match only — prefixes, extensions, case changes and a missing
// header are all rejected.
func TestHandleWebhookSecretExactMatch(t *testing.T) {
	const secret = "s3cret-1234567890"

	t.Setenv("SIGNAL_WEBHOOK_SECRET", secret)

	for _, got := range []string{"", "s", "s3cret", "s3cret-123456789", "s3cret-1234567890x", "S3CRET-1234567890"} {
		sg := New(channel.ChannelConfig{})

		if err := sg.HandleWebhook(webhookRequest(got)); err == nil {
			t.Errorf("HandleWebhook() with secret %q = nil error, want rejection", got)
		}
	}

	sg := New(channel.ChannelConfig{})
	if err := sg.HandleWebhook(webhookRequest(secret)); err != nil {
		t.Errorf("HandleWebhook() with the exact secret = %v, want nil", err)
	}
}
