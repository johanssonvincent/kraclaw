package credproxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/config"
	"github.com/johanssonvincent/kraclaw/internal/credproxy/grouptoken"
	"github.com/johanssonvincent/kraclaw/internal/metrics"
	"github.com/johanssonvincent/kraclaw/internal/provider"
	"github.com/johanssonvincent/kraclaw/internal/routing"
)

type resolvedCredential struct {
	Provider    string
	AuthMode    AuthMode
	APIKey      string
	AccountID   string
	IsFedRAMP   bool
	UpstreamURL string
}

const (
	chatGPTCodexUpstreamURL   = "https://chatgpt.com/backend-api/codex"
	maxUpstreamErrorBodyBytes = 4096
)

// CredentialResolver looks up credentials for a group.
type CredentialResolver interface {
	Resolve(ctx context.Context, groupJID string, requestedProvider string) (*resolvedCredential, error)
}

// defaultCredentialResolver wraps CredentialStore + platform fallback config.
type defaultCredentialResolver struct {
	credStore *CredentialStore
	cfg       config.ProxyConfig
}

// NewDefaultResolver creates a CredentialResolver that checks per-group credentials
// first, then falls back to platform-level credentials from config.
func NewDefaultResolver(credStore *CredentialStore, cfg config.ProxyConfig) CredentialResolver {
	return &defaultCredentialResolver{credStore: credStore, cfg: cfg}
}

// Resolve looks up credentials for a group, falling back to platform-level config.
func (r *defaultCredentialResolver) Resolve(ctx context.Context, groupJID string, requestedProvider string) (*resolvedCredential, error) {
	// Try per-group credential first.
	if r.credStore != nil && groupJID != "" {
		cred, err := r.credStore.GetCredential(ctx, groupJID)
		if err != nil {
			return nil, fmt.Errorf("resolve credential: %w", err)
		}

		if cred != nil {
			if cred.AuthMode == AuthModeChatGPT {
				if requestedProvider != "" && cred.Provider != requestedProvider {
					slog.Debug("per-group chatgpt credential provider mismatch, falling through to platform",
						"group", groupJID,
						"stored_provider", cred.Provider,
						"requested_provider", requestedProvider,
					)
				} else {
					tokens := cred.ChatGPT()

					return &resolvedCredential{
						Provider:    provider.ProviderOpenAI,
						AuthMode:    AuthModeChatGPT,
						APIKey:      tokens.AccessToken,
						AccountID:   tokens.AccountID,
						IsFedRAMP:   tokens.IsFedRAMP,
						UpstreamURL: chatGPTCodexUpstreamURL,
					}, nil
				}
			} else if requestedProvider != "" && cred.Provider != requestedProvider {
				slog.Debug("per-group credential provider mismatch, falling through to platform",
					"group", groupJID,
					"stored_provider", cred.Provider,
					"requested_provider", requestedProvider,
				)
			} else {
				rc := &resolvedCredential{
					Provider: cred.Provider,
					AuthMode: AuthModeAPIKey,
					APIKey:   cred.APIKey(),
				}
				switch cred.Provider {
				case provider.ProviderOpenAI:
					rc.UpstreamURL = r.cfg.OpenAIUpstreamURL
				default:
					rc.UpstreamURL = r.cfg.AnthropicUpstreamURL
				}

				return rc, nil
			}
		}
	}

	// Platform-level fallback: honour the requested provider.
	switch requestedProvider {
	case provider.ProviderOpenAI:
		if r.cfg.OpenAIAPIKey != "" {
			return &resolvedCredential{
				Provider:    provider.ProviderOpenAI,
				AuthMode:    AuthModeAPIKey,
				APIKey:      r.cfg.OpenAIAPIKey,
				UpstreamURL: r.cfg.OpenAIUpstreamURL,
			}, nil
		}
	case provider.ProviderAnthropic:
		if r.cfg.AnthropicAPIKey != "" {
			return &resolvedCredential{
				Provider:    provider.ProviderAnthropic,
				AuthMode:    AuthModeAPIKey,
				APIKey:      r.cfg.AnthropicAPIKey,
				UpstreamURL: r.cfg.AnthropicUpstreamURL,
			}, nil
		}
	default:
		// No explicit provider requested — try Anthropic first, then OpenAI.
		if r.cfg.AnthropicAPIKey != "" {
			return &resolvedCredential{
				Provider:    provider.ProviderAnthropic,
				AuthMode:    AuthModeAPIKey,
				APIKey:      r.cfg.AnthropicAPIKey,
				UpstreamURL: r.cfg.AnthropicUpstreamURL,
			}, nil
		}

		if r.cfg.OpenAIAPIKey != "" {
			slog.Warn("no anthropic credentials available, falling back to openai platform credentials",
				"group", groupJID,
			)

			return &resolvedCredential{
				Provider:    provider.ProviderOpenAI,
				AuthMode:    AuthModeAPIKey,
				APIKey:      r.cfg.OpenAIAPIKey,
				UpstreamURL: r.cfg.OpenAIUpstreamURL,
			}, nil
		}
	}

	return nil, fmt.Errorf("no credentials found for group %q (requested provider %q) and no matching platform fallback configured", groupJID, requestedProvider)
}

