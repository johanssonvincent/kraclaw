package config

import (
	"encoding/hex"
	"fmt"
	"time"

	"github.com/kelseyhightower/envconfig"

	"github.com/johanssonvincent/kraclaw/internal/approval"
	"github.com/johanssonvincent/kraclaw/internal/credproxy/grouptoken"
	"github.com/johanssonvincent/kraclaw/internal/routing"
)

// Config holds all application configuration.
type Config struct {
	Server    ServerConfig
	MySQL     MySQLConfig
	NATS      NATSConfig
	K8s       K8sConfig
	Proxy     ProxyConfig
	OAuth     OAuthConfig
	Queue     QueueConfig
	Scheduler SchedulerConfig
	Metrics   MetricsConfig
	Logging   LoggingConfig
	Channels  ChannelsConfig
	Approval  approval.Config
}

type ServerConfig struct {
	GRPCAddr              string `envconfig:"GRPC_ADDR" default:":50051"`
	RESTAddr              string `envconfig:"REST_ADDR" default:":8080"`
	GRPCInsecure          bool   `envconfig:"GRPC_INSECURE" default:"false"`
	GRPCTLSCertFile       string `envconfig:"GRPC_TLS_CERT_FILE" default:"/var/run/kraclaw/grpc-tls/tls.crt"`
	GRPCTLSKeyFile        string `envconfig:"GRPC_TLS_KEY_FILE" default:"/var/run/kraclaw/grpc-tls/tls.key"`
	GRPCTLSClientCAFile   string `envconfig:"GRPC_TLS_CLIENT_CA_FILE" default:"/var/run/kraclaw/grpc-tls/ca.crt"`
	GRPCAllowedCIDRs      string `envconfig:"GRPC_ALLOWED_CIDRS" default:"10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fd00::/8,127.0.0.0/8,::1/128"`
	GRPCReflectionEnabled bool   `envconfig:"GRPC_REFLECTION_ENABLED" default:"false"`
}

type MySQLConfig struct {
	DSN             string        `envconfig:"MYSQL_DSN" required:"true"`
	MaxOpenConns    int           `envconfig:"MYSQL_MAX_OPEN_CONNS" default:"10"`
	MaxIdleConns    int           `envconfig:"MYSQL_MAX_IDLE_CONNS" default:"5"`
	ConnMaxLifetime time.Duration `envconfig:"MYSQL_CONN_MAX_LIFETIME" default:"5m"`
}

type NATSConfig struct {
	URL        string `envconfig:"NATS_URL" default:"nats://localhost:4222"`
	User       string `envconfig:"NATS_USER"`
	Password   string `envconfig:"NATS_PASSWORD"`
	AuthSecret string `envconfig:"NATS_AUTH_SECRET"`
}

type K8sConfig struct {
	Namespace             string        `envconfig:"K8S_NAMESPACE" default:"kraclaw"`
	AgentImageAnthropic   string        `envconfig:"AGENT_IMAGE_ANTHROPIC"`
	AgentImageOpenAI      string        `envconfig:"AGENT_IMAGE_OPENAI"`
	InCluster             bool          `envconfig:"K8S_IN_CLUSTER" default:"true"`
	SessionsPVC           string        `envconfig:"K8S_SESSIONS_PVC" default:"kraclaw-sessions"`
	GroupsPVC             string        `envconfig:"K8S_GROUPS_PVC" default:"kraclaw-groups"`
	DataPVC               string        `envconfig:"K8S_DATA_PVC" default:"kraclaw-data"`
	SandboxStartupTimeout time.Duration `envconfig:"SANDBOX_STARTUP_TIMEOUT" default:"5m"`
	SandboxProxyURL       string        `envconfig:"SANDBOX_PROXY_URL" default:"http://kraclaw-credproxy:3001"`
	FastStartEnabled      bool          `envconfig:"K8S_FAST_START_ENABLED" default:"true"`

	// AllowedMountRoots is the allowlist of host paths a group's container
	// config may bind-mount into its sandbox pod. Comma-separated. Empty denies
	// every additional hostPath mount, because a host path is a node-level
	// capability that must be granted deliberately.
	AllowedMountRoots []string `envconfig:"SANDBOX_ALLOWED_MOUNT_ROOTS"`
}

// GroupsPVCPath returns the filesystem path for a group's workspace within the
// groups PVC. The mount path in the sandbox is /workspace, and each group has
// its own subdirectory via SubPathExpr.
func (c *K8sConfig) GroupsPVCPath(groupFolder string) string {
	return fmt.Sprintf("/groups/%s", groupFolder)
}

