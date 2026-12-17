package slack

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/channel"
	"github.com/slack-go/slack"
)

// Compile-time conformance: Slack satisfies the channel interface.
var _ channel.Channel = (*Slack)(nil)

func TestOwnsJID(t *testing.T) {
	s := &Slack{}

	tests := []struct {
		name string
		jid  string
		want bool
	}{
		{"slack jid", "slack:C12345", true},
		{"discord jid", "discord:12345", false},
		{"empty jid", "", false},
		{"prefix only", "slack:", true},
		{"partial prefix", "sla", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := s.OwnsJID(tt.jid); got != tt.want {
				t.Errorf("OwnsJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	if got := (&Slack{}).Name(); got != "slack" {
		t.Errorf("Name() = %q, want %q", got, "slack")
	}
}

func TestIsConnectedAndDisconnect(t *testing.T) {
	s := New("xoxb-test", channel.ChannelConfig{})

	if s.IsConnected() {
		t.Error("new Slack should not be connected")
	}

	if err := s.Disconnect(context.Background()); err != nil {
		t.Errorf("Disconnect() before Connect: %v", err)
	}
}

func TestConnectRunsAuthTest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth.test" {
			t.Errorf("AuthTest hit %s, want /auth.test", r.URL.Path)
		}

		w.Header().Set("Content-Type", "application/json")

		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"url":     "https://example.slack.com/",
			"team":    "T1",
			"user":    "bot",
			"bot_id":  "B456",
			"user_id": "U123",
		})
	}))
	defer srv.Close()

	orig := newClient
	newClient = func(token string, _ ...slack.Option) *slack.Client {
		return slack.New(token, slack.OptionAPIURL(srv.URL+"/"))
	}
	defer func() { newClient = orig }()

	s := New("xoxb-test", channel.ChannelConfig{})

	if err := s.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if !s.IsConnected() {
		t.Error("IsConnected() = false after Connect")
	}

	if s.botID != "U123" {
		t.Errorf("botID = %q, want U123 from the auth.test response", s.botID)
	}

	if err := s.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect() error = %v", err)
	}

	if s.IsConnected() {
		t.Error("IsConnected() = true after Disconnect")
	}
}

func TestSendMessagePostsToChannel(t *testing.T) {
	var body []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat.postMessage" {
			t.Errorf("SendMessage hit %s, want /chat.postMessage", r.URL.Path)
		}

		body, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")

		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"channel": "C12345",
			"ts":      "1234567890.1",
		})
	}))
	defer srv.Close()

	s := New("xoxb-test", channel.ChannelConfig{})
	s.api = slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))

	if err := s.SendMessage(context.Background(), "slack:C12345", "hello slack"); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}

	form, err := url.ParseQuery(string(body))
	if err != nil {
		t.Fatalf("chat.postMessage body is not form-encoded: %v (%s)", err, body)
	}

	if got := form.Get("channel"); got != "C12345" {
		t.Errorf("chat.postMessage channel = %q, want C12345", got)
	}

	if got := form.Get("text"); got != "hello slack" {
		t.Errorf("chat.postMessage text = %q, want %q", got, "hello slack")
	}
}

func TestSendMessageNotConnected(t *testing.T) {
	s := &Slack{}

	err := s.SendMessage(context.Background(), "slack:C1", "hi")
	if err == nil {
		t.Fatal("SendMessage() without Connect = nil error, want 'not connected'")
	}

	if !strings.Contains(err.Error(), "not connected") {
		t.Errorf("SendMessage() error = %v, want a not-connected error", err)
	}
}

func TestSetTypingIsNoOp(t *testing.T) {
	s := &Slack{}

	if err := s.SetTyping(context.Background(), "slack:C1", true); err != nil {
		t.Errorf("SetTyping(true) = %v, want nil (no typing API)", err)
	}

	if err := s.SetTyping(context.Background(), "slack:C1", false); err != nil {
		t.Errorf("SetTyping(false) = %v, want nil", err)
	}
}

func TestRegistryFactoryContract(t *testing.T) {
	factory, ok := channel.DefaultRegistry.Get("slack")
	if !ok {
		t.Fatal("'slack' not registered in DefaultRegistry")
	}

	t.Setenv("SLACK_TOKEN", "")

	ch, err := factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() without token: %v", err)
	}

	if ch != nil {
		t.Error("factory() without token returned a channel, want (nil, nil)")
	}

	t.Setenv("SLACK_TOKEN", "xoxb-test")

	ch, err = factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() with token: %v", err)
	}

	if ch == nil {
		t.Error("factory() with token = nil, want a channel")
	}
}