type contextKey int

const credentialContextKey contextKey = iota

type resolvedData struct {
	cred        *resolvedCredential
	upstreamURL *url.URL
}

// Proxy is a credential-injecting reverse proxy for AI provider APIs.
type Proxy struct {
	upstream             *url.URL
	allowedHost          string          // upstream host for credential injection validation
	allowedUpstreamHosts map[string]bool // defense-in-depth for multi-provider mode
	apiKey               string
	server               *http.Server
	addr                 string
	log                  *slog.Logger
	resolver             CredentialResolver // nil = legacy single-provider mode

	// groupTokenSecret, when non-empty, makes X-Kraclaw-Group a claim that must
	// be proved with the matching capability token. Empty keeps the legacy
	// behaviour (any reachable caller may name any group) for single-tenant
	// deployments that have not configured the secret yet.
	groupTokenSecret string

	// router selects and fails over providers for proxied requests. Nil
	// means routing is disabled: the proxy honours the requested provider.
	router *routing.Router
}

// New creates a new credential proxy from the given config.
func New(cfg config.ProxyConfig) (*Proxy, error) {
	if cfg.AnthropicUpstreamURL == "" {
		cfg.AnthropicUpstreamURL = "https://api.anthropic.com"
	}

	upstream, err := url.Parse(cfg.AnthropicUpstreamURL)
	if err != nil {
		return nil, fmt.Errorf("credproxy: invalid upstream URL: %w", err)
	}

	if cfg.AnthropicAPIKey == "" {
		return nil, fmt.Errorf("credproxy: AnthropicAPIKey must be set (use NewMultiProviderProxy for per-group credentials)")
	}

	router, err := newProxyRouter(cfg)
	if err != nil {
		return nil, err
	}

	return &Proxy{
		upstream:         upstream,
		allowedHost:      upstream.Host,
		apiKey:           cfg.AnthropicAPIKey,
		addr:             cfg.Addr,
		log:              slog.Default().With("component", "credproxy"),
		groupTokenSecret: cfg.GroupTokenSecret,
		router:           router,
	}, nil
}

// newProxyRouter builds the provider router from the proxy config. An empty
// strategy disables routing (nil router) and the proxy honours the requested
// provider exactly as before.
func newProxyRouter(cfg config.ProxyConfig) (*routing.Router, error) {
	if !cfg.Routing.StrategyEnabled() {
		return nil, nil
	}

	return routing.New(cfg.Routing, provider.NewRegistry())
}

