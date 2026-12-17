package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/auth"
	"github.com/johanssonvincent/kraclaw/internal/channel"
	"github.com/johanssonvincent/kraclaw/internal/config"
	"github.com/johanssonvincent/kraclaw/internal/ipc"
	"github.com/johanssonvincent/kraclaw/internal/metrics"
	"github.com/johanssonvincent/kraclaw/internal/metrics/metricstest"
	"github.com/johanssonvincent/kraclaw/internal/queue"
	"github.com/johanssonvincent/kraclaw/internal/router"
	"github.com/johanssonvincent/kraclaw/internal/sandbox"
	"github.com/johanssonvincent/kraclaw/internal/store"
)

// --- Mock Store ---

type mockStore struct {
	mu       sync.Mutex // guards the maps and counters below; saveState is called concurrently
	state    map[string]string
	groups   []store.Group
	sessions map[string]*store.Session
	messages map[string][]store.Message
	chats    map[string]*store.Chat
	tasks    map[string]*store.ScheduledTask

	storeMessageCalled     bool
	storeMessageCalledWith *store.Message
	storeMessageErr        error

	deleteMessageCalled  bool
	deleteMessageArgs    struct{ ID, ChatJID string }
	deleteMessageErr     error
	upsertSessionErr     error
	deleteSessionErr     error
	allowlist            map[string][]store.SenderAllowlistEntry
	getMessagesSinceHook func() // called at start of GetMessagesSince if non-nil
	getMessagesSinceErr  error  // if non-nil, GetMessagesSince returns this error

	updateTaskCalled     bool
	deleteTaskCalledWith [2]string // [id, groupFolder]
	setStateCalls        []string  // records keys passed to SetState for counting
	setStateErr          error     // if non-nil, SetState returns this error
}

func newMockStore() *mockStore {
	return &mockStore{
		state:     make(map[string]string),
		sessions:  make(map[string]*store.Session),
		messages:  make(map[string][]store.Message),
		chats:     make(map[string]*store.Chat),
		tasks:     make(map[string]*store.ScheduledTask),
		allowlist: make(map[string][]store.SenderAllowlistEntry),
	}
}

func (m *mockStore) GetState(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.state[key], nil
}

func (m *mockStore) SetState(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.setStateErr != nil {
		return m.setStateErr
	}
	m.state[key] = value
	m.setStateCalls = append(m.setStateCalls, key)
	return nil
}

func (m *mockStore) ListGroups(_ context.Context) ([]store.Group, error) {
	return m.groups, nil
}

func (m *mockStore) GetSession(_ context.Context, groupFolder string) (*store.Session, error) {
	return m.sessions[groupFolder], nil
}

func (m *mockStore) UpsertSession(_ context.Context, s *store.Session) error {
	if m.upsertSessionErr != nil {
		return m.upsertSessionErr
	}
	m.sessions[s.GroupFolder] = s
	return nil
}

func (m *mockStore) DeleteSession(_ context.Context, groupFolder string) error {
	if m.deleteSessionErr != nil {
		return m.deleteSessionErr
	}
	delete(m.sessions, groupFolder)
	return nil
}

func (m *mockStore) StoreMessage(_ context.Context, msg *store.Message) error {
	m.storeMessageCalled = true
	m.storeMessageCalledWith = msg
	if m.storeMessageErr != nil {
		return m.storeMessageErr
	}
	m.messages[msg.ChatJID] = append(m.messages[msg.ChatJID], *msg)
	return nil
}

func (m *mockStore) StoreBatch(_ context.Context, msgs []store.Message) error { return nil }

func (m *mockStore) DeleteMessage(_ context.Context, id, chatJID string) error {
	m.deleteMessageCalled = true
	m.deleteMessageArgs.ID = id
	m.deleteMessageArgs.ChatJID = chatJID
	if m.deleteMessageErr != nil {
		return m.deleteMessageErr
	}
	msgs := m.messages[chatJID]
	filtered := msgs[:0]
	for _, msg := range msgs {
		if msg.ID != id {
			filtered = append(filtered, msg)
		}
	}
	m.messages[chatJID] = filtered
	return nil
}

func (m *mockStore) GetNewMessages(_ context.Context, jids []string, since time.Time, limit int) ([]store.Message, error) {
	var result []store.Message
	for _, jid := range jids {
		for _, msg := range m.messages[jid] {
			if msg.Timestamp.After(since) {
				result = append(result, msg)
			}
		}
	}
	return result, nil
}

func (m *mockStore) GetMessagesSince(_ context.Context, chatJID string, since time.Time, limit int) ([]store.Message, error) {
	if m.getMessagesSinceHook != nil {
		m.getMessagesSinceHook()
	}
	if m.getMessagesSinceErr != nil {
		return nil, m.getMessagesSinceErr
	}
	var result []store.Message
	for _, msg := range m.messages[chatJID] {
		if msg.Timestamp.After(since) {
			result = append(result, msg)
		}
	}
	return result, nil
}

func (m *mockStore) UpsertChat(_ context.Context, c *store.Chat) error {
	m.chats[c.JID] = c
	return nil
}

func (m *mockStore) GetChat(_ context.Context, jid string) (*store.Chat, error) {
	return m.chats[jid], nil
}

func (m *mockStore) ListChats(_ context.Context) ([]store.Chat, error) { return nil, nil }

func (m *mockStore) GetGroup(_ context.Context, jid string) (*store.Group, error) {
	for _, g := range m.groups {
		if g.JID == jid {
			return &g, nil
		}
	}
	return nil, nil
}

func (m *mockStore) GetGroupByFolder(_ context.Context, folder string) (*store.Group, error) {
	for _, g := range m.groups {
		if g.Folder == folder {
			return &g, nil
		}
	}
	return nil, nil
}

func (m *mockStore) UpsertGroup(_ context.Context, g *store.Group) error { return nil }
func (m *mockStore) DeleteGroup(_ context.Context, jid string) error     { return nil }

func (m *mockStore) CreateTask(_ context.Context, task *store.ScheduledTask) error {
	m.tasks[task.ID] = task
	return nil
}

func (m *mockStore) GetTask(_ context.Context, id, groupFolder string) (*store.ScheduledTask, error) {
	return m.tasks[id], nil
}

func (m *mockStore) ListTasks(_ context.Context) ([]store.ScheduledTask, error) { return nil, nil }
func (m *mockStore) ListTasksByGroup(_ context.Context, _ string) ([]store.ScheduledTask, error) {
	return nil, nil
}

func (m *mockStore) UpdateTask(_ context.Context, task *store.ScheduledTask) error {
	m.updateTaskCalled = true
	m.tasks[task.ID] = task
	return nil
}

func (m *mockStore) DeleteTask(_ context.Context, id, groupFolder string) error {
	m.deleteTaskCalledWith = [2]string{id, groupFolder}
	delete(m.tasks, id)
	return nil
}

func (m *mockStore) GetDueTasks(_ context.Context) ([]store.ScheduledTask, error) { return nil, nil }
func (m *mockStore) LogTaskRun(_ context.Context, _ *store.TaskRunLog) error      { return nil }
func (m *mockStore) GetTaskRunLogs(_ context.Context, _, _ string, _ int) ([]store.TaskRunLog, error) {
	return nil, nil
}

func (m *mockStore) GetAllowlist(_ context.Context, chatJID string) ([]store.SenderAllowlistEntry, error) {
	return m.allowlist[chatJID], nil
}

func (m *mockStore) UpsertAllowlistEntry(_ context.Context, _ *store.SenderAllowlistEntry) error {
	return nil
}

func (m *mockStore) DeleteAllowlistEntry(_ context.Context, _ int64) error { return nil }

func (m *mockStore) Close() error { return nil }

func (m *mockStore) MarkGroupActive(_ context.Context, _ string) error       { return nil }
func (m *mockStore) MarkGroupInactive(_ context.Context, _ string) error     { return nil }
func (m *mockStore) IsGroupActive(_ context.Context, _ string) (bool, error) { return false, nil }
func (m *mockStore) ActiveGroupCount(_ context.Context) (int64, error)       { return 0, nil }
func (m *mockStore) ActiveGroupJIDs(_ context.Context) ([]string, error)     { return nil, nil }

// --- Mock Queue ---

type mockQueue struct {
	active          map[string]bool
	markActiveErr   error // if non-nil, MarkActive returns this error
	markInactiveErr error // if non-nil, MarkInactive returns this error
	isActiveErr     error // if non-nil, IsActive returns this error
	enqueueErr      error
	enqueueCalled   bool
	enqueueMsg      *queue.QueueMessage
}

func newMockQueue() *mockQueue {
	return &mockQueue{active: make(map[string]bool)}
}

func (m *mockQueue) Enqueue(_ context.Context, _ string, msg *queue.QueueMessage) error {
	m.enqueueCalled = true
	m.enqueueMsg = msg
	return m.enqueueErr
}

func (m *mockQueue) Dequeue(_ context.Context, _ string) (*queue.QueueMessage, error) {
	return nil, nil
}

func (m *mockQueue) Peek(_ context.Context, _ string) (*queue.QueueMessage, error) { return nil, nil }
func (m *mockQueue) Len(_ context.Context, _ string) (int64, error)                { return 0, nil }
func (m *mockQueue) MarkActive(_ context.Context, groupJID string) error {
	if m.markActiveErr != nil {
		return m.markActiveErr
	}
	m.active[groupJID] = true
	return nil
}

func (m *mockQueue) MarkInactive(_ context.Context, groupJID string) error {
	if m.markInactiveErr != nil {
		return m.markInactiveErr
	}
	delete(m.active, groupJID)
	return nil
}

func (m *mockQueue) IsActive(_ context.Context, groupJID string) (bool, error) {
	if m.isActiveErr != nil {
		return false, m.isActiveErr
	}
	return m.active[groupJID], nil
}
func (m *mockQueue) ActiveCount(_ context.Context) (int64, error) { return 0, nil }
func (m *mockQueue) ActiveJIDs(_ context.Context) ([]string, error) {
	jids := make([]string, 0, len(m.active))
	for jid := range m.active {
		jids = append(jids, jid)
	}
	return jids, nil
}
func (m *mockQueue) Close() error { return nil }

// --- Mock IPC Broker ---

type mockIPCBroker struct {
	mu                  sync.Mutex
	published           []*ipc.IPCMessage
	inputSent           []*ipc.IPCMessage
	subscribeCh         chan *ipc.IPCMessage // if set, SubscribeOutput returns this channel
	subscribeCount      int                  // number of SubscribeOutput calls
	deleteStreamsCalled int
	deleteStreamsGroup  string
	sendInputFn         func(ctx context.Context, group, agentID string, msg *ipc.IPCMessage) error
	subscribeOutputFn   func(ctx context.Context, group string) (<-chan *ipc.IPCMessage, <-chan error, error)

	ensureStreamForAgentCalls []struct{ group, agentID string }
	ensureStreamForAgentErrs  []error // queue of errors; consumed in order. nil entry = success.
	ensureStreamForAgentErr   error   // fallback if errs queue empty
	streams                   map[string]bool
	callOrderMu               sync.Mutex
	callOrder                 []string // appended on EnsureStreamForAgent + DeleteStreams
}

func (m *mockIPCBroker) PublishOutput(_ context.Context, _, _ string, msg *ipc.IPCMessage) error {
	m.published = append(m.published, msg)
	return nil
}

func (m *mockIPCBroker) SubscribeOutput(ctx context.Context, group string) (<-chan *ipc.IPCMessage, <-chan error, error) {
	m.subscribeCount++
	if m.subscribeOutputFn != nil {
		return m.subscribeOutputFn(ctx, group)
	}
	if m.subscribeCh != nil {
		// Return the preset channel on the first call only. Subsequent calls.
		if m.subscribeCount > 1 {
			return nil, nil, errors.New("mockIPCBroker: subscribeCh already consumed")
		}
		return m.subscribeCh, make(chan error), nil
	}
	ch := make(chan *ipc.IPCMessage)
	return ch, make(chan error), nil
}

func (m *mockIPCBroker) SendInput(ctx context.Context, group, agentID string, msg *ipc.IPCMessage) error {
	if m.sendInputFn != nil {
		return m.sendInputFn(ctx, group, agentID, msg)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.inputSent = append(m.inputSent, msg)

	return nil
}

// sentInputs returns a copy of the messages SendInput received, safe to read
// while orchestrator goroutines are still sending.
func (m *mockIPCBroker) sentInputs() []*ipc.IPCMessage {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]*ipc.IPCMessage(nil), m.inputSent...)
}

func (m *mockIPCBroker) ReadInput(_ context.Context, _, _ string) (<-chan *ipc.IPCMessage, error) {
	ch := make(chan *ipc.IPCMessage)
	return ch, nil
}

func (m *mockIPCBroker) EnsureStreamForAgent(_ context.Context, group, agentID string) error {
	m.callOrderMu.Lock()
	defer m.callOrderMu.Unlock()
	m.ensureStreamForAgentCalls = append(m.ensureStreamForAgentCalls, struct{ group, agentID string }{group, agentID})
	m.callOrder = append(m.callOrder, "EnsureStreamForAgent")
	if m.streams == nil {
		m.streams = make(map[string]bool)
	}

	m.streams[group] = true
	if len(m.ensureStreamForAgentErrs) > 0 {
		err := m.ensureStreamForAgentErrs[0]
		m.ensureStreamForAgentErrs = m.ensureStreamForAgentErrs[1:]
		return err
	}
	return m.ensureStreamForAgentErr
}
func (m *mockIPCBroker) Close() error { return nil }
func (m *mockIPCBroker) StreamExists(_ context.Context, group string) (bool, error) {
	m.callOrderMu.Lock()
	defer m.callOrderMu.Unlock()

	return m.streams[group], nil
}

func (m *mockIPCBroker) DeleteStreams(_ context.Context, group string) error {
	m.callOrderMu.Lock()
	m.deleteStreamsCalled++
	m.deleteStreamsGroup = group
	m.callOrder = append(m.callOrder, "DeleteStreams")
	if m.streams == nil {
		m.streams = make(map[string]bool)
	}

	delete(m.streams, group)
	m.callOrderMu.Unlock()
	return nil
}

// --- Mock Channel ---

type mockChannel struct {
	name      string
	connected bool
	sent      []sentMessage
	ownsJIDs  map[string]bool
}

type sentMessage struct {
	jid  string
	text string
}

func (m *mockChannel) Name() string                                        { return m.name }
func (m *mockChannel) Connect(_ context.Context) error                     { m.connected = true; return nil }
func (m *mockChannel) IsConnected() bool                                   { return m.connected }
func (m *mockChannel) Disconnect(_ context.Context) error                  { m.connected = false; return nil }
func (m *mockChannel) SetTyping(_ context.Context, _ string, _ bool) error { return nil }
func (m *mockChannel) OwnsJID(jid string) bool                             { return m.ownsJIDs[jid] }

func (m *mockChannel) SendMessage(_ context.Context, jid, text string) error {
	m.sent = append(m.sent, sentMessage{jid: jid, text: text})
	return nil
}

