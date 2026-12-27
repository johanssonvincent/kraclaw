package approval

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"
)

// Action represents an action that requires approval.
type Action string

const (
	// ActionFileWrite represents a file write operation.
	ActionFileWrite Action = "file_write"

	// ActionFileDelete represents a file deletion operation.
	ActionFileDelete Action = "file_delete"

	// ActionAPIKeyUsage represents an API key usage operation.
	ActionAPIKeyUsage Action = "api_key_usage"

	// ActionNetworkRequest represents a network request operation.
	ActionNetworkRequest Action = "network_request"

	// ActionCodeExecution represents a code execution operation.
	ActionCodeExecution Action = "code_execution"

	// ActionDatabaseWrite represents a database write operation.
	ActionDatabaseWrite Action = "database_write"
)

// Request represents an approval request.
type Request struct {
	ID          string    `json:"id"`
	GroupJID    string    `json:"group_jid"`
	AgentID     string    `json:"agent_id"`
	Action      Action    `json:"action"`
	Description string    `json:"description"`
	Payload     any       `json:"payload,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Status      Status    `json:"status"`
	ApprovedBy  string    `json:"approved_by,omitempty"`
}

// Status represents the status of an approval request.
type Status string

const (
	// StatusPending means the request is awaiting approval.
	StatusPending Status = "pending"

	// StatusApproved means the request was approved.
	StatusApproved Status = "approved"

	// StatusDenied means the request was denied.
	StatusDenied Status = "denied"

	// StatusExpired means the request expired.
	StatusExpired Status = "expired"
)

// Config holds approval gate configuration.
type Config struct {
	// Enabled controls whether approval gates are active.
	Enabled bool `envconfig:"APPROVAL_ENABLED" default:"false"`

	// Actions lists the actions that require approval.
	Actions []Action `envconfig:"APPROVAL_ACTIONS" default:"file_write,file_delete,code_execution,database_write"`

	// Timeout is the duration after which a pending request expires.
	Timeout time.Duration `envconfig:"APPROVAL_TIMEOUT" default:"5m"`

	// AutoApprovePatterns is a list of regex patterns that auto-approve matching requests.
	AutoApprovePatterns []string `envconfig:"APPROVAL_AUTO_APPROVE_PATTERNS"`

	// RequireExplicitDeny controls whether denied requests should be explicitly
	// communicated back to the agent.
	RequireExplicitDeny bool `envconfig:"APPROVAL_REQUIRE_EXPLICIT_DENY" default:"true"`
}

// maxHistory caps the completed-request history so a long-lived gate cannot
// grow it without bound.
const maxHistory = 500

// Gate manages approval requests.
type Gate struct {
	cfg Config
	mu  sync.RWMutex

	// pending stores pending approval requests.
	pending map[string]*Request

	// results carries each pending request's terminal state to its waiter.
	// Approve, Deny and expiry send on these instead of the waiter polling
	// the pending map — a waiter that polls a map its deciders delete from
	// misses the status change and returns nil.
	results map[string]chan *Request

	// history stores completed approval requests (capped at maxHistory).
	history []*Request

	// handlers are callbacks for approval events; written by the setters and
	// read under mu.
	onApproved func(*Request)
	onDenied   func(*Request)
	onExpired  func(*Request)

	// autoApproveRe is cfg.AutoApprovePatterns pre-compiled.
	autoApproveRe []*regexp.Regexp

	log *slog.Logger
}

// New creates a new approval gate.
func New(cfg Config) *Gate {
	g := &Gate{
		cfg:     cfg,
		pending: make(map[string]*Request),
		results: make(map[string]chan *Request),
		log:     slog.With("component", "approval"),
	}

	for _, pattern := range cfg.AutoApprovePatterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			g.log.Warn("invalid auto-approve pattern", "pattern", pattern, "error", err)

			continue
		}

		g.autoApproveRe = append(g.autoApproveRe, re)
	}

	return g
}

// Enabled returns whether approval gates are active.
func (g *Gate) Enabled() bool {
	return g.cfg.Enabled
}

// RequiresApproval checks if an action requires approval.
func (g *Gate) RequiresApproval(action Action) bool {
	if !g.cfg.Enabled {
		return false
	}

	for _, a := range g.cfg.Actions {
		if a == action {
			return true
		}
	}

	return false
}

// RequestApproval creates a new approval request and waits for a response.
// Submit registers a request for approval and returns it without waiting.
// Requests that need no approval — gate disabled, action ungated, or an
// auto-approve pattern match — come back with a terminal status already set.
func (g *Gate) Submit(req *Request) (*Request, error) {
	if !g.RequiresApproval(req.Action) {
		// Nothing to ask the user: the gate is disabled or the action is not
		// in the gated list. Return a terminal status — callers distinguish
		// only StatusPending ("ask the user") from StatusApproved, so leaving
		// Status empty made every ungated request read as a denial.
		req.Status = StatusApproved
		req.ApprovedBy = "auto-approval"

		return req, nil
	}

	// Generate ID if not provided.
	if req.ID == "" {
		req.ID = fmt.Sprintf("approval-%d-%s", time.Now().UnixNano(), req.Action)
	}

	req.CreatedAt = time.Now()
	req.ExpiresAt = req.CreatedAt.Add(g.cfg.Timeout)
	req.Status = StatusPending

	// Check for auto-approval patterns.
	if g.shouldAutoApprove(req) {
		req.Status = StatusApproved
		req.ApprovedBy = "auto-approval"

		g.mu.Lock()
		g.history = append(g.history, req)
		g.mu.Unlock()

		g.log.Info("approval auto-approved", "id", req.ID, "action", req.Action)

		return req, nil
	}

	// Store the pending request with its result channel.
	resultCh := make(chan *Request, 1)

	g.mu.Lock()
	g.pending[req.ID] = req
	g.results[req.ID] = resultCh
	g.mu.Unlock()

	g.log.Info("approval requested", "id", req.ID, "action", req.Action, "description", req.Description)

	return req, nil
}

// requestStatus reads the request's status under the lock: a decider may
// settle the request concurrently (e.g. between Submit and Wait when the
// prompt is in flight).
func (g *Gate) requestStatus(req *Request) Status {
	g.mu.RLock()
	defer g.mu.RUnlock()

	return req.Status
}

// Wait blocks until a submitted request is approved, denied or expires.
// A request that is already in a terminal status returns immediately.
func (g *Gate) Wait(ctx context.Context, req *Request) (*Request, error) {
	if g.requestStatus(req) != StatusPending {
		return req, nil
	}

	timer := time.NewTimer(time.Until(req.ExpiresAt))
	defer timer.Stop()

	// Wait for the decision. Approve, Deny and expiry all send the terminal
	// request on the result channel; nothing polls the pending map.
	select {
	case <-ctx.Done():
		g.mu.Lock()
		delete(g.pending, req.ID)
		delete(g.results, req.ID)
		g.mu.Unlock()

		return nil, fmt.Errorf("approval request cancelled: %w", ctx.Err())

	case result := <-g.resultChan(req.ID):
		return result, nil

	case <-timer.C:
		expired := g.settle(req.ID, StatusExpired, "")

		if expired == nil {
			// Decided concurrently with the timer: settle found nothing
			// pending because the decision already removed it and sent it
			// to the waiter's channel. Fetch the decided request from
			// history instead of blocking on a channel that is gone.
			return g.GetRequest(req.ID), nil
		}

		if fn := g.expiredHandler(); fn != nil {
			fn(expired)
		}

		g.log.Info("approval expired", "id", req.ID)

		return expired, nil
	}
}

// resultChan returns the request's result channel, or a closed channel when
// the request was never registered (nothing to wait for).
func (g *Gate) resultChan(id string) <-chan *Request {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if ch, ok := g.results[id]; ok {
		return ch
	}

	ch := make(chan *Request)

	return ch
}

// RequestApproval registers a request and waits for its decision.
func (g *Gate) RequestApproval(ctx context.Context, req *Request) (*Request, error) {
	submitted, err := g.Submit(req)
	if err != nil {
		return nil, err
	}

	return g.Wait(ctx, submitted)
}

// settle moves a request to its terminal status, removes it from pending,
// appends it to history and hands it to the waiter. Returns nil when the
// request was already decided. The caller must not hold g.mu.
func (g *Gate) settle(id string, status Status, approvedBy string) *Request {
	g.mu.Lock()

	req, ok := g.pending[id]
	if !ok {
		g.mu.Unlock()

		return nil
	}

	req.Status = status

	if approvedBy != "" {
		req.ApprovedBy = approvedBy
	}

	delete(g.pending, id)

	ch := g.results[id]
	delete(g.results, id)

	g.history = append(g.history, req)

	if len(g.history) > maxHistory {
		g.history = g.history[len(g.history)-maxHistory:]
	}

	g.mu.Unlock()

	if ch != nil {
		ch <- req
	}

	return req
}

// Approve approves a pending request.
func (g *Gate) Approve(id string, approvedBy string) error {
	req := g.settle(id, StatusApproved, approvedBy)
	if req == nil {
		return fmt.Errorf("approval request not found: %s", id)
	}

	g.log.Info("approval granted", "id", id, "approved_by", approvedBy)

	if fn := g.approvedHandler(); fn != nil {
		fn(req)
	}

	return nil
}

// Deny denies a pending request.
func (g *Gate) Deny(id string, approvedBy string) error {
	req := g.settle(id, StatusDenied, approvedBy)
	if req == nil {
		return fmt.Errorf("approval request not found: %s", id)
	}

	g.log.Info("approval denied", "id", id, "approved_by", approvedBy)

	if fn := g.deniedHandler(); fn != nil {
		fn(req)
	}

	return nil
}

// approvedHandler, deniedHandler and expiredHandler read the callback fields
// under the lock so setters can write them race-free.
func (g *Gate) approvedHandler() func(*Request) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	return g.onApproved
}

func (g *Gate) deniedHandler() func(*Request) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	return g.onDenied
}

func (g *Gate) expiredHandler() func(*Request) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	return g.onExpired
}

// PendingRequests returns all pending approval requests for a group.
func (g *Gate) PendingRequests(groupJID string) []*Request {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var requests []*Request

	for _, req := range g.pending {
		if req.GroupJID == groupJID {
			requests = append(requests, req)
		}
	}

	return requests
}

// GetRequest returns a request by ID.
func (g *Gate) GetRequest(id string) *Request {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if req, ok := g.pending[id]; ok {
		return req
	}

	for _, req := range g.history {
		if req.ID == id {
			return req
		}
	}

	return nil
}

// shouldAutoApprove checks if a request should be auto-approved: the config's
// regex patterns (pre-compiled in New) are matched against the description
// and the action.
func (g *Gate) shouldAutoApprove(req *Request) bool {
	for _, re := range g.autoApproveRe {
		if re.MatchString(req.Description) || re.MatchString(string(req.Action)) {
			return true
		}
	}

	return false
}

// SetOnApproved sets the callback for approved requests.
func (g *Gate) SetOnApproved(fn func(*Request)) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.onApproved = fn
}

// SetOnDenied sets the callback for denied requests.
func (g *Gate) SetOnDenied(fn func(*Request)) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.onDenied = fn
}

// SetOnExpired sets the callback for expired requests.
func (g *Gate) SetOnExpired(fn func(*Request)) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.onExpired = fn
}

// IPCMessage represents an IPC message for approval.
type IPCMessage struct {
	Type    string          `json:"type"`
	Request json.RawMessage `json:"request,omitempty"`
	ID      string          `json:"id,omitempty"`
	By      string          `json:"by,omitempty"`
}

// HandleIPCMessage processes an IPC message for approval.
func (g *Gate) HandleIPCMessage(msg *IPCMessage) error {
	switch msg.Type {
	case "approval_request":
		// Forward the request to the user for approval.
		g.log.Info("approval ipc request", "id", msg.ID)

		return nil

	case "approval_approve":
		return g.Approve(msg.ID, msg.By)

	case "approval_deny":
		return g.Deny(msg.ID, msg.By)

	default:
		return fmt.Errorf("unknown approval ipc message type: %s", msg.Type)
	}
}

// FormatApprovalPrompt formats the approval request for display to the user.
func FormatApprovalPrompt(req *Request) string {
	return fmt.Sprintf("⚠️ Approval Required\n\nAction: %s\nDescription: %s\nExpires in: %s\n\nReply with 'approve' or 'deny' to respond.",
		req.Action, req.Description, time.Until(req.ExpiresAt).Round(time.Second))
}
