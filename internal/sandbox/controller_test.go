package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johanssonvincent/kraclaw/internal/credproxy/grouptoken"
	"github.com/johanssonvincent/kraclaw/internal/provider"
	"github.com/johanssonvincent/kraclaw/internal/store"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	agentsandboxv1alpha1 "sigs.k8s.io/agent-sandbox/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newTestController() *Controller {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsandboxv1alpha1.AddToScheme(scheme)
	ctrlClient := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
	agentImages := map[string]string{provider.ProviderAnthropic: "ghcr.io/test/kraclaw-agent-anthropic:latest"}

	ctrl, err := New(fake.NewClientset(), ctrlClient, nil, "test-ns", agentImages, "nats://localhost:4222", "http://localhost:3001", "", true, "")
	if err != nil {
		panic("newTestController: " + err.Error())
	}
	return ctrl
}

func TestCreateSandbox(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	status, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder:   "test-group",
		GroupJID:      "123@g.us",
		IsMain:        true,
		Timeout:       5 * time.Minute,
		AssistantName: "Kraclaw",
	})
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	if !strings.HasPrefix(status.Name, "kraclaw-agent-test-group-") {
		t.Fatalf("unexpected sandbox name: %s", status.Name)
	}
	if status.Group != "test-group" {
		t.Fatalf("expected group 'test-group', got %q", status.Group)
	}

	// Verify the Sandbox was created in k8s via ctrlClient.
	sandbox := &agentsandboxv1alpha1.Sandbox{}
	err = ctrl.ctrlClient.Get(ctx, client.ObjectKey{Namespace: "test-ns", Name: status.Name}, sandbox)
	if err != nil {
		t.Fatalf("sandbox not found: %v", err)
	}

	// Check labels.
	if sandbox.Labels[labelManagedBy] != managedByValue {
		t.Fatalf("missing managed-by label")
	}
	if sandbox.Labels[labelRole] != roleAgent {
		t.Fatalf("missing role label")
	}
	if sandbox.Labels[labelGroup] != "test-group" {
		t.Fatalf("missing group label")
	}

	// GROUP_FOLDER env var must be injected into the agent container.
	containers := sandbox.Spec.PodTemplate.Spec.Containers
	if len(containers) == 0 {
		t.Fatal("no containers in pod spec")
	}
	var foundGroupFolder bool
	for _, env := range containers[0].Env {
		if env.Name == "GROUP_FOLDER" && env.Value == "test-group" {
			foundGroupFolder = true
			break
		}
	}
	if !foundGroupFolder {
		t.Fatalf("GROUP_FOLDER env var not set on agent container")
	}

	// With fast-start enabled (the default in newTestController), init containers.
}

// failNTimesCreateInterceptor returns an interceptor.Funcs that fails Create
// calls failCount times with the given error, then delegates to the real client.
func failNTimesCreateInterceptor(failCount int, err error) interceptor.Funcs {
	var attempts atomic.Int32
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			n := int(attempts.Add(1))
			if n <= failCount {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

func newTestControllerWithCreateInterceptor(funcs interceptor.Funcs) *Controller {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsandboxv1alpha1.AddToScheme(scheme)

	ctrlClient := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(funcs).
		Build()
	agentImages := map[string]string{provider.ProviderAnthropic: "ghcr.io/test/kraclaw-agent-anthropic:latest"}

	ctrl, err := New(fake.NewClientset(), ctrlClient, nil, "test-ns", agentImages, "nats://localhost:4222", "http://localhost:3001", "", true, "")
	if err != nil {
		panic("newTestControllerWithCreateInterceptor: " + err.Error())
	}
	return ctrl
}

func TestCreateSandbox_RetryTransientSuccess(t *testing.T) {
	// First attempt fails with transient error, second succeeds.
	ctrl := newTestControllerWithCreateInterceptor(
		failNTimesCreateInterceptor(1, fmt.Errorf("connection refused")),
	)
	ctx := context.Background()

	status, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "retry-ok",
		GroupJID:    "retry-ok@g.us",
	})
	if err != nil {
		t.Fatalf("expected success after retry, got: %v", err)
	}
	if status == nil {
		t.Fatal("expected non-nil status")
	}
	if status.Group != "retry-ok" {
		t.Fatalf("expected group 'retry-ok', got %q", status.Group)
	}
}

func TestCreateSandbox_RetryExhausted(t *testing.T) {
	// All 3 attempts fail with transient error.
	ctrl := newTestControllerWithCreateInterceptor(
		failNTimesCreateInterceptor(3, fmt.Errorf("connection refused")),
	)
	ctx := context.Background()

	_, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "retry-fail",
		GroupJID:    "retry-fail@g.us",
	})
	if err == nil {
		t.Fatal("expected error after exhausted retries")
	}
	if !strings.Contains(err.Error(), "failed after") {
		t.Fatalf("expected 'failed after' in error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected wrapped original error, got: %v", err)
	}
}

