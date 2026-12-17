package teams

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/channel"
)

// Compile-time conformance: Teams satisfies the channel interface.
var _ channel.Channel = (*Teams)(nil)

func TestOwnsJID(t *testing.T) {
	tm := &Teams{}

	tests := []struct {
		name string
		jid  string
		want bool
	}{
		{"teams jid", "teams:19:abc@thread", true},
		{"slack jid", "slack:C12345", false},
		{"empty jid", "", false},
		{"prefix only", "teams:", true},
		{"partial prefix", "team", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tm.OwnsJID(tt.jid); got != tt.want {
				t.Errorf("OwnsJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	if got := (&Teams{}).Name(); got != "teams" {
		t.Errorf("Name() = %q, want %q", got, "teams")
	}
}

func TestIsConnectedAndDisconnect(t *testing.T) {
	tm := New("https://example.com/webhook", channel.ChannelConfig{})

	if tm.IsConnected() {
		t.Error("new Teams should not be connected")
	}

	if err := tm.Disconnect(context.Background()); err != nil {
		t.Errorf("Disconnect() before Connect: %v", err)
	}
}

func TestSendMessagePostsAdaptiveCard(t *testing.T) {
	var body []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tm := New(srv.URL, channel.ChannelConfig{})

	if err := tm.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := tm.SendMessage(context.Background(), "teams:", "hello teams"); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}

	if !strings.Contains(string(body), "AdaptiveCard") {
		t.Errorf("webhook payload is not an AdaptiveCard: %s", body)
	}

	if !strings.Contains(string(body), "hello teams") {
		t.Errorf("webhook payload missing the text: %s", body)
	}
}

func TestSendMessageNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	tm := New(srv.URL, channel.ChannelConfig{})

	if err := tm.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	err := tm.SendMessage(context.Background(), "teams:", "hi")
	if err == nil {
		t.Fatal("SendMessage() on 500 = nil error, want a webhook error")
	}

	if !strings.Contains(err.Error(), "500") {
		t.Errorf("SendMessage() error = %v, want the status code in it", err)
	}
}

func TestSendMessageNotConnected(t *testing.T) {
	tm := New("https://example.com/webhook", channel.ChannelConfig{})

	err := tm.SendMessage(context.Background(), "teams:", "hi")
	if err == nil {
		t.Fatal("SendMessage() without Connect = nil error, want 'not connected'")
	}
}

func TestSetTypingIsNoOp(t *testing.T) {
	tm := New("https://example.com/webhook", channel.ChannelConfig{})

	if err := tm.SetTyping(context.Background(), "teams:", true); err != nil {
		t.Errorf("SetTyping(true) = %v, want nil", err)
	}
}

func TestRegistryFactoryContract(t *testing.T) {
	factory, ok := channel.DefaultRegistry.Get("teams")
	if !ok {
		t.Fatal("'teams' not registered in DefaultRegistry")
	}

	t.Setenv("TEAMS_WEBHOOK_URL", "")

	ch, err := factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() without config: %v", err)
	}

	if ch != nil {
		t.Error("factory() without config returned a channel, want (nil, nil)")
	}

	t.Setenv("TEAMS_WEBHOOK_URL", "https://example.com/webhook")

	ch, err = factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() with config: %v", err)
	}

	if ch == nil {
		t.Error("factory() with config = nil, want a channel")
	}
}
