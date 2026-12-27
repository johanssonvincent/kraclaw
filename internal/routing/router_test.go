package routing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/provider"
)

func newTestRouter(t *testing.T, cfg Config) *Router {
	t.Helper()

	r, err := New(cfg, provider.NewRegistry())
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	return r
}

func TestNew(t *testing.T) {
	r := newTestRouter(t, Config{Strategy: StrategyFailoverOnly})
	if r == nil {
		t.Fatal("New() returned nil")
	}
}

func TestNew_NilRegistry(t *testing.T) {
	r, err := New(Config{}, nil)
	if err == nil {
		t.Fatal("New() with nil registry should fail, got error = nil")
	}

	if r != nil {
		t.Errorf("New() = %v, want nil on error", r)
	}
}

func TestNew_ZeroValueConfigGetsDefaults(t *testing.T) {
	r := newTestRouter(t, Config{})

	if r.cfg.MaxRetries != 2 {
		t.Errorf("MaxRetries = %d, want 2", r.cfg.MaxRetries)
	}

	if r.cfg.UnhealthyThreshold != 3 {
		t.Errorf("UnhealthyThreshold = %d, want 3", r.cfg.UnhealthyThreshold)
	}

	if r.cfg.HealthyThreshold != 2 {
		t.Errorf("HealthyThreshold = %d, want 2", r.cfg.HealthyThreshold)
	}

	if r.cfg.HealthCheckInterval != 60*1e9 {
		t.Errorf("HealthCheckInterval = %v, want 60s", r.cfg.HealthCheckInterval)
	}

	if r.cfg.PrimaryProvider != provider.ProviderAnthropic {
		t.Errorf("PrimaryProvider = %q, want anthropic", r.cfg.PrimaryProvider)
	}
}

func TestSelectProvider_FailoverOnly(t *testing.T) {
	r := newTestRouter(t, Config{
		Strategy:          StrategyFailoverOnly,
		PrimaryProvider:   "anthropic",
		FailoverProviders: "openai",
	})

	p, err := r.SelectProvider(context.Background(), "test-group")
	if err != nil {
		t.Errorf("SelectProvider() error = %v", err)
	}
	if p != "anthropic" {
		t.Errorf("SelectProvider() = %q, want %q", p, "anthropic")
	}
}

func TestSelectProvider_RoundRobin(t *testing.T) {
	r := newTestRouter(t, Config{Strategy: StrategyRoundRobin})

	seen := map[string]bool{}

	for range 10 {
		p, err := r.SelectProvider(context.Background(), "test-group")
		if err != nil {
			t.Fatalf("SelectProvider() error = %v", err)
		}

		if p != "anthropic" && p != "openai" {
			t.Errorf("SelectProvider() = %q, want anthropic or openai", p)
		}

		seen[p] = true
	}

	// With both providers healthy the rotation must actually visit both.
	if len(seen) != 2 {
		t.Errorf("round robin visited %d providers, want 2", len(seen))
	}
}

func TestSelectProvider_RoundRobinSkipsUnhealthy(t *testing.T) {
	r := newTestRouter(t, Config{
		Strategy:           StrategyRoundRobin,
		UnhealthyThreshold: 1,
	})

	// One real failure marks it unhealthy; the rotation must walk forward
	// to the healthy provider instead of returning it (or providers[0]).
	r.RecordFailure("anthropic", testErr{})

	for range 6 {
		p, err := r.SelectProvider(context.Background(), "test-group")
		if err != nil {
			t.Fatalf("SelectProvider() error = %v", err)
		}

		if p != "openai" {
			t.Fatalf("SelectProvider() = %q, want openai (anthropic unhealthy)", p)
		}
	}
}

func TestSelectProvider_CostOptimizedUsesConfiguredModel(t *testing.T) {
	// claude-haiku-4-5 is an Anthropic model: the configured model must
	// decide, not the cheapest entry in the whole cost table.
	r := newTestRouter(t, Config{
		Strategy: StrategyCostOptimized,
		Model:    "claude-haiku-4-5",
	})

	p, err := r.SelectProvider(context.Background(), "test-group")
	if err != nil {
		t.Fatalf("SelectProvider() error = %v", err)
	}

	if p != "anthropic" {
		t.Errorf("SelectProvider() = %q, want anthropic (only provider serving claude-haiku-4-5)", p)
	}

	// gpt-5.2 is an OpenAI model.
	r2 := newTestRouter(t, Config{
		Strategy: StrategyCostOptimized,
		Model:    "gpt-5.2",
	})

	p, err = r2.SelectProvider(context.Background(), "test-group")
	if err != nil {
		t.Fatalf("SelectProvider() error = %v", err)
	}

	if p != "openai" {
		t.Errorf("SelectProvider() = %q, want openai (only provider serving gpt-5.2)", p)
	}
}