func TestCreateSandbox_NonTransientFailsFast(t *testing.T) {
	// Non-transient error should not retry.
	var attempts atomic.Int32
	funcs := interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			attempts.Add(1)
			return fmt.Errorf("already exists")
		},
	}
	ctrl := newTestControllerWithCreateInterceptor(funcs)
	ctx := context.Background()

	_, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "no-retry",
		GroupJID:    "no-retry@g.us",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt for non-transient error, got %d", attempts.Load())
	}
}

func TestCreateSandbox_ContextCancelledDuringBackoff(t *testing.T) {
	// First attempt fails with transient error; context is cancelled during backoff.
	ctrl := newTestControllerWithCreateInterceptor(
		failNTimesCreateInterceptor(3, fmt.Errorf("connection refused")),
	)
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel after a short delay (less than backoff of 100ms).
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "ctx-cancel",
		GroupJID:    "ctx-cancel@g.us",
	})
	if err == nil {
		t.Fatal("expected error from context cancellation")
	}

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestCreateSandbox_FirstAttemptSucceeds(t *testing.T) {
	// No failures — first attempt succeeds.
	var attempts atomic.Int32
	funcs := interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			attempts.Add(1)
			return c.Create(ctx, obj, opts...)
		},
	}
	ctrl := newTestControllerWithCreateInterceptor(funcs)
	ctx := context.Background()

	status, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "first-ok",
		GroupJID:    "first-ok@g.us",
	})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if status == nil {
		t.Fatal("expected non-nil status")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected exactly 1 attempt, got %d", attempts.Load())
	}
}

func TestGetSandbox(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	created, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "get-test",
		GroupJID:    "get-test@g.us",
		Timeout:     time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	status, err := ctrl.GetSandbox(ctx, created.Name)
	if err != nil {
		t.Fatal(err)
	}
	if status.Name != created.Name {
		t.Fatalf("expected %s, got %s", created.Name, status.Name)
	}
}

func TestListSandboxes(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	for _, folder := range []string{"group-a", "group-b"} {
		_, err := ctrl.CreateSandbox(ctx, SandboxConfig{
			GroupFolder: folder,
			GroupJID:    folder + "@g.us",
			Timeout:     time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	statuses, err := ctrl.ListSandboxes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 {
		t.Fatalf("expected 2 sandboxes, got %d", len(statuses))
	}
}

func TestStopSandbox(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	created, err := ctrl.CreateSandbox(ctx, SandboxConfig{
		GroupFolder: "stop-test",
		GroupJID:    "stop-test@g.us",
		Timeout:     time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := ctrl.StopSandbox(ctx, created.Name); err != nil {
		t.Fatal(err)
	}

	// Sandbox should be gone.
	_, err = ctrl.GetSandbox(ctx, created.Name)
	if err == nil {
		t.Fatal("expected error after deletion")
	}
}

func TestSandboxToStatus_States(t *testing.T) {
	finishTime := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

	// The agent-sandbox operator reports terminal pods through the Finished
	// condition (reason PodSucceeded/PodFailed) and leaves Ready at
	// False/DependenciesNotReady. Fixtures must match what it actually emits.
	finishedCondition := func(reason string, status metav1.ConditionStatus) metav1.Condition {
		return metav1.Condition{
			Type:               string(agentsandboxv1alpha1.SandboxConditionFinished),
			Status:             status,
			Reason:             reason,
			LastTransitionTime: finishTime,
		}
	}
	notReadyCondition := metav1.Condition{
		Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
		Status: metav1.ConditionFalse,
		Reason: "DependenciesNotReady",
	}

	tests := []struct {
		name        string
		sandbox     agentsandboxv1alpha1.Sandbox
		expected    SandboxState
		wantEndTime bool
	}{
		{
			name: "pending",
			sandbox: agentsandboxv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelGroup: "g"}},
				Status:     agentsandboxv1alpha1.SandboxStatus{Conditions: []metav1.Condition{}},
			},
			expected: StatePending,
		},
		{
			name: "ready",
			sandbox: agentsandboxv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelGroup: "g"}},
				Status: agentsandboxv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected: StateRunning,
		},
		{
			name: "finished succeeded",
			sandbox: agentsandboxv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelGroup: "g"}},
				Status: agentsandboxv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						notReadyCondition,
						finishedCondition(agentsandboxv1alpha1.SandboxReasonPodSucceeded, metav1.ConditionTrue),
					},
				},
			},
			expected:    StateCompleted,
			wantEndTime: true,
		},
		{
			name: "finished failed",
			sandbox: agentsandboxv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelGroup: "g"}},
				Status: agentsandboxv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						notReadyCondition,
						finishedCondition(agentsandboxv1alpha1.SandboxReasonPodFailed, metav1.ConditionTrue),
					},
				},
			},
			expected:    StateFailed,
			wantEndTime: true,
		},
		{
			name: "finished condition wins over ready ordering",
			sandbox: agentsandboxv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelGroup: "g"}},
				Status: agentsandboxv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						finishedCondition(agentsandboxv1alpha1.SandboxReasonPodSucceeded, metav1.ConditionTrue),
						{
							Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected:    StateCompleted,
			wantEndTime: true,
		},
		{
			name: "finished condition not true is not terminal",
			sandbox: agentsandboxv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{labelGroup: "g"}},
				Status: agentsandboxv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						notReadyCondition,
						finishedCondition(agentsandboxv1alpha1.SandboxReasonPodSucceeded, metav1.ConditionFalse),
					},
				},
			},
			expected: StatePending,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := sandboxToStatus(&tt.sandbox)
			if s.State != tt.expected {
				t.Fatalf("expected state %q, got %q", tt.expected, s.State)
			}

			if tt.wantEndTime && s.EndTime == nil {
				t.Fatal("expected EndTime to be set for a terminal sandbox")
			}
		})
	}
}

