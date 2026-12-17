package subagent

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakeAgentClient is a programmable AgentClient for behaviour tests.
type fakeAgentClient struct {
	mu       sync.Mutex
	spawned  []string // prompts passed to Spawn
	sent     []string // messages passed to SendWithTimeout
	agentIDs int

	spawnFn func(ctx context.Context, groupJID, prompt string) (string, error)
	sendFn  func(ctx context.Context, agentID, message string, timeout time.Duration) (string, error)
	stopFn  func(ctx context.Context, agentID string) error
}

func (f *fakeAgentClient) Spawn(ctx context.Context, groupJID, prompt string) (string, error) {
	f.mu.Lock()
	f.spawned = append(f.spawned, prompt)
	f.agentIDs++
	id := fmt.Sprintf("agent-%d", f.agentIDs)
	f.mu.Unlock()

	if f.spawnFn != nil {
		return f.spawnFn(ctx, groupJID, prompt)
	}

	return id, nil
}

func (f *fakeAgentClient) Send(ctx context.Context, agentID, message string) (string, error) {
	return f.SendWithTimeout(ctx, agentID, message, 0)
}

func (f *fakeAgentClient) SendWithTimeout(ctx context.Context, agentID, message string, timeout time.Duration) (string, error) {
	f.mu.Lock()
	f.sent = append(f.sent, message)
	f.mu.Unlock()

	if f.sendFn != nil {
		return f.sendFn(ctx, agentID, message, timeout)
	}

	return "result", nil
}

func (f *fakeAgentClient) Stop(ctx context.Context, agentID string) error {
	if f.stopFn != nil {
		return f.stopFn(ctx, agentID)
	}

	return nil
}

func (f *fakeAgentClient) spawnedPrompts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.spawned...)
}

func (f *fakeAgentClient) sentMessages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.sent...)
}

func newTestManager(t *testing.T, cfg Config, client AgentClient) *Manager {
	t.Helper()

	m, err := New(cfg, client)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	return m
}

// statusOf reads a subagent's status under the manager lock: the pointer
// returned by Get escapes, so unsynchronized field reads race with the
// runSubagent/completeSubagent writes.
func statusOf(m *Manager, id string) (Status, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	a, ok := m.agents[id]
	if !ok {
		return "", false
	}

	return a.Status, true
}

// waitForTerminal polls until the subagent reaches a terminal status.
func waitForTerminal(t *testing.T, m *Manager, id string) *Subagent {
	t.Helper()

	for range 200 {
		status, ok := statusOf(m, id)
		if ok && (status == StatusCompleted || status == StatusFailed || status == StatusCancelled) {
			a, err := m.Get(context.Background(), id)
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}

			return a
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("subagent %s never reached a terminal status", id)

	return nil
}

func TestNew(t *testing.T) {
	cfg := Config{MaxConcurrent: 5, DefaultTimeout: 5 * time.Minute}

	m := newTestManager(t, cfg, &fakeAgentClient{})
	if m == nil {
		t.Fatal("New() returned nil")
	}
}

func TestNew_NilClient(t *testing.T) {
	m, err := New(Config{}, nil)
	if err == nil {
		t.Fatal("New() with nil client should fail, got error = nil")
	}

	if m != nil {
		t.Errorf("New() = %v, want nil on error", m)
	}
}

func TestNew_ZeroValueConfigGetsDefaults(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})

	if m.cfg.MaxConcurrent != 5 {
		t.Errorf("MaxConcurrent = %d, want 5", m.cfg.MaxConcurrent)
	}

	if m.cfg.DefaultTimeout != 10*time.Minute {
		t.Errorf("DefaultTimeout = %v, want 10m", m.cfg.DefaultTimeout)
	}
}

func TestDelegate_CompletesAndSendsPromptOnce(t *testing.T) {
	f := &fakeAgentClient{}
	m := newTestManager(t, Config{DefaultTimeout: time.Minute}, f)

	sub, err := m.Delegate(context.Background(), &DelegationTask{
		Name:     "test task",
		Prompt:   "do the thing",
		Context:  "some background",
		GroupJID: "group1",
	})
	if err != nil {
		t.Fatalf("Delegate() error = %v", err)
	}

	a := waitForTerminal(t, m, sub.ID)

	if a.Status != StatusCompleted {
		t.Fatalf("Status = %v, want completed (error: %v)", a.Status, errorFromString(a.Error))
	}

	if a.Result == nil || *a.Result != "result" {
		t.Errorf("Result = %v, want result", a.Result)
	}

	// The task prompt (with its Context preamble) is delivered exactly once,
	// at spawn; the follow-up send only collects the result.
	spawned := f.spawnedPrompts()
	if len(spawned) != 1 {
		t.Fatalf("Spawn calls = %d, want 1", len(spawned))
	}

	if spawned[0] != "Context:\nsome background\n\nYour task:\ndo the thing" {
		t.Errorf("spawned prompt = %q, want context preamble", spawned[0])
	}

	sent := f.sentMessages()
	if len(sent) != 1 || sent[0] != collectResultPrompt {
		t.Errorf("sent = %v, want [%q] (no duplicate prompt send)", sent, collectResultPrompt)
	}
}