// NewMultiProviderProxy creates a credential proxy that supports multiple.
func NewMultiProviderProxy(cfg config.ProxyConfig, resolver CredentialResolver) (*Proxy, error) {
	if cfg.AnthropicUpstreamURL == "" {
		cfg.AnthropicUpstreamURL = "https://api.anthropic.com"
	}

	upstream, err := url.Parse(cfg.AnthropicUpstreamURL)
	if err != nil {
		return nil, fmt.Errorf("credproxy: invalid upstream URL: %w", err)
	}

	allowedHosts := map[string]bool{
		upstream.Host: true,
	}

	if cfg.OpenAIUpstreamURL != "" {
		if u, err := url.Parse(cfg.OpenAIUpstreamURL); err == nil {
			allowedHosts[u.Host] = true
		}
	} else {
		allowedHosts["api.openai.com"] = true
	}

	if u, err := url.Parse(chatGPTCodexUpstreamURL); err == nil {
		allowedHosts[u.Host] = true
	}

	router, err := newProxyRouter(cfg)
	if err != nil {
		return nil, err
	}

	return &Proxy{
		upstream:             upstream,
		allowedHost:          upstream.Host,
		allowedUpstreamHosts: allowedHosts,
		apiKey:               cfg.AnthropicAPIKey,
		addr:                 cfg.Addr,
		log:                  slog.Default().With("component", "credproxy"),
		resolver:             resolver,
		groupTokenSecret:     cfg.GroupTokenSecret,
		router:               router,
	}, nil
}

// handler returns the HTTP handler for the proxy, useful for testing.
func (p *Proxy) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", p.handleHealthz)
	mux.HandleFunc("/readyz", p.handleReadyz)
	rp := p.newReverseProxy()
	core := p.metricsMiddleware(
		p.hostGuard(
			p.groupTokenGuard(
				p.credentialMiddleware(rp),
			),
		),
	)

	// Provider routing: select and fail over providers for requests that do
	// not pin X-Kraclaw-Provider, retrying 5xx across providers. Streaming is
	// preserved: the retry wrapper's recorder implements Flush, which the
	// reverse proxy calls for SSE.
	if p.router != nil {
		core = routing.NewRetryHandler(p.router, core.ServeHTTP)
	}

	mux.Handle("/", core)

	return mux
}

// Start begins serving the proxy. It blocks until the context is cancelled
// or an error occurs.
func (p *Proxy) Start(ctx context.Context) error {
	if p.router != nil {
		p.router.Start(ctx)
	}

	p.server = &http.Server{
		Addr:              p.addr,
		Handler:           p.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      600 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	p.log.Info("credential proxy starting",
		"addr", p.addr,
		"upstream", p.upstream.String(),
		"auth_mode", p.authMode(),
		"group_token_auth", p.groupTokenSecret != "",
	)

	if p.groupTokenSecret == "" {
		p.log.Warn("CREDPROXY_GROUP_TOKEN_SECRET is not set: any caller that can reach the proxy may name any group in X-Kraclaw-Group and use that group's stored credential; set the secret to require a capability token")
	}

	errCh := make(chan error, 1)

	go func() {
		if err := p.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}

		close(errCh)
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("credproxy: listen error: %w", err)
	case <-ctx.Done():
		return p.Stop(context.Background())
	}
}

// Stop gracefully shuts down the proxy server.
func (p *Proxy) Stop(ctx context.Context) error {
	if p.server == nil {
		return nil
	}

	p.log.Info("credential proxy stopping")

	return p.server.Shutdown(ctx)
}

func (p *Proxy) authMode() string {
	return "api-key"
}