type ProxyConfig struct {
	Addr                 string `envconfig:"PROXY_ADDR" default:":3001"`
	AnthropicUpstreamURL string `envconfig:"ANTHROPIC_UPSTREAM_URL" default:"https://api.anthropic.com"`
	AnthropicAPIKey      string `envconfig:"ANTHROPIC_API_KEY"`
	AnthropicAPIVersion  string `envconfig:"ANTHROPIC_VERSION" default:"2023-06-01"`

	// OpenAI (platform-level fallback)
	OpenAIUpstreamURL string `envconfig:"OPENAI_UPSTREAM_URL" default:"https://api.openai.com"`
	OpenAIAPIKey      string `envconfig:"OPENAI_API_KEY"`

	// Encryption key for credential store (hex-encoded 32 bytes)
	CredentialEncryptionKey string `envconfig:"CREDENTIAL_ENCRYPTION_KEY"`

	// GroupTokenSecret authenticates the tenant selected by X-Kraclaw-Group.
	// When set (at least credproxy.MinGroupTokenSecretLen characters), the proxy
	// only serves a group's credential to a caller that also presents the
	// group's derived capability token. Empty disables the check and leaves the
	// proxy open to tenant impersonation from any pod that can reach it, so it
	// is required for multi-tenant deployments.
	GroupTokenSecret string `envconfig:"CREDPROXY_GROUP_TOKEN_SECRET"`

	// Routing selects and fails over providers for proxied requests. The
	// settings nest three levels deep (Proxy → Routing → field), so envconfig
	// reads them as PROXY_ROUTING_STRATEGY, PROXY_ROUTING_PRIMARY_PROVIDER,
	// PROXY_ROUTING_FAILOVER_PROVIDERS, ... — a bare ROUTING_STRATEGY is
	// silently ignored. See TestLoad_ProxyRoutingEnvNames. An empty strategy
	// disables routing and the proxy honours the requested provider exactly as
	// before.
	Routing routing.Config `envconfig:"ROUTING"`
}

// OAuthConfig holds OAuth-related configuration for interactive auth flows
// (e.g. ChatGPT device-code flow). Empty values fall back to package defaults.
type OAuthConfig struct {
	// ChatGPTIssuer overrides the OAuth issuer base URL used by the ChatGPT
	// device-code flow. Empty means use chatgpt.DefaultIssuer.
	ChatGPTIssuer string `envconfig:"OAUTH_CHATGPT_ISSUER"`
}

type QueueConfig struct {
	MaxConcurrent         int           `envconfig:"MAX_CONCURRENT" default:"5"`
	IdleTimeout           time.Duration `envconfig:"IDLE_TIMEOUT" default:"30m"`
	TaskCloseDelay        time.Duration `envconfig:"TASK_CLOSE_DELAY" default:"10s"`
	MaxRetries            int           `envconfig:"MAX_RETRIES" default:"5"`
	RetryBaseDelay        time.Duration `envconfig:"RETRY_BASE_DELAY" default:"5s"`
	RateLimitTokensPerSec int           `envconfig:"RATE_LIMIT_TOKENS_PER_SEC" default:"10"`
	MaxMessageSizeBytes   int           `envconfig:"MAX_MESSAGE_SIZE_BYTES" default:"32768"`
	MessageLimit          int           `envconfig:"MESSAGE_LIMIT" default:"500"`
}

type SchedulerConfig struct {
	PollInterval time.Duration `envconfig:"SCHEDULER_POLL_INTERVAL" default:"60s"`
}

type MetricsConfig struct {
	Enabled bool   `envconfig:"METRICS_ENABLED" default:"true"`
	Path    string `envconfig:"METRICS_PATH" default:"/metrics"`
}

type LoggingConfig struct {
	Level  string `envconfig:"LOG_LEVEL" default:"info"`
	Format string `envconfig:"LOG_FORMAT" default:"json"`
}

