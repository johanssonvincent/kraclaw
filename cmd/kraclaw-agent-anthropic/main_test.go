package main

import (
	"context"
	"log/slog"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/tools"
)

func TestInitSearchClient_NoKey(t *testing.T) {
	t.Setenv("KRACLAW_SEARCH_API_KEY", "")

	if got := initSearchClient(); got != nil {
		t.Errorf("initSearchClient() without a key = %v, want nil", got)
	}
}

func TestInitSearchClient_DefaultsToTavily(t *testing.T) {
	t.Setenv("KRACLAW_SEARCH_API_KEY", "test-key")
	t.Setenv("KRACLAW_SEARCH_PROVIDER", "")

	got := initSearchClient()
	if got == nil {
		t.Fatal("initSearchClient() with a key = nil, want a client")
	}

	if got.Provider() != "tavily" {
		t.Errorf("Provider() = %q, want the default tavily", got.Provider())
	}
}

func TestHandleToolCall_UnknownFallsThroughToMCP(t *testing.T) {
	tc := &toolCall{Name: "some_mcp_tool", Args: map[string]any{"a": 1}}

	text, handled := handleToolCall(context.Background(), tc, nil, slog.Default())
	if handled {
		t.Error("handleToolCall() handled = true, want false for an unknown name")
	}

	if text != "" {
		t.Errorf("handleToolCall() text = %q, want empty", text)
	}
}

func TestHandleToolCall_WebSearchWithoutClient(t *testing.T) {
	tc := &toolCall{Name: "web_search", Args: map[string]any{"query": "latest news"}}

	text, handled := handleToolCall(context.Background(), tc, nil, slog.Default())
	if !handled {
		t.Fatal("handleToolCall() handled = false, want true for web_search")
	}

	if text != "Web search is not configured." {
		t.Errorf("handleToolCall() = %q, want the not-configured message", text)
	}
}

func TestHandleToolCall_WebSearchEmptyQuery(t *testing.T) {
	client := tools.NewSearchClient(tools.Provider("tavily"), "test-key", "")
	tc := &toolCall{Name: "web_search", Args: map[string]any{"query": ""}}

	text, handled := handleToolCall(context.Background(), tc, client, slog.Default())
	if !handled {
		t.Fatal("handleToolCall() handled = false, want true for web_search")
	}

	if text != "Search query is required." {
		t.Errorf("handleToolCall() = %q, want the required-query message", text)
	}
}