// --- Helpers ---

func newTestOrchestrator(s *mockStore, q *mockQueue, b *mockIPCBroker) *Orchestrator {
	cfg := &config.Config{
		Channels: config.ChannelsConfig{AssistantName: "TestBot"},
		Queue: config.QueueConfig{
			IdleTimeout:           30 * time.Minute,
			RateLimitTokensPerSec: 1000,
			MaxMessageSizeBytes:   32768,
			MessageLimit:          500,
		},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()

	o, err := New(cfg, s, q, b, nil, reg, log, nil)
	if err != nil {
		panic("newTestOrchestrator: " + err.Error())
	}
	// Shrink IPC reconnect backoff so tests that exercise the watchGroupOutput
	// reconnect path don't burn the 1+2+4+8 second production schedule.
	o.ipcReconnectDelays = []time.Duration{time.Millisecond, time.Millisecond}
	return o
}

func newTestOrchestratorWithRouter(s *mockStore, q *mockQueue, b *mockIPCBroker, chs []channel.Channel) *Orchestrator {
	o := newTestOrchestrator(s, q, b)
	rtr, err := router.New(chs, s)
	if err != nil {
		panic("newTestOrchestratorWithRouter: " + err.Error())
	}
	o.router = rtr
	o.auth = auth.New(s)
	return o
}

func newTestOrchestratorWithLogger(s *mockStore, q *mockQueue, b *mockIPCBroker, logger *slog.Logger) *Orchestrator {
	o := newTestOrchestrator(s, q, b)
	o.log = logger
	return o
}

// --- loadState / saveState Tests ---

func TestLoadState_Empty(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	if err := o.loadState(context.Background()); err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	if !o.lastTimestamp.IsZero() {
		t.Errorf("lastTimestamp = %v, want zero", o.lastTimestamp)
	}
	if len(o.lastAgentTimestamp) != 0 {
		t.Errorf("lastAgentTimestamp has %d entries, want 0", len(o.lastAgentTimestamp))
	}
	if len(o.lastConfirmedTimestamp) != 0 {
		t.Errorf("lastConfirmedTimestamp has %d entries, want 0", len(o.lastConfirmedTimestamp))
	}
	if len(o.registeredGroups) != 0 {
		t.Errorf("registeredGroups has %d entries, want 0", len(o.registeredGroups))
	}
}

func TestLoadState_WithData(t *testing.T) {
	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	agentTs := map[string]string{
		"group1@g.us": ts.Add(-5 * time.Minute).Format(time.RFC3339Nano),
	}
	agentTsJSON, _ := json.Marshal(agentTs)

	s := newMockStore()
	s.state["last_timestamp"] = ts.Format(time.RFC3339Nano)
	s.state["last_agent_timestamp"] = string(agentTsJSON)
	s.groups = []store.Group{
		{JID: "group1@g.us", Name: "Test Group", Folder: "test-group"},
	}
	s.sessions["test-group"] = &store.Session{GroupFolder: "test-group", SessionID: "sess-123"}

	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	if err := o.loadState(context.Background()); err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	if !o.lastTimestamp.Equal(ts) {
		t.Errorf("lastTimestamp = %v, want %v", o.lastTimestamp, ts)
	}
	if len(o.lastAgentTimestamp) != 1 {
		t.Fatalf("lastAgentTimestamp has %d entries, want 1", len(o.lastAgentTimestamp))
	}
	if _, ok := o.lastAgentTimestamp["group1@g.us"]; !ok {
		t.Error("lastAgentTimestamp missing group1@g.us")
	}
	if len(o.registeredGroups) != 1 {
		t.Fatalf("registeredGroups has %d entries, want 1", len(o.registeredGroups))
	}
	if o.sessions["test-group"] != "sess-123" {
		t.Errorf("sessions[test-group] = %q, want %q", o.sessions["test-group"], "sess-123")
	}
}

func TestLoadState_BackfillsConfirmedFromAgent(t *testing.T) {
	// When last_confirmed_timestamp is absent (upgrade scenario), it should
	// be backfilled from last_agent_timestamp.
	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	agentTs := map[string]string{
		"group1@g.us": ts.Format(time.RFC3339Nano),
	}
	agentTsJSON, _ := json.Marshal(agentTs)

	s := newMockStore()
	s.state["last_agent_timestamp"] = string(agentTsJSON)
	// No last_confirmed_timestamp in state — simulates upgrade.
	s.groups = []store.Group{
		{JID: "group1@g.us", Name: "Test Group", Folder: "test-group"},
	}

	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})
	if err := o.loadState(context.Background()); err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	confirmed, ok := o.lastConfirmedTimestamp["group1@g.us"]
	if !ok {
		t.Fatal("lastConfirmedTimestamp missing group1@g.us after backfill")
	}
	if !confirmed.Equal(ts) {
		t.Errorf("lastConfirmedTimestamp = %v, want %v (backfilled from agent)", confirmed, ts)
	}
}

func TestLoadState_PreservesExistingConfirmed(t *testing.T) {
	agentTs := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	confirmedTs := time.Date(2025, 1, 15, 10, 25, 0, 0, time.UTC) // older than agent

	agentMap := map[string]string{"group1@g.us": agentTs.Format(time.RFC3339Nano)}
	confirmedMap := map[string]string{"group1@g.us": confirmedTs.Format(time.RFC3339Nano)}
	agentJSON, _ := json.Marshal(agentMap)
	confirmedJSON, _ := json.Marshal(confirmedMap)

	s := newMockStore()
	s.state["last_agent_timestamp"] = string(agentJSON)
	s.state["last_confirmed_timestamp"] = string(confirmedJSON)
	s.groups = []store.Group{
		{JID: "group1@g.us", Name: "Test Group", Folder: "test-group"},
	}

	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})
	if err := o.loadState(context.Background()); err != nil {
		t.Fatalf("loadState() error = %v", err)
	}

	confirmed := o.lastConfirmedTimestamp["group1@g.us"]
	if !confirmed.Equal(confirmedTs) {
		t.Errorf("lastConfirmedTimestamp = %v, want %v (should not be overwritten by backfill)", confirmed, confirmedTs)
	}
}

func TestSaveState_PersistsToStore(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastTimestamp = ts
	o.lastAgentTimestamp["group1@g.us"] = ts.Add(-2 * time.Minute)
	o.lastConfirmedTimestamp["group1@g.us"] = ts.Add(-5 * time.Minute)

	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}

	if s.state["last_timestamp"] != ts.Format(time.RFC3339Nano) {
		t.Errorf("last_timestamp = %q, want %q", s.state["last_timestamp"], ts.Format(time.RFC3339Nano))
	}
	if s.state["last_agent_timestamp"] == "" {
		t.Error("last_agent_timestamp not saved")
	}
	if s.state["last_confirmed_timestamp"] == "" {
		t.Error("last_confirmed_timestamp not saved")
	}

	var saved map[string]string
	if err := json.Unmarshal([]byte(s.state["last_agent_timestamp"]), &saved); err != nil {
		t.Fatalf("unmarshal last_agent_timestamp: %v", err)
	}
	if _, ok := saved["group1@g.us"]; !ok {
		t.Error("saved agent timestamps missing group1@g.us")
	}

	var savedConfirmed map[string]string
	if err := json.Unmarshal([]byte(s.state["last_confirmed_timestamp"]), &savedConfirmed); err != nil {
		t.Fatalf("unmarshal last_confirmed_timestamp: %v", err)
	}
	if _, ok := savedConfirmed["group1@g.us"]; !ok {
		t.Error("saved confirmed timestamps missing group1@g.us")
	}
}

func TestSaveState_SkipsUnchangedTimestamps(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastTimestamp = ts
	o.lastAgentTimestamp["group1@g.us"] = ts.Add(-2 * time.Minute)
	o.lastConfirmedTimestamp["group1@g.us"] = ts.Add(-5 * time.Minute)

	// First save — all 3 keys should be written.
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() first call error = %v", err)
	}
	if len(s.setStateCalls) != 3 {
		t.Fatalf("first saveState: SetState called %d times, want 3", len(s.setStateCalls))
	}

	// Reset tracking.
	s.setStateCalls = nil

	// Second save with same values — no SetState calls expected.
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() second call error = %v", err)
	}
	if len(s.setStateCalls) != 0 {
		t.Errorf("second saveState: SetState called %d times, want 0 (values unchanged)", len(s.setStateCalls))
	}
}

func TestSaveState_WritesOnlyChangedTimestamp(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastTimestamp = ts
	o.lastAgentTimestamp["group1@g.us"] = ts.Add(-2 * time.Minute)
	o.lastConfirmedTimestamp["group1@g.us"] = ts.Add(-5 * time.Minute)

	// First save writes everything.
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}
	s.setStateCalls = nil

	// Change only lastTimestamp.
	o.lastTimestamp = ts.Add(1 * time.Minute)
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}
	if len(s.setStateCalls) != 1 {
		t.Fatalf("SetState called %d times, want 1 (only last_timestamp changed)", len(s.setStateCalls))
	}
	if s.setStateCalls[0] != "last_timestamp" {
		t.Errorf("SetState key = %q, want %q", s.setStateCalls[0], "last_timestamp")
	}
}

func TestSaveState_WritesOnlyChangedAgentTimestamp(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastTimestamp = ts
	o.lastAgentTimestamp["group1@g.us"] = ts.Add(-2 * time.Minute)
	o.lastConfirmedTimestamp["group1@g.us"] = ts.Add(-5 * time.Minute)

	// First save.
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}
	s.setStateCalls = nil

	// Change only lastAgentTimestamp.
	o.lastAgentTimestamp["group1@g.us"] = ts
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}
	if len(s.setStateCalls) != 1 {
		t.Fatalf("SetState called %d times, want 1 (only last_agent_timestamp changed)", len(s.setStateCalls))
	}
	if s.setStateCalls[0] != "last_agent_timestamp" {
		t.Errorf("SetState key = %q, want %q", s.setStateCalls[0], "last_agent_timestamp")
	}
}

func TestSaveState_InitialSaveWritesAll(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastTimestamp = ts
	o.lastAgentTimestamp["group1@g.us"] = ts.Add(-2 * time.Minute)
	o.lastConfirmedTimestamp["group1@g.us"] = ts.Add(-5 * time.Minute)

	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("saveState() error = %v", err)
	}

	// All 3 SetState calls should be made on initial save.
	if len(s.setStateCalls) != 3 {
		t.Errorf("initial saveState: SetState called %d times, want 3", len(s.setStateCalls))
	}

	// Verify all three keys were written.
	keys := map[string]bool{}
	for _, k := range s.setStateCalls {
		keys[k] = true
	}
	for _, want := range []string{"last_timestamp", "last_agent_timestamp", "last_confirmed_timestamp"} {
		if !keys[want] {
			t.Errorf("initial saveState: missing SetState call for %q", want)
		}
	}
}

// TestFlushConfirmedCursor verifies that flushConfirmedCursor retains the dirty
// flag on saveState failure and clears it on success.
func TestFlushConfirmedCursor_RetainsOnErrorClearsOnSuccess(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	// Seed one group so saveState has actual data to write.
	o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us"}
	ts := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	o.lastConfirmedTimestamp["group1@g.us"] = ts

	// Inject a SetState error so saveState will fail.
	s.setStateErr = errors.New("mysql write error")
	o.confirmedCursorDirty.Store(true)

	// Flush should fail and leave dirty=true.
	if err := o.flushConfirmedCursor(context.Background()); err == nil {
		t.Error("flushConfirmedCursor() error = nil, want non-nil on saveState failure")
	}
	if !o.confirmedCursorDirty.Load() {
		t.Error("confirmedCursorDirty = false after failed flush, want true (retry pending)")
	}

	// Clear the error; next flush should succeed.
	s.setStateErr = nil

	if err := o.flushConfirmedCursor(context.Background()); err != nil {
		t.Errorf("flushConfirmedCursor() error = %v, want nil on saveState success", err)
	}
	if o.confirmedCursorDirty.Load() {
		t.Error("confirmedCursorDirty = true after successful flush, want false")
	}
}

// TestFlushConfirmedCursor_NoopWhenClean verifies that a clean (not-dirty) call
// is a no-op and does not write to the store.
func TestFlushConfirmedCursor_NoopWhenClean(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})
	o.confirmedCursorDirty.Store(false)

	if err := o.flushConfirmedCursor(context.Background()); err != nil {
		t.Errorf("flushConfirmedCursor() error = %v, want nil when not dirty", err)
	}
	if len(s.setStateCalls) != 0 {
		t.Errorf("SetState called %d times on clean flush, want 0", len(s.setStateCalls))
	}
}

// --- MAX_CONCURRENT Tests ---

// mockQueueWithActiveCount extends mockQueue with a configurable ActiveCount return.
type mockQueueWithActiveCount struct {
	mockQueue
	activeCount    int64
	activeCountErr error
}

func (m *mockQueueWithActiveCount) ActiveCount(_ context.Context) (int64, error) {
	return m.activeCount, m.activeCountErr
}

// mockSandboxControllerWithTracking tracks CreateSandbox and StopSandbox calls.
type mockSandboxControllerWithTracking struct {
	createCalled atomic.Bool
	createErr    error
	stopCalled   atomic.Bool
	onCreate     func() // called inside CreateSandbox before the early-return
	hasActive    bool   // returned by HasActiveSandbox; defaults to false
	hasActiveErr error  // returned by HasActiveSandbox; defaults to nil
}

func (m *mockSandboxControllerWithTracking) CreateSandbox(_ context.Context, _ sandbox.SandboxConfig) (*sandbox.SandboxStatus, error) {
	m.createCalled.Store(true)
	if m.onCreate != nil {
		m.onCreate()
	}
	if m.createErr != nil {
		return nil, m.createErr
	}
	return &sandbox.SandboxStatus{Name: "test-sandbox", State: sandbox.StatePending}, nil
}

func (m *mockSandboxControllerWithTracking) StopSandbox(_ context.Context, _ string) error {
	m.stopCalled.Store(true)
	return nil
}

func (m *mockSandboxControllerWithTracking) HasActiveSandbox(_ context.Context, _ string) (bool, error) {
	return m.hasActive, m.hasActiveErr
}
func (m *mockSandboxControllerWithTracking) CleanupOrphans(_ context.Context) error { return nil }
func (m *mockSandboxControllerWithTracking) WatchSandboxes(_ context.Context) (<-chan sandbox.SandboxEvent, error) {
	return make(chan sandbox.SandboxEvent), nil
}

