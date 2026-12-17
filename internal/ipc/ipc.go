package ipc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"time"
)

// IPCMessageType represents the type of an IPC message.
type IPCMessageType string

const (
	IPCMessageText   IPCMessageType = "message"
	IPCSessionUpdate IPCMessageType = "session_update"
	IPCTaskCreate    IPCMessageType = "task_create"
	IPCTaskUpdate    IPCMessageType = "task_update"
	IPCTaskDelete    IPCMessageType = "task_delete"
	IPCSetModel      IPCMessageType = "set_model"
	IPCShutdown      IPCMessageType = "shutdown"
	IPCSkillCreate   IPCMessageType = "skill_create"
	IPCSkillUpdate   IPCMessageType = "skill_update"
	IPCSkillDelete   IPCMessageType = "skill_delete"
	IPCSkillReload   IPCMessageType = "skill_reload"

	// IPCApprovalRequest asks the orchestrator's approval gate to mediate an
	// agent action; IPCApprovalResult carries the decision back to the agent.
	IPCApprovalRequest IPCMessageType = "approval_request"
	IPCApprovalResult  IPCMessageType = "approval_result"

	// DefaultAgentID is the well-known agent identifier used for the primary.
	DefaultAgentID = "main"
)

// StreamMaxAge is the max age for IPC JetStream streams. Exported so pkg/agent.
const (
	StreamMaxAge = time.Hour
)

// SanitizeGroupID returns the first 16 bytes of the SHA-256 hex digest of the.
func SanitizeGroupID(groupJID string) string {
	h := sha256.Sum256([]byte(groupJID))

	return hex.EncodeToString(h[:16])
}

// agentIDUnsafeRe matches any character that is not alphanumeric, dash, or underscore.
// Compiled once at package init for performance.
var agentIDUnsafeRe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// SanitizeAgentID replaces any character not in [a-zA-Z0-9_-] with "_" and.
func SanitizeAgentID(agentID string) string {
	safe := agentIDUnsafeRe.ReplaceAllString(agentID, "_")
	if len(safe) > 32 {
		safe = safe[:32]
	}

	return safe
}

// IPCMessage represents a message exchanged between agent and server.
type IPCMessage struct {
	Group   string          `json:"group"`
	AgentID string          `json:"agent_id"`
	Type    IPCMessageType  `json:"type"`
	Payload json.RawMessage `json:"payload"`
	ID      string          `json:"id"` // Message ID set by broker on receive
}

// IPCBroker defines the interface for IPC communication between server and agents.
type IPCBroker interface {
	// SendInput sends a message from the server to a specific agent in a group.
	SendInput(ctx context.Context, group, agentID string, msg *IPCMessage) error
	// PublishOutput sends a message from an agent to the server.
	PublishOutput(ctx context.Context, group, agentID string, msg *IPCMessage) error
	// SubscribeOutput returns a channel receiving output from all agents in a gro...
	SubscribeOutput(ctx context.Context, group string) (<-chan *IPCMessage, <-chan error, error)
	// ReadInput returns a channel receiving input messages for a specific agent.
	ReadInput(ctx context.Context, group, agentID string) (<-chan *IPCMessage, error)
	// EnsureStreamForAgent provisions the per-group stream and the per-agent.
	EnsureStreamForAgent(ctx context.Context, group, agentID string) error
	// DeleteStreams removes all IPC data for a group (all agents).
	DeleteStreams(ctx context.Context, group string) error
	// StreamExists reports whether the per-group IPC stream is provisioned.
	StreamExists(ctx context.Context, group string) (bool, error)
	Close() error
}