func TestDelegate_SpawnFailure(t *testing.T) {
	f := &fakeAgentClient{
		spawnFn: func(context.Context, string, string) (string, error) {
			return "", testErr{}
		},
	}
	m := newTestManager(t, Config{DefaultTimeout: time.Minute}, f)

	sub, err := m.Delegate(context.Background(), &DelegationTask{Name: "t", Prompt: "p", GroupJID: "g"})
	if err != nil {
		t.Fatalf("Delegate() error = %v", err)
	}

	a := waitForTerminal(t, m, sub.ID)

	if a.Status != StatusFailed {
		t.Errorf("Status = %v, want failed", a.Status)
	}

	if a.Error == nil {
		t.Error("Error should be set on failure")
	}
}

func TestDelegate_SendFailure(t *testing.T) {
	f := &fakeAgentClient{
		sendFn: func(context.Context, string, string, time.Duration) (string, error) {
			return "", testErr{}
		},
	}
	m := newTestManager(t, Config{DefaultTimeout: time.Minute}, f)

	sub, err := m.Delegate(context.Background(), &DelegationTask{Name: "t", Prompt: "p", GroupJID: "g"})
	if err != nil {
		t.Fatalf("Delegate() error = %v", err)
	}

	a := waitForTerminal(t, m, sub.ID)

	if a.Status != StatusFailed {
		t.Errorf("Status = %v, want failed", a.Status)
	}
}

func TestDelegate_ConcurrencyLimit(t *testing.T) {
	f := &fakeAgentClient{
		sendFn: func(ctx context.Context, _ string, _ string, _ time.Duration) (string, error) {
			<-ctx.Done()

			return "", ctx.Err()
		},
	}
	m := newTestManager(t, Config{MaxConcurrent: 1, DefaultTimeout: time.Minute}, f)

	_, err := m.Delegate(context.Background(), &DelegationTask{Name: "t1", Prompt: "p", GroupJID: "g"})
	if err != nil {
		t.Fatalf("Delegate() error = %v", err)
	}

	// Wait until the first subagent is running so it occupies the slot.
	for range 200 {
		if m.Count()[StatusRunning] == 1 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	_, err = m.Delegate(context.Background(), &DelegationTask{Name: "t2", Prompt: "p", GroupJID: "g"})
	if err == nil {
		t.Error("Delegate() should fail at the concurrency limit")
	}
}

func TestCancel_StopsTaskAndStaysCancelled(t *testing.T) {
	f := &fakeAgentClient{
		sendFn: func(ctx context.Context, _ string, _ string, _ time.Duration) (string, error) {
			<-ctx.Done()

			return "", ctx.Err()
		},
	}
	m := newTestManager(t, Config{DefaultTimeout: time.Minute}, f)

	sub, err := m.Delegate(context.Background(), &DelegationTask{Name: "t", Prompt: "p", GroupJID: "g"})
	if err != nil {
		t.Fatalf("Delegate() error = %v", err)
	}

	// Wait until the task is running (cancelFn stored).
	for range 200 {
		if status, ok := statusOf(m, sub.ID); ok && status == StatusRunning {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	if err := m.Cancel(context.Background(), sub.ID); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}

	// The task must stop, and the late completion must not overwrite the
	// cancellation (the reviewer's probe: cancelled → completed).
	time.Sleep(100 * time.Millisecond)

	if status, ok := statusOf(m, sub.ID); !ok || status != StatusCancelled {
		t.Errorf("Status = %v, want cancelled (late completion overwrote it)", status)
	}
}

func TestDelegateBatch(t *testing.T) {
	m := newTestManager(t, Config{MaxConcurrent: 3, DefaultTimeout: time.Minute}, &fakeAgentClient{})

	tasks := []*DelegationTask{
		{Name: "a", Prompt: "pa", GroupJID: "g"},
		{Name: "b", Prompt: "pb", GroupJID: "g"},
		{Name: "c", Prompt: "pc", GroupJID: "g"},
	}

	results := m.DelegateBatch(context.Background(), tasks)

	if len(results) != 3 {
		t.Fatalf("DelegateBatch() = %d results, want 3", len(results))
	}

	for i, r := range results {
		if r.Error != nil {
			t.Errorf("result %d error = %v", i, r.Error)
		}

		if r.GetResult() != "result" {
			t.Errorf("result %d = %q, want result", i, r.GetResult())
		}
	}
}

func TestDelegateBatch_ZeroValueConfigDoesNotDeadlock(t *testing.T) {
	// Config{} used to build an unbuffered semaphore: the batch deadlocked.
	m := newTestManager(t, Config{}, &fakeAgentClient{})

	done := make(chan struct{})

	go func() {
		defer close(done)

		m.DelegateBatch(context.Background(), []*DelegationTask{
			{Name: "a", Prompt: "pa", GroupJID: "g"},
			{Name: "b", Prompt: "pb", GroupJID: "g"},
		})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("DelegateBatch() deadlocked with zero-value config")
	}
}

func TestGet_NotFound(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})

	_, err := m.Get(context.Background(), "nonexistent")
	if err == nil {
		t.Error("Get() should return error for nonexistent subagent")
	}
}

