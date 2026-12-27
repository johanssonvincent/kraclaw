package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func validConfig() Config {
	return Config{
		Server: ServerConfig{
			GRPCInsecure:     true,
			GRPCAllowedCIDRs: "10.0.0.0/8",
		},
		Proxy: ProxyConfig{
			AnthropicAPIKey: "sk-test",
		},
		K8s: K8sConfig{
			AgentImageAnthropic: "ghcr.io/test/anthropic:latest",
		},
		Queue: QueueConfig{
			MaxConcurrent:         5,
			RateLimitTokensPerSec: 10,
			MaxMessageSizeBytes:   32768,
			MessageLimit:          500,
		},
		Channels: ChannelsConfig{
			Timezone: "UTC",
		},
	}
}

func TestValidate_RequiresAtLeastOneAgentImage(t *testing.T) {
	cfg := validConfig()
	cfg.K8s.AgentImageAnthropic = ""
	cfg.K8s.AgentImageOpenAI = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when no agent image configured")
	}
}

func TestValidate_RequiresAnthropicImageWhenAnthropicKeySet(t *testing.T) {
	cfg := validConfig()
	cfg.K8s.AgentImageAnthropic = ""
	cfg.K8s.AgentImageOpenAI = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when ANTHROPIC_API_KEY is set without AGENT_IMAGE_ANTHROPIC")
	}
}

func TestValidate_AcceptsProviderSpecificImage(t *testing.T) {
	cfg := validConfig()
	cfg.K8s.AgentImageAnthropic = "ghcr.io/test/anthropic:latest"
	cfg.K8s.AgentImageOpenAI = ""
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_InvalidEncryptionKeyLength(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.CredentialEncryptionKey = "tooshort"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for short encryption key")
	}
}

func TestValidate_InvalidEncryptionKeyHex(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.CredentialEncryptionKey = strings.Repeat("zz", 32)
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for invalid hex")
	}
}

func TestValidate_ValidEncryptionKey(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.CredentialEncryptionKey = strings.Repeat("ab", 32)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_OpenAIOnlyRequiresEncryptionKey(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.AnthropicAPIKey = ""
	cfg.Proxy.OpenAIAPIKey = "sk-openai-test"
	cfg.K8s.AgentImageAnthropic = ""
	cfg.K8s.AgentImageOpenAI = "ghcr.io/test/openai:latest"
	cfg.Proxy.CredentialEncryptionKey = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when only OpenAI credentials set without encryption key")
	}
}

func TestValidate_OpenAIOnlyWithEncryptionKeyPasses(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.AnthropicAPIKey = ""
	cfg.Proxy.OpenAIAPIKey = "sk-openai-test"
	cfg.K8s.AgentImageAnthropic = ""
	cfg.K8s.AgentImageOpenAI = "ghcr.io/test/openai:latest"
	cfg.Proxy.CredentialEncryptionKey = strings.Repeat("ab", 32)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_OpenAIProviderRequiresOpenAIImage(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.AnthropicAPIKey = ""
	cfg.Proxy.OpenAIAPIKey = "sk-openai-test"
	cfg.K8s.AgentImageAnthropic = ""
	cfg.K8s.AgentImageOpenAI = ""
	cfg.Proxy.CredentialEncryptionKey = strings.Repeat("ab", 32)
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when OPENAI_API_KEY is set without AGENT_IMAGE_OPENAI")
	}
}

func TestValidate_MultiProviderRequiresEncryptionKey(t *testing.T) {
	// Test case: when we have multiple providers that would require encryption,
	// we should require the encryption key to be set
	cfg := validConfig()
	cfg.Proxy.AnthropicAPIKey = "sk-anthropic-test"
	cfg.Proxy.OpenAIAPIKey = "sk-openai-test"
	cfg.K8s.AgentImageAnthropic = "ghcr.io/test/anthropic:latest"
	cfg.K8s.AgentImageOpenAI = "ghcr.io/test/openai:latest"
	// No encryption key set - should fail validation
	cfg.Proxy.CredentialEncryptionKey = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when multi-provider setup requires encryption key")
	}
}