func TestHasActiveSandbox_FinishedSandboxIsNotActive(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	// Shape emitted by the agent-sandbox operator once the agent pod exits.
	finished := &agentsandboxv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kraclaw-agent-done-xyz789",
			Namespace: "test-ns",
			Labels: map[string]string{
				labelManagedBy: managedByValue,
				labelRole:      roleAgent,
				labelGroup:     "finished-group",
			},
		},
		Status: agentsandboxv1alpha1.SandboxStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionFalse,
					Reason: "DependenciesNotReady",
				},
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionFinished),
					Status: metav1.ConditionTrue,
					Reason: agentsandboxv1alpha1.SandboxReasonPodSucceeded,
				},
			},
		},
	}

	if err := ctrl.ctrlClient.Create(ctx, finished); err != nil {
		t.Fatal(err)
	}

	active, err := ctrl.HasActiveSandbox(ctx, "finished-group")
	if err != nil {
		t.Fatal(err)
	}

	if active {
		t.Fatal("finished sandbox counted as active: the group is never marked inactive and the sandbox is never cleaned up")
	}
}

func TestCleanupOrphans(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	// Create a completed sandbox.
	completedSandbox := &agentsandboxv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kraclaw-agent-done-abc123",
			Namespace: "test-ns",
			Labels: map[string]string{
				labelManagedBy: managedByValue,
				labelRole:      roleAgent,
				labelGroup:     "done",
			},
		},
		Status: agentsandboxv1alpha1.SandboxStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionFalse,
					Reason: "DependenciesNotReady",
				},
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionFinished),
					Status: metav1.ConditionTrue,
					Reason: agentsandboxv1alpha1.SandboxReasonPodSucceeded,
				},
			},
		},
	}

	// Create a running sandbox.
	runningSandbox := &agentsandboxv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kraclaw-agent-active-def456",
			Namespace: "test-ns",
			Labels: map[string]string{
				labelManagedBy: managedByValue,
				labelRole:      roleAgent,
				labelGroup:     "active",
			},
		},
		Status: agentsandboxv1alpha1.SandboxStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	if err := ctrl.ctrlClient.Create(ctx, completedSandbox); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.ctrlClient.Create(ctx, runningSandbox); err != nil {
		t.Fatal(err)
	}

	if err := ctrl.CleanupOrphans(ctx); err != nil {
		t.Fatal(err)
	}

	// Completed sandbox should be deleted.
	err := ctrl.ctrlClient.Get(ctx, client.ObjectKey{Namespace: "test-ns", Name: "kraclaw-agent-done-abc123"}, &agentsandboxv1alpha1.Sandbox{})
	if err == nil {
		t.Fatal("expected completed sandbox to be deleted")
	}

	// Running sandbox should still exist.
	err = ctrl.ctrlClient.Get(ctx, client.ObjectKey{Namespace: "test-ns", Name: "kraclaw-agent-active-def456"}, &agentsandboxv1alpha1.Sandbox{})
	if err != nil {
		t.Fatal("expected running sandbox to still exist")
	}
}

// deleteFailClient wraps a controller-runtime client and makes Delete return.
type deleteFailClient struct {
	client.WithWatch
	failName string
}

func (d *deleteFailClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if obj.GetName() == d.failName {
		return apierrors.NewNotFound(
			agentsandboxv1alpha1.Resource("sandboxes"),
			obj.GetName(),
		)
	}
	return d.WithWatch.Delete(ctx, obj, opts...)
}

func TestCleanupOrphans_IsNotFoundSkipped(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsandboxv1alpha1.AddToScheme(scheme)

	// Pre-populate the fake client with a completed sandbox.
	completedSandbox := &agentsandboxv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kraclaw-agent-gone-aaa111",
			Namespace: "test-ns",
			Labels: map[string]string{
				labelManagedBy: managedByValue,
				labelRole:      roleAgent,
				labelGroup:     "gone",
			},
		},
		Status: agentsandboxv1alpha1.SandboxStatus{
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionFalse,
					Reason: "DependenciesNotReady",
				},
				{
					Type:   string(agentsandboxv1alpha1.SandboxConditionFinished),
					Status: metav1.ConditionTrue,
					Reason: agentsandboxv1alpha1.SandboxReasonPodSucceeded,
				},
			},
		},
	}

	baseClient := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(completedSandbox).
		Build()

	// Wrap with a client that returns NotFound on Delete for our sandbox.
	wrappedClient := &deleteFailClient{
		WithWatch: baseClient,
		failName:  "kraclaw-agent-gone-aaa111",
	}

	ctrl, err := New(fake.NewClientset(), wrappedClient, nil, "test-ns", nil, "nats://localhost:4222", "http://localhost:3001", "", true, "")
	if err != nil {
		t.Fatal(err)
	}

	// CleanupOrphans should handle NotFound gracefully — no error returned.
	if err := ctrl.CleanupOrphans(context.Background()); err != nil {
		t.Fatalf("CleanupOrphans returned error: %v", err)
	}
}

