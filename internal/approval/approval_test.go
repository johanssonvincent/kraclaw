package approval

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	cfg := Config{Enabled: true}
	g := New(cfg)
	if g == nil {
		t.Fatal("New() returned nil")
	}
	if !g.Enabled() {
		t.Error("Enabled() should be true")
	}
}

func TestConfig_Disabled(t *testing.T) {
	cfg := Config{Enabled: false}
	g := New(cfg)
	if g.Enabled() {
		t.Error("Enabled() should be false")
	}
}

func TestRequiresApproval(t *testing.T) {
	tests := []struct {
		name    string
		actions []Action
		action  Action
		want    bool
	}{
		{"file_write enabled", []Action{ActionFileWrite}, ActionFileWrite, true},
		{"code_execution enabled", []Action{ActionCodeExecution}, ActionCodeExecution, true},
		{"unknown action", []Action{ActionFileWrite}, Action("unknown"), false},
		{"empty actions", []Action{}, ActionFileWrite, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Enabled: true, Actions: tt.actions}
			g := New(cfg)
			if got := g.RequiresApproval(tt.action); got != tt.want {
				t.Errorf("RequiresApproval(%v) = %v, want %v", tt.action, got, tt.want)
			}
		})
	}
}

func TestRequiresApproval_Disabled(t *testing.T) {
	cfg := Config{Enabled: false, Actions: []Action{ActionFileWrite}}
	g := New(cfg)
	if g.RequiresApproval(ActionFileWrite) {
		t.Error("RequiresApproval should be false when disabled")
	}
}

func TestRequestApproval_NoApprovalNeeded(t *testing.T) {
	cfg := Config{Enabled: false}
	g := New(cfg)
	req := &Request{Action: ActionFileWrite}
	result, err := g.RequestApproval(context.Background(), req)
	if err != nil {
		t.Errorf("RequestApproval() error = %v", err)
	}
	if result == nil {
		t.Error("RequestApproval() should return request when no approval needed")
	}
}

func TestRequestApproval_ContextCancel(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileWrite},
		Timeout: 10 * time.Second,
	}
	g := New(cfg)
	req := &Request{
		Action:      ActionFileWrite,
		Description: "test write",
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately.

	_, err := g.RequestApproval(ctx, req)
	if err == nil {
		t.Error("RequestApproval() should return error on cancelled context")
	}
}

func TestRequestApproval_AutoApprove(t *testing.T) {
	cfg := Config{
		Enabled:             true,
		Actions:             []Action{ActionFileWrite},
		AutoApprovePatterns: []string{"test"},
	}
	g := New(cfg)
	req := &Request{
		Action:      ActionFileWrite,
		Description: "test file write",
	}

	result, err := g.RequestApproval(context.Background(), req)
	if err != nil {
		t.Errorf("RequestApproval() error = %v", err)
	}
	if result.Status != StatusApproved {
		t.Errorf("Status = %v, want %v", result.Status, StatusApproved)
	}
	if result.ApprovedBy != "auto-approval" {
		t.Errorf("ApprovedBy = %v, want 'auto-approval'", result.ApprovedBy)
	}
}

func TestApprove(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileWrite},
		Timeout: 10 * time.Second,
	}
	g := New(cfg)
	req := &Request{
		ID:          "test-1",
		Action:      ActionFileWrite,
		Description: "test",
	}

	// Store request manually for test.
	g.mu.Lock()
	g.pending[req.ID] = req
	g.mu.Unlock()

	err := g.Approve(req.ID, "tester")
	if err != nil {
		t.Errorf("Approve() error = %v", err)
	}

	result := g.GetRequest(req.ID)
	if result == nil {
		t.Fatal("GetRequest() returned nil after approve")
	}
	if result.Status != StatusApproved {
		t.Errorf("Status = %v, want %v", result.Status, StatusApproved)
	}
}

