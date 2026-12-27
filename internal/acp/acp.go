package acp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/johanssonvincent/kraclaw/internal/approval"
	"github.com/johanssonvincent/kraclaw/internal/sandbox"
)

const (
	// defaultTerminalTimeout is the /terminal command timeout when the request
	// omits the timeout field: 0 is "unset", not "already expired", so it must
	// be replaced before it reaches context.WithTimeout.
	defaultTerminalTimeout = 30 * time.Second

	// maxTerminalTimeout caps the per-request timeout. It matches the HTTP
	// server's WriteTimeout, so a command allowed to run longer would still
	// have its response cut off.
	maxTerminalTimeout = 120 * time.Second
)

type Config struct {
	Enabled              bool   `envconfig:"ACP_ENABLED" default:"false"`
	ListenAddr           string `envconfig:"ACP_LISTEN_ADDR" default:"127.0.0.1:6118"`
	WorkspacePath        string `envconfig:"ACP_WORKSPACE_PATH"`
	EnableFileOperations bool   `envconfig:"ACP_FILE_OPS" default:"true"`
	EnableTerminal       bool   `envconfig:"ACP_TERMINAL" default:"true"`
	MaxFileSize          int64  `envconfig:"ACP_MAX_FILE_SIZE" default:"1048576"`

	// AuthToken is the bearer token every request must present
	// (Authorization: Bearer <token>). Required: /terminal executes an
	// arbitrary command, so an empty token would be unauthenticated remote
	// command execution for anyone who can reach the listen address.
	AuthToken string `envconfig:"ACP_AUTH_TOKEN"`

	// AllowedOrigins is a comma-separated list of origins allowed by CORS.
	// An origin not in the list gets no Access-Control-Allow-Origin header.
	// Empty disables cross-origin access entirely (same-origin only).
	AllowedOrigins string `envconfig:"ACP_ALLOWED_ORIGINS"`
}

type Server struct {
	cfg      Config
	httpSrv  *http.Server
	listener net.Listener
	mu       sync.RWMutex
	sessions map[string]*Session
	sandbox  *sandbox.Controller
	gate     *approval.Gate
	log      *slog.Logger
}

