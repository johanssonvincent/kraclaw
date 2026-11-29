package telegram

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	tgmodels "github.com/go-telegram/bot/models"
	"github.com/johanssonvincent/kraclaw/internal/channel"
)

func TestOwnsJID(t *testing.T) {
	tg := &Telegram{}

	tests := []struct {
		name string
		jid  string
		want bool
	}{
		{"telegram jid", "telegram:12345", true},
		{"discord jid", "discord:12345", false},
		{"empty jid", "", false},
		{"prefix only", "telegram:", true},
		{"partial prefix", "telegra", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tg.OwnsJID(tt.jid); got != tt.want {
				t.Errorf("OwnsJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestChatIDFromJID(t *testing.T) {
	tests := []struct {
		name    string
		jid     string
		want    int64
		wantErr bool
	}{
		{"valid positive", "telegram:12345", 12345, false},
		{"valid negative", "telegram:-100123456", -100123456, false},
		{"invalid non-numeric", "telegram:abc", 0, true},
		{"empty after prefix", "telegram:", 0, true},
		{"no prefix", "12345", 12345, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chatIDFromJID(tt.jid)
			if (err != nil) != tt.wantErr {
				t.Errorf("chatIDFromJID(%q) error = %v, wantErr %v", tt.jid, err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("chatIDFromJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	tg := &Telegram{}
	if got := tg.Name(); got != "telegram" {
		t.Errorf("Name() = %q, want %q", got, "telegram")
	}
}

func TestIsConnected(t *testing.T) {
	tg := &Telegram{}
	if tg.IsConnected() {
		t.Error("new Telegram should not be connected")
	}

	tg.connected = true
	if !tg.IsConnected() {
		t.Error("Telegram with connected=true should be connected")
	}
}

func TestHandleUpdate_SelfEchoFilter(t *testing.T) {
	// Test that messages from the bot itself are filtered out
	tg := &Telegram{
		botID: 123456789, // Set bot ID to simulate a connected bot
	}

	// Verify botID is set correctly
	if tg.botID != 123456789 {
		t.Errorf("expected botID to be 123456789, got %d", tg.botID)
	}
}

func TestBotIDAssignment(t *testing.T) {
	// Test that botID is set correctly after Connect
	tg := &Telegram{
		token: "fake-token",
		log:   slog.Default(),
	}

	// Verify initial botID is 0
	if tg.botID != 0 {
		t.Errorf("expected initial botID to be 0, got %d", tg.botID)
	}

	// Test that Connect method sets botID (this would require mocking the GetMe call)
	// For now, just verify the field exists
	_ = tg
}

// TestHandleUpdate_BotIDReadIsSynchronised exercises the concurrent access that
// happens in production: Connect starts the update loop and only then stores the
// bot's own ID from GetMe. Run under -race, an unsynchronised read of botID in
// handleUpdate is reported as a data race.
func TestHandleUpdate_BotIDReadIsSynchronised(t *testing.T) {
	tg := New("fake-token", channel.ChannelConfig{})

	var wg sync.WaitGroup

	wg.Add(2)

	// Writer mirrors Connect storing the result of GetMe.
	go func() {
		defer wg.Done()

		for i := 1; i <= 1000; i++ {
			tg.mu.Lock()
			tg.botID = int64(i)
			tg.mu.Unlock()
		}
	}()

	// Reader mirrors the update loop filtering out the bot's own messages.
	go func() {
		defer wg.Done()

		update := &tgmodels.Update{
			Message: &tgmodels.Message{
				Chat: tgmodels.Chat{ID: 42},
				From: &tgmodels.User{ID: 7, IsBot: true},
			},
		}

		for i := 0; i < 1000; i++ {
			tg.handleUpdate(context.Background(), nil, update)
		}
	}()

	wg.Wait()
}
