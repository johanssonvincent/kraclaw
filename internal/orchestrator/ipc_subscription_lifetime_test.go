package orchestrator

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/channel"
	"github.com/johanssonvincent/kraclaw/internal/config"
	"github.com/johanssonvincent/kraclaw/internal/ipc"
	"github.com/johanssonvincent/kraclaw/internal/router"
	"github.com/johanssonvincent/kraclaw/internal/store"
)

// A spawn's IPC output subscription is a live pull iterator on the group's
// durable consumer: it keeps fetching and acking messages for as long as its
// context lives, into a channel only that watcher drains. When the watcher
// stopped (agent shutdown, startup timeout, liveness failure) the subscription
// used to keep running on the orchestrator's own context, so the next spawn for
// the same group created a second subscriber to the same durable consumer and
// the two split the agent's output — replies read by the stale subscriber were
// acked into a channel nobody drains and silently dropped.
func TestSpawnAgent_CancelsIPCSubscriptionWhenWatcherStops(t *testing.T) {
	s := newMockStore()
	q := newMockQueue()
	sb := &mockSandboxControllerWithTracking{}

	var subCtx context.Context

	ipcCh := make(chan *ipc.IPCMessage, 4)
	b := &mockIPCBroker{
		subscribeOutputFn: func(ctx context.Context, _ string) (<-chan *ipc.IPCMessage, <-chan error, error) {
			subCtx = ctx

			return ipcCh, make(chan error), nil
		},
	}

	cfg := &config.Config{
		Channels:  config.ChannelsConfig{AssistantName: "TestBot"},
		Queue:     config.QueueConfig{IdleTimeout: 30 * time.Minute, MaxConcurrent: 10, MessageLimit: 500},
		Scheduler: config.SchedulerConfig{PollInterval: 60 * time.Second},
	}

	o, err := New(cfg, s, q, b, nil, channel.NewRegistry(), slog.Default(), nil)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	o.sandbox = sb

	ch := &mockChannel{name: "test", connected: true, ownsJIDs: map[string]bool{"group1@g.us": true}}

	o.router, err = router.New([]channel.Channel{ch}, s)
	if err != nil {
		t.Fatalf("router.New() error = %v", err)
	}

	ts := time.Now().Add(-time.Second)
	o.registeredGroups["group1@g.us"] = store.Group{
		JID:    "group1@g.us",
		Folder: "test-group",
		IsMain: true,
	}
	s.messages["group1@g.us"] = []store.Message{
		{ChatJID: "group1@g.us", Content: "hello", Timestamp: ts, Sender: "alice"},
	}
	o.lastAgentTimestamp["group1@g.us"] = ts.Add(-time.Second)

	spawned, err := o.processGroupMessages(context.Background(), "group1@g.us", func() {})
	if err != nil {
		t.Fatalf("processGroupMessages() error = %v", err)
	}

	if !spawned {
		t.Fatal("processGroupMessages() did not spawn a sandbox")
	}

	if subCtx == nil {
		t.Fatal("SubscribeOutput was not called")
	}

	// The agent shuts down: watchGroupOutput returns and must drop its
	// subscription with it.
	ipcCh <- &ipc.IPCMessage{Type: ipc.IPCShutdown, Payload: json.RawMessage(`{}`)}

	select {
	case <-subCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("IPC output subscription still live after the watcher stopped; " +
			"the leaked subscriber keeps consuming the group's durable consumer")
	}
}
