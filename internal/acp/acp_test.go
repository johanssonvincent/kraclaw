package acp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	cfg := Config{Enabled: true, AuthToken: "tok"}
	s, err := New(cfg, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if s == nil {
		t.Fatal("New() returned nil")
	}
}

func TestConfig_Disabled(t *testing.T) {
	cfg := Config{Enabled: false}
	s, err := New(cfg, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	err = s.Start(ctx)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := s.Stop(ctx); err != nil {
		t.Logf("failed to stop server: %v", err)
	}
}

func TestHandleRoot(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	s.handleRoot(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp["status"] != "running" {
		t.Errorf("status = %v, want running", resp["status"])
	}
}

func TestHandleHealth(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/health", nil)
	s.handleHealth(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
	if w.Body.String() != "ok" {
		t.Errorf("Body = %q, want ok", w.Body.String())
	}
}

func TestHandleSessions_Get(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/sessions", nil)
	s.handleSessions(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleSessions_Post(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"client_name":"test-client"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleSessions(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp["session_id"] == "" {
		t.Error("session_id should not be empty")
	}
}

func TestHandleFilesRead(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true, WorkspacePath: "/tmp"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"path":"/tmp/acp_read_test_nonexistent.txt"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/read", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesRead(w, r)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("Status = %d, want 500 for nonexistent file", w.Code)
	}
}

func TestHandleFilesWrite(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true, WorkspacePath: "/tmp"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"path":"/tmp/test.txt","content":"test"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/write", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesWrite(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleFilesList(t *testing.T) {
	s, err := New(Config{WorkspacePath: "/tmp"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"path":"/tmp"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/list", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesList(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleFilesSearch(t *testing.T) {
	s, err := New(Config{WorkspacePath: "/tmp"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"path":"/tmp","pattern":"test"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/search", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesSearch(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleTerminal(t *testing.T) {
	s, err := New(Config{EnableTerminal: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"command":"echo hello","sandbox":"test-sandbox"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/terminal", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleTerminal(w, r)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("Status = %d, want 500 (no sandbox controller)", w.Code)
	}
}

func TestHandleRoot_NotGet(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	s.handleRoot(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
}

func TestHandleHealth_NotGet(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/health", nil)
	s.handleHealth(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleFilesRead_BadJSON(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/read", strings.NewReader("not json"))
	s.handleFilesRead(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleFilesRead_MissingPath(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"content":"test"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/read", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesRead(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleFilesWrite_BadJSON(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/write", strings.NewReader("not json"))
	s.handleFilesWrite(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleFilesWrite_MissingPath(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"content":"test"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/write", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesWrite(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleFilesWrite_MissingContent(t *testing.T) {
	s, err := New(Config{EnableFileOperations: true, WorkspacePath: "/tmp"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"path":"/tmp/test.txt"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/write", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesWrite(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleFilesList_BadJSON(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/list", strings.NewReader("not json"))
	s.handleFilesList(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleFilesList_MissingPath(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/list", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesList(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleFilesSearch_BadJSON(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/search", strings.NewReader("not json"))
	s.handleFilesSearch(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleFilesSearch_MissingPath(t *testing.T) {
	s, err := New(Config{WorkspacePath: "."}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"pattern":"test"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/search", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesSearch(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHandleTerminal_BadJSON(t *testing.T) {
	s, err := New(Config{EnableTerminal: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/terminal", strings.NewReader("not json"))
	s.handleTerminal(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestHandleTerminal_MissingCommand(t *testing.T) {
	s, err := New(Config{EnableTerminal: true}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/terminal", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.handleTerminal(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestCORS(t *testing.T) {
	s, err := New(Config{AllowedOrigins: "https://app.example"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := s.corsMiddleware(mux)

	// PreFlight from an allowed origin.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodOptions, "/", nil)
	r.Header.Set("Origin", "https://app.example")
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example" {
		t.Errorf("ACAO = %q, want the allowed origin echoed", got)
	}
}

func TestReadFile(t *testing.T) {
	_, err := readFile("/nonexistent/file.txt", 1024)
	if err == nil {
		t.Error("readFile() should return error for nonexistent file")
	}
}

func TestWriteFile(t *testing.T) {
	err := writeFile("/tmp/test_acp_write.txt", "test content")
	if err != nil {
		t.Fatalf("writeFile() error = %v", err)
	}
}

func TestListDirectory(t *testing.T) {
	entries, err := listDirectory("/tmp")
	if err != nil {
		t.Fatalf("listDirectory() error = %v", err)
	}
	if len(entries) == 0 {
		t.Error("listDirectory() should return entries for /tmp")
	}
}

func TestSearchFiles(t *testing.T) {
	results, err := searchFiles("/tmp", "test", 10)
	if err != nil {
		t.Fatalf("searchFiles() error = %v", err)
	}
	_ = results
}

func TestConfig_Defaults(t *testing.T) {
	cfg := Config{}
	if cfg.Enabled {
		t.Error("Enabled should default to false")
	}
}

func TestServer_CreateSession(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	body := `{"client_name":"test-client"}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	s.createSession(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestServer_ListSessions(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/sessions", nil)
	s.listSessions(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("Status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestNew_EnabledWithoutToken(t *testing.T) {
	_, err := New(Config{Enabled: true}, nil, nil)
	if err == nil {
		t.Error("New() with Enabled and no token should fail")
	}
}

func TestNew_TerminalWithoutGate(t *testing.T) {
	_, err := New(Config{Enabled: true, AuthToken: "tok", EnableTerminal: true}, nil, nil)
	if err == nil {
		t.Error("New() with terminal enabled and no gate should fail")
	}
}

func TestAuthMiddleware(t *testing.T) {
	s, err := New(Config{AuthToken: "secret"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	handler := s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// No token: 401.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sessions", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", w.Code)
	}

	// Wrong token: 401.
	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/sessions", nil)
	r.Header.Set("Authorization", "Bearer wrong")
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: status = %d, want 401", w.Code)
	}

	// Correct token: passes through.
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/sessions", nil)
	r.Header.Set("Authorization", "Bearer secret")
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("correct token: status = %d, want 200", w.Code)
	}

	// /health is exempt.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Errorf("health: status = %d, want 200 (exempt)", w.Code)
	}
}

func TestCORSMiddleware_ExplicitOrigins(t *testing.T) {
	s, err := New(Config{AuthToken: "t", AllowedOrigins: "https://a.example, https://b.example"}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	handler := s.corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Allowed origin is echoed.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Origin", "https://b.example")
	handler.ServeHTTP(w, r)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://b.example" {
		t.Errorf("allowed origin: ACAO = %q", got)
	}

	// Unlisted origin gets no ACAO header.
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Origin", "https://evil.example")
	handler.ServeHTTP(w, r)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("unlisted origin: ACAO = %q, want empty", got)
	}
}

func TestValidatePath_SymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "ws")
	outside := filepath.Join(dir, "outside")

	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	// A symlink inside the workspace pointing outside it must be rejected.
	link := filepath.Join(workspace, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	s, err := New(Config{WorkspacePath: workspace}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if _, err := s.validatePath(link); err == nil {
		t.Error("validatePath() should reject a symlink escaping the workspace")
	}

	// A plain in-workspace path is accepted.
	inner := filepath.Join(workspace, "file.txt")
	if _, err := s.validatePath(inner); err != nil {
		t.Errorf("validatePath() in-workspace error = %v", err)
	}
}

func TestWriteFile_NoSeparator(t *testing.T) {
	dir := t.TempDir()

	// A bare filename (no "/") used to panic in the LastIndex-based slice.
	if err := writeFile(filepath.Join(dir, "plain.txt"), "content"); err != nil {
		t.Fatalf("writeFile() error = %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "plain.txt"))
	if err != nil {
		t.Fatalf("readFile: %v", err)
	}

	if string(data) != "content" {
		t.Errorf("content = %q", data)
	}
}

// Relative paths are workspace-relative. They were resolved with
// filepath.Abs, i.e. against the server process's working directory, so
// "notes.txt" was rejected as outside the workspace unless the process
// happened to run inside it — and the default "." used by /files/list and
// /files/search had the same problem.
func TestValidatePath_RelativeResolvesAgainstWorkspace(t *testing.T) {
	workspace := t.TempDir()

	s, err := New(Config{WorkspacePath: workspace}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	got, err := s.validatePath("notes.txt")
	if err != nil {
		t.Fatalf("validatePath(%q) error = %v, want nil", "notes.txt", err)
	}

	want := filepath.Join(workspace, "notes.txt")
	if got != want {
		t.Errorf("validatePath(%q) = %q, want %q", "notes.txt", got, want)
	}

	got, err = s.validatePath("sub/dir/notes.txt")
	if err != nil {
		t.Fatalf("validatePath(%q) error = %v, want nil", "sub/dir/notes.txt", err)
	}

	if want := filepath.Join(workspace, "sub", "dir", "notes.txt"); got != want {
		t.Errorf("validatePath(nested) = %q, want %q", got, want)
	}

	// "." is the default path used by /files/list and /files/search.
	if got, err := s.validatePath("."); err != nil {
		t.Fatalf("validatePath(\".\") error = %v, want nil", err)
	} else if got != workspace {
		t.Errorf("validatePath(\".\") = %q, want the workspace %q", got, workspace)
	}

	if _, err := s.validatePath("../escape.txt"); err == nil {
		t.Error("validatePath(\"../escape.txt\") = nil error, want rejection")
	}

	if _, err := s.validatePath("/etc/passwd"); err == nil {
		t.Error("validatePath(\"/etc/passwd\") = nil error, want rejection")
	}
}

func TestHandleFilesRead_RelativePath(t *testing.T) {
	workspace := t.TempDir()

	if err := os.WriteFile(filepath.Join(workspace, "notes.txt"), []byte("workspace-relative"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	s, err := New(Config{WorkspacePath: workspace, EnableFileOperations: true, MaxFileSize: 1 << 20}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/files/read", strings.NewReader(`{"path":"notes.txt"}`))
	r.Header.Set("Content-Type", "application/json")
	s.handleFilesRead(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("Status = %d, want %d (body: %s)", w.Code, http.StatusOK, w.Body.String())
	}

	if !strings.Contains(w.Body.String(), "workspace-relative") {
		t.Errorf("body = %s, want the file contents", w.Body.String())
	}
}

// A relative path that escapes through a symlink must still be rejected.
func TestValidatePath_RelativeSymlinkEscape(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()

	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	if err := os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	s, err := New(Config{WorkspacePath: workspace}, nil, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if _, err := s.validatePath("link/secret.txt"); err == nil {
		t.Error("validatePath(\"link/secret.txt\") = nil error, want rejection")
	}
}