type ChannelsConfig struct {
	AssistantName string `envconfig:"ASSISTANT_NAME" default:"Kraclaw"`
	Timezone      string `envconfig:"TZ" default:"UTC"`

	// Discord
	DiscordToken string `envconfig:"DISCORD_TOKEN"`

	// Telegram
	TelegramToken string `envconfig:"TELEGRAM_TOKEN"`
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	var cfg Config
	if err := envconfig.Process("", &cfg); err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// Validate checks that the configuration is valid.
func (c *Config) Validate() error {
	if c.Proxy.AnthropicAPIKey == "" && c.Proxy.OpenAIAPIKey == "" {
		return fmt.Errorf("at least one provider credential must be set (ANTHROPIC_API_KEY or OPENAI_API_KEY)")
	}
	// OpenAI-based setups (OpenAI-only or mixed multi-provider) all go through.
	if c.Proxy.OpenAIAPIKey != "" && c.Proxy.CredentialEncryptionKey == "" {
		return fmt.Errorf("CREDENTIAL_ENCRYPTION_KEY is required when OPENAI_API_KEY is configured (multi-provider proxy encrypts per-group credentials)")
	}

	if !c.Server.GRPCInsecure && (c.Server.GRPCTLSCertFile == "" || c.Server.GRPCTLSKeyFile == "" || c.Server.GRPCTLSClientCAFile == "") {
		return fmt.Errorf("GRPC_TLS_CERT_FILE, GRPC_TLS_KEY_FILE, and GRPC_TLS_CLIENT_CA_FILE must all be set (or set GRPC_INSECURE=true)")
	}

	if c.Server.GRPCAllowedCIDRs == "" {
		return fmt.Errorf("GRPC_ALLOWED_CIDRS must not be empty")
	}

	if _, err := time.LoadLocation(c.Channels.Timezone); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", c.Channels.Timezone, err)
	}

	if c.Queue.MaxConcurrent <= 0 {
		return fmt.Errorf("MAX_CONCURRENT must be positive, got %d", c.Queue.MaxConcurrent)
	}

	// The three settings below are read at message-delivery time, where a bad
	// value does not fail loudly: it silently stops the pipeline. Reject them
	// here so a typo surfaces at startup with the variable's name instead of as
	// "the bot stopped answering".
	if c.Queue.RateLimitTokensPerSec <= 0 {
		return fmt.Errorf("RATE_LIMIT_TOKENS_PER_SEC must be positive, got %d (the token bucket starts at capacity, so a non-positive value drops every inbound message)", c.Queue.RateLimitTokensPerSec)
	}

	if c.Queue.MessageLimit <= 0 {
		return fmt.Errorf("MESSAGE_LIMIT must be positive, got %d (a poll selects LIMIT %d rows, so no message is ever delivered)", c.Queue.MessageLimit, c.Queue.MessageLimit)
	}

	// 0 is meaningful: the size check is skipped when the bound is zero.
	if c.Queue.MaxMessageSizeBytes < 0 {
		return fmt.Errorf("MAX_MESSAGE_SIZE_BYTES must not be negative, got %d (set 0 to disable the size check)", c.Queue.MaxMessageSizeBytes)
	}

	if c.K8s.AgentImageAnthropic == "" && c.K8s.AgentImageOpenAI == "" {
		return fmt.Errorf("at least one agent image must be set (AGENT_IMAGE_ANTHROPIC or AGENT_IMAGE_OPENAI)")
	}

	if c.Proxy.AnthropicAPIKey != "" && c.K8s.AgentImageAnthropic == "" {
		return fmt.Errorf("AGENT_IMAGE_ANTHROPIC is required when ANTHROPIC_API_KEY is configured (legacy AGENT_IMAGE fallback is not supported with NATS)")
	}

	if c.Proxy.OpenAIAPIKey != "" && c.K8s.AgentImageOpenAI == "" {
		return fmt.Errorf("AGENT_IMAGE_OPENAI is required when OPENAI_API_KEY is configured")
	}

	if c.Proxy.CredentialEncryptionKey != "" {
		if len(c.Proxy.CredentialEncryptionKey) != 64 {
			return fmt.Errorf("CREDENTIAL_ENCRYPTION_KEY must be 64 hex characters (32 bytes), got %d characters", len(c.Proxy.CredentialEncryptionKey))
		}

		if _, err := hex.DecodeString(c.Proxy.CredentialEncryptionKey); err != nil {
			return fmt.Errorf("CREDENTIAL_ENCRYPTION_KEY must be valid hex: %w", err)
		}
	}

	if c.Proxy.GroupTokenSecret != "" && len(c.Proxy.GroupTokenSecret) < grouptoken.MinSecretLen {
		return fmt.Errorf("CREDPROXY_GROUP_TOKEN_SECRET must be at least %d characters, got %d", grouptoken.MinSecretLen, len(c.Proxy.GroupTokenSecret))
	}

	return nil
}