func TestList(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})
	m.agents["test"] = &Subagent{ID: "test", Name: "Test Agent", Status: StatusPending}

	agents := m.List(context.Background())
	if len(agents) != 1 {
		t.Errorf("List() = %d, want 1", len(agents))
	}
}

func TestListByGroup(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})
	m.agents["a"] = &Subagent{ID: "a", Name: "A", Group: "group-1", Status: StatusPending}
	m.agents["b"] = &Subagent{ID: "b", Name: "B", Group: "group-2", Status: StatusPending}

	agents := m.ListByGroup(context.Background(), "group-1")
	if len(agents) != 1 {
		t.Errorf("ListByGroup() = %d, want 1", len(agents))
	}
}

func TestCancel_NotFound(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})

	err := m.Cancel(context.Background(), "nonexistent")
	if err == nil {
		t.Error("Cancel() should return error for nonexistent subagent")
	}
}

func TestCancel_NotRunning(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})
	m.agents["test"] = &Subagent{ID: "test", Status: StatusCompleted}

	err := m.Cancel(context.Background(), "test")
	if err == nil {
		t.Error("Cancel() should return error for non-running subagent")
	}
}

func TestCount(t *testing.T) {
	m := newTestManager(t, Config{}, &fakeAgentClient{})
	m.agents["a"] = &Subagent{ID: "a", Status: StatusPending}
	m.agents["b"] = &Subagent{ID: "b", Status: StatusRunning}
	m.agents["c"] = &Subagent{ID: "c", Status: StatusCompleted}

	counts := m.Count()
	if counts[StatusPending] != 1 {
		t.Errorf("Count(Pending) = %d, want 1", counts[StatusPending])
	}
	if counts[StatusRunning] != 1 {
		t.Errorf("Count(Running) = %d, want 1", counts[StatusRunning])
	}
	if counts[StatusCompleted] != 1 {
		t.Errorf("Count(Completed) = %d, want 1", counts[StatusCompleted])
	}
}

func TestGetResult(t *testing.T) {
	result := "test result"
	r := &SubagentResult{
		Subagent: &Subagent{ID: "test"},
		Result:   &result,
	}
	if r.GetResult() != "test result" {
		t.Errorf("GetResult() = %q, want %q", r.GetResult(), "test result")
	}

	r2 := &SubagentResult{Subagent: &Subagent{ID: "test"}}
	if r2.GetResult() != "" {
		t.Errorf("GetResult() = %q, want empty", r2.GetResult())
	}
}

func TestFormatResults(t *testing.T) {
	result := "Success"
	results := []*SubagentResult{
		{Subagent: &Subagent{Name: "Agent 1"}, Result: &result},
		{Subagent: &Subagent{Name: "Agent 2"}, Error: testErr{}},
	}

	out := FormatResults(results)
	if out == "" {
		t.Error("FormatResults() should not be empty")
	}
}

func TestStatus_Constants(t *testing.T) {
	if StatusPending != "pending" {
		t.Error("StatusPending should be 'pending'")
	}
	if StatusRunning != "running" {
		t.Error("StatusRunning should be 'running'")
	}
	if StatusCompleted != "completed" {
		t.Error("StatusCompleted should be 'completed'")
	}
	if StatusFailed != "failed" {
		t.Error("StatusFailed should be 'failed'")
	}
	if StatusCancelled != "cancelled" {
		t.Error("StatusCancelled should be 'cancelled'")
	}
}

type testErr struct{}

func (testErr) Error() string { return "test error" }
