package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	agentsandboxv1alpha1 "sigs.k8s.io/agent-sandbox/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/johanssonvincent/kraclaw/internal/credproxy/grouptoken"
	"github.com/johanssonvincent/kraclaw/internal/ipc"
	"github.com/johanssonvincent/kraclaw/internal/provider"
	"github.com/johanssonvincent/kraclaw/internal/store"
)

const (
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelRole      = "kraclaw.io/role"
	labelGroup     = "kraclaw.io/group"

	managedByValue = "kraclaw"
	roleAgent      = "agent"

	runAsUser = int64(1000)

	sandboxCreateMaxRetries  = 3
	sandboxCreateBaseBackoff = 100 * time.Millisecond
)

// Controller manages agent sandboxes via Sandbox resources.
type Controller struct {
	clientset        kubernetes.Interface
	ctrlClient       client.WithWatch
	config           *rest.Config
	namespace        string
	agentImages      map[string]string // provider -> image
	natsURL          string
	proxyURL         string
	natsAuthSecret   string
	groupTokenSecret string
	fastStartEnabled bool
	log              *slog.Logger
}

// SandboxConfig holds the parameters for creating a new sandbox.
type SandboxConfig struct {
	GroupFolder     string
	GroupJID        string
	SessionID       string
	IsMain          bool
	Timeout         time.Duration
	Input           string // JSON-encoded input, sent via NATS IPC after sandbox creation
	AssistantName   string
	Model           string
	SessionsPVC     string // PVC for .claude/ session transcripts (default: kraclaw-sessions)
	GroupsPVC       string // PVC for per-group workspace (default: kraclaw-groups)
	DataPVC         string // PVC for read-only global config (default: kraclaw-data)
	ContainerConfig *store.ContainerConfig

	// AllowedMountRoots bounds the host paths that ContainerConfig may mount.
	// Empty means no additional hostPath mounts are permitted at all.
	AllowedMountRoots []string
}

// Validate checks that required SandboxConfig fields are set.
func (c *SandboxConfig) Validate() error {
	if c.GroupFolder == "" {
		return fmt.Errorf("sandbox: GroupFolder is required")
	}

	if c.GroupJID == "" {
		return fmt.Errorf("sandbox: GroupJID is required")
	}

	if err := c.ContainerConfig.Validate(); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}

	// Reserved-path rejection lives on the write path, not on the shared
	// ContainerConfig.Validate: Validate also runs on the database read path,
	// where a legacy row must not be able to fail ListGroups.
	if err := store.ValidateReservedMountPaths(c.ContainerConfig); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}

	// HostPath mounts hand the pod whatever the kubelet can read at that path,
	// so they are constrained to deployment-owned roots. This runs before any
	// resource is created: a rejected mount must not leave a half-built sandbox.
	if c.ContainerConfig != nil {
		for i, mount := range c.ContainerConfig.AdditionalMounts {
			if err := mount.ValidateAllowedRoot(c.AllowedMountRoots); err != nil {
				return fmt.Errorf("sandbox: additional mount %d: %w", i, err)
			}
		}
	}

	return nil
}

// SandboxState represents the lifecycle state of a sandbox.
type SandboxState string

const (
	StatePending   SandboxState = "pending"
	StateRunning   SandboxState = "running"
	StateCompleted SandboxState = "completed"
	StateFailed    SandboxState = "failed"
)

// SandboxStatus represents the current state of a sandbox.
type SandboxStatus struct {
	Name      string
	Group     string
	State     SandboxState
	StartTime *time.Time
	EndTime   *time.Time
}

