package orchestrator

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/approval"
	"github.com/johanssonvincent/kraclaw/internal/channel"
	"github.com/johanssonvincent/kraclaw/internal/config"
	"github.com/johanssonvincent/kraclaw/internal/ipc"
	"github.com/johanssonvincent/kraclaw/internal/router"
	"github.com/johanssonvincent/kraclaw/internal/store"
)

// newApprovalTestOrchestrator builds an orchestrator with the approval gate
// enabled for file_delete.
func newApprovalTestOrchestrator(t *testing.T, b *mockIPCBroker) *Orchestrator {
	t.Helper()

	s := newMockStore()
	q := newMockQueue()

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 10},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
		K8s:       config.K8sConfig{SandboxStartupTimeout: 50 * time.Millisecond},
		Approval: approval.Config{
			Enabled: true,
			Actions: []approval.Action{approval.ActionFileDelete},
			Timeout: 5 * time.Second,
		},
	}

	o, err := New(cfg, s, q, b, nil, channel.NewRegistry(), slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// Start wires the router; the tests exercise the approval path directly.
	o.router, err = router.New(nil, s)
	if err != nil {
		t.Fatalf("router.New() error = %v", err)
	}

	o.registeredGroups["group1@g.us"] = store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}

	return o
}

func submitPending(t *testing.T, o *Orchestrator, chatJID string) *approval.Request {
	t.Helper()

	submitted, err := o.approvalGate.Submit(&approval.Request{
		GroupJID:    chatJID,
		Action:      approval.ActionFileDelete,
		Description: "delete /tmp/x",
	})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}

	if submitted.Status != approval.StatusPending {
		t.Fatalf("Submit() status = %v, want pending", submitted.Status)
	}

	return submitted
}

func TestInterceptApprovalRepliesApproves(t *testing.T) {
	b := &mockIPCBroker{}
	o := newApprovalTestOrchestrator(t, b)

	submitted := submitPending(t, o, "group1@g.us")

	messages := []store.Message{
		{ChatJID: "group1@g.us", Sender: "alice", Content: "approve"},
		{ChatJID: "group1@g.us", Sender: "alice", Content: "hello agent"},
	}

	out := o.interceptApprovalReplies(context.Background(), "group1@g.us", messages)

	if len(out) != 1 || out[0].Content != "hello agent" {
		t.Errorf("intercepted batch = %+v, want only the non-decision message", out)
	}

	got := o.approvalGate.GetRequest(submitted.ID)
	if got == nil || got.Status != approval.StatusApproved {
		t.Errorf("request status = %v, want approved", got)
	}

	if got.ApprovedBy != "alice" {
		t.Errorf("ApprovedBy = %q, want the sender alice", got.ApprovedBy)
	}
}

func TestInterceptApprovalRepliesDenies(t *testing.T) {
	b := &mockIPCBroker{}
	o := newApprovalTestOrchestrator(t, b)

	submitted := submitPending(t, o, "group1@g.us")

	messages := []store.Message{
		{ChatJID: "group1@g.us", Sender: "bob", Content: " DENY "},
	}

	out := o.interceptApprovalReplies(context.Background(), "group1@g.us", messages)

	if len(out) != 0 {
		t.Errorf("intercepted batch = %+v, want empty (the decision was consumed)", out)
	}

	got := o.approvalGate.GetRequest(submitted.ID)
	if got == nil || got.Status != approval.StatusDenied {
		t.Errorf("request status = %v, want denied", got)
	}
}

func TestInterceptApprovalRepliesNoPending(t *testing.T) {
	b := &mockIPCBroker{}
	o := newApprovalTestOrchestrator(t, b)

	messages := []store.Message{
		{ChatJID: "group1@g.us", Sender: "alice", Content: "approve"},
	}

	out := o.interceptApprovalReplies(context.Background(), "group1@g.us", messages)

	if len(out) != 1 || out[0].Content != "approve" {
		t.Error("with no pending request, 'approve' must pass through to the agent")
	}
}

func TestInterceptApprovalRepliesGateDisabled(t *testing.T) {
	b := &mockIPCBroker{}

	s := newMockStore()
	q := newMockQueue()

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 10},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
		K8s:       config.K8sConfig{SandboxStartupTimeout: 50 * time.Millisecond},
	}

	o, err := New(cfg, s, q, b, nil, channel.NewRegistry(), slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	messages := []store.Message{
		{ChatJID: "group1@g.us", Sender: "alice", Content: "approve"},
	}

	out := o.interceptApprovalReplies(context.Background(), "group1@g.us", messages)

	if len(out) != 1 {
		t.Error("a disabled gate must not consume 'approve' messages")
	}
}

func TestSendApprovalResult(t *testing.T) {
	b := &mockIPCBroker{}
	o := newApprovalTestOrchestrator(t, b)

	o.sendApprovalResult(context.Background(), "group1@g.us", "main", "approval-1", true, "alice")

	sent := b.sentInputs()
	if len(sent) != 1 {
		t.Fatalf("inputSent = %d messages, want 1", len(sent))
	}

	if sent[0].Type != ipc.IPCApprovalResult {
		t.Errorf("type = %v, want approval_result", sent[0].Type)
	}

	var payload struct {
		ID       string `json:"id"`
		Approved bool   `json:"approved"`
		By       string `json:"by"`
	}

	if err := json.Unmarshal(sent[0].Payload, &payload); err != nil {
		t.Fatalf("payload does not decode: %v", err)
	}

	if payload.ID != "approval-1" || !payload.Approved || payload.By != "alice" {
		t.Errorf("payload = %+v, want id approval-1, approved true, by alice", payload)
	}
}

// The full IPC flow: an approval_request from the agent creates a pending
// request, and a decision resolves it with an approval_result back to the agent.
func TestHandleApprovalRequestFlow(t *testing.T) {
	b := &mockIPCBroker{}
	o := newApprovalTestOrchestrator(t, b)

	o.handleApprovalRequest(context.Background(), "group1@g.us", "main", "file_delete", "delete /tmp/x")

	// Wait for the request to be submitted and pending.
	var submitted *approval.Request

	for range 200 {
		reqs := o.approvalGate.PendingRequests("group1@g.us")
		if len(reqs) > 0 {
			submitted = reqs[0]

			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	if submitted == nil {
		t.Fatal("handleApprovalRequest never submitted a pending request")
	}

	// The user decides via a chat reply.
	o.interceptApprovalReplies(context.Background(), "group1@g.us", []store.Message{
		{ChatJID: "group1@g.us", Sender: "alice", Content: "approve"},
	})

	// The wait goroutine reports the decision back to the agent.
	var sent []*ipc.IPCMessage

	for range 200 {
		sent = b.sentInputs()
		if len(sent) > 0 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	if len(sent) == 0 {
		t.Fatal("no approval_result was sent back to the agent")
	}

	var payload struct {
		Approved bool `json:"approved"`
	}

	if err := json.Unmarshal(sent[0].Payload, &payload); err != nil {
		t.Fatalf("payload does not decode: %v", err)
	}

	if !payload.Approved {
		t.Error("approval_result approved = false, want true")
	}
}