func TestSelectProvider_QualityOptimized(t *testing.T) {
	r := newTestRouter(t, Config{
		Strategy:         StrategyQualityOptimized,
		HealthyThreshold: 1,
	})

	r.RecordSuccess("anthropic", 100)
	r.RecordSuccess("openai", 50)

	// Anthropic outranks OpenAI regardless of latency.
	p, err := r.SelectProvider(context.Background(), "test-group")
	if err != nil {
		t.Fatalf("SelectProvider() error = %v", err)
	}

	if p != "anthropic" {
		t.Errorf("SelectProvider() = %q, want anthropic (higher quality)", p)
	}
}

func TestSelectProvider_LatencyOptimized(t *testing.T) {
	r := newTestRouter(t, Config{
		Strategy:         StrategyLatencyOptimized,
		HealthyThreshold: 1,
	})

	r.RecordSuccess("anthropic", 200)
	r.RecordSuccess("openai", 40)

	p, err := r.SelectProvider(context.Background(), "test-group")
	if err != nil {
		t.Fatalf("SelectProvider() error = %v", err)
	}

	if p != "openai" {
		t.Errorf("SelectProvider() = %q, want openai (lower latency)", p)
	}
}

func TestRecordSuccess(t *testing.T) {
	cfg := Config{
		Strategy:         StrategyFailoverOnly,
		HealthyThreshold: 2,
	}
	r := newTestRouter(t, cfg)

	r.RecordSuccess("anthropic", 100.0)
	r.RecordSuccess("anthropic", 120.0)

	health := r.GetHealth()
	h := health["anthropic"]
	if h.Status != StatusHealthy {
		t.Errorf("Status = %v, want %v after %d successes", h.Status, StatusHealthy, cfg.HealthyThreshold)
	}
}

func TestRecordFailure(t *testing.T) {
	cfg := Config{
		Strategy:           StrategyFailoverOnly,
		UnhealthyThreshold: 3,
	}
	r := newTestRouter(t, cfg)

	// Mark as healthy first.
	r.RecordSuccess("anthropic", 100.0)
	r.RecordSuccess("anthropic", 100.0)

	// Then fail.
	r.RecordFailure("anthropic", testErr{})
	r.RecordFailure("anthropic", testErr{})
	r.RecordFailure("anthropic", testErr{})

	health := r.GetHealth()
	h := health["anthropic"]
	if h.Status != StatusUnhealthy {
		t.Errorf("Status = %v, want %v after %d failures", h.Status, StatusUnhealthy, cfg.UnhealthyThreshold)
	}
}

func TestIsHealthy(t *testing.T) {
	r := newTestRouter(t, Config{Strategy: StrategyFailoverOnly})

	// Unknown provider should be considered healthy.
	if !r.isHealthy("unknown-provider") {
		t.Error("isHealthy() should return true for unknown provider")
	}

	// Mark a provider as unhealthy.
	r.mu.Lock()
	r.health["anthropic"] = &ProviderHealth{
		Name:   "anthropic",
		Status: StatusUnhealthy,
	}
	r.mu.Unlock()

	if r.isHealthy("anthropic") {
		t.Error("isHealthy() should return false for unhealthy provider")
	}
}

func TestGetHealth(t *testing.T) {
	r := newTestRouter(t, Config{Strategy: StrategyFailoverOnly})

	health := r.GetHealth()
	if len(health) == 0 {
		t.Error("GetHealth() should return health for registered providers")
	}
}