// New creates a new sandbox controller.
func New(
	clientset kubernetes.Interface,
	ctrlClient client.WithWatch,
	config *rest.Config,
	namespace string,
	agentImages map[string]string,
	natsURL, proxyURL, natsAuthSecret string,
	fastStartEnabled bool,
	groupTokenSecret string,
) (*Controller, error) {
	if clientset == nil {
		return nil, fmt.Errorf("sandbox: kubernetes clientset is required")
	}

	if agentImages == nil {
		agentImages = map[string]string{}
	}

	return &Controller{
		clientset:        clientset,
		ctrlClient:       ctrlClient,
		config:           config,
		namespace:        namespace,
		agentImages:      agentImages,
		natsURL:          natsURL,
		proxyURL:         proxyURL,
		natsAuthSecret:   natsAuthSecret,
		groupTokenSecret: groupTokenSecret,
		fastStartEnabled: fastStartEnabled,
		log:              slog.Default().With("component", "sandbox"),
	}, nil
}

// agentImageForProvider returns the container image for the given provider.
// Provider-specific images are required; legacy AGENT_IMAGE fallback is not supported with NATS.
func (c *Controller) agentImageForProvider(prov string) (string, error) {
	if prov == "" {
		prov = provider.ProviderAnthropic
	}

	if img, ok := c.agentImages[prov]; ok && img != "" {
		return img, nil
	}

	if prov == provider.ProviderAnthropic {
		return "", fmt.Errorf("no agent image configured for provider %q (set AGENT_IMAGE_ANTHROPIC); legacy AGENT_IMAGE fallback is not supported with NATS", prov)
	}

	return "", fmt.Errorf("no agent image configured for provider %q (set AGENT_IMAGE_%s)", prov, strings.ToUpper(prov))
}

// isTransientError reports whether err is likely a transient K8s API failure.
func isTransientError(err error) bool {
	if err == nil {
		return false
	}

	msg := err.Error()

	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "unavailable") ||
		strings.Contains(msg, "temporary")
}

// CreateSandbox creates a new Sandbox resource for an agent.
func (c *Controller) CreateSandbox(ctx context.Context, cfg SandboxConfig) (*SandboxStatus, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	name, err := c.generateSandboxName(cfg.GroupFolder)
	if err != nil {
		return nil, fmt.Errorf("sandbox: generate name: %w", err)
	}

	var lastErr error

	backoff := sandboxCreateBaseBackoff

	for attempt := 1; attempt <= sandboxCreateMaxRetries; attempt++ {
		if attempt > 1 {
			c.log.Warn("retrying sandbox creation",
				"attempt", attempt, "group", cfg.GroupFolder, "error", lastErr)

			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			backoff *= 2
		}

		sb, err := c.buildSandbox(name, cfg)
		if err != nil {
			return nil, fmt.Errorf("sandbox: build sandbox: %w", err)
		}

		if err := c.ctrlClient.Create(ctx, sb); err != nil {
			lastErr = err
			if isTransientError(err) {
				continue
			}
			// Non-transient: fail immediately.
			return nil, fmt.Errorf("sandbox: create sandbox: %w", err)
		}

		c.log.Info("sandbox created", "name", name, "group", cfg.GroupFolder)

		return sandboxToStatus(sb), nil
	}

	return nil, fmt.Errorf("sandbox: create sandbox failed after %d retries: %w", sandboxCreateMaxRetries, lastErr)
}

// ExecInPod executes a command in the agent container of a sandbox pod.
func (c *Controller) ExecInPod(ctx context.Context, sandboxName string, command string) (string, error) {
	podName, err := c.findPodForSandbox(ctx, sandboxName)
	if err != nil {
		return "", fmt.Errorf("sandbox: find pod for %s: %w", sandboxName, err)
	}

	parts := strings.Fields(command)
	if len(parts) == 0 {
		return "", fmt.Errorf("sandbox: empty command")
	}

	req := c.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(c.namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: "agent",
			Command:   parts,
			Stdin:     false,
			Stdout:    true,
			Stderr:    true,
			TTY:       false,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(c.config, "POST", req.URL())
	if err != nil {
		return "", fmt.Errorf("sandbox: create executor: %w", err)
	}

	var stdout, stderr bytes.Buffer

	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		output := stdout.String()
		if stderr.Len() > 0 {
			output += "\n" + stderr.String()
		}

		return "", fmt.Errorf("sandbox: exec failed: %w\n%s", err, output)
	}

	output := stdout.String()
	if stderr.Len() > 0 {
		output += "\n" + stderr.String()
	}

	return output, nil
}