func TestCleanupOrphans_CleansTerminal(t *testing.T) {
	ctrl := newTestController()
	ctx := context.Background()

	// Create two terminal sandboxes: one completed, one failed.
	for _, sb := range []*agentsandboxv1alpha1.Sandbox{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kraclaw-agent-completed-bbb222",
				Namespace: "test-ns",
				Labels: map[string]string{
					labelManagedBy: managedByValue,
					labelRole:      roleAgent,
					labelGroup:     "completed-group",
				},
			},
			Status: agentsandboxv1alpha1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionFalse,
						Reason: "DependenciesNotReady",
					},
					{
						Type:   string(agentsandboxv1alpha1.SandboxConditionFinished),
						Status: metav1.ConditionTrue,
						Reason: agentsandboxv1alpha1.SandboxReasonPodSucceeded,
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kraclaw-agent-failed-ccc333",
				Namespace: "test-ns",
				Labels: map[string]string{
					labelManagedBy: managedByValue,
					labelRole:      roleAgent,
					labelGroup:     "failed-group",
				},
			},
			Status: agentsandboxv1alpha1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsandboxv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionFalse,
						Reason: "DependenciesNotReady",
					},
					{
						Type:   string(agentsandboxv1alpha1.SandboxConditionFinished),
						Status: metav1.ConditionTrue,
						Reason: agentsandboxv1alpha1.SandboxReasonPodFailed,
					},
				},
			},
		},
	} {
		if err := ctrl.ctrlClient.Create(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}

	if err := ctrl.CleanupOrphans(ctx); err != nil {
		t.Fatal(err)
	}

	// Both terminal sandboxes should be deleted.
	for _, name := range []string{"kraclaw-agent-completed-bbb222", "kraclaw-agent-failed-ccc333"} {
		err := ctrl.ctrlClient.Get(ctx, client.ObjectKey{Namespace: "test-ns", Name: name}, &agentsandboxv1alpha1.Sandbox{})
		if err == nil {
			t.Fatalf("expected sandbox %s to be deleted", name)
		}
	}
}

func TestGenerateSandboxName_LongFolder(t *testing.T) {
	ctrl := newTestController()
	name, err := ctrl.generateSandboxName("this-is-a-very-long-folder-name-that-exceeds-the-limit-for-kubernetes")
	if err != nil {
		t.Fatal(err)
	}
	if len(name) > 63 {
		t.Fatalf("sandbox name too long: %d chars (%s)", len(name), name)
	}
}

func TestBuildSandbox_AdditionalMounts(t *testing.T) {
	ctrl := newTestController()
	cfg := SandboxConfig{
		GroupFolder: "test-group",
		GroupJID:    "test@jid",
		ContainerConfig: &store.ContainerConfig{
			AdditionalMounts: []store.AdditionalMount{
				{HostPath: "/data/models", ContainerPath: "/models", ReadOnly: true},
				{HostPath: "/data/cache", ContainerPath: "/cache", ReadOnly: false},
			},
		},
	}

	sb, err := ctrl.buildSandbox("test-sandbox", cfg)
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}
	podSpec := sb.Spec.PodTemplate.Spec

	// Base volumes: sessions, groups, data (3) + 2 extra = 5
	if len(podSpec.Volumes) != 5 {
		t.Fatalf("expected 5 volumes, got %d", len(podSpec.Volumes))
	}
	// Base mounts on agent container: 3 + 2 extra = 5
	agentMounts := podSpec.Containers[0].VolumeMounts
	if len(agentMounts) != 5 {
		t.Fatalf("expected 5 volume mounts, got %d", len(agentMounts))
	}

	// Verify extra volume names and HostPath sources.
	extra0 := podSpec.Volumes[3]
	if extra0.Name != "extra-0" {
		t.Fatalf("extra volume 0 name = %q, want %q", extra0.Name, "extra-0")
	}
	if extra0.HostPath == nil || extra0.HostPath.Path != "/data/models" {
		t.Fatalf("extra volume 0 HostPath = %v, want /data/models", extra0.HostPath)
	}
	if *extra0.HostPath.Type != corev1.HostPathDirectory {
		t.Fatalf("extra volume 0 HostPath type = %v, want Directory", *extra0.HostPath.Type)
	}

	extra1 := podSpec.Volumes[4]
	if extra1.Name != "extra-1" {
		t.Fatalf("extra volume 1 name = %q, want %q", extra1.Name, "extra-1")
	}
	if extra1.HostPath == nil || extra1.HostPath.Path != "/data/cache" {
		t.Fatalf("extra volume 1 HostPath = %v, want /data/cache", extra1.HostPath)
	}

	// Verify extra mount paths and ReadOnly.
	mount0 := agentMounts[3]
	if mount0.Name != "extra-0" || mount0.MountPath != "/models" || !mount0.ReadOnly {
		t.Fatalf("extra mount 0 = %+v, want name=extra-0 mountPath=/models readOnly=true", mount0)
	}
	mount1 := agentMounts[4]
	if mount1.Name != "extra-1" || mount1.MountPath != "/cache" || mount1.ReadOnly {
		t.Fatalf("extra mount 1 = %+v, want name=extra-1 mountPath=/cache readOnly=false", mount1)
	}
}