func TestConfig_StrategyEnabled(t *testing.T) {
	tests := []struct {
		strategy Strategy
		want     bool
	}{
		{StrategyFailoverOnly, true},
		{StrategyCostOptimized, true},
		{"", false},
		{"none", false},
	}

	for _, tt := range tests {
		t.Run(string(tt.strategy), func(t *testing.T) {
			cfg := Config{Strategy: tt.strategy}
			if got := cfg.StrategyEnabled(); got != tt.want {
				t.Errorf("StrategyEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadDefaultCosts(t *testing.T) {
	costs := loadDefaultCosts()
	if len(costs) == 0 {
		t.Error("loadDefaultCosts() should return costs")
	}

	// Check that we have costs for both providers.
	hasAnthropic := false
	hasOpenAI := false
	for _, c := range costs {
		if c.Provider == provider.ProviderAnthropic {
			hasAnthropic = true
		}
		if c.Provider == provider.ProviderOpenAI {
			hasOpenAI = true
		}
	}

	if !hasAnthropic {
		t.Error("Should have Anthropic costs")
	}
	if !hasOpenAI {
		t.Error("Should have OpenAI costs")
	}
}

// retryTestRouter builds a failover router where the primary is marked
// unhealthy after a single failure, so a 5xx on the primary fails over.
func retryTestRouter(t *testing.T) *Router {
	t.Helper()

	return newTestRouter(t, Config{
		Strategy:           StrategyFailoverOnly,
		PrimaryProvider:    provider.ProviderAnthropic,
		FailoverProviders:  provider.ProviderOpenAI,
		UnhealthyThreshold: 1,
		MaxRetries:         2,
	})
}

func TestRetryHandler_RetriesAndRebuildsBody(t *testing.T) {
	r := retryTestRouter(t)

	var bodiesSeen []string
	var providersSeen []string

	h := NewRetryHandler(r, func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}

		bodiesSeen = append(bodiesSeen, string(body))
		providersSeen = append(providersSeen, req.Header.Get("X-Kraclaw-Provider"))

		if req.Header.Get("X-Kraclaw-Provider") == "anthropic" {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("hello"))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}

	if rec.Body.String() != "ok" {
		t.Errorf("body = %q, want %q (retried 5xx must not leak into the response)", rec.Body.String(), "ok")
	}

	// The request body must be intact on every attempt.
	if len(bodiesSeen) != 2 || bodiesSeen[0] != "hello" || bodiesSeen[1] != "hello" {
		t.Errorf("bodies seen = %v, want [hello hello]", bodiesSeen)
	}

	// The retry must have failed over to the other provider.
	if len(providersSeen) != 2 || providersSeen[0] != "anthropic" || providersSeen[1] != "openai" {
		t.Errorf("providers seen = %v, want [anthropic openai]", providersSeen)
	}
}

func TestRetryHandler_AllAttemptsFail(t *testing.T) {
	r := retryTestRouter(t)

	h := NewRetryHandler(r, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("hello"))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}

	if !strings.Contains(rec.Body.String(), "all providers failed") {
		t.Errorf("body = %q, want all-providers-failed message", rec.Body.String())
	}
}

func TestRetryHandler_StreamingPreserved(t *testing.T) {
	r := retryTestRouter(t)

	h := NewRetryHandler(r, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("chunk1"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("chunk2"))
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}

	if rec.Body.String() != "chunk1chunk2" {
		t.Errorf("body = %q, want chunk1chunk2", rec.Body.String())
	}
}

type testErr struct{}

func (testErr) Error() string { return "test error" }

// The retry handler buffers the request body so a retry can replay it, and it
// runs outside the credential/host guards. Without a cap, any caller that can
// reach the proxy — including one with no valid group token — could make it
// allocate an unbounded buffer before the request is rejected.
func TestRetryHandler_RejectsOversizedBody(t *testing.T) {
	r := newTestRouter(t, Config{
		Strategy:            StrategyFailoverOnly,
		PrimaryProvider:     provider.ProviderAnthropic,
		FailoverProviders:   provider.ProviderOpenAI,
		MaxRetries:          2,
		MaxRequestBodyBytes: 16,
	})

	handlerCalled := false
	h := NewRetryHandler(r, func(w http.ResponseWriter, _ *http.Request) {
		handlerCalled = true
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(strings.Repeat("x", 64)))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", rec.Code)
	}

	if handlerCalled {
		t.Error("wrapped handler ran for an oversized body")
	}
}

func TestRetryHandler_AllowsBodyAtLimit(t *testing.T) {
	r := newTestRouter(t, Config{
		Strategy:            StrategyFailoverOnly,
		PrimaryProvider:     provider.ProviderAnthropic,
		MaxRetries:          0,
		MaxRequestBodyBytes: 16,
	})

	var seen string
	h := NewRetryHandler(r, func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		seen = string(body)
		w.WriteHeader(http.StatusOK)
	})

	payload := strings.Repeat("x", 16)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(payload))
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	if seen != payload {
		t.Errorf("handler saw %d bytes, want %d", len(seen), len(payload))
	}
}

func TestWithDefaults_MaxRequestBodyBytes(t *testing.T) {
	if got := withDefaults(Config{}).MaxRequestBodyBytes; got != defaultMaxRequestBodyBytes {
		t.Errorf("MaxRequestBodyBytes = %d, want %d", got, defaultMaxRequestBodyBytes)
	}

	if got := withDefaults(Config{MaxRequestBodyBytes: 5}).MaxRequestBodyBytes; got != 5 {
		t.Errorf("explicit MaxRequestBodyBytes = %d, want 5 (must not be overwritten)", got)
	}
}