func TestMaxConcurrent_AtLimit_SkipsCreateSandbox(t *testing.T) {
	s := newMockStore()
	mq := &mockQueueWithActiveCount{
		mockQueue:   mockQueue{active: make(map[string]bool)},
		activeCount: 5, // at limit
	}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{}

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, log, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = sb
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	// Register group and add messages.
	o.registeredGroups["group1@g.us"] = store.Group{
		JID: "group1@g.us", Folder: "test-group", IsMain: true,
	}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
	}

	// claimSandboxSlot must be held before entering processGroupMessages, matching
	// the production calling convention (pollMessages always claims first).
	release, ok := o.claimSandboxSlot("group1@g.us")
	if !ok {
		t.Fatal("failed to claim sandbox slot for test group")
	}
	defer release()

	_, err = o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err != nil {
		t.Fatalf("processGroupMessages() error = %v, want nil", err)
	}
	if sb.createCalled.Load() {
		t.Error("CreateSandbox was called, want skipped when at MAX_CONCURRENT")
	}
}

func TestMaxConcurrent_BelowLimit_ProceedsToCreateSandbox(t *testing.T) {
	s := newMockStore()
	mq := &mockQueueWithActiveCount{
		mockQueue:   mockQueue{active: make(map[string]bool)},
		activeCount: 4, // below limit of 5
	}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{}

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, log, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = sb
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	o.registeredGroups["group1@g.us"] = store.Group{
		JID: "group1@g.us", Folder: "test-group", IsMain: true,
	}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
	}

	// claimSandboxSlot must be held before entering processGroupMessages, matching
	// the production calling convention (pollMessages always claims first).
	release, ok := o.claimSandboxSlot("group1@g.us")
	if !ok {
		t.Fatal("failed to claim sandbox slot for test group")
	}
	defer release()

	_, err = o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	// CreateSandbox should be called — the full happy path runs through since.
	if !sb.createCalled.Load() {
		t.Error("CreateSandbox was NOT called, want called when below MAX_CONCURRENT")
	}
	_ = err
}

func TestMaxConcurrent_ActiveCountError_ReturnsError(t *testing.T) {
	s := newMockStore()
	mq := &mockQueueWithActiveCount{
		mockQueue:      mockQueue{active: make(map[string]bool)},
		activeCountErr: fmt.Errorf("queue connection failed"),
	}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, log, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	o.registeredGroups["group1@g.us"] = store.Group{
		JID: "group1@g.us", Folder: "test-group", IsMain: true,
	}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
	}

	_, err = o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err == nil {
		t.Fatal("processGroupMessages() error = nil, want error from ActiveCount failure")
	}
	if !strings.Contains(err.Error(), "check active count") {
		t.Errorf("error = %q, want to contain %q", err.Error(), "check active count")
	}
}

// TestClaimSandboxSlot_LoserReturnsNilFalse verifies that:.
func TestClaimSandboxSlot_LoserReturnsNilFalse(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	o, err := New(cfg, s, q, &mockIPCBroker{}, nil, channel.NewRegistry(), slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	const jid = "group-slot@g.us"

	// First claim wins.
	release1, ok := o.claimSandboxSlot(jid)
	if !ok {
		t.Fatal("first claimSandboxSlot returned ok=false, want true")
	}
	if release1 == nil {
		t.Fatal("first claimSandboxSlot returned nil release, want non-nil")
	}

	// Second claim loses.
	release2, ok := o.claimSandboxSlot(jid)
	if ok {
		t.Error("second claimSandboxSlot returned ok=true, want false")
	}
	if release2 != nil {
		t.Error("second claimSandboxSlot returned non-nil release, want nil")
	}

	// Release the first claim; entry should be deleted.
	release1()

	// Third claim wins again (entry was deleted by release).
	release3, ok := o.claimSandboxSlot(jid)
	if !ok {
		t.Fatal("third claimSandboxSlot returned ok=false after release, want true")
	}
	if release3 == nil {
		t.Fatal("third claimSandboxSlot returned nil release after release, want non-nil")
	}

	// Calling release1 a second time must be a no-op (sync.Once idempotency).
	release1() // must not panic

	release3()
}

// TestMaxConcurrent_InflightSlotsCountedInAdmission verifies that sandboxes
// already in-flight for *other* groups count towards the MAX_CONCURRENT gate.
func TestMaxConcurrent_InflightSlotsCountedInAdmission(t *testing.T) {
	s := newMockStore()
	mq := &mockQueueWithActiveCount{
		mockQueue:   mockQueue{active: make(map[string]bool)},
		activeCount: 1, // one group already active in MySQL
	}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group2@g.us": true}}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{}

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 2},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, log, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = sb
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	// Register the group and queue a pending message.
	o.registeredGroups["group2@g.us"] = store.Group{
		JID: "group2@g.us", Folder: "test-group2", IsMain: true,
	}
	s.messages["group2@g.us"] = []store.Message{
		{ChatJID: "group2@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
	}

	// Pre-populate inflightSandboxes with a *different* JID so others=1.
	o.inflightSandboxes.Store("other@g.us", struct{}{})

	// Claim slot for our group (as production does before calling processGroupMessages).
	releaseSlot, ok := o.claimSandboxSlot("group2@g.us")
	if !ok {
		t.Fatal("failed to claim sandbox slot for test group")
	}
	defer releaseSlot()

	// activeCount(1) + others(1) >= MaxConcurrent(2) → should skip CreateSandbox.
	spawned, err := o.processGroupMessages(context.Background(), "group2@g.us", func() {})
	if err != nil {
		t.Fatalf("processGroupMessages() error = %v, want nil", err)
	}
	if spawned {
		t.Error("processGroupMessages() returned spawned=true, want false (at MAX_CONCURRENT)")
	}
	if sb.createCalled.Load() {
		t.Error("CreateSandbox was called, want skipped when inflight others fill the limit")
	}
}

// --- SendInput / MarkActive failure tests ---

func TestProcessGroupMessages_SendInputFailure_TeardownAndErrors(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	sb := &mockSandboxControllerWithTracking{}
	b := &mockIPCBroker{
		sendInputFn: func(_ context.Context, _, _ string, _ *ipc.IPCMessage) error {
			return fmt.Errorf("NATS publish timeout")
		},
	}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 10, MessageLimit: 500},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()
	o, err := New(cfg, s, q, b, nil, reg, log, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = sb
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	before := time.Now().Add(-time.Second)
	o.registeredGroups["group1@g.us"] = store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: before, Sender: "alice"},
	}
	o.lastAgentTimestamp["group1@g.us"] = before.Add(-time.Second)
	previousCursor := o.lastAgentTimestamp["group1@g.us"]

	_, err = o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err == nil {
		t.Fatal("expected error from SendInput failure, got nil")
	}
	if !strings.Contains(err.Error(), "send initial input") {
		t.Errorf("error = %q, want to contain %q", err.Error(), "send initial input")
	}
	if !sb.createCalled.Load() {
		t.Error("CreateSandbox must be called before SendInput")
	}
	if !sb.stopCalled.Load() {
		t.Error("StopSandbox must be called on SendInput failure")
	}
	if q.active["group1@g.us"] {
		t.Error("group must be marked inactive after SendInput failure")
	}
	if got := o.lastAgentTimestamp["group1@g.us"]; !got.Equal(previousCursor) {
		t.Errorf("cursor = %v, want rolled back to %v", got, previousCursor)
	}
}

func TestProcessGroupMessages_MarkActiveFailure_StopsSandbox(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	sb := &mockSandboxControllerWithTracking{}
	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 10, MessageLimit: 500},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	log := slog.Default()
	reg := channel.NewRegistry()
	o, err := New(cfg, s, q, b, nil, reg, log, nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = sb
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	before := time.Now().Add(-time.Second)
	o.registeredGroups["group1@g.us"] = store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: before, Sender: "alice"},
	}
	o.lastAgentTimestamp["group1@g.us"] = before.Add(-time.Second)
	previousCursor := o.lastAgentTimestamp["group1@g.us"]

	q.markActiveErr = fmt.Errorf("NATS MarkActive failed")

	_, err = o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err == nil {
		t.Fatal("expected MarkActive failure error, got nil")
	}
	if !strings.Contains(err.Error(), "mark active") {
		t.Errorf("error = %q, want to contain %q", err.Error(), "mark active")
	}
	if !sb.stopCalled.Load() {
		t.Error("StopSandbox must be called on MarkActive failure")
	}
	if q.active["group1@g.us"] {
		t.Error("group must not be active after MarkActive failure")
	}
	if got := o.lastAgentTimestamp["group1@g.us"]; !got.Equal(previousCursor) {
		t.Errorf("cursor = %v, want rolled back to %v", got, previousCursor)
	}
}

// --- hasTriggerMessage Tests ---

func TestHasTriggerMessage(t *testing.T) {
	s := newMockStore()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	group := store.Group{
		JID:             "group1@g.us",
		Folder:          "test-group",
		TriggerPattern:  "!bot",
		RequiresTrigger: true,
	}

	tests := []struct {
		name     string
		messages []store.Message
		want     bool
	}{
		{
			name: "trigger present from allowed sender",
			messages: []store.Message{
				{Content: "!bot hello", Sender: "alice", IsFromMe: true},
			},
			want: true,
		},
		{
			name: "trigger absent",
			messages: []store.Message{
				{Content: "hello world", Sender: "alice", IsFromMe: true},
			},
			want: false,
		},
		{
			name: "trigger present but sender not allowed",
			messages: []store.Message{
				{Content: "!bot hello", Sender: "unknown", IsFromMe: false},
			},
			// No allowlist entries → all senders allowed
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := o.hasTriggerMessage(context.Background(), "group1@g.us", group, tt.messages)
			if err != nil {
				t.Fatalf("hasTriggerMessage() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("hasTriggerMessage() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A scheduled task's prompt is stored by the server, not typed by a user, so it
// cannot carry a trigger pattern. It must still start an agent in a
// trigger-gated group; otherwise every scheduled task is silently enqueued and
// never delivered.
func TestHasTriggerMessage_SchedulerPromptTriggers(t *testing.T) {
	s := newMockStore()
	// Deny every user sender: a server-generated prompt must not depend on the
	// allowlist, which exists to gate who may address the bot.
	s.allowlist["group1@g.us"] = []store.SenderAllowlistEntry{
		{ChatJID: "group1@g.us", AllowPattern: "*", Mode: store.ModeDrop},
	}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	group := store.Group{
		JID:             "group1@g.us",
		Folder:          "test-group",
		TriggerPattern:  "!bot",
		RequiresTrigger: true,
	}

	got, err := o.hasTriggerMessage(context.Background(), "group1@g.us", group, []store.Message{
		{Sender: schedulerSender, SenderName: "Scheduled Task", Content: "summarise yesterday", IsFromMe: true},
	})
	if err != nil {
		t.Fatalf("hasTriggerMessage() error = %v", err)
	}

	if !got {
		t.Error("hasTriggerMessage() = false, want true (a scheduled-task prompt must start an agent in a trigger-gated group)")
	}

	// The sender string is caller-controlled (gRPC SendMessage takes it from the
	// request), so a message that only claims to be the scheduler must not
	// bypass the trigger gate.
	got, err = o.hasTriggerMessage(context.Background(), "group1@g.us", group, []store.Message{
		{Sender: schedulerSender, Content: "summarise yesterday"},
	})
	if err != nil {
		t.Fatalf("hasTriggerMessage() error = %v", err)
	}

	if got {
		t.Error("hasTriggerMessage() = true, want false (a forged scheduler sender must not match)")
	}
}

func TestHasTriggerMessage_MainGroup(t *testing.T) {
	// Main groups skip trigger check entirely in the caller (pollMessages/process...
	s := newMockStore()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"main@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	group := store.Group{
		JID:             "main@g.us",
		Folder:          "main-group",
		TriggerPattern:  "!bot",
		RequiresTrigger: true,
		IsMain:          true,
	}

	// Even without trigger, main groups are processed because the caller skips the check.
	// But hasTriggerMessage itself doesn't know about IsMain — it checks the pattern and sender auth.
	got, err := o.hasTriggerMessage(context.Background(), "main@g.us", group, []store.Message{
		{Content: "no trigger here", Sender: "alice", IsFromMe: true},
	})
	if err != nil {
		t.Fatalf("hasTriggerMessage() error = %v", err)
	}
	if got != false {
		t.Error("hasTriggerMessage() = true, want false (trigger not present in content)")
	}
}

// --- onInboundMessage Tests ---

func TestOnInboundMessage_StoresMessage(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	msg := &channel.InboundMessage{
		ID:         "msg-1",
		ChatJID:    "group1@g.us",
		Sender:     "alice",
		SenderName: "Alice",
		Content:    "hello",
		Timestamp:  time.Now(),
	}

	o.onInboundMessage("group1@g.us", msg)

	if !s.storeMessageCalled {
		t.Error("StoreMessage was not called")
	}
	if len(s.messages["group1@g.us"]) != 1 {
		t.Fatalf("expected 1 stored message, got %d", len(s.messages["group1@g.us"]))
	}
	if s.messages["group1@g.us"][0].Content != "hello" {
		t.Errorf("stored message content = %q, want %q", s.messages["group1@g.us"][0].Content, "hello")
	}
}

func TestOnInboundMessage_StoreError(t *testing.T) {
	s := newMockStore()
	s.storeMessageErr = fmt.Errorf("db write failed")
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	msg := &channel.InboundMessage{
		ID:      "msg-1",
		ChatJID: "group1@g.us",
		Content: "hello",
	}

	// Should not panic.
	o.onInboundMessage("group1@g.us", msg)

	if !s.storeMessageCalled {
		t.Error("StoreMessage was not called")
	}
}

func TestOnInboundMessage_RateLimitDrop(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})
	// Allow only 1 message per second.
	o.cfg.Queue.RateLimitTokensPerSec = 1

	msg := &channel.InboundMessage{
		ID:      "msg-1",
		ChatJID: "group1@g.us",
		Sender:  "alice",
		Content: "hello",
	}

	// First message should be stored.
	o.onInboundMessage("group1@g.us", msg)
	if !s.storeMessageCalled {
		t.Fatal("first message should have been stored")
	}

	// Reset and send second message immediately — should be dropped.
	s.storeMessageCalled = false
	msg2 := &channel.InboundMessage{
		ID:      "msg-2",
		ChatJID: "group1@g.us",
		Sender:  "alice",
		Content: "world",
	}
	o.onInboundMessage("group1@g.us", msg2)
	if s.storeMessageCalled {
		t.Error("second message should have been dropped by rate limiter")
	}
}

func TestOnInboundMessage_SizeLimitDrop(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})
	o.cfg.Queue.RateLimitTokensPerSec = 100 // High limit so rate limiter doesn't interfere.
	o.cfg.Queue.MaxMessageSizeBytes = 10

	msg := &channel.InboundMessage{
		ID:      "msg-1",
		ChatJID: "group1@g.us",
		Sender:  "alice",
		Content: "this message is way too long",
	}

	o.onInboundMessage("group1@g.us", msg)
	if s.storeMessageCalled {
		t.Error("oversized message should have been dropped")
	}
}

func TestOnInboundMessage_BothChecksPassed(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})
	o.cfg.Queue.RateLimitTokensPerSec = 100
	o.cfg.Queue.MaxMessageSizeBytes = 1000

	msg := &channel.InboundMessage{
		ID:        "msg-1",
		ChatJID:   "group1@g.us",
		Sender:    "alice",
		Content:   "hello",
		Timestamp: time.Now(),
	}

	o.onInboundMessage("group1@g.us", msg)
	if !s.storeMessageCalled {
		t.Error("message should have been stored when rate and size checks pass")
	}
}

