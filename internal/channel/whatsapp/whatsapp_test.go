package whatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/channel"
)

// Compile-time conformance: WhatsApp satisfies the channel interface.
var _ channel.Channel = (*WhatsApp)(nil)

func TestOwnsJID(t *testing.T) {
	wa := &WhatsApp{}

	tests := []struct {
		name string
		jid  string
		want bool
	}{
		{"whatsapp jid", "whatsapp:15551234567", true},
		{"slack jid", "slack:C12345", false},
		{"empty jid", "", false},
		{"prefix only", "whatsapp:", true},
		{"partial prefix", "whatsap", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := wa.OwnsJID(tt.jid); got != tt.want {
				t.Errorf("OwnsJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	if got := (&WhatsApp{}).Name(); got != "whatsapp" {
		t.Errorf("Name() = %q, want %q", got, "whatsapp")
	}
}

func TestIsConnectedAndDisconnect(t *testing.T) {
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	wa := New(channel.ChannelConfig{})

	if wa.IsConnected() {
		t.Error("new WhatsApp should not be connected")
	}

	if err := wa.Disconnect(context.Background()); err != nil {
		t.Errorf("Disconnect() before Connect: %v", err)
	}
}

func TestValidSignature(t *testing.T) {
	body := []byte(`{"hello":"world"}`)
	secret := "app-secret"

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)

	valid := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if !validSignature(body, valid, secret) {
		t.Error("validSignature() = false for a correct signature, want true")
	}

	if validSignature(body, valid, "wrong-secret") {
		t.Error("validSignature() = true for the wrong secret, want false")
	}

	if validSignature([]byte(`{"hello":"other"}`), valid, secret) {
		t.Error("validSignature() = true for a different body, want false")
	}

	if validSignature(body, "", secret) {
		t.Error("validSignature() = true for an empty header, want false")
	}

	if validSignature(body, hex.EncodeToString(mac.Sum(nil)), secret) {
		t.Error("validSignature() = true without the sha256= prefix, want false")
	}
}

func TestHandleWebhookVerificationEchoesChallenge(t *testing.T) {
	t.Setenv("WHATSAPP_VERIFY_TOKEN", "verify-me")

	wa := New(channel.ChannelConfig{})

	req := httptest.NewRequest(http.MethodGet, "/?hub.mode=subscribe&hub.verify_token=verify-me&hub.challenge=12345", nil)
	rw := httptest.NewRecorder()

	if err := wa.HandleWebhook(rw, req); err != nil {
		t.Fatalf("HandleWebhook() verify error = %v", err)
	}

	if got := rw.Body.String(); got != "12345" {
		t.Errorf("verification body = %q, want the echoed challenge 12345", got)
	}

	if got := rw.Header().Get("Content-Type"); got != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", got)
	}
}

func TestHandleWebhookVerificationWrongToken(t *testing.T) {
	t.Setenv("WHATSAPP_VERIFY_TOKEN", "verify-me")

	wa := New(channel.ChannelConfig{})

	req := httptest.NewRequest(http.MethodGet, "/?hub.mode=subscribe&hub.verify_token=nope&hub.challenge=1", nil)
	rw := httptest.NewRecorder()

	if err := wa.HandleWebhook(rw, req); err == nil {
		t.Error("HandleWebhook() with a wrong verify token = nil error, want a mismatch error")
	}
}

const webhookPayload = `{"entry":[{"messaging":[{"sender":{"id":"15551234567"},"contact":{"profile":{"name":"Alice"}},"messages":[{"id":"wamid.1","timestamp":"1730000000","type":"text","text":{"body":"hello from meta"}}]}]}]}`

func signedRequest(t *testing.T, secret string) *http.Request {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(webhookPayload))
	req.Header.Set("Content-Type", "application/json")

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(webhookPayload))

	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))

	return req
}

func TestHandleWebhookPostAuthenticated(t *testing.T) {
	t.Setenv("WHATSAPP_APP_SECRET", "app-secret")
	t.Setenv("WHATSAPP_VERIFY_TOKEN", "verify-me")
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	type got struct {
		jid     string
		content string
	}

	gotCh := make(chan got, 4)

	wa := New(channel.ChannelConfig{
		OnMessage: func(chatJID string, msg *channel.InboundMessage) {
			gotCh <- got{jid: chatJID, content: msg.Content}
		},
	})

	if err := wa.HandleWebhook(httptest.NewRecorder(), signedRequest(t, "app-secret")); err != nil {
		t.Fatalf("HandleWebhook() with a valid signature: %v", err)
	}

	select {
	case g := <-gotCh:
		if g.jid != "whatsapp:15551234567" {
			t.Errorf("chatJID = %q, want whatsapp:15551234567", g.jid)
		}

		if g.content != "hello from meta" {
			t.Errorf("content = %q, want the message body", g.content)
		}
	default:
		t.Fatal("OnMessage was not called for a valid signed webhook")
	}
}

