package credproxy

import (
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/config"
	"github.com/johanssonvincent/kraclaw/internal/routing"
)

func TestNewProxyRouter_Disabled(t *testing.T) {
	r, err := newProxyRouter(config.ProxyConfig{})
	if err != nil {
		t.Fatalf("newProxyRouter() error = %v", err)
	}

	if r != nil {
		t.Error("newProxyRouter() with empty strategy should disable routing (nil)")
	}
}

func TestNewProxyRouter_Enabled(t *testing.T) {
	r, err := newProxyRouter(config.ProxyConfig{
		Routing: routing.Config{Strategy: routing.StrategyFailoverOnly},
	})
	if err != nil {
		t.Fatalf("newProxyRouter() error = %v", err)
	}

	if r == nil {
		t.Fatal("newProxyRouter() with failover_only should build a router")
	}
}

func TestNew_WithRouting(t *testing.T) {
	p, err := New(config.ProxyConfig{
		AnthropicAPIKey: "test-key",
		Routing:         routing.Config{Strategy: routing.StrategyFailoverOnly},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if p.router == nil {
		t.Error("New() with routing enabled should install a router")
	}
}

func TestNew_WithoutRouting(t *testing.T) {
	p, err := New(config.ProxyConfig{AnthropicAPIKey: "test-key"})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if p.router != nil {
		t.Error("New() with routing disabled should not install a router")
	}
}