func TestDeny(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileWrite},
		Timeout: 10 * time.Second,
	}
	g := New(cfg)
	req := &Request{
		ID:          "test-2",
		Action:      ActionFileWrite,
		Description: "test",
	}

	g.mu.Lock()
	g.pending[req.ID] = req
	g.mu.Unlock()

	err := g.Deny(req.ID, "tester")
	if err != nil {
		t.Errorf("Deny() error = %v", err)
	}

	result := g.GetRequest(req.ID)
	if result == nil {
		t.Fatal("GetRequest() returned nil after deny")
	}
	if result.Status != StatusDenied {
		t.Errorf("Status = %v, want %v", result.Status, StatusDenied)
	}
}

func TestApprove_NotFound(t *testing.T) {
	g := New(Config{})
	err := g.Approve("nonexistent", "tester")
	if err == nil {
		t.Error("Approve() should return error for nonexistent request")
	}
}

func TestDeny_NotFound(t *testing.T) {
	g := New(Config{})
	err := g.Deny("nonexistent", "tester")
	if err == nil {
		t.Error("Deny() should return error for nonexistent request")
	}
}

func TestPendingRequests(t *testing.T) {
	cfg := Config{Enabled: true, Actions: []Action{ActionFileWrite}}
	g := New(cfg)

	g.mu.Lock()
	g.pending["req-1"] = &Request{ID: "req-1", GroupJID: "group-a", Action: ActionFileWrite}
	g.pending["req-2"] = &Request{ID: "req-2", GroupJID: "group-b", Action: ActionFileWrite}
	g.mu.Unlock()

	requests := g.PendingRequests("group-a")
	if len(requests) != 1 {
		t.Errorf("PendingRequests() = %d, want 1", len(requests))
	}
}

func TestGetRequest(t *testing.T) {
	g := New(Config{})

	// Test not found.
	result := g.GetRequest("nonexistent")
	if result != nil {
		t.Error("GetRequest() should return nil for nonexistent request")
	}

	// Test found in pending.
	g.mu.Lock()
	g.pending["test"] = &Request{ID: "test", Action: ActionFileWrite}
	g.mu.Unlock()

	result = g.GetRequest("test")
	if result == nil {
		t.Error("GetRequest() should return request from pending")
	}
}

func TestFormatApprovalPrompt(t *testing.T) {
	req := &Request{
		Action:      ActionFileWrite,
		Description: "Write to /etc/passwd",
		ExpiresAt:   time.Now().Add(5 * time.Minute),
	}

	prompt := FormatApprovalPrompt(req)
	if prompt == "" {
		t.Error("FormatApprovalPrompt() should not be empty")
	}
	if !contains(prompt, "file_write") {
		t.Error("Prompt should contain action")
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && search(s, substr))
}

func search(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// waitPending blocks until the gate has at least one pending request for the
// group, so a test can approve between registration and the waiter's return.
func waitPending(t *testing.T, g *Gate, groupJID string) {
	t.Helper()

	for range 200 {
		if len(g.PendingRequests(groupJID)) > 0 {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("request never became pending")
}

// The reviewer's differential test: RequestApproval in one goroutine, Approve
// from another. Before the result-channel fix this returned (nil, nil) because
// the waiter polled a pending map that Approve deletes from.
func TestRequestApproval_ApproveRoundTrip(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileDelete},
		Timeout: 5 * time.Second,
	}
	g := New(cfg)

	req := &Request{
		GroupJID:    "group1@g.us",
		Action:      ActionFileDelete,
		Description: "delete /tmp/x",
	}

	resultCh := make(chan *Request, 1)

	go func() {
		res, err := g.RequestApproval(context.Background(), req)
		if err != nil {
			t.Errorf("RequestApproval() error = %v", err)
		}

		resultCh <- res
	}()

	waitPending(t, g, "group1@g.us")

	if err := g.Approve(req.ID, "tester"); err != nil {
		t.Fatalf("Approve() error = %v", err)
	}

	select {
	case res := <-resultCh:
		if res == nil {
			t.Fatal("RequestApproval() returned a nil result after approval")
		}

		if res.Status != StatusApproved {
			t.Errorf("Status = %v, want %v", res.Status, StatusApproved)
		}

		if res.ApprovedBy != "tester" {
			t.Errorf("ApprovedBy = %q, want tester", res.ApprovedBy)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RequestApproval() did not return after approval")
	}
}

func TestRequestApproval_DenyRoundTrip(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileDelete},
		Timeout: 5 * time.Second,
	}
	g := New(cfg)

	req := &Request{
		GroupJID:    "group2@g.us",
		Action:      ActionFileDelete,
		Description: "delete /tmp/y",
	}

	resultCh := make(chan *Request, 1)

	go func() {
		res, err := g.RequestApproval(context.Background(), req)
		if err != nil {
			t.Errorf("RequestApproval() error = %v", err)
		}

		resultCh <- res
	}()

	waitPending(t, g, "group2@g.us")

	if err := g.Deny(req.ID, "tester"); err != nil {
		t.Fatalf("Deny() error = %v", err)
	}

	select {
	case res := <-resultCh:
		if res == nil {
			t.Fatal("RequestApproval() returned a nil result after denial")
		}

		if res.Status != StatusDenied {
			t.Errorf("Status = %v, want %v", res.Status, StatusDenied)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RequestApproval() did not return after denial")
	}
}

func TestRequestApproval_Expiry(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileWrite},
		Timeout: 50 * time.Millisecond,
	}
	g := New(cfg)

	res, err := g.RequestApproval(context.Background(), &Request{
		Action:      ActionFileWrite,
		Description: "never answered",
	})
	if err != nil {
		t.Fatalf("RequestApproval() error = %v", err)
	}

	if res == nil {
		t.Fatal("RequestApproval() returned nil on expiry")
	}

	if res.Status != StatusExpired {
		t.Errorf("Status = %v, want %v", res.Status, StatusExpired)
	}
}