func TestHandleWebhookPostBadSignature(t *testing.T) {
	t.Setenv("WHATSAPP_APP_SECRET", "app-secret")
	t.Setenv("WHATSAPP_VERIFY_TOKEN", "verify-me")
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	wa := New(channel.ChannelConfig{})

	req := signedRequest(t, "app-secret")
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")

	if err := wa.HandleWebhook(httptest.NewRecorder(), req); err == nil {
		t.Error("HandleWebhook() with a bad signature = nil error, want an invalid-signature error")
	}
}

func TestHandleWebhookPostWithoutSecret(t *testing.T) {
	t.Setenv("WHATSAPP_APP_SECRET", "")
	t.Setenv("WHATSAPP_VERIFY_TOKEN", "verify-me")
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	wa := New(channel.ChannelConfig{})

	if err := wa.HandleWebhook(httptest.NewRecorder(), signedRequest(t, "app-secret")); err == nil {
		t.Error("HandleWebhook() without an app secret = nil error, want a not-configured error")
	}
}

func TestSendMessagePostsToGraph(t *testing.T) {
	var (
		body    []byte
		authHdr string
		path    string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		authHdr = r.Header.Get("Authorization")

		body, _ = io.ReadAll(r.Body)

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	orig := graphBase
	graphBase = srv.URL

	defer func() { graphBase = orig }()

	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")
	t.Setenv("WHATSAPP_PHONE_NUMBER_ID", "123456789")
	t.Setenv("WHATSAPP_API_VERSION", "v21.0")

	wa := New(channel.ChannelConfig{})

	if err := wa.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := wa.SendMessage(context.Background(), "whatsapp:15551234567", "hello whatsapp"); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}

	if path != "/v21.0/123456789/messages" {
		t.Errorf("graph path = %q, want /v21.0/123456789/messages", path)
	}

	if authHdr != "Bearer token" {
		t.Errorf("Authorization = %q, want Bearer token", authHdr)
	}

	var payload whatsappPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("graph payload does not decode: %v (%s)", err, body)
	}

	if payload.To != "15551234567" || payload.Text.Body != "hello whatsapp" {
		t.Errorf("graph payload = %+v, want the recipient and text", payload)
	}
}

func TestSendMessageNotConnected(t *testing.T) {
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	wa := New(channel.ChannelConfig{})

	if err := wa.SendMessage(context.Background(), "whatsapp:15551234567", "hi"); err == nil {
		t.Error("SendMessage() without Connect = nil error, want 'not connected'")
	}
}

func TestSendMessageNoPhoneNumber(t *testing.T) {
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	wa := New(channel.ChannelConfig{})

	if err := wa.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := wa.SendMessage(context.Background(), "whatsapp:", "hi"); err == nil {
		t.Error("SendMessage() with empty phone = nil error, want 'no phone number'")
	}
}

func TestSetTypingIsNoOp(t *testing.T) {
	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	wa := New(channel.ChannelConfig{})

	if err := wa.SetTyping(context.Background(), "whatsapp:1555", true); err != nil {
		t.Errorf("SetTyping(true) = %v, want nil", err)
	}
}

func TestRegistryFactoryContract(t *testing.T) {
	factory, ok := channel.DefaultRegistry.Get("whatsapp")
	if !ok {
		t.Fatal("'whatsapp' not registered in DefaultRegistry")
	}

	t.Setenv("WHATSAPP_ACCESS_TOKEN", "")

	ch, err := factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() without token: %v", err)
	}

	if ch != nil {
		t.Error("factory() without token returned a channel, want (nil, nil)")
	}

	t.Setenv("WHATSAPP_ACCESS_TOKEN", "token")

	ch, err = factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() with token: %v", err)
	}

	if ch == nil {
		t.Error("factory() with token = nil, want a channel")
	}
}

// The hub.verify_token comparison is the subscription handshake's only
// authentication, so it is compared in constant time. This pins the
// accept/reject matrix: exact match only.
func TestHandleWebhookVerifyTokenExactMatch(t *testing.T) {
	const verifyToken = "verify-me-1234567890"

	t.Setenv("WHATSAPP_VERIFY_TOKEN", verifyToken)

	for _, got := range []string{"", "verify-me", "verify-me-123456789", "verify-me-1234567890x", "VERIFY-ME-1234567890"} {
		wa := New(channel.ChannelConfig{})

		req := httptest.NewRequest(http.MethodGet, "/?hub.mode=subscribe&hub.verify_token="+got+"&hub.challenge=12345", nil)
		rw := httptest.NewRecorder()

		if err := wa.HandleWebhook(rw, req); err == nil {
			t.Errorf("HandleWebhook() with verify token %q = nil error, want rejection", got)
		}
	}

	wa := New(channel.ChannelConfig{})

	req := httptest.NewRequest(http.MethodGet, "/?hub.mode=subscribe&hub.verify_token="+verifyToken+"&hub.challenge=12345", nil)
	rw := httptest.NewRecorder()

	if err := wa.HandleWebhook(rw, req); err != nil {
		t.Errorf("HandleWebhook() with the exact verify token = %v, want nil", err)
	}
}