type Session struct {
	ID            string    `json:"id"`
	ClientName    string    `json:"client_name"`
	ClientVersion string    `json:"client_version,omitempty"`
	Workspace     string    `json:"workspace,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	LastActive    time.Time `json:"last_active"`
}

// New creates an ACP server. gate guards /terminal: when the terminal is
// enabled a gate is required, so every command runs only after an approval
// decision (the gate auto-approves actions its config does not gate).
func New(cfg Config, sb *sandbox.Controller, gate *approval.Gate) (*Server, error) {
	if cfg.Enabled && cfg.AuthToken == "" {
		return nil, fmt.Errorf("acp: ACP_AUTH_TOKEN is required when the server is enabled")
	}

	if cfg.Enabled && cfg.EnableTerminal && gate == nil {
		return nil, fmt.Errorf("acp: an approval gate is required when the terminal is enabled")
	}

	return &Server{
		cfg:      cfg,
		sessions: make(map[string]*Session),
		sandbox:  sb,
		gate:     gate,
		log:      slog.With("component", "acp"),
	}, nil
}

func (s *Server) Start(ctx context.Context) error {
	if !s.cfg.Enabled {
		s.log.Info("ACP server disabled")

		return nil
	}

	listener, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("acp: listen on %s: %w", s.cfg.ListenAddr, err)
	}

	s.listener = listener

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/sessions", s.handleSessions)
	mux.HandleFunc("/files/read", s.handleFilesRead)
	mux.HandleFunc("/files/write", s.handleFilesWrite)
	mux.HandleFunc("/files/list", s.handleFilesList)
	mux.HandleFunc("/files/search", s.handleFilesSearch)
	mux.HandleFunc("/terminal", s.handleTerminal)

	s.httpSrv = &http.Server{
		Handler:           s.authMiddleware(s.corsMiddleware(mux)),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	s.log.Info("ACP server starting", "addr", s.cfg.ListenAddr)

	go func() {
		<-ctx.Done()

		if err := s.Stop(context.Background()); err != nil {
			s.log.Error("ACP server shutdown error", "error", err)
		}
	}()

	if err := s.httpSrv.Serve(listener); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("acp: serve error: %w", err)
	}

	return nil
}

func (s *Server) Stop(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}

	s.log.Info("ACP server stopping")

	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	resp := map[string]any{
		"name":    "Kraclaw ACP Server",
		"version": "1.0.0",
		"status":  "running",
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.createSession(w, r)
	case http.MethodGet:
		s.listSessions(w, r)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName    string `json:"client_name"`
		ClientVersion string `json:"client_version"`
		Workspace     string `json:"workspace"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)

		return
	}

	if req.ClientName == "" {
		req.ClientName = "unknown"
	}

	session := &Session{
		ID:            uuid.New().String(),
		ClientName:    req.ClientName,
		ClientVersion: req.ClientVersion,
		Workspace:     req.Workspace,
		CreatedAt:     time.Now(),
		LastActive:    time.Now(),
	}

	s.mu.Lock()
	s.sessions[session.ID] = session
	s.mu.Unlock()

	s.log.Info("ACP session created", "id", session.ID, "client", req.ClientName)

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"session_id": session.ID,
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	sessions := make([]*Session, 0, len(s.sessions))

	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}

	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"sessions": sessions,
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) handleFilesRead(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.EnableFileOperations {
		http.Error(w, "File operations disabled", http.StatusForbidden)

		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req struct {
		Path string `json:"path"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)

		return
	}

	if req.Path == "" {
		http.Error(w, "path is required", http.StatusBadRequest)

		return
	}

	absPath, err := s.validatePath(req.Path)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid path: %v", err), http.StatusBadRequest)

		return
	}

	data, err := readFile(absPath, s.cfg.MaxFileSize)
	if err != nil {
		http.Error(w, fmt.Sprintf("read file: %v", err), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"path":    req.Path,
		"content": string(data),
		"size":    len(data),
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) handleFilesWrite(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.EnableFileOperations {
		http.Error(w, "File operations disabled", http.StatusForbidden)

		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)

		return
	}

	if req.Path == "" {
		http.Error(w, "path is required", http.StatusBadRequest)

		return
	}

	absPath, err := s.validatePath(req.Path)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid path: %v", err), http.StatusBadRequest)

		return
	}

	if err := writeFile(absPath, req.Content); err != nil {
		http.Error(w, fmt.Sprintf("write file: %v", err), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"path":   req.Path,
		"status": "ok",
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) handleFilesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req struct {
		Path string `json:"path"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)

		return
	}

	if req.Path == "" {
		req.Path = "."
	}

	absPath, err := s.validatePath(req.Path)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid path: %v", err), http.StatusBadRequest)

		return
	}

	entries, err := listDirectory(absPath)
	if err != nil {
		http.Error(w, fmt.Sprintf("list directory: %v", err), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"path":    req.Path,
		"entries": entries,
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) handleFilesSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Limit   int    `json:"limit"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)

		return
	}

	if req.Pattern == "" {
		http.Error(w, "pattern is required", http.StatusBadRequest)

		return
	}

	if req.Path == "" {
		req.Path = "."
	}

	absPath, err := s.validatePath(req.Path)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid path: %v", err), http.StatusBadRequest)

		return
	}

	if req.Limit <= 0 {
		req.Limit = 50
	}

	results, err := searchFiles(absPath, req.Pattern, req.Limit)
	if err != nil {
		http.Error(w, fmt.Sprintf("search files: %v", err), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"pattern": req.Pattern,
		"results": results,
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

func (s *Server) handleTerminal(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.EnableTerminal {
		http.Error(w, "Terminal operations disabled", http.StatusForbidden)

		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req struct {
		Command string `json:"command"`
		Sandbox string `json:"sandbox"`
		Workdir string `json:"workdir"`
		Timeout int    `json:"timeout"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)

		return
	}

	if req.Command == "" {
		http.Error(w, "command is required", http.StatusBadRequest)

		return
	}

	if req.Sandbox == "" {
		http.Error(w, "sandbox is required", http.StatusBadRequest)

		return
	}

	// Resolve the timeout before anything else is awaited: 0 means "unset" (an
	// omitted field) and must not reach context.WithTimeout as an already
	// expired deadline; a negative or oversized value is a bad request.
	timeout, err := terminalTimeout(req.Timeout)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid timeout: %v", err), http.StatusBadRequest)

		return
	}

	if s.sandbox == nil {
		http.Error(w, "sandbox controller not configured", http.StatusInternalServerError)

		return
	}

	// Approval gate: every terminal command needs a decision. The gate
	// auto-approves actions its config does not gate, so an ungated
	// "terminal_exec" is a no-op round trip.
	if s.gate != nil {
		submitted, err := s.gate.Submit(&approval.Request{
			GroupJID:    "acp",
			Action:      approval.Action("terminal_exec"),
			Description: fmt.Sprintf("exec %q in sandbox %s", req.Command, req.Sandbox),
		})
		if err != nil {
			http.Error(w, fmt.Sprintf("approval submit: %v", err), http.StatusInternalServerError)

			return
		}

		decided, err := s.gate.Wait(r.Context(), submitted)
		if err != nil {
			http.Error(w, fmt.Sprintf("approval wait: %v", err), http.StatusGatewayTimeout)

			return
		}

		if decided.Status != approval.StatusApproved {
			http.Error(w, "terminal command denied", http.StatusForbidden)

			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	output, err := s.sandbox.ExecInPod(ctx, req.Sandbox, req.Command)
	if err != nil {
		http.Error(w, fmt.Sprintf("run command: %v", err), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(map[string]any{
		"command": req.Command,
		"output":  output,
	}); err != nil {
		s.log.Error("failed to encode response", "error", err)
	}
}

// authMiddleware requires a bearer token on every request except /health.
// The comparison is constant-time; a missing or wrong token is a 401.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)

			return
		}

		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.AuthToken)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// corsMiddleware allows only explicitly configured origins; an origin that
// is not listed gets no Access-Control-Allow-Origin header, and an empty
// allow-list disables cross-origin access entirely.
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	allowed := map[string]bool{}

	for _, o := range strings.Split(s.cfg.AllowedOrigins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		if origin != "" && allowed[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)

			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) validatePath(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", path, err)
	}

	workspace := s.cfg.WorkspacePath
	if workspace == "" {
		workspace = "."
	}

	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("invalid workspace path %q: %w", workspace, err)
	}

	// Resolve symlinks and re-check containment: a symlink inside the
	// workspace can point outside it. A not-yet-existing path (writes) is
	// checked through its parent directory.
	checkPath := absPath

	if real, err := filepath.EvalSymlinks(absPath); err == nil {
		checkPath = real
	} else if parent := filepath.Dir(absPath); parent != absPath {
		if real, err := filepath.EvalSymlinks(parent); err == nil {
			checkPath = filepath.Join(real, filepath.Base(absPath))
		}
	}

	checkWorkspace := absWorkspace

	if real, err := filepath.EvalSymlinks(absWorkspace); err == nil {
		checkWorkspace = real
	}

	rel, err := filepath.Rel(checkWorkspace, checkPath)
	if err != nil {
		return "", fmt.Errorf("path %q is outside workspace %q: %w", path, workspace, err)
	}

	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", fmt.Errorf("path %q is outside workspace %q", path, workspace)
	}

	return absPath, nil
}