func (p *Proxy) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (p *Proxy) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (p *Proxy) newReverseProxy() *httputil.ReverseProxy {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConns:        20,
		MaxIdleConnsPerHost: 20,
		MaxConnsPerHost:     50,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   true,
	}

	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // flush SSE events immediately
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Check for pre-resolved credentials from middleware.
			if rd, ok := pr.In.Context().Value(credentialContextKey).(*resolvedData); ok {
				pr.Out.URL.Scheme = rd.upstreamURL.Scheme
				pr.Out.URL.Host = rd.upstreamURL.Host
				pr.Out.URL.Path = upstreamPath(rd.upstreamURL.Path, pr.Out.URL.Path, rd.cred.AuthMode)
				pr.Out.Host = rd.upstreamURL.Host

				// Strip hop-by-hop and kraclaw-internal headers.
				pr.Out.Header.Del("Connection")
				pr.Out.Header.Del("Keep-Alive")
				pr.Out.Header.Del("Transfer-Encoding")
				pr.Out.Header.Del("X-Kraclaw-Group")
				pr.Out.Header.Del("X-Kraclaw-Provider")
				pr.Out.Header.Del(grouptoken.HeaderGroupToken)

				// Inject provider-specific auth headers.
				switch rd.cred.Provider {
				case provider.ProviderOpenAI:
					pr.Out.Header.Del("X-Api-Key")
					pr.Out.Header.Set("Authorization", "Bearer "+rd.cred.APIKey)

					if rd.cred.AuthMode == AuthModeChatGPT {
						pr.Out.Header.Set("ChatGPT-Account-ID", rd.cred.AccountID)

						if rd.cred.IsFedRAMP {
							pr.Out.Header.Set("X-OpenAI-Fedramp", "true")
						} else {
							pr.Out.Header.Del("X-OpenAI-Fedramp")
						}
					} else {
						pr.Out.Header.Del("ChatGPT-Account-ID")
						pr.Out.Header.Del("X-OpenAI-Fedramp")
					}
				case provider.ProviderAnthropic:
					pr.Out.Header.Del("Authorization")
					pr.Out.Header.Del("ChatGPT-Account-ID")
					pr.Out.Header.Del("X-OpenAI-Fedramp")
					pr.Out.Header.Set("X-Api-Key", rd.cred.APIKey)
				}

				return
			}

			// Legacy single-provider path (backwards compatible).
			// Rewrite target to configured upstream.
			pr.Out.URL.Scheme = p.upstream.Scheme
			pr.Out.URL.Host = p.upstream.Host
			pr.Out.Host = p.upstream.Host

			// Safety check: verify the target host matches the allowlist.
			if pr.Out.URL.Host != p.allowedHost {
				p.log.Error("blocked request to non-allowed host",
					"target_host", pr.Out.URL.Host,
					"allowed_host", p.allowedHost,
					"path", pr.Out.URL.Path,
				)
				// Clear any credentials that may have been set and return.
				// The request will fail at the transport level but no credentials leak.
				pr.Out.Header.Del("X-Api-Key")
				pr.Out.Header.Del("Authorization")

				return
			}

			// Strip hop-by-hop headers
			pr.Out.Header.Del("Connection")
			pr.Out.Header.Del("Keep-Alive")
			pr.Out.Header.Del("Transfer-Encoding")

			// Internal routing headers are not part of the provider API; never
			// leak the tenant identity to the upstream.
			pr.Out.Header.Del("X-Kraclaw-Group")
			pr.Out.Header.Del("X-Kraclaw-Provider")
			pr.Out.Header.Del(grouptoken.HeaderGroupToken)

			// API key mode: strip incoming auth, inject real key.
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Set("X-Api-Key", p.apiKey)
		},
		ModifyResponse: func(resp *http.Response) error {
			p.log.Debug("upstream response",
				"status", resp.StatusCode,
				"content_type", resp.Header.Get("Content-Type"),
				"path", resp.Request.URL.Path,
			)

			if resp.StatusCode >= 400 {
				// Buffer at most maxUpstreamErrorBodyBytes+1: a hostile or
				// misbehaving upstream streaming an unbounded error body must
				// not OOM the proxy. The cap bounds OUR buffering and the
				// logged preview only — the caller always receives the upstream
				// body unmodified. Re-serving a truncated prefix (the previous
				// behaviour) handed back a body that contradicted the response:
				// cut-off JSON does not decode, and a cut-off
				// Content-Encoding: gzip stream fails its checksum, so the
				// provider's actual error text never reached the agent.
				prefix, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorBodyBytes+1))
				if err != nil {
					_ = resp.Body.Close()

					return fmt.Errorf("read upstream error body: %w", err)
				}

				logBody := prefix

				if len(prefix) > maxUpstreamErrorBodyBytes {
					logBody = prefix[:maxUpstreamErrorBodyBytes]

					p.log.Warn("upstream error body exceeded buffer cap; streaming the remainder unmodified",
						"status", resp.StatusCode,
						"content_type", resp.Header.Get("Content-Type"),
						"content_encoding", resp.Header.Get("Content-Encoding"),
						"upstream_host", resp.Request.URL.Host,
						"path", resp.Request.URL.Path,
						"buffered_bytes", len(prefix),
					)

					// Replay what was read, then the rest of the body. Length
					// headers are left alone: the payload the caller receives is
					// byte-for-byte the upstream's.
					original := resp.Body

					resp.Body = &prefixedReadCloser{
						Reader: io.MultiReader(bytes.NewReader(prefix), original),
						Closer: original,
					}
				} else {
					_ = resp.Body.Close()

					resp.Body = io.NopCloser(bytes.NewReader(prefix))
					resp.ContentLength = int64(len(prefix))
					resp.Header.Del("Content-Length")
				}

				p.log.Warn("upstream error response",
					"status", resp.StatusCode,
					"content_type", resp.Header.Get("Content-Type"),
					"upstream_host", resp.Request.URL.Host,
					"path", resp.Request.URL.Path,
					"body", strings.TrimSpace(string(logBody)),
					"x_request_id", resp.Header.Get("x-request-id"),
					"x_oai_request_id", resp.Header.Get("x-oai-request-id"),
					"cf_ray", resp.Header.Get("cf-ray"),
					"x_error_json", resp.Header.Get("x-error-json"),
				)
			}

			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				p.log.Debug("client disconnected", "path", r.URL.Path)

				return
			}

			if errors.Is(err, context.DeadlineExceeded) {
				p.log.Warn("upstream timeout", "path", r.URL.Path)
				w.WriteHeader(http.StatusGatewayTimeout)

				return
			}

			p.log.Error("upstream error", "url", r.URL.String(), "error", err)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("Bad Gateway"))
		},
	}

	return rp
}