// --- processGroupMessages Tests ---

func TestProcessGroupMessages_UnknownGroup(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	_, err := o.processGroupMessages(context.Background(), "unknown@g.us", func() {})
	if err != nil {
		t.Errorf("processGroupMessages() error = %v, want nil for unknown group", err)
	}
}

func TestProcessGroupMessages_NoMessages(t *testing.T) {
	s := newMockStore()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	o.registeredGroups["group1@g.us"] = store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}

	_, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err != nil {
		t.Errorf("processGroupMessages() error = %v, want nil for no messages", err)
	}
}

func TestProcessGroupMessages_MarshalInitialInputFailure_ReturnsEarly(t *testing.T) {
	s := newMockStore()
	mq := &mockQueueWithActiveCount{
		mockQueue:   mockQueue{active: make(map[string]bool)},
		activeCount: 0,
	}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	o, err := New(cfg, s, mq, b, nil, channel.NewRegistry(), slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = sb
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)
	o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}
	s.messages["group1@g.us"] = []store.Message{{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"}}

	o.marshalInitialInput = func(v any) ([]byte, error) {
		return nil, fmt.Errorf("marshal boom")
	}

	_, err = o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err == nil {
		t.Fatal("processGroupMessages() error = nil, want wrapped marshal error")
	}
	if !strings.Contains(err.Error(), "marshal initial input") {
		t.Fatalf("error = %q, want context %q", err.Error(), "marshal initial input")
	}
	if sb.createCalled.Load() {
		t.Fatal("CreateSandbox was called, want processGroupMessages to return early")
	}
}

// --- handleIPCMessage Tests ---

func TestHandleIPCMessage_MessageType(t *testing.T) {
	s := newMockStore()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	payload, _ := json.Marshal(map[string]string{"text": "hello from agent"})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCMessageText,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	if len(ch.sent) != 1 {
		t.Fatalf("expected 1 sent message, got %d", len(ch.sent))
	}
	if ch.sent[0].text != "hello from agent" {
		t.Errorf("sent text = %q, want %q", ch.sent[0].text, "hello from agent")
	}
}

func TestHandleIPCMessage_SessionUpdate(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	payload, _ := json.Marshal(map[string]string{"sessionId": "new-session-456"})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCSessionUpdate,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	if o.sessions["test-group"] != "new-session-456" {
		t.Errorf("sessions[test-group] = %q, want %q", o.sessions["test-group"], "new-session-456")
	}
	if s.sessions["test-group"] == nil || s.sessions["test-group"].SessionID != "new-session-456" {
		t.Error("session not persisted to store")
	}
}

func TestHandleIPCMessage_MessageUpdatesConfirmedCursor(t *testing.T) {
	s := newMockStore()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	agentCursor := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	confirmedCursor := time.Date(2025, 1, 15, 10, 20, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = agentCursor
	o.lastConfirmedTimestamp["group1@g.us"] = confirmedCursor

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	payload, _ := json.Marshal(map[string]string{"text": "response from agent"})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCMessageText,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	// After a text response, confirmed cursor should match agent cursor.
	confirmed := o.lastConfirmedTimestamp["group1@g.us"]
	if !confirmed.Equal(agentCursor) {
		t.Errorf("lastConfirmedTimestamp = %v, want %v (should match lastAgentTimestamp after response)", confirmed, agentCursor)
	}
	if !o.confirmedCursorDirty.Load() {
		t.Error("expected confirmedCursorDirty to be true after IPC message update")
	}
}

func TestHandleIPCMessage_SessionUpdateDoesNotUpdateConfirmed(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	agentCursor := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	confirmedCursor := time.Date(2025, 1, 15, 10, 20, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = agentCursor
	o.lastConfirmedTimestamp["group1@g.us"] = confirmedCursor

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	payload, _ := json.Marshal(map[string]string{"sessionId": "sess-456"})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCSessionUpdate,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	// Session update should NOT advance confirmed cursor.
	confirmed := o.lastConfirmedTimestamp["group1@g.us"]
	if !confirmed.Equal(confirmedCursor) {
		t.Errorf("lastConfirmedTimestamp = %v, want %v (should not change on session update)", confirmed, confirmedCursor)
	}
}

func TestDeactivate_RollsBackCursorToConfirmed(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	o := newTestOrchestratorWithRouter(s, q, b, []channel.Channel{ch})

	// Simulate: agent cursor advanced past confirmed (message piped but not processed).
	confirmedTs := time.Date(2025, 1, 15, 10, 20, 0, 0, time.UTC)
	sentTs := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = sentTs
	o.lastConfirmedTimestamp["group1@g.us"] = confirmedTs

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// No messages in store — deactivate will roll back the cursor but won't
	// spawn a processGroupMessages goroutine, so assertions are race-free.

	// Call watchGroupOutput with a channel that closes immediately to trigger deactivate.
	ipcCh := make(chan *ipc.IPCMessage)
	close(ipcCh)
	b.subscribeCh = ipcCh

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))

	// Agent cursor should be rolled back to confirmed.
	o.mu.Lock()
	agent := o.lastAgentTimestamp["group1@g.us"]
	o.mu.Unlock()
	if !agent.Equal(confirmedTs) {
		t.Errorf("lastAgentTimestamp after deactivate = %v, want %v (should roll back to confirmed)", agent, confirmedTs)
	}

	// Group should be marked inactive.
	if q.active["group1@g.us"] {
		t.Error("group should be marked inactive after deactivate")
	}

	// State should be persisted.
	if s.state["last_agent_timestamp"] == "" {
		t.Error("state not saved after deactivate")
	}
}

func TestDeactivate_PendingMessagesTriggersReprocessing(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	o := newTestOrchestratorWithRouter(s, q, b, []channel.Channel{ch})

	confirmedTs := time.Date(2025, 1, 15, 10, 20, 0, 0, time.UTC)
	sentTs := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = sentTs
	o.lastConfirmedTimestamp["group1@g.us"] = confirmedTs

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// Add a message between confirmed and sent timestamps.
	s.messages["group1@g.us"] = []store.Message{
		{
			ChatJID:   "group1@g.us",
			Content:   "lost message",
			Timestamp: time.Date(2025, 1, 15, 10, 25, 0, 0, time.UTC),
		},
	}

	// Hook GetMessagesSince to detect when processGroupMessages is called.
	var callCount atomic.Int32
	processStarted := make(chan struct{}, 1)
	processBlock := make(chan struct{})
	s.getMessagesSinceHook = func() {
		n := callCount.Add(1)
		if n <= 1 {
			return // first call is from deactivate's pending check
		}
		// Second call is from processGroupMessages goroutine.
		select {
		case processStarted <- struct{}{}:
		default:
		}
		<-processBlock
	}

	ipcCh := make(chan *ipc.IPCMessage)
	close(ipcCh)
	b.subscribeCh = ipcCh

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))

	// Wait for processGroupMessages goroutine to start (it calls GetMessagesSince).
	<-processStarted

	// Verify cursor was rolled back before re-processing began.
	o.mu.Lock()
	agent := o.lastAgentTimestamp["group1@g.us"]
	o.mu.Unlock()
	if !agent.Equal(confirmedTs) {
		t.Errorf("lastAgentTimestamp = %v, want %v (should roll back before re-processing)", agent, confirmedTs)
	}

	// Clear messages so the unblocked goroutine finds nothing and returns
	// without reaching CreateSandbox (which would panic on nil controller).
	s.messages["group1@g.us"] = nil

	// Unblock the goroutine so it can finish cleanly.
	close(processBlock)

	// Join the recovery goroutine: wait until its in-flight slot is released.
	waitSlotReleased(t, o, "group1@g.us", 2*time.Second)
}

// TestDeactivate_PendingCheckFailedTriggersReprocessing verifies that when.
func TestDeactivate_PendingCheckFailedTriggersReprocessing(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	o := newTestOrchestratorWithRouter(s, q, b, []channel.Channel{ch})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// First GetMessagesSince call (from deactivate's pending check) returns an error,.
	var callCount atomic.Int32
	processStarted := make(chan struct{}, 1)
	processBlock := make(chan struct{})
	s.getMessagesSinceErr = errors.New("store unavailable")
	s.getMessagesSinceHook = func() {
		if callCount.Add(1) < 2 {
			return // first call: leave error set so deactivate sees it
		}
		s.getMessagesSinceErr = nil
		select {
		case processStarted <- struct{}{}:
		default:
		}
		<-processBlock
	}

	ipcCh := make(chan *ipc.IPCMessage)
	close(ipcCh)
	b.subscribeCh = ipcCh

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))

	// processGroupMessages must have been triggered even though the pending check failed.
	select {
	case <-processStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("processGroupMessages was not triggered after pendingCheckFailed")
	}

	// Clear messages and unblock the goroutine so it finishes cleanly.
	s.messages["group1@g.us"] = nil
	close(processBlock)
}

func TestDeactivate_NoRollbackWhenCursorsMatch(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	o := newTestOrchestratorWithRouter(s, q, b, []channel.Channel{ch})

	// Both cursors match — no rollback needed.
	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = ts
	o.lastConfirmedTimestamp["group1@g.us"] = ts

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	ipcCh := make(chan *ipc.IPCMessage)
	close(ipcCh)
	b.subscribeCh = ipcCh

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))

	// Cursor should remain unchanged.
	agent := o.lastAgentTimestamp["group1@g.us"]
	if !agent.Equal(ts) {
		t.Errorf("lastAgentTimestamp = %v, want %v (should not change when cursors match)", agent, ts)
	}
}

func TestHandleIPCMessage_MalformedJSON(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	msg := &ipc.IPCMessage{
		Type:    ipc.IPCMessageText,
		Payload: json.RawMessage(`{invalid json`),
	}

	// Should not panic.
	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)
}

// --- Startup Timeout Tests ---

// mockSandboxController implements sandboxController for testing.
type mockSandboxController struct {
	hasActive            bool
	hasErr               error
	cleanupOrphansCalled atomic.Int32
}

func (m *mockSandboxController) CreateSandbox(_ context.Context, _ sandbox.SandboxConfig) (*sandbox.SandboxStatus, error) {
	return &sandbox.SandboxStatus{Name: "test-sandbox", State: sandbox.StatePending}, nil
}
func (m *mockSandboxController) StopSandbox(_ context.Context, _ string) error { return nil }
func (m *mockSandboxController) HasActiveSandbox(_ context.Context, _ string) (bool, error) {
	return m.hasActive, m.hasErr
}

func (m *mockSandboxController) CleanupOrphans(_ context.Context) error {
	m.cleanupOrphansCalled.Add(1)
	return nil
}

func (m *mockSandboxController) WatchSandboxes(_ context.Context) (<-chan sandbox.SandboxEvent, error) {
	ch := make(chan sandbox.SandboxEvent)
	// Return an open channel that never sends — tests don't exercise the watcher loop.
	return ch, nil
}

// newTestOrchestratorWithSandbox creates an orchestrator that includes a sandbox controller.
func newTestOrchestratorWithSandbox(s *mockStore, q *mockQueue, b *mockIPCBroker, sb sandboxController, startupTimeout time.Duration) *Orchestrator {
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
		K8s:       config.K8sConfig{SandboxStartupTimeout: startupTimeout},
	}
	log := slog.Default()
	reg := channel.NewRegistry()

	o, err := New(cfg, s, q, b, nil, reg, log, nil)
	if err != nil {
		panic("newTestOrchestratorWithSandbox: " + err.Error())
	}
	// Inject the mock sandbox directly via the interface field.
	o.sandbox = sb
	return o
}

func TestWatchGroupOutput_StartupTimeoutDeactivatesGroupWhenPodNeverStarts(t *testing.T) {
	// Simulates: SandboxClaim created, operator never creates a pod.

	s := newMockStore()
	q := newMockQueue()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}

	// Startup timeout short enough for a fast test.
	const startupTimeout = 50 * time.Millisecond

	// Sandbox always reports HasActiveSandbox = true (stuck in StatePending).
	sb := &mockSandboxController{hasActive: true}

	o := newTestOrchestratorWithSandbox(s, q, b, sb, startupTimeout)
	_ = ch // used to build router if needed

	// Advance agent cursor past confirmed so we can verify rollback.
	confirmedTs := time.Date(2025, 1, 15, 10, 20, 0, 0, time.UTC)
	sentTs := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = sentTs
	o.lastConfirmedTimestamp["group1@g.us"] = confirmedTs

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// IPC channel that never delivers any messages (simulates pod never connecting).
	ipcCh := make(chan *ipc.IPCMessage)
	b.subscribeCh = ipcCh

	// watchGroupOutput should block until the startup timeout fires, then deactivate.
	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))

	// Group should be deactivated.
	if q.active["group1@g.us"] {
		t.Error("group should be marked inactive after startup timeout")
	}

	// Agent cursor should be rolled back to the confirmed position.
	o.mu.Lock()
	agent := o.lastAgentTimestamp["group1@g.us"]
	o.mu.Unlock()
	if !agent.Equal(confirmedTs) {
		t.Errorf("lastAgentTimestamp after startup timeout = %v, want %v (should roll back to confirmed)", agent, confirmedTs)
	}
}

func TestWatchGroupOutput_StartupTimeoutNotFiredWhenAgentConnects(t *testing.T) {
	// Simulates: SandboxClaim created, operator creates a pod, agent connects via IPC.
	// The startup deadline should NOT deactivate the group when the agent has connected.

	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}

	const startupTimeout = 100 * time.Millisecond

	sb := &mockSandboxController{hasActive: true}
	o := newTestOrchestratorWithSandbox(s, q, b, sb, startupTimeout)

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = ts
	o.lastConfirmedTimestamp["group1@g.us"] = ts

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// IPC channel that delivers a shutdown message immediately, then closes.
	ipcCh := make(chan *ipc.IPCMessage, 1)
	shutdownPayload, _ := json.Marshal(map[string]string{})
	ipcCh <- &ipc.IPCMessage{Type: ipc.IPCShutdown, Payload: shutdownPayload}
	close(ipcCh)
	b.subscribeCh = ipcCh

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))

	// Group should be deactivated by normal agent shutdown, not by startup timeout.
	// The cursor should NOT be rolled back because confirmedTs == agentTs.
	agent := o.lastAgentTimestamp["group1@g.us"]
	if !agent.Equal(ts) {
		t.Errorf("lastAgentTimestamp = %v, want %v (should not roll back when cursors match)", agent, ts)
	}
}