func (c *Controller) findPodForSandbox(ctx context.Context, sandboxName string) (string, error) {
	pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "kraclaw.io/sandbox=" + sandboxName,
	})
	if err != nil {
		return "", fmt.Errorf("list pods: %w", err)
	}

	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no pod found for sandbox %s", sandboxName)
	}

	return pods.Items[0].Name, nil
}

// StopSandbox deletes a Sandbox resource.
func (c *Controller) StopSandbox(ctx context.Context, name string) error {
	sandbox := &agentsandboxv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: c.namespace,
		},
	}
	if err := c.ctrlClient.Delete(ctx, sandbox); err != nil {
		return fmt.Errorf("sandbox: delete sandbox %s: %w", name, err)
	}

	c.log.Info("sandbox stopped", "name", name)

	return nil
}

// GetSandbox returns the status of a single Sandbox resource.
func (c *Controller) GetSandbox(ctx context.Context, name string) (*SandboxStatus, error) {
	sandbox := &agentsandboxv1alpha1.Sandbox{}

	err := c.ctrlClient.Get(ctx, client.ObjectKey{Namespace: c.namespace, Name: name}, sandbox)
	if err != nil {
		return nil, fmt.Errorf("sandbox: get sandbox %s: %w", name, err)
	}

	return sandboxToStatus(sandbox), nil
}

// ListSandboxes returns the status of all kraclaw-managed Sandbox resources.
func (c *Controller) ListSandboxes(ctx context.Context) ([]SandboxStatus, error) {
	var sandboxes agentsandboxv1alpha1.SandboxList

	err := c.ctrlClient.List(ctx, &sandboxes, client.InNamespace(c.namespace), client.MatchingLabels{
		labelManagedBy: managedByValue,
	})
	if err != nil {
		return nil, fmt.Errorf("sandbox: list sandboxes: %w", err)
	}

	statuses := make([]SandboxStatus, 0, len(sandboxes.Items))
	for i := range sandboxes.Items {
		statuses = append(statuses, *sandboxToStatus(&sandboxes.Items[i]))
	}

	return statuses, nil
}

// HasActiveSandbox checks whether a running or pending Sandbox exists for the given group.
func (c *Controller) HasActiveSandbox(ctx context.Context, groupFolder string) (bool, error) {
	var sandboxes agentsandboxv1alpha1.SandboxList

	err := c.ctrlClient.List(ctx, &sandboxes, client.InNamespace(c.namespace), client.MatchingLabels{
		labelManagedBy: managedByValue,
		labelGroup:     groupFolder,
	})
	if err != nil {
		return false, fmt.Errorf("sandbox: list sandboxes for group %s: %w", groupFolder, err)
	}

	for i := range sandboxes.Items {
		s := sandboxToStatus(&sandboxes.Items[i])
		if s.State == StatePending || s.State == StateRunning {
			return true, nil
		}
	}

	return false, nil
}

func (c *Controller) generateSandboxName(folder string) (string, error) {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}

		if r >= 'A' && r <= 'Z' {
			return r + 32 // lowercase
		}

		return '-'
	}, folder)
	if len(safe) > 40 {
		safe = safe[:40]
	}

	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return fmt.Sprintf("kraclaw-agent-%s-%s", safe, hex.EncodeToString(b)), nil
}

// pvcName returns cfg value if non-empty, or the provided default.
func pvcName(configured, defaultName string) string {
	if configured != "" {
		return configured
	}

	return defaultName
}