// The callback setters write under the lock and the deciders read under the
// lock; run with -race this fails when either side is unguarded.
func TestCallbackSettersRaceFree(t *testing.T) {
	cfg := Config{
		Enabled: true,
		Actions: []Action{ActionFileWrite},
		Timeout: time.Second,
	}
	g := New(cfg)

	done := make(chan struct{})

	go func() {
		defer close(done)

		for range 200 {
			g.SetOnApproved(func(*Request) {})
			g.SetOnDenied(func(*Request) {})
			g.SetOnExpired(func(*Request) {})
		}
	}()

	for i := 0; i < 200; i++ {
		req := &Request{ID: fmt.Sprintf("r-%d", i), Action: ActionFileWrite, Description: "x"}

		g.mu.Lock()
		g.pending[req.ID] = req
		g.mu.Unlock()

		if err := g.Approve(req.ID, "tester"); err != nil {
			t.Fatalf("Approve(%q) error = %v", req.ID, err)
		}
	}

	<-done
}

// Auto-approve patterns are regexes: an anchored pattern must NOT auto-approve
// a description that merely contains it as a substring.
func TestShouldAutoApproveAnchoredRegex(t *testing.T) {
	cfg := Config{
		Enabled:             true,
		Actions:             []Action{ActionFileWrite},
		AutoApprovePatterns: []string{"^test"},
	}
	g := New(cfg)

	if !g.shouldAutoApprove(&Request{Action: ActionFileWrite, Description: "test file"}) {
		t.Error("^test should match 'test file'")
	}

	if g.shouldAutoApprove(&Request{Action: ActionFileWrite, Description: "rm -rf latest-test-data"}) {
		t.Error("^test must not match 'rm -rf latest-test-data' (substring would)")
	}
}

// A request that needs no approval is terminal, not denied: Submit's contract
// is to return a request whose status is already set. Callers (the orchestrator
// approval-result path and the ACP /terminal handler) treat anything other than
// StatusApproved as a denial, so an empty status turned every ungated action
// into "denied".
func TestSubmit_UngatedActionIsApproved(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{"gate disabled", Config{Enabled: false, Actions: []Action{ActionFileWrite}}},
		{"action not gated", Config{Enabled: true, Actions: []Action{ActionFileWrite}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := New(tt.cfg)
			req := &Request{Action: ActionNetworkRequest, Description: "call an API"}

			got, err := g.Submit(req)
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}

			if got.Status != StatusApproved {
				t.Errorf("Status = %q, want %q", got.Status, StatusApproved)
			}

			if reqs := g.PendingRequests(req.GroupJID); len(reqs) != 0 {
				t.Errorf("ungated request left %d pending, want 0", len(reqs))
			}
		})
	}
}