func TestBuildSandbox_NoAdditionalMounts(t *testing.T) {
	ctrl := newTestController()
	cfg := SandboxConfig{
		GroupFolder: "test-group",
		GroupJID:    "test@jid",
	}

	sb, err := ctrl.buildSandbox("test-sandbox", cfg)
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}
	podSpec := sb.Spec.PodTemplate.Spec

	// Base only: 3 volumes, 3 mounts.
	if len(podSpec.Volumes) != 3 {
		t.Fatalf("expected 3 volumes, got %d", len(podSpec.Volumes))
	}
	if len(podSpec.Containers[0].VolumeMounts) != 3 {
		t.Fatalf("expected 3 volume mounts, got %d", len(podSpec.Containers[0].VolumeMounts))
	}
}

func TestBuildSandbox_AdditionalMountFallback(t *testing.T) {
	ctrl := newTestController()
	cfg := SandboxConfig{
		GroupFolder: "test-group",
		GroupJID:    "test@jid",
		ContainerConfig: &store.ContainerConfig{
			AdditionalMounts: []store.AdditionalMount{
				{HostPath: "/data/shared", ContainerPath: "", ReadOnly: false},
			},
		},
	}

	sb, err := ctrl.buildSandbox("test-sandbox", cfg)
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}
	agentMounts := sb.Spec.PodTemplate.Spec.Containers[0].VolumeMounts

	// When ContainerPath is empty, MountPath should fall back to HostPath.
	lastMount := agentMounts[len(agentMounts)-1]
	if lastMount.MountPath != "/data/shared" {
		t.Fatalf("MountPath = %q, want %q (fallback to HostPath)", lastMount.MountPath, "/data/shared")
	}
}

func TestAgentImageForProvider_Anthropic(t *testing.T) {
	c := &Controller{
		agentImages: map[string]string{
			"anthropic": "ghcr.io/johanssonvincent/kraclaw-agent-anthropic:latest",
			"openai":    "ghcr.io/johanssonvincent/kraclaw-agent-openai:latest",
		},
	}
	img, err := c.agentImageForProvider("anthropic")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if img != "ghcr.io/johanssonvincent/kraclaw-agent-anthropic:latest" {
		t.Fatalf("expected anthropic image, got %q", img)
	}
}

func TestAgentImageForProvider_OpenAI(t *testing.T) {
	c := &Controller{
		agentImages: map[string]string{
			"openai": "ghcr.io/johanssonvincent/kraclaw-agent-openai:latest",
		},
	}
	img, err := c.agentImageForProvider("openai")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if img != "ghcr.io/johanssonvincent/kraclaw-agent-openai:latest" {
		t.Fatalf("expected openai image, got %q", img)
	}
}

func TestAgentImageForProvider_AnthropicWithoutImageReturnsError(t *testing.T) {
	c := &Controller{
		agentImages: map[string]string{},
		log:         slog.Default(),
	}
	_, err := c.agentImageForProvider("anthropic")
	if err == nil {
		t.Fatal("expected error when anthropic image is not configured")
	}
}

func TestAgentImageForProvider_EmptyProviderUsesAnthropicImage(t *testing.T) {
	c := &Controller{
		agentImages: map[string]string{
			"anthropic": "new-image:latest",
		},
	}
	img, err := c.agentImageForProvider("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if img != "new-image:latest" {
		t.Fatalf("expected anthropic image for empty provider, got %q", img)
	}
}

func TestBuildSandbox_OpenAIEnvVars(t *testing.T) {
	c := &Controller{
		namespace: "test",
		natsURL:   "nats://localhost:4222",
		proxyURL:  "http://proxy:3001",
		agentImages: map[string]string{
			"openai": "ghcr.io/johanssonvincent/kraclaw-agent-openai:latest",
		},
	}
	cfg := SandboxConfig{
		GroupFolder: "testgroup",
		GroupJID:    "discord:123",
		ContainerConfig: &store.ContainerConfig{
			Provider: "openai",
			Model:    "gpt-5.4",
		},
	}
	sb, err := c.buildSandbox("test-sandbox", cfg)
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}
	envs := sb.Spec.PodTemplate.Spec.Containers[0].Env

	foundProvider := false
	foundModel := false
	for _, e := range envs {
		if e.Name == "KRACLAW_PROVIDER" && e.Value == "openai" {
			foundProvider = true
		}
		if e.Name == "OPENAI_MODEL" && e.Value == "gpt-5.4" {
			foundModel = true
		}
	}
	if !foundProvider {
		t.Error("missing KRACLAW_PROVIDER=openai env var")
	}
	if !foundModel {
		t.Error("missing OPENAI_MODEL=gpt-5.4 env var")
	}
}