// buildSandbox constructs a Sandbox resource with the full pod spec and GROUP...
func (c *Controller) buildSandbox(name string, cfg SandboxConfig) (*agentsandboxv1alpha1.Sandbox, error) {
	labels := map[string]string{
		labelManagedBy: managedByValue,
		labelRole:      roleAgent,
		labelGroup:     cfg.GroupFolder,
	}

	sessionsPVC := pvcName(cfg.SessionsPVC, "kraclaw-sessions")
	groupsPVC := pvcName(cfg.GroupsPVC, "kraclaw-groups")
	dataPVC := pvcName(cfg.DataPVC, "kraclaw-data")

	groupFolderEnv := corev1.EnvVar{Name: "GROUP_FOLDER", Value: cfg.GroupFolder}

	providerID := ""
	if cfg.ContainerConfig != nil {
		providerID = cfg.ContainerConfig.Provider
	}

	image, err := c.agentImageForProvider(providerID)
	if err != nil {
		return nil, err
	}

	// Build env vars based on provider.
	envVars := []corev1.EnvVar{
		groupFolderEnv,
		{Name: "NATS_URL", Value: c.natsURL},
		{Name: "KRACLAW_AGENT_ID", Value: ipc.DefaultAgentID},
		{Name: "KRACLAW_PROXY_URL", Value: c.proxyURL},
		{Name: "KRACLAW_PROVIDER", Value: providerID},
		{Name: "KRACLAW_GROUP", Value: cfg.GroupJID},
	}

	// The proxy only honours X-Kraclaw-Group together with this token. It is
	// derived from the shared secret and this sandbox's group, so a compromised
	// sandbox can use its own credential but cannot mint another group's.
	if token := grouptoken.Token(c.groupTokenSecret, cfg.GroupJID); token != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "KRACLAW_GROUP_TOKEN", Value: token})
	}

	if c.natsAuthSecret != "" {
		envVars = append(envVars,
			corev1.EnvVar{
				Name: "NATS_USER",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: c.natsAuthSecret},
						Key:                  "NATS_USER",
					},
				},
			},
			corev1.EnvVar{
				Name: "NATS_PASSWORD",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: c.natsAuthSecret},
						Key:                  "NATS_PASSWORD",
					},
				},
			},
		)
	}

	switch providerID {
	case provider.ProviderOpenAI:
		model := ""
		if cfg.ContainerConfig != nil {
			model = cfg.ContainerConfig.Model
		}

		envVars = append(envVars, corev1.EnvVar{Name: "OPENAI_MODEL", Value: model})
		envVars = append(envVars, corev1.EnvVar{Name: "HOME", Value: store.SandboxHomeDir})
	case provider.ProviderAnthropic, "":
		model := ""
		if cfg.ContainerConfig != nil {
			model = cfg.ContainerConfig.Model
		}

		envVars = append(envVars, corev1.EnvVar{Name: "ANTHROPIC_MODEL", Value: model})
		envVars = append(envVars, corev1.EnvVar{Name: "HOME", Value: store.SandboxHomeDir})
	default:
		return nil, fmt.Errorf("sandbox: unsupported provider %q", providerID)
	}

	// When fast-start is disabled, the orchestrator skips EnsureStreamForAgent
	// so the agent must restore its self-create defensive path.
	if !c.fastStartEnabled {
		envVars = append(envVars, corev1.EnvVar{Name: "KRACLAW_AGENT_DEFENSIVE_STREAM", Value: "1"})
	}

	nonRoot := true
	allowPrivEsc := false
	runAs := runAsUser
	replicas := int32(1)

	// Gate the legacy init-dirs container behind the fast-start flag.
	var initContainers []corev1.Container
	if !c.fastStartEnabled {
		initContainers = []corev1.Container{
			{
				Name:  "init-dirs",
				Image: "busybox",
				Command: []string{
					"sh", "-c",
					"mkdir -p /sessions/$(GROUP_FOLDER)/.claude && mkdir -p /groups/$(GROUP_FOLDER)/archives",
				},
				Env: []corev1.EnvVar{groupFolderEnv},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "sessions", MountPath: "/sessions"},
					{Name: "groups", MountPath: "/groups"},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:                &runAs,
					AllowPrivilegeEscalation: &allowPrivEsc,
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
			},
		}
	}

	// Build the agent container.
	container := corev1.Container{
		Name:            "agent",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		WorkingDir:      store.SandboxWorkspaceMountPath,
		Env:             envVars,
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:        "sessions",
				MountPath:   store.SandboxSessionMountPath,
				SubPathExpr: "$(GROUP_FOLDER)/.claude",
			},
			{
				Name:        "groups",
				MountPath:   store.SandboxWorkspaceMountPath,
				SubPathExpr: "$(GROUP_FOLDER)",
			},
			{
				Name:      "data",
				MountPath: store.SandboxConfigMountPath,
				ReadOnly:  true,
			},
		},
	}

	sb := &agentsandboxv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: c.namespace,
			Labels:    labels,
		},
		Spec: agentsandboxv1alpha1.SandboxSpec{
			Replicas: &replicas,
			PodTemplate: agentsandboxv1alpha1.PodTemplate{
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: boolPtr(false),
					ImagePullSecrets: []corev1.LocalObjectReference{
						{Name: "ghcr-pull-secret"},
					},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &nonRoot,
						RunAsUser:    &runAs,
					},
					InitContainers: initContainers,
					Containers:     []corev1.Container{container},
					Volumes: []corev1.Volume{
						{
							Name: "sessions",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: sessionsPVC,
								},
							},
						},
						{
							Name: "groups",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: groupsPVC,
								},
							},
						},
						{
							Name: "data",
							VolumeSource: corev1.VolumeSource{
								PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
									ClaimName: dataPVC,
									ReadOnly:  true,
								},
							},
						},
					},
				},
			},
		},
	}

	// Apply additional mounts from group ContainerConfig.
	if cfg.ContainerConfig != nil {
		podSpec := &sb.Spec.PodTemplate.Spec

		for i, mount := range cfg.ContainerConfig.AdditionalMounts {
			volName := fmt.Sprintf("extra-%d", i)

			mountPath := mount.ContainerPath
			if mountPath == "" {
				mountPath = mount.HostPath
			}

			hostPathType := corev1.HostPathDirectory
			podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
				Name: volName,
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: mount.HostPath,
						Type: &hostPathType,
					},
				},
			})
			podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      volName,
				MountPath: mountPath,
				ReadOnly:  mount.ReadOnly,
			})
		}
	}

	return sb, nil
}