func upstreamPath(basePath, requestPath string, authMode AuthMode) string {
	reqPath := requestPath
	if authMode == AuthModeChatGPT {
		reqPath = strings.TrimPrefix(reqPath, "/v1")
		if reqPath == "" {
			reqPath = "/"
		}
	}

	if basePath == "" || basePath == "/" {
		return reqPath
	}

	base := "/" + strings.Trim(basePath, "/")

	if reqPath == "" || reqPath == "/" {
		return base
	}

	// The request path is caller-controlled, so resolve "." and ".." segments
	// before joining: the result must stay inside basePath instead of letting
	// the agent reach another endpoint on the same upstream host.
	cleaned := path.Clean(base + "/" + strings.TrimLeft(reqPath, "/"))
	if cleaned != base && !strings.HasPrefix(cleaned, base+"/") {
		return base
	}

	if strings.HasSuffix(reqPath, "/") && cleaned != base {
		cleaned += "/"
	}

	return cleaned
}

func (p *Proxy) metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(rw, r)

		duration := time.Since(start).Seconds()

		metrics.ProxyRequests.WithLabelValues(strconv.Itoa(rw.statusCode)).Inc()
		metrics.ProxyDuration.Observe(duration)
	})
}

// hostGuard rejects requests with a Host header that does not match the.
func (p *Proxy) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// When a resolver is set, the upstream is determined dynamically by the.
		if p.resolver != nil && r.URL.Host != "" &&
			len(p.allowedUpstreamHosts) > 0 && !p.allowedUpstreamHosts[r.URL.Host] {
			p.log.Warn("rejected request with non-allowed target host in resolver mode",
				"request_host", r.URL.Host,
				"allowed_hosts", p.allowedUpstreamHosts,
			)
			http.Error(w, "Forbidden: target host not allowed", http.StatusForbidden)

			return
		}

		// If the request has an explicit upstream target in the URL (absolute URI),
		// verify it matches the allowed upstream host.
		if r.URL.Host != "" && r.URL.Host != p.allowedHost {
			p.log.Warn("rejected request with non-allowed target host",
				"request_host", r.URL.Host,
				"allowed_host", p.allowedHost,
			)
			http.Error(w, "Forbidden: target host not allowed", http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// groupTokenGuard enforces that a caller naming a group proves possession of
// that group's capability token before any credential is resolved for it.
//
// Without this check X-Kraclaw-Group is an unauthenticated tenant selector: any
// pod that can reach the proxy (every sandbox runs untrusted instructions by
// design) could name another group and have that group's stored provider key
// injected into its own outbound request. With CREDPROXY_GROUP_TOKEN_SECRET set,
// the header is only honoured together with a token the sandbox cannot mint for
// a group it was not created for.
//
// Requests without the group header stay on the platform-credential path, which
// is not a cross-tenant boundary: it resolves the deployment's own key.
func (p *Proxy) groupTokenGuard(next http.Handler) http.Handler {
	if p.groupTokenSecret == "" {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		groupJID := r.Header.Get(grouptoken.HeaderGroup)
		if groupJID == "" {
			next.ServeHTTP(w, r)

			return
		}

		if !grouptoken.Verify(p.groupTokenSecret, groupJID, r.Header.Get(grouptoken.HeaderGroupToken)) {
			p.log.Warn("rejected request without a valid group capability token",
				"group", groupJID,
				"remote_addr", r.RemoteAddr,
			)
			http.Error(w, "Forbidden: invalid group capability token", http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// credentialMiddleware resolves credentials before the reverse proxy Director...
func (p *Proxy) credentialMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		groupJID := r.Header.Get(grouptoken.HeaderGroup)

		if p.resolver != nil && groupJID != "" {
			requestedProvider := r.Header.Get(grouptoken.HeaderProvider)

			cred, err := p.resolver.Resolve(r.Context(), groupJID, requestedProvider)
			if err != nil {
				p.log.Error("credential resolution failed",
					"group", groupJID,
					"error", err,
				)
				http.Error(w, "credential resolution failed", http.StatusBadGateway)

				return
			}

			upstreamURL, err := url.Parse(cred.UpstreamURL)
			if err != nil {
				p.log.Error("invalid resolved upstream URL",
					"upstream_url", cred.UpstreamURL,
					"error", err,
				)
				http.Error(w, "invalid upstream URL for resolved credential", http.StatusBadGateway)

				return
			}

			// Defense-in-depth: verify the resolved upstream is an allowed host.
			if len(p.allowedUpstreamHosts) > 0 && !p.allowedUpstreamHosts[upstreamURL.Host] {
				p.log.Error("blocked request to non-allowed upstream host",
					"upstream_host", upstreamURL.Host,
					"group", groupJID,
				)
				http.Error(w, "Forbidden: resolved upstream host not allowed", http.StatusForbidden)

				return
			}

			ctx := context.WithValue(r.Context(), credentialContextKey, &resolvedData{
				cred:        cred,
				upstreamURL: upstreamURL,
			})
			next.ServeHTTP(w, r.WithContext(ctx))

			return
		}

		next.ServeHTTP(w, r)
	})
}

// prefixedReadCloser replays bytes already read from a body ahead of the
// remaining stream, so a caller sees the whole payload after the proxy has
// inspected only its prefix.
type prefixedReadCloser struct {
	io.Reader
	io.Closer
}

type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}