func TestBuildSandbox_AnthropicWithoutImageReturnsError(t *testing.T) {
	c := &Controller{
		namespace:   "test",
		agentImages: map[string]string{},
		natsURL:     "nats://localhost:4222",
		proxyURL:    "http://proxy:3001",
	}
	cfg := SandboxConfig{
		GroupFolder: "testgroup",
		GroupJID:    "discord:123",
	}
	_, err := c.buildSandbox("test-sandbox", cfg)
	if err == nil {
		t.Fatal("expected buildSandbox to fail without AGENT_IMAGE_ANTHROPIC")
	}
	if !strings.Contains(err.Error(), "AGENT_IMAGE_ANTHROPIC") {
		t.Fatalf("expected AGENT_IMAGE_ANTHROPIC guidance, got %v", err)
	}
}

func TestBuildSandbox_OpenAINoCommand(t *testing.T) {
	c := &Controller{
		namespace: "test",
		agentImages: map[string]string{
			"openai": "ghcr.io/johanssonvincent/kraclaw-agent-openai:latest",
		},
		natsURL:  "nats://localhost:4222",
		proxyURL: "http://proxy:3001",
	}
	cfg := SandboxConfig{
		GroupFolder: "testgroup",
		GroupJID:    "discord:123",
		ContainerConfig: &store.ContainerConfig{
			Provider: "openai",
		},
	}
	sb, err := c.buildSandbox("test-sandbox", cfg)
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}
	container := sb.Spec.PodTemplate.Spec.Containers[0]

	// OpenAI agent should NOT have explicit command (uses Dockerfile ENTRYPOINT).
	if len(container.Command) != 0 {
		t.Fatalf("expected no command for openai container, got %v", container.Command)
	}
}

func TestBuildSandbox_AnthropicGoAgentEnvVars(t *testing.T) {
	ctrl := &Controller{
		namespace: "test-ns",
		agentImages: map[string]string{
			provider.ProviderAnthropic: "ghcr.io/johanssonvincent/kraclaw-agent-anthropic:latest",
		},
		natsURL:  "nats://nats:4222",
		proxyURL: "http://proxy:3001",
		log:      slog.Default(),
	}

	cfg := SandboxConfig{
		GroupFolder: "test-group",
		GroupJID:    "discord:123",
		ContainerConfig: &store.ContainerConfig{
			Provider: provider.ProviderAnthropic,
			Model:    "claude-opus-4-6",
		},
	}

	sb, err := ctrl.buildSandbox("test-sandbox", cfg)
	if err != nil {
		t.Fatal(err)
	}

	container := sb.Spec.PodTemplate.Spec.Containers[0]

	// Should use the Go agent image, not the legacy Node.js image.
	if container.Image != "ghcr.io/johanssonvincent/kraclaw-agent-anthropic:latest" {
		t.Errorf("expected Anthropic Go agent image, got %q", container.Image)
	}

	// Should have ANTHROPIC_MODEL env var.
	var foundModel bool
	for _, env := range container.Env {
		if env.Name == "ANTHROPIC_MODEL" {
			foundModel = true
			if env.Value != "claude-opus-4-6" {
				t.Errorf("expected ANTHROPIC_MODEL=claude-opus-4-6, got %q", env.Value)
			}
		}
	}
	if !foundModel {
		t.Error("expected ANTHROPIC_MODEL env var to be set")
	}

	// Should NOT have the legacy Node.js command.
	if len(container.Command) > 0 {
		t.Errorf("Go agent should not have explicit command, got %v", container.Command)
	}

	// HOME should be /home/nonroot for distroless image.
	var foundHome bool
	for _, env := range container.Env {
		if env.Name == "HOME" && env.Value == "/home/nonroot" {
			foundHome = true
		}
	}
	if !foundHome {
		t.Error("expected HOME=/home/nonroot for Go agent")
	}
}

