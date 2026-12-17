package server

import (
	"context"
	"testing"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/store"
	kraclawv1 "github.com/johanssonvincent/kraclaw/pkg/pb/kraclawv1"
)

// TestUpdateTask_ScheduleChangeRecomputesNextRun is the regression guard for a
// task that kept firing on its old cadence after its schedule was edited.
//
// UpdateTask loads the stored task (including next_run), applies the requested
// changes and writes the whole row back. Because next_run was copied from the
// pre-edit row and never recomputed, the scheduler kept waking the task at the
// old time: a task moved from "every hour" to "every 5 minutes" waited up to an
// hour for its first run on the new cadence, and a task moved to a slower
// cadence still fired once on the discarded schedule.
func TestUpdateTask_ScheduleChangeRecomputesNextRun(t *testing.T) {
	// next_run the previous schedule produced: an hour away.
	staleNext := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

	existingTask := &store.ScheduledTask{
		ID:            "task-1",
		GroupFolder:   "test",
		ChatJID:       "chat@jid",
		Prompt:        "ping",
		ScheduleType:  store.ScheduleInterval,
		ScheduleValue: "1h",
		ContextMode:   store.ContextGroup,
		Status:        store.TaskActive,
		NextRun:       &staleNext,
	}

	ms := &mockGroupStore{getTaskResult: existingTask}
	svc := &taskService{store: ms, log: testLogger()}

	before := time.Now().UTC()

	if _, err := svc.UpdateTask(context.Background(), &kraclawv1.UpdateTaskRequest{
		Id:            "task-1",
		GroupFolder:   "test",
		ScheduleType:  string(store.ScheduleInterval),
		ScheduleValue: "5m",
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ms.updatedTask == nil {
		t.Fatal("store.UpdateTask was not called")
	}

	if ms.updatedTask.ScheduleValue != "5m" {
		t.Fatalf("ScheduleValue = %q, want %q", ms.updatedTask.ScheduleValue, "5m")
	}

	if ms.updatedTask.NextRun == nil {
		t.Fatal("NextRun = nil, want the first run of the new schedule")
	}

	if ms.updatedTask.NextRun.Equal(staleNext) {
		t.Fatalf("NextRun was not recomputed after the schedule changed: still %s (the old schedule's next run)",
			ms.updatedTask.NextRun)
	}

	// The new cadence is 5 minutes, so the first run must be one interval from
	// now (not the stale hour).
	want := before.Add(5 * time.Minute)
	if diff := ms.updatedTask.NextRun.Sub(want); diff < -2*time.Second || diff > 2*time.Second {
		t.Fatalf("NextRun = %s, want ≈ %s (now + 5m)", ms.updatedTask.NextRun, want)
	}
}

// TestUpdateTask_ScheduleUnchangedKeepsNextRun pins the other half of the
// contract: editing only the prompt must not move the task's next run, or a
// prompt edit would silently reset the cadence anchor.
func TestUpdateTask_ScheduleUnchangedKeepsNextRun(t *testing.T) {
	next := time.Now().UTC().Add(90 * time.Minute).Truncate(time.Second)

	existingTask := &store.ScheduledTask{
		ID:            "task-2",
		GroupFolder:   "test",
		ChatJID:       "chat@jid",
		Prompt:        "ping",
		ScheduleType:  store.ScheduleInterval,
		ScheduleValue: "1h",
		ContextMode:   store.ContextGroup,
		Status:        store.TaskActive,
		NextRun:       &next,
	}

	ms := &mockGroupStore{getTaskResult: existingTask}
	svc := &taskService{store: ms, log: testLogger()}

	if _, err := svc.UpdateTask(context.Background(), &kraclawv1.UpdateTaskRequest{
		Id:          "task-2",
		GroupFolder: "test",
		Prompt:      "ping again",
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ms.updatedTask == nil || ms.updatedTask.NextRun == nil {
		t.Fatal("NextRun is nil after a prompt-only update")
	}

	if !ms.updatedTask.NextRun.Equal(next) {
		t.Fatalf("NextRun = %s, want unchanged %s", ms.updatedTask.NextRun, next)
	}
}