func TestHandleIPCMessage_TaskUpdateGroupMismatch(t *testing.T) {
	ms := newMockStore()
	o := &Orchestrator{
		store: ms,
		log:   slog.Default(),
	}

	group := store.Group{
		JID:    "group1@g.us",
		Name:   "test-group",
		Folder: "group-a",
	}

	// Agent sends a task_update with a different group folder.
	task := store.ScheduledTask{
		ID:          "task-1",
		GroupFolder: "group-b", // mismatch with group.Folder="group-a"
	}
	payload, _ := json.Marshal(task)
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCTaskUpdate,
		Payload: payload,
	}

	_ = o.handleIPCMessage(context.Background(), "chat@g.us", group, msg)

	if ms.updateTaskCalled {
		t.Error("UpdateTask should NOT be called when group folder mismatches")
	}
}

func TestHandleIPCMessage_TaskUpdateGroupMatch(t *testing.T) {
	ms := newMockStore()
	o := &Orchestrator{
		store: ms,
		log:   slog.Default(),
	}

	group := store.Group{
		JID:    "group1@g.us",
		Name:   "test-group",
		Folder: "group-a",
	}

	// Agent sends a task_update with the correct group folder.
	task := store.ScheduledTask{
		ID:            "task-1",
		GroupFolder:   "group-a", // matches group.Folder
		ScheduleType:  "cron",
		ScheduleValue: "* * * * *",
	}
	payload, _ := json.Marshal(task)
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCTaskUpdate,
		Payload: payload,
	}

	result := o.handleIPCMessage(context.Background(), "chat@g.us", group, msg)

	if result {
		t.Error("handleIPCMessage should return false for task_update (not shutdown)")
	}
	if !ms.updateTaskCalled {
		t.Error("UpdateTask should be called when group folder matches")
	}
}

func TestHandleIPCMessage_TaskUpdateValidation(t *testing.T) {
	ms := newMockStore()
	o := &Orchestrator{
		store: ms,
		log:   slog.Default(),
	}

	group := store.Group{
		JID:    "group1@g.us",
		Name:   "test-group",
		Folder: "group-a",
	}

	// Agent sends a task_update with invalid schedule type - should be rejected
	task := store.ScheduledTask{
		ID:            "task-1",
		GroupFolder:   "group-a",
		ScheduleType:  "invalid-schedule-type", // Invalid schedule type
		ScheduleValue: "some-value",
	}
	payload, _ := json.Marshal(task)
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCTaskUpdate,
		Payload: payload,
	}

	result := o.handleIPCMessage(context.Background(), "chat@g.us", group, msg)

	// Should return false because task validation should fail
	if result {
		t.Error("handleIPCMessage should return false for invalid schedule type")
	}
	// Should NOT call UpdateTask because validation should fail
	if ms.updateTaskCalled {
		t.Error("UpdateTask should NOT be called when task validation fails")
	}
}

func TestHandleIPCMessage_TaskDeleteScopedToGroup(t *testing.T) {
	ms := newMockStore()
	ms.tasks["task-1"] = &store.ScheduledTask{ID: "task-1", GroupFolder: "group-a"}
	o := &Orchestrator{
		store: ms,
		log:   slog.Default(),
	}

	group := store.Group{
		JID:    "group1@g.us",
		Name:   "test-group",
		Folder: "group-a",
	}

	payload, _ := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: "task-1"})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCTaskDelete,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "chat@g.us", group, msg)

	// DeleteTask should have been called with the group's folder for scoping.
	if ms.deleteTaskCalledWith[1] != "group-a" {
		t.Errorf("DeleteTask groupFolder = %q, want %q", ms.deleteTaskCalledWith[1], "group-a")
	}
}

func TestHandleIPCMessage_TaskCreate_InvalidPayload(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	// Invalid: ScheduleType="cron" with bad ScheduleValue
	payload := json.RawMessage(`{"ID":"task-1","ScheduleType":"cron","ScheduleValue":"not-valid","Prompt":"test"}`)
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCTaskCreate,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	// CreateTask should NOT have been called — task map should be empty
	if len(s.tasks) != 0 {
		t.Fatalf("expected 0 tasks in store, got %d — validation should have rejected the task", len(s.tasks))
	}
}

func TestHandleIPCMessage_TaskCreate_ValidPayload(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	payload := json.RawMessage(`{"ID":"task-1","ScheduleType":"cron","ScheduleValue":"* * * * *","Prompt":"test"}`)
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCTaskCreate,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	if len(s.tasks) != 1 {
		t.Fatalf("expected 1 task in store, got %d", len(s.tasks))
	}
	task := s.tasks["task-1"]
	if task == nil {
		t.Fatal("expected task-1 in store")
	}
	if task.GroupFolder != "test-group" {
		t.Fatalf("GroupFolder = %q, want %q", task.GroupFolder, "test-group")
	}
}

// --- BUG-01: Bot reply storage tests ---

func TestHandleIPCMessage_TextStoresBotReply(t *testing.T) {
	s := newMockStore()
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, newMockQueue(), &mockIPCBroker{}, []channel.Channel{ch})

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	payload, _ := json.Marshal(map[string]string{"text": "hello from agent"})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCMessageText,
		Payload: payload,
	}

	o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	// The bot reply should be stored in the message store.
	msgs := s.messages["group1@g.us"]
	if len(msgs) != 1 {
		t.Fatalf("expected 1 stored message, got %d", len(msgs))
	}
	botMsg := msgs[0]
	if !botMsg.IsBotMessage {
		t.Error("stored message IsBotMessage = false, want true")
	}
	if botMsg.Content != "hello from agent" {
		t.Errorf("stored message Content = %q, want %q", botMsg.Content, "hello from agent")
	}
	if botMsg.ChatJID != "group1@g.us" {
		t.Errorf("stored message ChatJID = %q, want %q", botMsg.ChatJID, "group1@g.us")
	}
	if botMsg.ID == "" {
		t.Error("stored message ID is empty, want non-empty UUID")
	}
}

// --- REL-02: refreshGroups full-rebuild tests ---

func TestRefreshGroups_RemovesDeletedGroup(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	groupA := store.Group{JID: "jid-a", Name: "Group A", Folder: "group-a"}
	groupB := store.Group{JID: "jid-b", Name: "Group B", Folder: "group-b"}
	o.registeredGroups["jid-a"] = groupA
	o.registeredGroups["jid-b"] = groupB

	// ListGroups returns only group A — group B was deleted.
	s.groups = []store.Group{groupA}

	o.refreshGroups(context.Background())

	if len(o.registeredGroups) != 1 {
		t.Fatalf("registeredGroups has %d entries, want 1", len(o.registeredGroups))
	}
	if _, ok := o.registeredGroups["jid-a"]; !ok {
		t.Error("registeredGroups missing jid-a")
	}
	if _, ok := o.registeredGroups["jid-b"]; ok {
		t.Error("registeredGroups still contains jid-b after deletion")
	}
}

func TestRefreshGroups_AddsNewGroup(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	groupA := store.Group{JID: "jid-a", Name: "Group A", Folder: "group-a"}
	groupB := store.Group{JID: "jid-b", Name: "Group B", Folder: "group-b"}
	o.registeredGroups["jid-a"] = groupA

	// ListGroups returns both groups.
	s.groups = []store.Group{groupA, groupB}

	o.refreshGroups(context.Background())

	if len(o.registeredGroups) != 2 {
		t.Fatalf("registeredGroups has %d entries, want 2", len(o.registeredGroups))
	}
	if _, ok := o.registeredGroups["jid-a"]; !ok {
		t.Error("registeredGroups missing jid-a")
	}
	if _, ok := o.registeredGroups["jid-b"]; !ok {
		t.Error("registeredGroups missing jid-b")
	}
}

// --- REL-03: Nil sandbox guard test ---

func TestWatchGroupOutput_NilSandboxNoPanic(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	o := newTestOrchestratorWithRouter(s, q, b, []channel.Channel{ch})

	// Ensure sandbox is nil (default from newTestOrchestrator).
	o.sandbox = nil

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true
	o.lastAgentTimestamp["group1@g.us"] = time.Now()
	o.lastConfirmedTimestamp["group1@g.us"] = time.Now()

	// Create IPC channel that delivers a shutdown message after a brief delay.
	// This forces the liveness ticker to fire at least once before shutdown.
	ipcCh := make(chan *ipc.IPCMessage, 1)
	b.subscribeCh = ipcCh

	// Use a very short startup timeout so the test doesn't hang.
	o.cfg.K8s.SandboxStartupTimeout = 200 * time.Millisecond

	// Set liveness ticker to fire quickly. Since we can't override the liveness.
	go func() {
		// Wait enough for at least one liveness tick (10s default is too long).
		// Instead, send a shutdown message quickly.
		time.Sleep(50 * time.Millisecond)
		ipcCh <- &ipc.IPCMessage{Type: ipc.IPCShutdown, Payload: json.RawMessage(`{}`)}
		close(ipcCh)
	}()

	// This must not panic even though o.sandbox is nil.
	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", ipcCh, make(chan error))
}

// --- BUG-03: DeleteStreams on shutdown test ---

func TestHandleIPCMessage_ShutdownDeletesStreams(t *testing.T) {
	s := newMockStore()
	b := &mockIPCBroker{}
	o := newTestOrchestrator(s, newMockQueue(), b)

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
	}

	shutdownPayload, _ := json.Marshal(map[string]string{})
	msg := &ipc.IPCMessage{
		Type:    ipc.IPCShutdown,
		Payload: shutdownPayload,
	}

	result := o.handleIPCMessage(context.Background(), "group1@g.us", group, msg)

	if !result {
		t.Error("handleIPCMessage should return true for shutdown")
	}
	if b.deleteStreamsCalled != 1 {
		t.Errorf("DeleteStreams called %d times, want 1", b.deleteStreamsCalled)
	}
	if b.deleteStreamsGroup != "test-group" {
		t.Errorf("DeleteStreams group = %q, want %q", b.deleteStreamsGroup, "test-group")
	}
}

// --- CleanupOrphans Startup Tests ---

func TestStart_CleanupOrphansOnStartup(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}
	sb := &mockSandboxController{hasActive: false}

	// Register a mock channel factory so ConnectAll succeeds.
	reg := channel.NewRegistry()
	reg.Register("mock", func(_ channel.ChannelConfig) (channel.Channel, error) {
		return &mockChannel{name: "mock", connected: true, ownsJIDs: map[string]bool{}}, nil
	})

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}

	o, err := New(cfg, s, q, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Inject mock sandbox controller directly.
	o.sandbox = sb

	// Cancel context after a short delay so Start() returns.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_ = o.Start(ctx)

	if sb.cleanupOrphansCalled.Load() < 1 {
		t.Fatal("expected CleanupOrphans to be called at startup, but it was not")
	}
}

func TestStart_CleanupOrphansSkippedWhenNilSandbox(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}

	// Register a mock channel factory so ConnectAll succeeds.
	reg := channel.NewRegistry()
	reg.Register("mock", func(_ channel.ChannelConfig) (channel.Channel, error) {
		return &mockChannel{name: "mock", connected: true, ownsJIDs: map[string]bool{}}, nil
	})

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}

	o, err := New(cfg, s, q, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// sandbox is nil — should not panic.

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Should not panic.
	_ = o.Start(ctx)
}

// --- reconcileActiveSet Tests ---

// mockSandboxWithHasActive allows controlling HasActiveSandbox per group folder.
type mockSandboxWithHasActive struct {
	mockSandboxControllerWithTracking
	hasActive map[string]bool // folder -> whether a sandbox is running
}

func (m *mockSandboxWithHasActive) HasActiveSandbox(_ context.Context, groupFolder string) (bool, error) {
	return m.hasActive[groupFolder], nil
}

func TestReconcileActiveSet_RemovesStaleJIDs(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	// Pre-populate the active set with stale JIDs.
	_ = mq.MarkActive(ctx, "tui:stale-1")
	_ = mq.MarkActive(ctx, "tui:stale-2")
	_ = mq.MarkActive(ctx, "tui:live-1")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	sb := &mockSandboxWithHasActive{
		hasActive: map[string]bool{
			"live-folder": true, // tui:live-1 has a running sandbox
			// stale-1 and stale-2 have no running sandboxes
		},
	}
	o.sandbox = sb

	// Register only the groups that are in the active set (stale ones will be
	// unregistered, which should also cause removal).
	o.registeredGroups["tui:stale-1"] = store.Group{JID: "tui:stale-1", Folder: "stale-1-folder"}
	o.registeredGroups["tui:stale-2"] = store.Group{JID: "tui:stale-2", Folder: "stale-2-folder"}
	o.registeredGroups["tui:live-1"] = store.Group{JID: "tui:live-1", Folder: "live-folder"}

	o.reconcileActiveSet(ctx)

	active1, _ := mq.IsActive(ctx, "tui:stale-1")
	if active1 {
		t.Error("tui:stale-1 should have been removed from active set")
	}
	active2, _ := mq.IsActive(ctx, "tui:stale-2")
	if active2 {
		t.Error("tui:stale-2 should have been removed from active set")
	}
	liveActive, _ := mq.IsActive(ctx, "tui:live-1")
	if !liveActive {
		t.Error("tui:live-1 should remain in active set (has running sandbox)")
	}
}

func TestReconcileActiveSet_RemovesUnregisteredJIDs(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:deleted-group")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = &mockSandboxControllerWithTracking{}
	// registeredGroups is empty — tui:deleted-group is not registered.

	o.reconcileActiveSet(ctx)

	active, _ := mq.IsActive(ctx, "tui:deleted-group")
	if active {
		t.Error("tui:deleted-group should have been removed from active set (unregistered)")
	}
}

func TestReconcileActiveSet_EmptySet_NoOp(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	o.sandbox = &mockSandboxControllerWithTracking{}

	// Should not panic and should not call MarkInactive for any JID.
	o.reconcileActiveSet(ctx)

	count, _ := mq.ActiveCount(ctx)
	if count != 0 {
		t.Errorf("ActiveCount = %d, want 0", count)
	}
}

// --- handleSandboxEvent Tests ---

func TestHandleSandboxEvent_CompletedSandbox_MarksGroupInactive(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:test-1")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.registeredGroups["tui:test-1"] = store.Group{
		JID: "tui:test-1", Folder: "test-1-folder",
	}

	event := sandbox.SandboxEvent{
		Type: "updated",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-test-1-abc123",
			Group: "test-1-folder",
			State: sandbox.StateCompleted,
		},
	}

	o.handleSandboxEvent(ctx, event)

	active, _ := mq.IsActive(ctx, "tui:test-1")
	if active {
		t.Error("tui:test-1 should be inactive after sandbox completed event")
	}
}

func TestHandleSandboxEvent_DeletedSandbox_MarksGroupInactive(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:test-2")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.registeredGroups["tui:test-2"] = store.Group{
		JID: "tui:test-2", Folder: "test-2-folder",
	}

	event := sandbox.SandboxEvent{
		Type: "deleted",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-test-2-def456",
			Group: "test-2-folder",
			State: sandbox.StateRunning,
		},
	}

	o.handleSandboxEvent(ctx, event)

	active, _ := mq.IsActive(ctx, "tui:test-2")
	if active {
		t.Error("tui:test-2 should be inactive after sandbox deleted event")
	}
}