func TestValidate_MultiProviderWithEncryptionPasses(t *testing.T) {
	// Test case: when we have multiple providers that would require encryption,
	// and the encryption key is set, it should pass
	cfg := validConfig()
	cfg.Proxy.AnthropicAPIKey = "sk-anthropic-test"
	cfg.Proxy.OpenAIAPIKey = "sk-openai-test"
	cfg.K8s.AgentImageAnthropic = "ghcr.io/test/anthropic:latest"
	cfg.K8s.AgentImageOpenAI = "ghcr.io/test/openai:latest"
	cfg.Proxy.CredentialEncryptionKey = strings.Repeat("ab", 32)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		check   func(*testing.T, *Config)
		wantErr bool
	}{
		{
			name:    "required fields missing",
			env:     map[string]string{},
			wantErr: true,
		},
		{
			name: "minimal valid config",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
			},
			check: func(t *testing.T, cfg *Config) {
				if cfg.MySQL.DSN != "user:pass@tcp(localhost:3306)/kraclaw" {
					t.Errorf("unexpected MySQL DSN: %s", cfg.MySQL.DSN)
				}
				if cfg.K8s.AgentImageAnthropic != "registry.local/anthropic:latest" {
					t.Errorf("unexpected anthropic agent image: %s", cfg.K8s.AgentImageAnthropic)
				}
			},
		},
		{
			name: "defaults applied",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
			},
			check: func(t *testing.T, cfg *Config) {
				if cfg.Server.GRPCAddr != ":50051" {
					t.Errorf("unexpected gRPC addr: %s", cfg.Server.GRPCAddr)
				}
				if cfg.Server.RESTAddr != ":8080" {
					t.Errorf("unexpected REST addr: %s", cfg.Server.RESTAddr)
				}
				if cfg.Server.GRPCTLSCertFile != "/var/run/kraclaw/grpc-tls/tls.crt" {
					t.Errorf("unexpected gRPC TLS cert file: %s", cfg.Server.GRPCTLSCertFile)
				}
				if cfg.Server.GRPCAllowedCIDRs != "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fd00::/8,127.0.0.0/8,::1/128" {
					t.Errorf("unexpected gRPC allowed CIDRs: %s", cfg.Server.GRPCAllowedCIDRs)
				}
				if cfg.Queue.MaxConcurrent != 5 {
					t.Errorf("unexpected max concurrent: %d", cfg.Queue.MaxConcurrent)
				}
				if cfg.Queue.IdleTimeout != 30*time.Minute {
					t.Errorf("unexpected idle timeout: %v", cfg.Queue.IdleTimeout)
				}
				if cfg.MySQL.MaxOpenConns != 10 {
					t.Errorf("unexpected max open conns: %d", cfg.MySQL.MaxOpenConns)
				}
				if cfg.Logging.Format != "json" {
					t.Errorf("unexpected log format: %s", cfg.Logging.Format)
				}
				if cfg.Channels.AssistantName != "Kraclaw" {
					t.Errorf("unexpected assistant name: %s", cfg.Channels.AssistantName)
				}
			},
		},
		{
			name: "custom values",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
				"GRPC_ADDR":             ":9090",
				"GRPC_ALLOWED_CIDRS":    "10.42.0.0/16,10.43.0.0/16",
				"MAX_CONCURRENT":        "10",
				"LOG_LEVEL":             "debug",
				"ASSISTANT_NAME":        "Andy",
			},
			check: func(t *testing.T, cfg *Config) {
				if cfg.Server.GRPCAddr != ":9090" {
					t.Errorf("unexpected gRPC addr: %s", cfg.Server.GRPCAddr)
				}
				if cfg.Server.GRPCAllowedCIDRs != "10.42.0.0/16,10.43.0.0/16" {
					t.Errorf("unexpected gRPC allowed CIDRs: %s", cfg.Server.GRPCAllowedCIDRs)
				}
				if cfg.Queue.MaxConcurrent != 10 {
					t.Errorf("unexpected max concurrent: %d", cfg.Queue.MaxConcurrent)
				}
				if cfg.Logging.Level != "debug" {
					t.Errorf("unexpected log level: %s", cfg.Logging.Level)
				}
				if cfg.Channels.AssistantName != "Andy" {
					t.Errorf("unexpected assistant name: %s", cfg.Channels.AssistantName)
				}
			},
		},
		{
			name: "missing API key",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
			},
			wantErr: true,
		},
		{
			name: "invalid timezone",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
				"TZ":                    "Not/A/Timezone",
			},
			wantErr: true,
		},
		{
			name: "zero max concurrent",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
				"MAX_CONCURRENT":        "0",
			},
			wantErr: true,
		},
		{
			name: "empty gRPC allowlist",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE":           "registry.local/agent:latest",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
				"GRPC_ALLOWED_CIDRS":    "",
			},
			wantErr: true,
		},
		{
			name: "fast start enabled by default",
			env: map[string]string{
				"MYSQL_DSN":             "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE_ANTHROPIC": "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":     "sk-test",
				"GRPC_INSECURE":         "true",
			},
			check: func(t *testing.T, cfg *Config) {
				if !cfg.K8s.FastStartEnabled {
					t.Errorf("expected default FastStartEnabled true, got %v", cfg.K8s.FastStartEnabled)
				}
			},
		},
		{
			name: "fast start disabled via env",
			env: map[string]string{
				"MYSQL_DSN":              "user:pass@tcp(localhost:3306)/kraclaw",
				"AGENT_IMAGE_ANTHROPIC":  "registry.local/anthropic:latest",
				"ANTHROPIC_API_KEY":      "sk-test",
				"GRPC_INSECURE":          "true",
				"K8S_FAST_START_ENABLED": "false",
			},
			check: func(t *testing.T, cfg *Config) {
				if cfg.K8s.FastStartEnabled {
					t.Errorf("expected FastStartEnabled false, got %v", cfg.K8s.FastStartEnabled)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetNATSEnv(t)
			envKeys := []string{
				"MYSQL_DSN", "AGENT_IMAGE", "GRPC_ADDR", "REST_ADDR",
				"GRPC_TLS_CERT_FILE", "GRPC_TLS_KEY_FILE", "GRPC_TLS_CLIENT_CA_FILE",
				"GRPC_ALLOWED_CIDRS", "GRPC_REFLECTION_ENABLED",
				"K8S_NAMESPACE", "K8S_IN_CLUSTER", "K8S_FAST_START_ENABLED",
				"PROXY_ADDR", "ANTHROPIC_UPSTREAM_URL", "ANTHROPIC_API_KEY",
				"OPENAI_UPSTREAM_URL", "OPENAI_API_KEY", "CREDENTIAL_ENCRYPTION_KEY",
				"AGENT_IMAGE_ANTHROPIC", "AGENT_IMAGE_OPENAI",
				"MAX_CONCURRENT", "IDLE_TIMEOUT", "LOG_LEVEL", "LOG_FORMAT",
				"ASSISTANT_NAME", "TZ", "DISCORD_TOKEN", "TELEGRAM_TOKEN",
				"METRICS_ENABLED", "METRICS_PATH",
				"MYSQL_MAX_OPEN_CONNS", "MYSQL_MAX_IDLE_CONNS", "MYSQL_CONN_MAX_LIFETIME",
				"TASK_CLOSE_DELAY", "MAX_RETRIES", "RETRY_BASE_DELAY",
				"SCHEDULER_POLL_INTERVAL",
			}
			for _, k := range envKeys {
				_ = os.Unsetenv(k)
			}

			for k, v := range tt.env {
				_ = os.Setenv(k, v)
			}

			cfg, err := Load()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.check != nil && cfg != nil {
				tt.check(t, cfg)
			}
		})
	}
}

func unsetNATSEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"NATS_URL", "NATS_USER", "NATS_PASSWORD", "NATS_AUTH_SECRET"} {
		key := key
		if old, had := os.LookupEnv(key); had {
			t.Cleanup(func() { _ = os.Setenv(key, old) })
		}
		_ = os.Unsetenv(key)
	}
}

func TestValidate_GroupTokenSecretTooShort(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.GroupTokenSecret = "short"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for a group token secret shorter than 32 characters")
	}
}

func TestValidate_GroupTokenSecretAccepted(t *testing.T) {
	cfg := validConfig()
	cfg.Proxy.GroupTokenSecret = strings.Repeat("a", 32)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Queue settings that reach the message pipeline are rejected when they would
// silently stop delivery: a zero-capacity token bucket drops every inbound
// message, and LIMIT 0 makes every poll return nothing. Both used to start
// cleanly and look like "the bot stopped answering".
func TestValidate_QueueSettingsThatStopDelivery(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr bool
	}{
		{
			name:    "zero rate limit drops every message",
			mutate:  func(c *Config) { c.Queue.RateLimitTokensPerSec = 0 },
			wantErr: true,
		},
		{
			name:    "negative rate limit drops every message",
			mutate:  func(c *Config) { c.Queue.RateLimitTokensPerSec = -1 },
			wantErr: true,
		},
		{
			name:    "zero message limit never selects a row",
			mutate:  func(c *Config) { c.Queue.MessageLimit = 0 },
			wantErr: true,
		},
		{
			name:    "negative message limit is not a valid LIMIT",
			mutate:  func(c *Config) { c.Queue.MessageLimit = -5 },
			wantErr: true,
		},
		{
			name:    "negative message size is meaningless",
			mutate:  func(c *Config) { c.Queue.MaxMessageSizeBytes = -1 },
			wantErr: true,
		},
		{
			name:    "zero message size keeps meaning disabled",
			mutate:  func(c *Config) { c.Queue.MaxMessageSizeBytes = 0 },
			wantErr: false,
		},
		{
			name: "smallest usable values are accepted",
			mutate: func(c *Config) {
				c.Queue.RateLimitTokensPerSec = 1
				c.Queue.MessageLimit = 1
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(&cfg)

			err := cfg.Validate()

			if tt.wantErr && err == nil {
				t.Fatal("expected a validation error, got nil")
			}

			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// The error has to name the environment variable: the operator reads it in a
// crash-loop log, not next to docs.
func TestValidate_QueueErrorNamesTheVariable(t *testing.T) {
	cfg := validConfig()
	cfg.Queue.RateLimitTokensPerSec = 0

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected a validation error, got nil")
	}

	if !strings.Contains(err.Error(), "RATE_LIMIT_TOKENS_PER_SEC") {
		t.Fatalf("error does not name the variable: %v", err)
	}
}

// The routing knobs are nested three levels deep (Config.Proxy → ProxyConfig.
// Routing → routing.Config fields). envconfig joins the levels, so the names
// the binary reads are PROXY_ROUTING_<FIELD>. config.go documented
// "ROUTING_STRATEGY etc.", which has no effect: setting it leaves the strategy
// at the default. Pin every name so the doc and the code cannot drift again.
func TestLoad_ProxyRoutingEnvNames(t *testing.T) {
	t.Setenv("MYSQL_DSN", "user:pass@tcp(localhost:3306)/kraclaw")
	t.Setenv("AGENT_IMAGE", "registry.local/agent:latest")
	t.Setenv("AGENT_IMAGE_ANTHROPIC", "registry.local/anthropic:latest")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Proxy.Routing.Strategy != "failover_only" {
		t.Errorf("default routing strategy = %q, want %q", cfg.Proxy.Routing.Strategy, "failover_only")
	}

	// ROUTING_STRATEGY — the name config.go used to document — does not reach
	// the setting: the nested field prefix is PROXY_ROUTING.
	t.Setenv("ROUTING_STRATEGY", "round_robin")

	if cfg, err = Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Proxy.Routing.Strategy != "failover_only" {
		t.Fatalf("ROUTING_STRATEGY reached Proxy.Routing.Strategy (%q): update config.go and this test", cfg.Proxy.Routing.Strategy)
	}

	for k, v := range map[string]string{
		"PROXY_ROUTING_STRATEGY":             "round_robin",
		"PROXY_ROUTING_PRIMARY_PROVIDER":     "openai",
		"PROXY_ROUTING_FAILOVER_PROVIDERS":   "anthropic,google",
		"PROXY_ROUTING_MAX_RETRIES":          "4",
		"PROXY_ROUTING_HEALTH_CHECK_TIMEOUT": "9s",
		"PROXY_ROUTING_UNHEALTHY_THRESHOLD":  "5",
		"PROXY_ROUTING_HEALTHY_THRESHOLD":    "3",
		"PROXY_ROUTING_COST_OPTIMIZED":       "true",
		"PROXY_ROUTING_MODEL":                "claude-sonnet-4-6",
	} {
		t.Setenv(k, v)
	}

	if cfg, err = Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	got := cfg.Proxy.Routing

	if got.Strategy != "round_robin" || got.PrimaryProvider != "openai" || got.FailoverProviders != "anthropic,google" {
		t.Errorf("strategy/primary/failover = %q/%q/%q, want round_robin/openai/anthropic,google",
			got.Strategy, got.PrimaryProvider, got.FailoverProviders)
	}

	if got.MaxRetries != 4 || got.UnhealthyThreshold != 5 || got.HealthyThreshold != 3 || !got.EnableCostOptimization {
		t.Errorf("thresholds/cost = maxRetries %d, unhealthy %d, healthy %d, costOptimized %v",
			got.MaxRetries, got.UnhealthyThreshold, got.HealthyThreshold, got.EnableCostOptimization)
	}

	if got.Model != "claude-sonnet-4-6" {
		t.Errorf("model = %q, want claude-sonnet-4-6", got.Model)
	}

	if got.HealthCheckTimeout != 9*time.Second {
		t.Errorf("health check timeout = %s, want 9s", got.HealthCheckTimeout)
	}
}
