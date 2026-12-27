package whatsapp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/channel"
)

const jidPrefix = "whatsapp:"

var (
	// httpClient is shared across sends; a fresh client per message wastes
	// connection pooling.
	httpClient = &http.Client{Timeout: 10 * time.Second}

	// graphBase is the Graph API root; swappable in tests.
	graphBase = "https://graph.facebook.com"
)

func init() {
	channel.DefaultRegistry.Register("whatsapp", func(cfg channel.ChannelConfig) (channel.Channel, error) {
		accessToken := os.Getenv("WHATSAPP_ACCESS_TOKEN")
		if accessToken == "" {
			return nil, nil
		}

		return New(cfg), nil
	})
}

// WhatsApp implements the channel.Channel interface for WhatsApp Business API.
type WhatsApp struct {
	accessToken   string
	phoneNumberID string
	apiVersion    string
	connected     bool
	cfg           channel.ChannelConfig
	mu            sync.RWMutex
	log           *slog.Logger
}

// New creates a new WhatsApp channel.
func New(cfg channel.ChannelConfig) *WhatsApp {
	return &WhatsApp{
		accessToken:   os.Getenv("WHATSAPP_ACCESS_TOKEN"),
		phoneNumberID: os.Getenv("WHATSAPP_PHONE_NUMBER_ID"),
		apiVersion:    os.Getenv("WHATSAPP_API_VERSION"),
		cfg:           cfg,
		log:           slog.With("channel", "whatsapp"),
	}
}

func (w *WhatsApp) Name() string { return "whatsapp" }

func (w *WhatsApp) Connect(_ context.Context) error {
	if w.apiVersion == "" {
		w.apiVersion = "v21.0"
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.connected = true
	w.log.Info("whatsapp channel ready", "api_version", w.apiVersion)

	return nil
}

// HandleWebhook serves Meta's webhook: the GET subscription check echoes
// hub.challenge, and POST notifications are authenticated with an
// X-Hub-Signature-256 HMAC over the raw body (WHATSAPP_APP_SECRET) before
// they are decoded and dispatched.
func (w *WhatsApp) HandleWebhook(rw http.ResponseWriter, req *http.Request) error {
	verifyToken := os.Getenv("WHATSAPP_VERIFY_TOKEN")
	mode := req.URL.Query().Get("hub.mode")
	token := req.URL.Query().Get("hub.verify_token")
	challenge := req.URL.Query().Get("hub.challenge")

	if mode == "subscribe" {
		// Constant-time compare: the verify token is the subscription handshake's
		// only authentication; != short-circuits on the first differing byte.
		if subtle.ConstantTimeCompare([]byte(token), []byte(verifyToken)) != 1 {
			return fmt.Errorf("webhook verification token mismatch")
		}

		w.log.Info("whatsapp webhook verified", "challenge", challenge)

		rw.Header().Set("Content-Type", "text/plain")
		rw.WriteHeader(http.StatusOK)

		_, err := io.WriteString(rw, challenge)

		return err
	}

	if req.Method != http.MethodPost {
		return fmt.Errorf("unsupported method: %s", req.Method)
	}

	appSecret := os.Getenv("WHATSAPP_APP_SECRET")
	if appSecret == "" {
		return fmt.Errorf("webhook app secret not configured (WHATSAPP_APP_SECRET)")
	}

	body, err := io.ReadAll(req.Body)
	if err != nil {
		return fmt.Errorf("read webhook body: %w", err)
	}

	if !validSignature(body, req.Header.Get("X-Hub-Signature-256"), appSecret) {
		return fmt.Errorf("invalid X-Hub-Signature-256")
	}

	var entry struct {
		Entry []struct {
			Messaging []struct {
				Sender struct {
					ID string `json:"id"`
				} `json:"sender"`
				Contact struct {
					Profile struct {
						Name string `json:"name"`
					} `json:"profile"`
				} `json:"contact"`
				Messages []struct {
					ID        string `json:"id"`
					Timestamp string `json:"timestamp"`
					Type      string `json:"type"`
					Text      struct {
						Body string `json:"body"`
					} `json:"text"`
				} `json:"messages"`
			} `json:"messaging"`
		} `json:"entry"`
	}

	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&entry); err != nil {
		return fmt.Errorf("decode webhook payload: %w", err)
	}

	for _, e := range entry.Entry {
		for _, msg := range e.Messaging {
			for _, m := range msg.Messages {
				if m.Type != "text" {
					continue
				}

				chatJID := jidPrefix + msg.Sender.ID

				inbound := &channel.InboundMessage{
					ID:         m.ID,
					ChatJID:    chatJID,
					Sender:     msg.Sender.ID,
					SenderName: msg.Contact.Profile.Name,
					Content:    m.Text.Body,
					Timestamp:  time.Now(),
					IsGroup:    false,
				}

				if w.cfg.OnMessage != nil {
					w.cfg.OnMessage(chatJID, inbound)
				}
			}
		}
	}

	return nil
}

// validSignature checks the X-Hub-Signature-256 header against an HMAC-SHA256
// of the raw body keyed with the app secret (constant-time comparison).
func validSignature(body []byte, header, appSecret string) bool {
	const prefix = "sha256="

	if !strings.HasPrefix(header, prefix) {
		return false
	}

	mac := hmac.New(sha256.New, []byte(appSecret))

	if _, err := mac.Write(body); err != nil {
		return false
	}

	return hmac.Equal([]byte(prefix+hex.EncodeToString(mac.Sum(nil))), []byte(header))
}

type whatsappPayload struct {
	MessagingProduct string      `json:"messaging_product"`
	To               string      `json:"to"`
	Type             string      `json:"type"`
	Text             textContent `json:"text"`
}

type textContent struct {
	Body string `json:"body"`
}

func (w *WhatsApp) SendMessage(_ context.Context, jid string, text string) error {
	w.mu.RLock()
	defer w.mu.RUnlock()

	if !w.connected {
		return fmt.Errorf("whatsapp not connected")
	}

	phoneNumber := strings.TrimPrefix(jid, jidPrefix)
	if phoneNumber == "" {
		return fmt.Errorf("no phone number specified")
	}

	payload := whatsappPayload{
		MessagingProduct: "whatsapp",
		To:               phoneNumber,
		Type:             "text",
		Text:             textContent{Body: text},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal whatsapp payload: %w", err)
	}

	url := fmt.Sprintf("%s/%s/%s/messages", graphBase, w.apiVersion, w.phoneNumberID)

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create whatsapp request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+w.accessToken)

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send whatsapp message: %w", err)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			w.log.Warn("failed to close response body", "err", err)
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		buf := new(bytes.Buffer)
		if _, err := buf.ReadFrom(resp.Body); err != nil {
			return fmt.Errorf("read response body: %w", err)
		}

		return fmt.Errorf("whatsapp API returned %d: %s", resp.StatusCode, buf.String())
	}

	return nil
}

func (w *WhatsApp) SetTyping(_ context.Context, _ string, _ bool) error {
	// No typing indicator for WhatsApp Business API.
	return nil
}

func (w *WhatsApp) IsConnected() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()

	return w.connected
}

func (w *WhatsApp) OwnsJID(jid string) bool {
	return strings.HasPrefix(jid, jidPrefix)
}

func (w *WhatsApp) Disconnect(_ context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.connected = false
	w.log.Info("whatsapp channel disconnected")

	return nil
}
