package email

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/channel"
)

// Compile-time conformance: Email satisfies the channel interface.
var _ channel.Channel = (*Email)(nil)

// fakeSMTP starts a minimal SMTP server (EHLO, AUTH LOGIN, MAIL/RCPT/DATA,
// QUIT) and returns its address plus a channel carrying the DATA bodies.
func fakeSMTP(t *testing.T) (addr string, bodies chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	bodies = make(chan string, 8)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			go func(c net.Conn) {
				defer func() { _ = c.Close() }()

				buf := bufio.NewReader(c)

				say(c, "220 fake SMTP ready\r\n")

				inData := false

				var data strings.Builder

				for {
					line, err := buf.ReadString('\n')
					if err != nil {
						return
					}

					trimmed := strings.TrimRight(line, "\r\n")

					if inData {
						if trimmed == "." {
							inData = false

							bodies <- data.String()

							say(c, "250 OK\r\n")

							continue
						}

						data.WriteString(line)

						continue
					}

					switch {
					case strings.HasPrefix(trimmed, "EHLO"), strings.HasPrefix(trimmed, "HELO"):
						say(c, "250-fake\r\n250 AUTH PLAIN\r\n")
					case strings.HasPrefix(trimmed, "AUTH"):
						// PLAIN carries identity+username+password in one line;
						// a 235 with no challenge completes it.
						say(c, "235 2.7.0 Accepted\r\n")
					case strings.HasPrefix(trimmed, "DATA"):
						inData = true

						data.Reset()

						say(c, "354 End data\r\n")
					case strings.HasPrefix(trimmed, "QUIT"):
						say(c, "221 Bye\r\n")

						return
					default:
						say(c, "250 OK\r\n")
					}
				}
			}(conn)
		}
	}()

	_, port, _ := net.SplitHostPort(ln.Addr().String())

	return "127.0.0.1:" + port, bodies
}

func say(c net.Conn, s string) {
	_, _ = fmt.Fprint(c, s)
}

func setEnv(t *testing.T, addr string) {
	t.Helper()

	host, port, _ := net.SplitHostPort(addr)

	t.Setenv("EMAIL_SMTP_HOST", host)
	t.Setenv("EMAIL_SMTP_PORT", port)
	t.Setenv("EMAIL_SMTP_USER", "")
	t.Setenv("EMAIL_SMTP_PASS", "")
	t.Setenv("EMAIL_FROM", "kraclaw@example.com")
	t.Setenv("EMAIL_SUBJECT", "Test")
}

func TestOwnsJID(t *testing.T) {
	e := &Email{}

	tests := []struct {
		name string
		jid  string
		want bool
	}{
		{"email jid", "email:bob@example.com", true},
		{"slack jid", "slack:C12345", false},
		{"empty jid", "", false},
		{"prefix only", "email:", true},
		{"partial prefix", "emai", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := e.OwnsJID(tt.jid); got != tt.want {
				t.Errorf("OwnsJID(%q) = %v, want %v", tt.jid, got, tt.want)
			}
		})
	}
}

func TestName(t *testing.T) {
	if got := (&Email{}).Name(); got != "email" {
		t.Errorf("Name() = %q, want %q", got, "email")
	}
}

func TestIsConnectedAndDisconnect(t *testing.T) {
	e := New(channel.ChannelConfig{})

	if e.IsConnected() {
		t.Error("new Email should not be connected")
	}

	if err := e.Disconnect(context.Background()); err != nil {
		t.Errorf("Disconnect() before Connect: %v", err)
	}
}

func TestConnectHandshake(t *testing.T) {
	addr, _ := fakeSMTP(t)
	setEnv(t, addr)

	e := New(channel.ChannelConfig{})

	if err := e.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if !e.IsConnected() {
		t.Error("IsConnected() = false after a successful handshake")
	}
}

func TestConnectFailsWithoutServer(t *testing.T) {
	// Port 1 on loopback: nothing listens there, the dial fails fast.
	t.Setenv("EMAIL_SMTP_HOST", "127.0.0.1")
	t.Setenv("EMAIL_SMTP_PORT", "1")

	e := New(channel.ChannelConfig{})

	if err := e.Connect(context.Background()); err == nil {
		t.Error("Connect() without a server = nil error, want a dial failure")
	}
}

func TestSendMessageDelivers(t *testing.T) {
	addr, bodies := fakeSMTP(t)
	setEnv(t, addr)

	e := New(channel.ChannelConfig{})

	if err := e.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := e.SendMessage(context.Background(), "email:bob@example.com", "hello email"); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}

	select {
	case body := <-bodies:
		if !strings.Contains(body, "To: bob@example.com") {
			t.Errorf("DATA body missing recipient: %q", body)
		}

		if !strings.Contains(body, "hello email") {
			t.Errorf("DATA body missing message text: %q", body)
		}
	default:
		t.Fatal("no DATA body received by the fake SMTP server")
	}
}

func TestSendMessageNotConnected(t *testing.T) {
	e := New(channel.ChannelConfig{})

	err := e.SendMessage(context.Background(), "email:bob@example.com", "hi")
	if err == nil {
		t.Fatal("SendMessage() without Connect = nil error, want 'not connected'")
	}
}

func TestSendMessageNoRecipient(t *testing.T) {
	addr, _ := fakeSMTP(t)
	setEnv(t, addr)

	e := New(channel.ChannelConfig{})

	if err := e.Connect(context.Background()); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := e.SendMessage(context.Background(), "email:", "hi"); err == nil {
		t.Error("SendMessage() with empty recipient = nil error, want 'no recipient'")
	}
}

func TestSetTypingIsNoOp(t *testing.T) {
	e := New(channel.ChannelConfig{})

	if err := e.SetTyping(context.Background(), "email:bob@example.com", true); err != nil {
		t.Errorf("SetTyping(true) = %v, want nil", err)
	}
}

func TestRegistryFactoryContract(t *testing.T) {
	factory, ok := channel.DefaultRegistry.Get("email")
	if !ok {
		t.Fatal("'email' not registered in DefaultRegistry")
	}

	t.Setenv("EMAIL_SMTP_HOST", "")

	ch, err := factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() without config: %v", err)
	}

	if ch != nil {
		t.Error("factory() without config returned a channel, want (nil, nil)")
	}

	t.Setenv("EMAIL_SMTP_HOST", "smtp.example.com")

	ch, err = factory(channel.ChannelConfig{})
	if err != nil {
		t.Fatalf("factory() with config: %v", err)
	}

	if ch == nil {
		t.Error("factory() with config = nil, want a channel")
	}
}