func TestAgentImageForProvider_IncompatibleFallbackReturnsError(t *testing.T) {
	c := &Controller{
		agentImages: map[string]string{},
		log:         slog.Default(),
	}
	_, err := c.agentImageForProvider("openai")
	if err == nil {
		t.Fatal("expected error when falling back to legacy image for non-Anthropic provider")
	}
	if !strings.Contains(err.Error(), "no agent image") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAgentImageForProvider_AnthropicFallbackReturnsError(t *testing.T) {
	c := &Controller{
		agentImages: map[string]string{},
		log:         slog.Default(),
	}
	_, err := c.agentImageForProvider("anthropic")
	if err == nil {
		t.Fatal("expected error when falling back to legacy anthropic image")
	}
}

// newTestControllerWithFastStart returns a Controller wired exactly like
// newTestController but with the given fastStartEnabled value.
func newTestControllerWithFastStart(t *testing.T, fastStart bool) *Controller {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsandboxv1alpha1.AddToScheme(scheme)
	ctrlClient := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
	agentImages := map[string]string{provider.ProviderAnthropic: "ghcr.io/test/kraclaw-agent-anthropic:latest"}
	ctrl, err := New(fake.NewClientset(), ctrlClient, nil, "test-ns", agentImages, "nats://localhost:4222", "http://localhost:3001", "", fastStart, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ctrl
}

// validSandboxConfig returns a minimal SandboxConfig suitable for buildSandbox calls.
func validSandboxConfig() SandboxConfig {
	return SandboxConfig{
		GroupFolder:   "test-group",
		GroupJID:      "123@g.us",
		IsMain:        true,
		Timeout:       5 * time.Minute,
		AssistantName: "Kraclaw",
	}
}

func TestBuildSandbox_FastStartInitContainerGating(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		fastStart    bool
		wantInitLen  int
		wantInitName string // empty when wantInitLen == 0
	}{
		"fast_start_enabled":  {fastStart: true, wantInitLen: 0},
		"fast_start_disabled": {fastStart: false, wantInitLen: 1, wantInitName: "init-dirs"},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newTestControllerWithFastStart(t, tt.fastStart)
			sb, err := c.buildSandbox("test-name", validSandboxConfig())
			if err != nil {
				t.Fatalf("buildSandbox: %v", err)
			}
			got := sb.Spec.PodTemplate.Spec.InitContainers
			if len(got) != tt.wantInitLen {
				t.Errorf("InitContainers len = %d, want %d", len(got), tt.wantInitLen)
				return
			}
			if tt.wantInitLen > 0 && got[0].Name != tt.wantInitName {
				t.Errorf("InitContainers[0].Name = %q, want %q", got[0].Name, tt.wantInitName)
			}
		})
	}
}

// TestCreateSandbox_NATSAuthSecretEnv tests NATS auth secret environment injection.
func TestCreateSandbox_NATSAuthSecretEnv(t *testing.T) {
	t.Run("auth secret injects cred refs", func(t *testing.T) {
		scheme := runtime.NewScheme()
		_ = clientgoscheme.AddToScheme(scheme)
		_ = agentsandboxv1alpha1.AddToScheme(scheme)
		ctrlClient := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
		agentImages := map[string]string{provider.ProviderAnthropic: "ghcr.io/test/kraclaw-agent-anthropic:latest"}

		ctrl, err := New(fake.NewClientset(), ctrlClient, nil, "test-ns", agentImages, "nats://localhost:4222", "http://localhost:3001", "nats-auth-test", true, "")
		if err != nil {
			t.Fatal(err)
		}

		status, err := ctrl.CreateSandbox(context.Background(), SandboxConfig{
			GroupFolder:   "test-group",
			GroupJID:      "123@g.us",
			IsMain:        true,
			Timeout:       5 * time.Minute,
			AssistantName: "Kraclaw",
		})
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}

		// Fetch the Sandbox via ctrl.ctrlClient
		sandbox := &agentsandboxv1alpha1.Sandbox{}
		err = ctrl.ctrlClient.Get(context.Background(), client.ObjectKey{Namespace: "test-ns", Name: status.Name}, sandbox)
		if err != nil {
			t.Fatalf("sandbox not found: %v", err)
		}

		// Iterate containers[0].Env and check NATS_USER and NATS_PASSWORD
		containers := sandbox.Spec.PodTemplate.Spec.Containers
		if len(containers) == 0 {
			t.Fatal("no containers in pod spec")
		}

		envVars := containers[0].Env
		natsUserFound := false
		natsPasswordFound := false

		for _, env := range envVars {
			if env.Name == "NATS_USER" {
				if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
					t.Fatalf("NATS_USER should have a ValueFrom.SecretKeyRef")
				}
				if env.ValueFrom.SecretKeyRef.Name != "nats-auth-test" {
					t.Fatalf("NATS_USER SecretKeyRef.Name = %q, want %q", env.ValueFrom.SecretKeyRef.Name, "nats-auth-test")
				}
				if env.ValueFrom.SecretKeyRef.Key != "NATS_USER" {
					t.Fatalf("NATS_USER SecretKeyRef.Key = %q, want %q", env.ValueFrom.SecretKeyRef.Key, "NATS_USER")
				}
				natsUserFound = true
			}
			if env.Name == "NATS_PASSWORD" {
				if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
					t.Fatalf("NATS_PASSWORD should have a ValueFrom.SecretKeyRef")
				}
				if env.ValueFrom.SecretKeyRef.Name != "nats-auth-test" {
					t.Fatalf("NATS_PASSWORD SecretKeyRef.Name = %q, want %q", env.ValueFrom.SecretKeyRef.Name, "nats-auth-test")
				}
				if env.ValueFrom.SecretKeyRef.Key != "NATS_PASSWORD" {
					t.Fatalf("NATS_PASSWORD SecretKeyRef.Key = %q, want %q", env.ValueFrom.SecretKeyRef.Key, "NATS_PASSWORD")
				}
				natsPasswordFound = true
			}
		}

		if !natsUserFound {
			t.Error("NATS_USER env var not found in container")
		}
		if !natsPasswordFound {
			t.Error("NATS_PASSWORD env var not found in container")
		}
	})

	t.Run("no auth secret omits cred envs", func(t *testing.T) {
		// Test 2: no auth secret omits cred envs
		ctrl := newTestController()
		status, err := ctrl.CreateSandbox(context.Background(), SandboxConfig{
			GroupFolder:   "test-group",
			GroupJID:      "123@g.us",
			IsMain:        true,
			Timeout:       5 * time.Minute,
			AssistantName: "Kraclaw",
		})
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}

		// Fetch the Sandbox via ctrl.ctrlClient
		sandbox2 := &agentsandboxv1alpha1.Sandbox{}
		err = ctrl.ctrlClient.Get(context.Background(), client.ObjectKey{Namespace: "test-ns", Name: status.Name}, sandbox2)
		if err != nil {
			t.Fatalf("sandbox not found: %v", err)
		}

		// Iterate env and assert NO "NATS_USER" and NO "NATS_PASSWORD" entries exist
		containers2 := sandbox2.Spec.PodTemplate.Spec.Containers
		if len(containers2) == 0 {
			t.Fatal("no containers in pod spec")
		}

		envVars2 := containers2[0].Env
		natsUserFound2 := false
		natsPasswordFound2 := false

		for _, env := range envVars2 {
			if env.Name == "NATS_USER" {
				natsUserFound2 = true
			}
			if env.Name == "NATS_PASSWORD" {
				natsPasswordFound2 = true
			}
		}

		if natsUserFound2 {
			t.Error("NATS_USER env var found when it should be omitted")
		}
		if natsPasswordFound2 {
			t.Error("NATS_PASSWORD env var found when it should be omitted")
		}
	})
}