func TestHandleSandboxEvent_RunningUpdate_NoChange(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:test-3")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.registeredGroups["tui:test-3"] = store.Group{
		JID: "tui:test-3", Folder: "test-3-folder",
	}

	event := sandbox.SandboxEvent{
		Type: "updated",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-test-3-ghi789",
			Group: "test-3-folder",
			State: sandbox.StateRunning,
		},
	}

	o.handleSandboxEvent(ctx, event)

	active, _ := mq.IsActive(ctx, "tui:test-3")
	if !active {
		t.Error("tui:test-3 should remain active after a running update event")
	}
}

func TestHandleSandboxEvent_UnknownFolder_NoOp(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	// No groups registered.

	event := sandbox.SandboxEvent{
		Type: "deleted",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-ghost-abc",
			Group: "ghost-folder",
			State: sandbox.StateCompleted,
		},
	}

	// Should not panic.
	o.handleSandboxEvent(ctx, event)

	count, _ := mq.ActiveCount(ctx)
	if count != 0 {
		t.Errorf("ActiveCount = %d, want 0 (no group registered)", count)
	}
}

func TestHandleSandboxEvent_StaleSandboxDeletion_PreservesActiveState(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:test-stale")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.registeredGroups["tui:test-stale"] = store.Group{
		JID: "tui:test-stale", Folder: "stale-folder",
	}
	// Simulate: a new sandbox is the current one.
	o.activeSandboxes["tui:test-stale"] = "kraclaw-agent-stale-new-xyz"

	// An OLD sandbox for the same folder is deleted (orphan cleanup).
	event := sandbox.SandboxEvent{
		Type: "deleted",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-stale-old-abc",
			Group: "stale-folder",
			State: sandbox.StateCompleted,
		},
	}

	o.handleSandboxEvent(ctx, event)

	// Group should STILL be active because the deleted sandbox is not the current one.
	active, _ := mq.IsActive(ctx, "tui:test-stale")
	if !active {
		t.Error("tui:test-stale should remain active — deleted sandbox was stale, not the current one")
	}
}

func TestHandleSandboxEvent_CurrentSandboxDeletion_MarksInactive(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:test-current")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.registeredGroups["tui:test-current"] = store.Group{
		JID: "tui:test-current", Folder: "current-folder",
	}
	o.activeSandboxes["tui:test-current"] = "kraclaw-agent-current-abc"

	// The CURRENT sandbox is deleted.
	event := sandbox.SandboxEvent{
		Type: "deleted",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-current-abc",
			Group: "current-folder",
			State: sandbox.StateCompleted,
		},
	}

	o.handleSandboxEvent(ctx, event)

	active, _ := mq.IsActive(ctx, "tui:test-current")
	if active {
		t.Error("tui:test-current should be inactive — the current sandbox was deleted")
	}
}

// TestWatchGroupOutput_ReconnectSuccess exercises the happy path of the.
func TestWatchGroupOutput_ReconnectSuccess(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}

	// channel1 delivers one session_update message and then closes, simulating.
	channel1 := make(chan *ipc.IPCMessage, 1)
	channel2 := make(chan *ipc.IPCMessage, 1)

	var subCalls int
	b.subscribeOutputFn = func(_ context.Context, _ string) (<-chan *ipc.IPCMessage, <-chan error, error) {
		subCalls++
		return channel2, make(chan error), nil
	}

	o := newTestOrchestrator(s, q, b)

	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)
	o.lastAgentTimestamp["group1@g.us"] = ts
	o.lastConfirmedTimestamp["group1@g.us"] = ts

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// First message on channel1: a benign session_update that handleIPCMessage
	// can process without a router.
	sessionPayload, _ := json.Marshal(map[string]string{"sessionId": "sess-from-ch1"})
	channel1 <- &ipc.IPCMessage{Type: ipc.IPCSessionUpdate, Payload: sessionPayload}
	close(channel1)

	// Second message on channel2 after reconnect: a session_update that
	// proves channel2 is being consumed, followed by a shutdown to exit.
	go func() {
		sessionPayload2, _ := json.Marshal(map[string]string{"sessionId": "sess-from-ch2"})
		channel2 <- &ipc.IPCMessage{Type: ipc.IPCSessionUpdate, Payload: sessionPayload2}
		// Small delay so the session_update is processed before shutdown.
		time.Sleep(20 * time.Millisecond)
		shutdownPayload, _ := json.Marshal(map[string]string{})
		channel2 <- &ipc.IPCMessage{Type: ipc.IPCShutdown, Payload: shutdownPayload}
		close(channel2)
	}()

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", channel1, make(chan error))

	// SubscribeOutput must have been called exactly once — the reconnect call.
	if subCalls != 1 {
		t.Errorf("SubscribeOutput reconnect calls = %d, want 1", subCalls)
	}

	// Both session_update messages must have been processed: the latest write.
	got := o.sessions["test-group"]
	if got != "sess-from-ch2" {
		t.Errorf("session after reconnect = %q, want %q (channel2 message was not processed)", got, "sess-from-ch2")
	}

	// Ensure the session from channel1 was also processed (i.e. the earlier.
}

// TestWatchGroupOutput_ReconnectExhaustedLogsLastError verifies that when all
// reconnect attempts fail, watchGroupOutput deactivates the group.
func TestWatchGroupOutput_ReconnectExhaustedLogsLastError(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}

	// Every SubscribeOutput call returns an error, simulating a persistently
	// broken IPC connection during the reconnect phase.
	reconnectErr := errors.New("ipc: connection refused")
	b.subscribeOutputFn = func(_ context.Context, _ string) (<-chan *ipc.IPCMessage, <-chan error, error) {
		return nil, nil, reconnectErr
	}

	o := newTestOrchestrator(s, q, b)

	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true
	o.activeSandboxes["group1@g.us"] = "kraclaw-agent-test-abc"

	// channel1 closes immediately, triggering the reconnect loop.
	channel1 := make(chan *ipc.IPCMessage)
	close(channel1)

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", channel1, make(chan error))

	// After all reconnect delays are exhausted, the group must be deactivated.
	if q.active["group1@g.us"] {
		t.Error("group still active after reconnect exhaustion; expected MarkInactive to be called")
	}
	if _, exists := o.activeSandboxes["group1@g.us"]; exists {
		t.Error("activeSandboxes entry still present after reconnect exhaustion; expected it to be removed")
	}
	// SubscribeOutput must be called exactly once per reconnect delay — no more, no less.
	wantCalls := len(o.ipcReconnectDelays)
	if b.subscribeCount != wantCalls {
		t.Errorf("SubscribeOutput called %d times, want %d (one per reconnect delay)", b.subscribeCount, wantCalls)
	}
}

// mockQueueRecording wraps mockQueue and records Enqueue calls for assertion.
type mockQueueRecording struct {
	*mockQueue
	mu          sync.Mutex
	enqueued    []string // groupJIDs passed to Enqueue
	enqueueErr  error
	dequeueOnce *queue.QueueMessage // if non-nil, returned once then cleared
	dequeueErr  error               // if non-nil, Dequeue returns this error
}

func (m *mockQueueRecording) Enqueue(_ context.Context, groupJID string, _ *queue.QueueMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enqueued = append(m.enqueued, groupJID)
	return m.enqueueErr
}

func (m *mockQueueRecording) Dequeue(_ context.Context, _ string) (*queue.QueueMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dequeueErr != nil {
		return nil, m.dequeueErr
	}
	if m.dequeueOnce != nil {
		msg := m.dequeueOnce
		m.dequeueOnce = nil
		return msg, nil
	}
	return nil, nil
}

func (m *mockQueueRecording) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.enqueued)
}

// TestRecoverPendingMessages covers the startup recovery path that checks each.
func TestRecoverPendingMessages(t *testing.T) {
	ts := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)

	tests := []struct {
		name         string
		setupStore   func(s *mockStore)
		enqueueErr   error
		wantEnqueues int
	}{
		{
			name: "no pending messages",
			setupStore: func(s *mockStore) {
				// No messages in store for the group.
			},
			wantEnqueues: 0,
		},
		{
			name: "pending messages exist",
			setupStore: func(s *mockStore) {
				s.messages["group1@g.us"] = []store.Message{
					{ChatJID: "group1@g.us", Content: "pending", Timestamp: ts.Add(1 * time.Minute)},
				}
			},
			wantEnqueues: 1,
		},
		{
			name: "GetMessagesSince error is logged and does not abort loop",
			setupStore: func(s *mockStore) {
				// Force GetMessagesSince to return an error for every group.
				s.getMessagesSinceErr = errors.New("store boom")
			},
			wantEnqueues: 0,
		},
		{
			name: "Enqueue error is logged",
			setupStore: func(s *mockStore) {
				s.messages["group1@g.us"] = []store.Message{
					{ChatJID: "group1@g.us", Content: "pending", Timestamp: ts.Add(1 * time.Minute)},
				}
			},
			enqueueErr:   errors.New("enqueue failed"),
			wantEnqueues: 1, // Enqueue was called; error is logged, not propagated.
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			tc.setupStore(s)

			q := &mockQueueRecording{mockQueue: newMockQueue(), enqueueErr: tc.enqueueErr}
			o := newTestOrchestrator(s, q.mockQueue, &mockIPCBroker{})
			// Replace queue with the recording wrapper.
			o.queue = q

			o.registeredGroups["group1@g.us"] = store.Group{
				JID:    "group1@g.us",
				Folder: "test-group",
				Name:   "Test Group",
			}
			o.lastAgentTimestamp["group1@g.us"] = ts

			o.recoverPendingMessages(context.Background())

			if got := q.count(); got != tc.wantEnqueues {
				t.Errorf("Enqueue call count = %d, want %d", got, tc.wantEnqueues)
			}
		})
	}
}

func TestHandleSandboxEvent_UntrackedSandbox_StillMarksInactive(t *testing.T) {
	s := newMockStore()
	mq := newMockQueue()
	ctx := context.Background()

	_ = mq.MarkActive(ctx, "tui:test-untracked")

	b := &mockIPCBroker{}
	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 5},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}
	reg := channel.NewRegistry()
	o, err := New(cfg, s, mq, b, nil, reg, slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.registeredGroups["tui:test-untracked"] = store.Group{
		JID: "tui:test-untracked", Folder: "untracked-folder",
	}
	// No activeSandboxes entry — simulates server restart.

	event := sandbox.SandboxEvent{
		Type: "deleted",
		Status: sandbox.SandboxStatus{
			Name:  "kraclaw-agent-untracked-xyz",
			Group: "untracked-folder",
			State: sandbox.StateCompleted,
		},
	}

	o.handleSandboxEvent(ctx, event)

	active, _ := mq.IsActive(ctx, "tui:test-untracked")
	if active {
		t.Error("tui:test-untracked should be inactive — untracked sandbox means safety-net should fire")
	}
}

func TestWatchGroupOutput_ReconnectUsesGroupFolder(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	b := &mockIPCBroker{}
	o := newTestOrchestrator(s, q, b)

	// JID and Folder are deliberately different — this is the normal production case
	// where Folder is a sanitized filesystem path, not the raw group JID.
	group := store.Group{
		JID:    "group1@g.us",
		Folder: "test-group-folder",
		IsMain: true,
	}
	o.registeredGroups["group1@g.us"] = group
	q.active["group1@g.us"] = true

	// Capture the group argument passed to SubscribeOutput on reconnect.
	var reconnectGroup string
	b.subscribeOutputFn = func(ctx context.Context, grp string) (<-chan *ipc.IPCMessage, <-chan error, error) {
		reconnectGroup = grp
		// Return a channel with an agent shutdown message so watchGroupOutput terminates cleanly.
		ch := make(chan *ipc.IPCMessage, 1)
		ch <- &ipc.IPCMessage{Type: ipc.IPCShutdown}
		return ch, make(chan error), nil
	}

	// A closed initial channel triggers the reconnect path immediately.
	initialCh := make(chan *ipc.IPCMessage)
	close(initialCh)

	o.watchGroupOutput(context.Background(), context.Background(), "group1@g.us", initialCh, make(chan error))

	if reconnectGroup != group.Folder {
		t.Errorf("SubscribeOutput reconnect arg = %q, want group.Folder %q (was chatJID %q before fix)", reconnectGroup, group.Folder, group.JID)
	}
}

// --- executeScheduledTask tests ---

func TestExecuteScheduledTask_StoresPromptThenEnqueues(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	o := newTestOrchestrator(s, q, &mockIPCBroker{})

	task := store.ScheduledTask{
		ID:      "task-abc",
		ChatJID: "test-group@g.us",
		Prompt:  "Run daily report",
	}

	if err := o.executeScheduledTask(context.Background(), task); err != nil {
		t.Fatalf("executeScheduledTask: unexpected error: %v", err)
	}

	if !s.storeMessageCalled {
		t.Fatal("StoreMessage was not called")
	}
	if s.storeMessageCalledWith == nil {
		t.Fatal("storeMessageCalledWith is nil")
	}
	got := s.storeMessageCalledWith
	if got.ID == "" || got.ID == task.ID {
		t.Errorf("stored message ID = %q: want a fresh UUID (non-empty, not equal to task.ID %q)", got.ID, task.ID)
	}
	if got.ChatJID != task.ChatJID {
		t.Errorf("stored message ChatJID = %q, want %q", got.ChatJID, task.ChatJID)
	}
	if got.Content != task.Prompt {
		t.Errorf("stored message Content = %q, want %q", got.Content, task.Prompt)
	}
	if got.Sender != "scheduler" {
		t.Errorf("stored message Sender = %q, want %q", got.Sender, "scheduler")
	}
	if !got.IsFromMe {
		t.Error("stored message IsFromMe = false, want true (a scheduled prompt is server-generated, so the trigger gate must accept it)")
	}
	if got.SenderName != "Scheduled Task" {
		t.Errorf("stored message SenderName = %q, want %q", got.SenderName, "Scheduled Task")
	}
	if !q.enqueueCalled {
		t.Fatal("Enqueue was not called after StoreMessage succeeded")
	}
	if q.enqueueMsg == nil {
		t.Fatal("enqueueMsg is nil")
	}
	if q.enqueueMsg.GroupJID != task.ChatJID {
		t.Errorf("enqueueMsg.GroupJID = %q, want %q", q.enqueueMsg.GroupJID, task.ChatJID)
	}
	if q.enqueueMsg.Content != task.Prompt {
		t.Errorf("enqueued content = %q, want %q", q.enqueueMsg.Content, task.Prompt)
	}
	if q.enqueueMsg.TaskID != task.ID {
		t.Errorf("enqueued TaskID = %q, want %q", q.enqueueMsg.TaskID, task.ID)
	}
	if !q.enqueueMsg.IsTask {
		t.Error("enqueued IsTask = false, want true")
	}
}