// terminalTimeout converts the request's timeout field (seconds) into a
// duration. A zero field is "unset" and takes defaultTerminalTimeout; negative
// and above-maximum values are rejected.
func terminalTimeout(seconds int) (time.Duration, error) {
	maxSeconds := int(maxTerminalTimeout / time.Second)

	switch {
	case seconds == 0:
		return defaultTerminalTimeout, nil
	case seconds < 0:
		return 0, fmt.Errorf("timeout must not be negative (got %d seconds)", seconds)
	case seconds > maxSeconds:
		return 0, fmt.Errorf("timeout %ds exceeds the %ds maximum", seconds, maxSeconds)
	default:
		return time.Duration(seconds) * time.Second, nil
	}
}

func readFile(path string, maxSize int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	if info.Size() > maxSize {
		return nil, fmt.Errorf("file too large (%d > %d bytes)", info.Size(), maxSize)
	}

	return os.ReadFile(path)
}

func writeFile(path string, content string) error {
	// filepath.Dir handles paths without a separator (the old
	// LastIndex-based slice panicked on them).
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create directory: %w", err)
		}
	}

	// O_NOFOLLOW refuses to write through a symlink at the target.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}

	defer func() {
		_ = f.Close()
	}()

	if _, err := f.Write([]byte(content)); err != nil {
		return fmt.Errorf("write file: %w", err)
	}

	return nil
}

func listDirectory(path string) ([]map[string]any, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}

	result := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}

		result = append(result, map[string]any{
			"name":     entry.Name(),
			"is_dir":   entry.IsDir(),
			"size":     info.Size(),
			"modified": info.ModTime().Format(time.RFC3339),
		})
	}

	return result, nil
}

func searchFiles(path string, pattern string, limit int) ([]string, error) {
	var results []string

	err := filepathWalk(path, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}

		if len(results) >= limit {
			return fmt.Errorf("limit reached")
		}

		if !info.IsDir() && strings.Contains(strings.ToLower(filePath), strings.ToLower(pattern)) {
			results = append(results, filePath)
		}

		return nil
	})

	if err != nil && err.Error() != "limit reached" {
		return nil, err
	}

	return results, nil
}

func filepathWalk(root string, fn func(path string, info os.FileInfo, err error) error) error {
	info, err := os.Stat(root)
	if err != nil {
		return fn(root, nil, err)
	}

	if err := fn(root, info, nil); err != nil {
		return err
	}

	if !info.IsDir() {
		return nil
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return fn(root, info, err)
	}

	for _, entry := range entries {
		path := root + "/" + entry.Name()
		if err := filepathWalk(path, fn); err != nil {
			if err.Error() == "limit reached" {
				return err
			}
		}
	}

	return nil
}