// sandboxToStatus maps a Sandbox resource to a SandboxStatus.
//
// Terminal state comes from the operator's dedicated Finished condition, whose
// reasons are PodSucceeded/PodFailed. The Ready condition only ever reports
// readiness (reason DependenciesReady/DependenciesNotReady), so keying terminal
// state off Ready meant a finished sandbox was reported as pending for its whole
// life: CleanupOrphans never deleted it, HasActiveSandbox counted it as active
// forever, and the group was never marked inactive.
func sandboxToStatus(sandbox *agentsandboxv1alpha1.Sandbox) *SandboxStatus {
	s := &SandboxStatus{
		Name:  sandbox.Name,
		Group: sandbox.Labels[labelGroup],
		State: StatePending,
	}

	var finished *metav1.Condition

	for i := range sandbox.Status.Conditions {
		cond := &sandbox.Status.Conditions[i]

		switch cond.Type {
		case string(agentsandboxv1alpha1.SandboxConditionReady):
			if cond.Status == metav1.ConditionTrue {
				s.State = StateRunning
				t := cond.LastTransitionTime.Time
				s.StartTime = &t
			}
		case string(agentsandboxv1alpha1.SandboxConditionFinished):
			finished = cond
		}
	}

	// Applied after the loop so condition ordering cannot let Ready overwrite a
	// terminal state.
	if finished != nil && finished.Status == metav1.ConditionTrue {
		switch finished.Reason {
		case agentsandboxv1alpha1.SandboxReasonPodSucceeded:
			s.State = StateCompleted
		case agentsandboxv1alpha1.SandboxReasonPodFailed:
			s.State = StateFailed
		}

		if s.State == StateCompleted || s.State == StateFailed {
			t := finished.LastTransitionTime.Time
			s.EndTime = &t
		}
	}

	return s
}

func boolPtr(b bool) *bool {
	return &b
}