func TestBuildSandbox_AgentImagePullPolicy(t *testing.T) {
	t.Parallel()
	c := newTestControllerWithFastStart(t, true)
	sb, err := c.buildSandbox("test-name", validSandboxConfig())
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}
	got := sb.Spec.PodTemplate.Spec.Containers[0].ImagePullPolicy
	if got != corev1.PullIfNotPresent {
		t.Errorf("agent ImagePullPolicy = %q, want %q", got, corev1.PullIfNotPresent)
	}
}

func TestBuildSandbox_DefensiveStreamEnvGating(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		fastStart bool
		wantEnv   bool
	}{
		"fast_start_enabled_no_env":   {fastStart: true, wantEnv: false},
		"fast_start_disabled_env_set": {fastStart: false, wantEnv: true},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newTestControllerWithFastStart(t, tt.fastStart)
			sb, err := c.buildSandbox("test-name", validSandboxConfig())
			if err != nil {
				t.Fatalf("buildSandbox: %v", err)
			}
			var found bool
			for _, e := range sb.Spec.PodTemplate.Spec.Containers[0].Env {
				if e.Name == "KRACLAW_AGENT_DEFENSIVE_STREAM" {
					if e.Value != "1" {
						t.Errorf("KRACLAW_AGENT_DEFENSIVE_STREAM value = %q, want %q", e.Value, "1")
					}
					found = true
					break
				}
			}
			if found != tt.wantEnv {
				t.Errorf("KRACLAW_AGENT_DEFENSIVE_STREAM env present = %v, want %v", found, tt.wantEnv)
			}
		})
	}
}

// TestBuildSandbox_GroupTokenEnv asserts the sandbox receives the capability
// token for its own group only. The proxy rejects X-Kraclaw-Group without it, so
// a missing token would break every agent call, and a token for another group
// would let one sandbox spend another tenant's credential.
func TestBuildSandbox_GroupTokenEnv(t *testing.T) {
	t.Parallel()

	const secret = "0123456789abcdef0123456789abcdef"

	ctrl := newTestControllerWithFastStart(t, true)
	ctrl.groupTokenSecret = secret

	sb, err := ctrl.buildSandbox("test-name", validSandboxConfig())
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}

	var got string

	for _, e := range sb.Spec.PodTemplate.Spec.Containers[0].Env {
		if e.Name == "KRACLAW_GROUP_TOKEN" {
			got = e.Value
		}
	}

	if want := grouptoken.Token(secret, "123@g.us"); got != want {
		t.Fatalf("KRACLAW_GROUP_TOKEN = %q, want the token for 123@g.us (%q)", got, want)
	}

	if other := grouptoken.Token(secret, "456@g.us"); got == other {
		t.Fatal("sandbox received another group's token")
	}
}

// TestBuildSandbox_NoGroupTokenWithoutSecret keeps legacy deployments working:
// without a shared secret the proxy does not ask for a token, so none is injected.
func TestBuildSandbox_NoGroupTokenWithoutSecret(t *testing.T) {
	t.Parallel()

	ctrl := newTestControllerWithFastStart(t, true)

	sb, err := ctrl.buildSandbox("test-name", validSandboxConfig())
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}

	for _, e := range sb.Spec.PodTemplate.Spec.Containers[0].Env {
		if e.Name == "KRACLAW_GROUP_TOKEN" {
			t.Fatalf("KRACLAW_GROUP_TOKEN must be omitted when no secret is configured, got %q", e.Value)
		}
	}
}