func TestExecuteScheduledTask_StoreFailureShortCircuitsEnqueue(t *testing.T) {
	s := newMockStore()
	s.storeMessageErr = errors.New("db down")
	q := newMockQueue()
	o := newTestOrchestrator(s, q, &mockIPCBroker{})

	task := store.ScheduledTask{
		ID:      "task-xyz",
		ChatJID: "test-group@g.us",
		Prompt:  "Morning standup",
	}

	err := o.executeScheduledTask(context.Background(), task)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, s.storeMessageErr) {
		t.Errorf("error does not wrap store error: %v", err)
	}
	if q.enqueueCalled {
		t.Error("Enqueue was called despite StoreMessage failure")
	}
}

func TestExecuteScheduledTask_UTCEnforced(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	o := newTestOrchestrator(s, q, &mockIPCBroker{})

	task := store.ScheduledTask{
		ID:      "task-utc",
		ChatJID: "utc-group@g.us",
		Prompt:  "UTC check",
	}

	before := time.Now().UTC()
	if err := o.executeScheduledTask(context.Background(), task); err != nil {
		t.Fatalf("executeScheduledTask: unexpected error: %v", err)
	}
	after := time.Now().UTC()

	if s.storeMessageCalledWith == nil {
		t.Fatal("storeMessageCalledWith is nil")
	}
	storedTS := s.storeMessageCalledWith.Timestamp
	if storedTS.Location() != time.UTC {
		t.Errorf("stored message timestamp location = %v, want UTC", storedTS.Location())
	}
	if storedTS.Before(before) || storedTS.After(after) {
		t.Errorf("stored message timestamp %v outside [%v, %v]", storedTS, before, after)
	}

	if q.enqueueMsg == nil {
		t.Fatal("enqueueMsg is nil")
	}
	enqueuedTS := q.enqueueMsg.Timestamp
	if enqueuedTS.Location() != time.UTC {
		t.Errorf("enqueued message timestamp location = %v, want UTC", enqueuedTS.Location())
	}
	if enqueuedTS != storedTS {
		t.Errorf("enqueued timestamp %v != stored timestamp %v (must use same now)", enqueuedTS, storedTS)
	}
}

func TestScheduledTaskPromptReachesAgentFormatting(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	o := newTestOrchestrator(s, q, &mockIPCBroker{})

	rtr, err := router.New(nil, s)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}

	task := store.ScheduledTask{
		ID:      "task-format",
		ChatJID: "format-group@g.us",
		Prompt:  "Weekly summary: please report.",
	}

	if err := o.executeScheduledTask(context.Background(), task); err != nil {
		t.Fatalf("executeScheduledTask: %v", err)
	}

	msgs, err := s.GetMessagesSince(context.Background(), task.ChatJID, time.Time{}, 100)
	if err != nil {
		t.Fatalf("GetMessagesSince: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("GetMessagesSince returned %d messages, want 1", len(msgs))
	}

	formatted := rtr.FormatMessagesForAgent(msgs, "TestBot")
	if !strings.Contains(formatted, task.Prompt) {
		t.Errorf("formatted output does not contain task prompt %q:\n%s", task.Prompt, formatted)
	}
	if !strings.Contains(formatted, "Scheduled Task") {
		t.Errorf("formatted output does not contain sender name %q:\n%s", "Scheduled Task", formatted)
	}
}

func TestExecuteScheduledTask_EnqueueFailureCompensates(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	enqueueErr := errors.New("nats unavailable")
	q.enqueueErr = enqueueErr
	o := newTestOrchestrator(s, q, &mockIPCBroker{})

	task := store.ScheduledTask{
		ID:      "task-enq-fail",
		ChatJID: "group-enq@g.us",
		Prompt:  "Compensating delete test",
	}

	err := o.executeScheduledTask(context.Background(), task)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, enqueueErr) {
		t.Errorf("error = %v, want it to wrap enqueueErr", err)
	}
	if !s.deleteMessageCalled {
		t.Error("DeleteMessage was not called after enqueue failure")
	}
	if s.deleteMessageArgs.ChatJID != task.ChatJID {
		t.Errorf("DeleteMessage chatJID = %q, want %q", s.deleteMessageArgs.ChatJID, task.ChatJID)
	}
	if s.storeMessageCalledWith == nil {
		t.Fatal("StoreMessage was not called")
	}
	if s.deleteMessageArgs.ID != s.storeMessageCalledWith.ID {
		t.Errorf("DeleteMessage ID = %q, want stored message ID %q", s.deleteMessageArgs.ID, s.storeMessageCalledWith.ID)
	}
	if len(s.messages[task.ChatJID]) != 0 {
		t.Errorf("messages[%q] has %d entries after compensating delete, want 0", task.ChatJID, len(s.messages[task.ChatJID]))
	}
}

func TestExecuteScheduledTask_EnqueueFailureCleanupAlsoFails(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	enqueueErr := errors.New("nats unavailable")
	cleanupErr := errors.New("mysql gone")
	q.enqueueErr = enqueueErr
	s.deleteMessageErr = cleanupErr

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	o := newTestOrchestratorWithLogger(s, q, &mockIPCBroker{}, logger)

	task := store.ScheduledTask{
		ID:      "task-double-fail",
		ChatJID: "group-df@g.us",
		Prompt:  "Double failure test",
	}

	err := o.executeScheduledTask(context.Background(), task)
	if !errors.Is(err, enqueueErr) {
		t.Errorf("error = %v, want it to wrap enqueueErr", err)
	}
	errStr := err.Error()
	if !strings.Contains(errStr, "compensating delete also failed") {
		t.Errorf("error string missing cleanup fragment: %s", errStr)
	}
	if !strings.Contains(errStr, cleanupErr.Error()) {
		t.Errorf("error string missing cleanupErr text: %s", errStr)
	}
	logOutput := logBuf.String()
	if !strings.Contains(logOutput, "enqueue_error") {
		t.Errorf("log output missing enqueue_error field:\n%s", logOutput)
	}
	if !strings.Contains(logOutput, "cleanup_error") {
		t.Errorf("log output missing cleanup_error field:\n%s", logOutput)
	}
}

func TestExecuteScheduledTask_RecurringTaskWritesDistinctRows(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	o := newTestOrchestrator(s, q, &mockIPCBroker{})

	task := store.ScheduledTask{
		ID:      "task-recurring",
		ChatJID: "group-rec@g.us",
		Prompt:  "Daily digest",
	}

	if err := o.executeScheduledTask(context.Background(), task); err != nil {
		t.Fatalf("first firing: %v", err)
	}
	if err := o.executeScheduledTask(context.Background(), task); err != nil {
		t.Fatalf("second firing: %v", err)
	}

	msgs := s.messages[task.ChatJID]
	if len(msgs) != 2 {
		t.Fatalf("expected 2 rows in messages[%q], got %d", task.ChatJID, len(msgs))
	}
	if msgs[0].ID == msgs[1].ID {
		t.Errorf("both firings wrote the same message ID %q — recurring task overwrites history", msgs[0].ID)
	}
	if msgs[0].Content != task.Prompt || msgs[1].Content != task.Prompt {
		t.Errorf("message content mismatch: got %q and %q, want %q", msgs[0].Content, msgs[1].Content, task.Prompt)
	}
}

// waitSlotReleased polls inflightSandboxes until chatJID is absent (the
// in-flight slot was released) or the deadline is reached.
func waitSlotReleased(t *testing.T, o *Orchestrator, chatJID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, loaded := o.inflightSandboxes.Load(chatJID); !loaded {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("timed out waiting for in-flight slot to be released for %q", chatJID)
}

// --- EnsureStreamForAgent pre-call tests ---

func TestSpawnAgent_CallsEnsureStreamBeforeCreateSandbox(t *testing.T) {
	t.Parallel()
	s := newMockStore()
	mq := &mockQueue{active: make(map[string]bool)}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{
		onCreate: func() {
			b.callOrderMu.Lock()
			b.callOrder = append(b.callOrder, "CreateSandbox")
			b.callOrderMu.Unlock()
		},
	}

	o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
	o.cfg.K8s.FastStartEnabled = true
	o.cfg.Queue.MaxConcurrent = 10
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
	}

	release, ok := o.claimSandboxSlot("group1@g.us")
	if !ok {
		t.Fatal("claim slot")
	}
	defer release()

	if _, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {}); err != nil {
		t.Fatalf("processGroupMessages: %v", err)
	}
	if got := len(b.ensureStreamForAgentCalls); got != 1 {
		t.Errorf("EnsureStreamForAgent calls = %d, want 1", got)
	}
	if got := b.ensureStreamForAgentCalls[0]; got.group != "test-group" || got.agentID != ipc.DefaultAgentID {
		t.Errorf("EnsureStreamForAgent args = %+v, want {group: test-group, agentID: main}", got)
	}
	if !sb.createCalled.Load() {
		t.Error("CreateSandbox not called")
	}
	// Ordering check.
	b.callOrderMu.Lock()
	order := append([]string(nil), b.callOrder...)
	b.callOrderMu.Unlock()
	foundEnsure, foundCreate := -1, -1
	for i, op := range order {
		if op == "EnsureStreamForAgent" && foundEnsure == -1 {
			foundEnsure = i
		}
		if op == "CreateSandbox" && foundCreate == -1 {
			foundCreate = i
		}
	}
	if foundEnsure == -1 || foundCreate == -1 || foundEnsure >= foundCreate {
		t.Errorf("EnsureStreamForAgent must precede CreateSandbox; got order = %v", order)
	}
}

func TestSpawnAgent_FailurePaths(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		ensureStreamForAgentErr  error
		ensureStreamForAgentErrs []error
		createErr                error
		hasActiveErr             error
		seedCursor               bool
		wantErr                  bool
		wantErrContains          string
		wantEnsureStreamCalls    int
		wantCreateCalled         bool
		wantDeleteStreams        int
	}{
		"ensure stream fails no sandbox created": {
			ensureStreamForAgentErr: errors.New("boom"),
			seedCursor:              true,
			wantErr:                 true,
			wantErrContains:         "ensure stream for agent",
			wantEnsureStreamCalls:   3,
			wantDeleteStreams:       1,
		},
		"create sandbox fails deletes streams": {
			createErr:             errors.New("api timeout"),
			wantErr:               true,
			wantEnsureStreamCalls: 1,
			wantCreateCalled:      true,
			wantDeleteStreams:     1,
		},
		"create sandbox fails active sandbox error skips delete": {
			createErr:             errors.New("api timeout"),
			hasActiveErr:          errors.New("kube api down"),
			wantErr:               true,
			wantEnsureStreamCalls: 1,
			wantCreateCalled:      true,
			wantDeleteStreams:     0,
		},
		"ensure stream transient failure retries then creates sandbox": {
			ensureStreamForAgentErrs: []error{errors.New("temporary"), nil},
			wantEnsureStreamCalls:    2,
			wantCreateCalled:         true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newMockStore()
			mq := &mockQueue{active: make(map[string]bool)}
			ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
			b := &mockIPCBroker{ensureStreamForAgentErr: tt.ensureStreamForAgentErr, ensureStreamForAgentErrs: tt.ensureStreamForAgentErrs}
			sb := &mockSandboxControllerWithTracking{createErr: tt.createErr, hasActiveErr: tt.hasActiveErr}

			o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
			o.cfg.K8s.FastStartEnabled = true
			o.cfg.Queue.MaxConcurrent = 10
			rtr, _ := router.New([]channel.Channel{ch}, s)
			o.router = rtr
			o.auth = auth.New(s)

			var preSpawnCursor time.Time
			if tt.seedCursor {
				preSpawnCursor = time.Date(2026, 5, 28, 12, 0, 0, 0, time.UTC)
				o.lastAgentTimestamp["group1@g.us"] = preSpawnCursor
				s.messages["group1@g.us"] = []store.Message{
					{ChatJID: "group1@g.us", Content: "hello", Timestamp: preSpawnCursor.Add(time.Hour), Sender: "alice"},
				}
			} else {
				s.messages["group1@g.us"] = []store.Message{
					{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
				}
			}

			o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}

			release, ok := o.claimSandboxSlot("group1@g.us")
			if !ok {
				t.Fatal("claim slot")
			}
			defer release()

			_, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {})
			if (err != nil) != tt.wantErr {
				t.Errorf("processGroupMessages err = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.wantErrContains != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrContains)) {
				t.Errorf("processGroupMessages err = %v, want substring %q", err, tt.wantErrContains)
			}

			if got := len(b.ensureStreamForAgentCalls); got != tt.wantEnsureStreamCalls {
				t.Errorf("EnsureStreamForAgent calls = %d, want %d", got, tt.wantEnsureStreamCalls)
			}

			if got := sb.createCalled.Load(); got != tt.wantCreateCalled {
				t.Errorf("CreateSandbox called = %v, want %v", got, tt.wantCreateCalled)
			}

			if got := b.deleteStreamsCalled; got != tt.wantDeleteStreams {
				t.Errorf("DeleteStreams calls = %d, want %d", got, tt.wantDeleteStreams)
			}

			if tt.seedCursor {
				o.mu.Lock()
				gotCursor := o.lastAgentTimestamp["group1@g.us"]
				o.mu.Unlock()

				if !gotCursor.Equal(preSpawnCursor) {
					t.Errorf("cursor after spawn failure = %v, want rolled back to %v", gotCursor, preSpawnCursor)
				}
			}
		})
	}
}

// TestSpawnAgent_FastStartDisabled_LegacyPath covers the FastStartEnabled=false.
func TestSpawnAgent_FastStartDisabled_LegacyPath(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		createErr             error
		wantErr               bool
		wantEnsureStreamCalls int
		wantDeleteStreams     int
		wantCreateCalled      bool
	}{
		"happy path skips EnsureStreamForAgent": {
			wantCreateCalled: true,
		},
		"CreateSandbox failure skips pre-created-stream rollback": {
			createErr:         errors.New("api timeout"),
			wantErr:           true,
			wantDeleteStreams: 0,
			wantCreateCalled:  true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newMockStore()
			mq := &mockQueue{active: make(map[string]bool)}
			ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
			b := &mockIPCBroker{}
			sb := &mockSandboxControllerWithTracking{createErr: tt.createErr}

			o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
			o.cfg.K8s.FastStartEnabled = false
			o.cfg.Queue.MaxConcurrent = 10
			rtr, _ := router.New([]channel.Channel{ch}, s)
			o.router = rtr
			o.auth = auth.New(s)

			o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}
			s.messages["group1@g.us"] = []store.Message{
				{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
			}

			release, ok := o.claimSandboxSlot("group1@g.us")
			if !ok {
				t.Fatal("claim slot")
			}
			defer release()

			_, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {})
			if (err != nil) != tt.wantErr {
				t.Errorf("processGroupMessages err = %v, wantErr %v", err, tt.wantErr)
			}
			if got := len(b.ensureStreamForAgentCalls); got != tt.wantEnsureStreamCalls {
				t.Errorf("EnsureStreamForAgent calls = %d, want %d (legacy path must not pre-create)", got, tt.wantEnsureStreamCalls)
			}
			if got := b.deleteStreamsCalled; got != tt.wantDeleteStreams {
				t.Errorf("DeleteStreams calls = %d, want %d", got, tt.wantDeleteStreams)
			}
			if got := sb.createCalled.Load(); got != tt.wantCreateCalled {
				t.Errorf("CreateSandbox called = %v, want %v", got, tt.wantCreateCalled)
			}
		})
	}
}

func TestReconcileIPCStreams(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		streamExists bool
		queueActive  bool
		isActiveErr  error
		hasActive    bool
		hasActiveErr error
		inflight     bool
		wantDeletes  int
	}{
		"reclaims orphaned stream": {
			streamExists: true,
			wantDeletes:  1,
		},
		"skips group with active sandbox": {
			streamExists: true,
			hasActive:    true,
			wantDeletes:  0,
		},
		"skips group with in-flight spawn claim": {
			streamExists: true,
			inflight:     true,
			wantDeletes:  0,
		},
		"skips group with active queue": {
			streamExists: true,
			queueActive:  true,
			wantDeletes:  0,
		},
		"skips when queue check errors": {
			streamExists: true,
			isActiveErr:  errors.New("db down"),
			wantDeletes:  0,
		},
		"skips when active-sandbox check errors": {
			streamExists: true,
			hasActiveErr: errors.New("kube api down"),
			wantDeletes:  0,
		},
		"skips when stream absent": {
			wantDeletes: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newMockStore()
			mq := &mockQueue{active: make(map[string]bool)}
			b := &mockIPCBroker{}
			sb := &mockSandboxControllerWithTracking{hasActive: tt.hasActive, hasActiveErr: tt.hasActiveErr}
			o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
			o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}

			if tt.queueActive {
				mq.active["group1@g.us"] = true
			}

			if tt.isActiveErr != nil {
				mq.isActiveErr = tt.isActiveErr
			}

			if tt.streamExists {
				if err := b.EnsureStreamForAgent(context.Background(), "test-group", ipc.DefaultAgentID); err != nil {
					t.Fatalf("seed stream: %v", err)
				}
			}

			if tt.inflight {
				o.inflightSandboxes.Store("group1@g.us", struct{}{})
				defer o.inflightSandboxes.Delete("group1@g.us")
			}

			o.reconcileIPCStreams(context.Background())

			if got := b.deleteStreamsCalled; got != tt.wantDeletes {
				t.Errorf("DeleteStreams calls = %d, want %d", got, tt.wantDeletes)
			}

			if tt.streamExists && !tt.inflight && !tt.queueActive && !tt.hasActive && tt.hasActiveErr == nil && tt.isActiveErr == nil {
				if b.streams["test-group"] {
					t.Error("stream still present after reclamation")
				}
			}
		})
	}
}

func TestReconcileIPCStreams_MultipleGroups(t *testing.T) {
	t.Parallel()

	s := newMockStore()
	mq := &mockQueue{active: make(map[string]bool)}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{}
	o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
	o.registeredGroups["orphan@g.us"] = store.Group{JID: "orphan@g.us", Folder: "orphan", IsMain: true}
	o.registeredGroups["live@g.us"] = store.Group{JID: "live@g.us", Folder: "live", IsMain: true}
	mq.active["live@g.us"] = true

	for _, folder := range []string{"orphan", "live"} {
		if err := b.EnsureStreamForAgent(context.Background(), folder, ipc.DefaultAgentID); err != nil {
			t.Fatalf("seed stream %s: %v", folder, err)
		}
	}

	o.reconcileIPCStreams(context.Background())

	if got := b.deleteStreamsCalled; got != 1 {
		t.Errorf("DeleteStreams calls = %d, want 1", got)
	}

	if got := b.deleteStreamsGroup; got != "orphan" {
		t.Errorf("DeleteStreams group = %q, want %q", got, "orphan")
	}
}

func TestRecordFirstOutputPhase(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	// No seed: must be a no-op.
	o.recordFirstOutputPhase("absent@g.us")

	// Seed and observe.
	o.spawnStartMu.Lock()
	o.spawnStart["seeded@g.us"] = time.Now().Add(-100 * time.Millisecond)
	o.spawnStartMu.Unlock()

	before := metricstest.PhaseSampleCount(t, string(metrics.PhaseFirstOutput))
	o.recordFirstOutputPhase("seeded@g.us")

	// A seeded observation must record exactly one first_output histogram sample.
	if got := metricstest.PhaseSampleCount(t, string(metrics.PhaseFirstOutput)) - before; got != 1 {
		t.Errorf("recordFirstOutputPhase(seeded) sample-count delta = %d, want 1", got)
	}

	o.spawnStartMu.Lock()
	_, stillPresent := o.spawnStart["seeded@g.us"]
	o.spawnStartMu.Unlock()
	if stillPresent {
		t.Errorf("spawnStart entry should be deleted after observation")
	}

	// Idempotent: second call is a no-op (entry already deleted).
	o.recordFirstOutputPhase("seeded@g.us")
}

func TestSpawnAgent_SeedsSpawnStartBeforeCreateSandbox(t *testing.T) {
	t.Parallel()
	s := newMockStore()
	mq := &mockQueue{active: make(map[string]bool)}
	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
	b := &mockIPCBroker{}
	sb := &mockSandboxControllerWithTracking{}

	o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
	o.cfg.K8s.FastStartEnabled = true
	o.cfg.Queue.MaxConcurrent = 10
	rtr, _ := router.New([]channel.Channel{ch}, s)
	o.router = rtr
	o.auth = auth.New(s)

	o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
	}

	release, ok := o.claimSandboxSlot("group1@g.us")
	if !ok {
		t.Fatal("claim slot")
	}
	defer release()

	if _, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {}); err != nil {
		t.Fatalf("processGroupMessages: %v", err)
	}

	o.spawnStartMu.Lock()
	_, present := o.spawnStart["group1@g.us"]
	o.spawnStartMu.Unlock()
	if !present {
		t.Errorf("spawnStart entry not seeded for chatJID after CreateSandbox")
	}
}

// TestSpawnAgent_FailurePaths_ClearSpawnStart verifies that every spawn-failure.
func TestSpawnAgent_FailurePaths_ClearSpawnStart(t *testing.T) {
	t.Parallel()
	failingSubscribe := func(_ context.Context, _ string) (<-chan *ipc.IPCMessage, <-chan error, error) {
		return nil, nil, errors.New("subscribe boom")
	}
	failingSend := func(_ context.Context, _, _ string, _ *ipc.IPCMessage) error {
		return errors.New("send boom")
	}

	tests := map[string]struct {
		fastStart             bool
		createErr             error
		markActiveErr         error
		hasActive             bool
		hasActiveErr          error
		subscribeOutputFn     func(context.Context, string) (<-chan *ipc.IPCMessage, <-chan error, error)
		sendInputFn           func(context.Context, string, string, *ipc.IPCMessage) error
		wantErrSubstr         string
		wantDeleteStreams     int
		wantSpawnStartPresent bool
	}{
		"CreateSandbox failure clears spawnStart": {
			fastStart:             true,
			createErr:             errors.New("api timeout"),
			hasActive:             false,
			wantErrSubstr:         "create sandbox",
			wantDeleteStreams:     1,
			wantSpawnStartPresent: false,
		},
		"MarkActive failure with no active sandbox deletes stream and clears spawnStart": {
			fastStart:             true,
			markActiveErr:         errors.New("nats down"),
			hasActive:             false,
			wantErrSubstr:         "mark active",
			wantDeleteStreams:     1,
			wantSpawnStartPresent: false,
		},
		// The MarkActive path deletes the stream UNCONDITIONALLY (it does not use.
		"MarkActive failure deletes stream even when HasActiveSandbox reports active (TOCTOU)": {
			fastStart:             true,
			markActiveErr:         errors.New("nats down"),
			hasActive:             true,
			wantErrSubstr:         "mark active",
			wantDeleteStreams:     1,
			wantSpawnStartPresent: false,
		},
		"MarkActive failure deletes stream even when HasActiveSandbox errors": {
			fastStart:             true,
			markActiveErr:         errors.New("nats down"),
			hasActiveErr:          errors.New("kube api down"),
			wantErrSubstr:         "mark active",
			wantDeleteStreams:     1,
			wantSpawnStartPresent: false,
		},
		"SubscribeOutput failure clears spawnStart": {
			fastStart:             true,
			subscribeOutputFn:     failingSubscribe,
			wantErrSubstr:         "subscribe output",
			wantDeleteStreams:     1,
			wantSpawnStartPresent: false,
		},
		"SendInput failure clears spawnStart": {
			fastStart:             true,
			sendInputFn:           failingSend,
			wantErrSubstr:         "send initial input",
			wantDeleteStreams:     1,
			wantSpawnStartPresent: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newMockStore()
			mq := &mockQueue{active: make(map[string]bool), markActiveErr: tt.markActiveErr}
			ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}
			b := &mockIPCBroker{subscribeOutputFn: tt.subscribeOutputFn, sendInputFn: tt.sendInputFn}
			sb := &mockSandboxControllerWithTracking{createErr: tt.createErr, hasActive: tt.hasActive, hasActiveErr: tt.hasActiveErr}

			o := newTestOrchestratorWithSandbox(s, mq, b, sb, 30*time.Second)
			o.cfg.K8s.FastStartEnabled = tt.fastStart
			o.cfg.Queue.MaxConcurrent = 10
			rtr, _ := router.New([]channel.Channel{ch}, s)
			o.router = rtr
			o.auth = auth.New(s)

			o.registeredGroups["group1@g.us"] = store.Group{JID: "group1@g.us", Folder: "test-group", IsMain: true}
			s.messages["group1@g.us"] = []store.Message{
				{ChatJID: "group1@g.us", Content: "hello", Timestamp: time.Now(), Sender: "alice"},
			}

			release, ok := o.claimSandboxSlot("group1@g.us")
			if !ok {
				t.Fatal("claim slot")
			}
			defer release()

			_, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {})
			if err == nil || !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Errorf("processGroupMessages err = %v, want substring %q", err, tt.wantErrSubstr)
			}

			if got := b.deleteStreamsCalled; got != tt.wantDeleteStreams {
				t.Errorf("DeleteStreams calls = %d, want %d", got, tt.wantDeleteStreams)
			}

			o.spawnStartMu.Lock()
			_, present := o.spawnStart["group1@g.us"]
			o.spawnStartMu.Unlock()
			if present != tt.wantSpawnStartPresent {
				t.Errorf("spawnStart present = %v, want %v", present, tt.wantSpawnStartPresent)
			}
		})
	}
}

// TestReleaseOrphanedStreams exercises the HasActiveSandbox-gated helper used by.
func TestReleaseOrphanedStreams(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		fastStart         bool
		hasActive         bool
		hasActiveErr      error
		wantDeleteStreams int
	}{
		"no active sandbox deletes orphaned stream": {
			fastStart:         true,
			hasActive:         false,
			wantDeleteStreams: 1,
		},
		"separate active sandbox owns group skips delete": {
			fastStart:         true,
			hasActive:         true,
			wantDeleteStreams: 0,
		},
		"active-sandbox check error skips delete (conservative leak)": {
			fastStart:         true,
			hasActiveErr:      errors.New("kube api down"),
			wantDeleteStreams: 0,
		},
		"fast-start disabled is a no-op": {
			fastStart:         false,
			hasActive:         false,
			wantDeleteStreams: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newMockStore()
			b := &mockIPCBroker{}
			sb := &mockSandboxControllerWithTracking{hasActive: tt.hasActive, hasActiveErr: tt.hasActiveErr}
			o := newTestOrchestratorWithSandbox(s, newMockQueue(), b, sb, 30*time.Second)
			o.cfg.K8s.FastStartEnabled = tt.fastStart

			grp := store.Group{JID: "group1@g.us", Folder: "test-group", Name: "test"}
			o.releaseOrphanedStreams(context.Background(), grp, "unit-test")

			if got := b.deleteStreamsCalled; got != tt.wantDeleteStreams {
				t.Errorf("releaseOrphanedStreams(hasActive=%v, err=%v) DeleteStreams calls = %d, want %d",
					tt.hasActive, tt.hasActiveErr, got, tt.wantDeleteStreams)
			}
		})
	}
}

// TestSaveState_ConcurrentCallsRace reproduces the data race on the saveState
// dedup fields: cursors are mutated under o.mu from many goroutines while
// saveState reads and rewrites prevLastTimestampStr/prevAgentTsJSON/
// prevConfirmedTsJSON with no lock at all. Run with -race; without the fix the
// detector reports a write/read race on those three fields.
func TestSaveState_ConcurrentCallsRace(t *testing.T) {
	s := newMockStore()
	o := newTestOrchestrator(s, newMockQueue(), &mockIPCBroker{})

	const (
		workers    = 8
		iterations = 25
	)

	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)

		go func(w int) {
			defer wg.Done()

			for i := 0; i < iterations; i++ {
				jid := fmt.Sprintf("group%d@g.us", w)
				cursor := time.Unix(int64(w*1000+i), 0).UTC()

				o.mu.Lock()
				o.lastTimestamp = cursor
				o.lastAgentTimestamp[jid] = cursor
				o.lastConfirmedTimestamp[jid] = cursor
				o.mu.Unlock()

				if err := o.saveState(context.Background()); err != nil {
					t.Errorf("saveState() error = %v", err)

					return
				}
			}
		}(w)
	}

	wg.Wait()

	// One final save after all mutations: what is persisted must match what is
	// in memory, so a lost update from an interleaved save is caught too.
	if err := o.saveState(context.Background()); err != nil {
		t.Fatalf("final saveState() error = %v", err)
	}

	o.mu.Lock()
	lastTimestamp := o.lastTimestamp
	agentTs := make(map[string]string, len(o.lastAgentTimestamp))
	for k, v := range o.lastAgentTimestamp {
		agentTs[k] = v.Format(time.RFC3339Nano)
	}
	o.mu.Unlock()

	persisted, err := s.GetState(context.Background(), "last_timestamp")
	if err != nil {
		t.Fatalf("GetState(last_timestamp) error = %v", err)
	}

	if persisted != lastTimestamp.Format(time.RFC3339Nano) {
		t.Errorf("persisted last_timestamp = %q, want %q", persisted, lastTimestamp.Format(time.RFC3339Nano))
	}

	persistedAgent, err := s.GetState(context.Background(), "last_agent_timestamp")
	if err != nil {
		t.Fatalf("GetState(last_agent_timestamp) error = %v", err)
	}

	persistedAgentMap := map[string]string{}
	if err := json.Unmarshal([]byte(persistedAgent), &persistedAgentMap); err != nil {
		t.Fatalf("unmarshal persisted last_agent_timestamp: %v", err)
	}

	if len(persistedAgentMap) != len(agentTs) {
		t.Fatalf("persisted last_agent_timestamp has %d entries, want %d", len(persistedAgentMap), len(agentTs))
	}

	for k, want := range agentTs {
		if persistedAgentMap[k] != want {
			t.Errorf("persisted last_agent_timestamp[%q] = %q, want %q", k, persistedAgentMap[k], want)
		}
	}
}
