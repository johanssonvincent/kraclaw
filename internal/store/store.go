package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// ErrGroupNotFound is returned when an operation targets a group JID that does
// not exist in the database.
var ErrGroupNotFound = errors.New("group not found")

// CronParser is the single parser for every schedule string in the codebase —.
var CronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ContainerConfig holds per-group container settings.
type ContainerConfig struct {
	AdditionalMounts []AdditionalMount `json:"additionalMounts,omitempty"`
	Timeout          int               `json:"timeout,omitempty"` // milliseconds, default 300000
	Model            string            `json:"model,omitempty"`
	Provider         string            `json:"provider,omitempty"` // "openai", "anthropic" — empty defaults to "anthropic"
}

type AdditionalMount struct {
	HostPath      string `json:"hostPath"`
	ContainerPath string `json:"containerPath,omitempty"`
	ReadOnly      bool   `json:"readonly,omitempty"`
}

// Validate checks the shape of the configured additional mounts. It does not
// decide which host paths are acceptable — that is a deployment policy, applied
// with ValidateAllowedRoot before a pod is built. Called from
// ParseContainerConfig so every entry point (gRPC, REST, MySQL reads) is covered.
func (cc *ContainerConfig) Validate() error {
	if cc == nil {
		return nil
	}

	if cc.Timeout < 0 {
		return fmt.Errorf("container config: timeout must not be negative")
	}

	seen := make(map[string]struct{}, len(cc.AdditionalMounts))

	for i, mount := range cc.AdditionalMounts {
		if err := mount.validateStructure(); err != nil {
			return fmt.Errorf("container config: additional mount %d: %w", i, err)
		}

		containerPath := mount.ContainerPath
		if containerPath == "" {
			containerPath = mount.HostPath
		}

		if _, duplicate := seen[containerPath]; duplicate {
			return fmt.Errorf("container config: additional mount %d: duplicate container path %q", i, containerPath)
		}

		seen[containerPath] = struct{}{}
	}

	return nil
}

// ValidateReservedMountPaths rejects additional mounts that collide with
// container paths the sandbox mounts itself. It is enforced on the write
// paths (API group create/update and sandbox config validation), not inside
// the shared Validate: Validate also runs on the database read path, where a
// single legacy row written before this check existed must not be able to
// fail ListGroups and stop the whole control plane.
func ValidateReservedMountPaths(cc *ContainerConfig) error {
	if cc == nil {
		return nil
	}

	for i, mount := range cc.AdditionalMounts {
		containerPath := mount.ContainerPath
		if containerPath == "" {
			containerPath = mount.HostPath
		}

		if IsReservedSandboxMountPath(containerPath) {
			return fmt.Errorf("container config: additional mount %d: container path %q is already mounted by the sandbox (reserved: %s)",
				i, containerPath, strings.Join(SandboxReservedMountPaths, ", "))
		}
	}

	return nil
}

// validateStructure rejects mount paths that cannot be made safe by policy:
// they must be absolute, already clean, and never the filesystem root.
func (m AdditionalMount) validateStructure() error {
	if m.HostPath == "" {
		return fmt.Errorf("hostPath is required")
	}

	if err := validateMountPath("hostPath", m.HostPath); err != nil {
		return err
	}

	if m.ContainerPath != "" {
		if err := validateMountPath("containerPath", m.ContainerPath); err != nil {
			return err
		}
	}

	return nil
}

func validateMountPath(field, value string) error {
	if !filepath.IsAbs(value) {
		return fmt.Errorf("%s %q must be an absolute path", field, value)
	}

	clean := filepath.Clean(value)
	if clean != value {
		return fmt.Errorf("%s %q must be a clean path (write %q instead)", field, value, clean)
	}

	if clean == string(filepath.Separator) {
		return fmt.Errorf("%s must not be the filesystem root", field)
	}

	return nil
}

// Container paths the sandbox always mounts. A group's additional mount may not
// reuse one of them: the API server requires a container's mountPath values to
// be unique (ValidateVolumeMounts reports `Invalid value: ...: must be unique`
// for a duplicate), so such a group registers cleanly and then fails every
// sandbox creation with an opaque 422 while the rest of the platform keeps
// accepting messages for it — the same register-then-never-run failure
// validateGroupFolder exists to prevent.
//
// internal/sandbox builds its own mounts from these constants, so the list and
// the real mounts cannot drift apart.
const (
	SandboxWorkspaceMountPath = "/workspace"
	SandboxConfigMountPath    = "/config"
	SandboxHomeDir            = "/home/nonroot"
	SandboxSessionMountPath   = SandboxHomeDir + "/.claude"
)

// SandboxReservedMountPaths lists every container path the sandbox mounts
// itself. Additional mounts are compared exactly: a nested path such as
// /workspace/assets is a legitimate extra mount and stays permitted.
var SandboxReservedMountPaths = []string{
	SandboxWorkspaceMountPath,
	SandboxConfigMountPath,
	SandboxSessionMountPath,
}

// IsReservedSandboxMountPath reports whether the sandbox already mounts path.
func IsReservedSandboxMountPath(path string) bool {
	for _, reserved := range SandboxReservedMountPaths {
		if path == reserved {
			return true
		}
	}

	return false
}

// ValidateAllowedRoot reports whether the mount's host path sits inside one of
// the allowed roots. A host path mount is a node-level capability: the pod
// inherits whatever the kubelet can read at that path, so the path must come
// from a deployment-owned allowlist rather than from a request.
func (m AdditionalMount) ValidateAllowedRoot(roots []string) error {
	if err := m.validateStructure(); err != nil {
		return err
	}

	if len(roots) == 0 {
		return fmt.Errorf("hostPath mount %q is not permitted: no allowed mount roots configured (set SANDBOX_ALLOWED_MOUNT_ROOTS)", m.HostPath)
	}

	for _, root := range roots {
		cleanRoot := filepath.Clean(root)

		rel, err := filepath.Rel(cleanRoot, m.HostPath)
		if err != nil {
			continue
		}

		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return nil
		}
	}

	return fmt.Errorf("hostPath mount %q is outside the allowed mount roots %v", m.HostPath, roots)
}

// Group represents a registered chat group.
type Group struct {
	JID             string
	Name            string
	Folder          string
	TriggerPattern  string
	AddedAt         time.Time
	ContainerConfig *ContainerConfig
	RequiresTrigger bool
	IsMain          bool
}

// groupFolderMaxLen is the Kubernetes label-value limit. A group folder is used
// verbatim as the value of the labelGroup label that selects a group's Sandbox
// resources, so a longer value is rejected by the API server.
const groupFolderMaxLen = 63

// groupFolderRe matches exactly the characters a Kubernetes label value allows:
// alphanumeric at both ends, with [A-Za-z0-9_.-] in between. It is deliberately
// narrower than "anything but a separator", because the same string is also a
// single element of the sessions/groups PVC path (the agent container's
// SubPathExpr) and an unquoted shell word in the init container's `mkdir -p`,
// where spaces, globs and command substitutions are split and expanded.
var groupFolderRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$`)

// validateGroupFolder rejects folders that register successfully but can never
// run: a folder like "Team Alpha" passes the old non-empty check, then fails
// every sandbox creation with an opaque 422 from the Kubernetes API server,
// leaving the group listed and permanently un-runnable.
func validateGroupFolder(folder string) error {
	if len(folder) > groupFolderMaxLen {
		return fmt.Errorf("group folder %q is %d characters, the maximum is %d",
			folder, len(folder), groupFolderMaxLen)
	}

	if !groupFolderRe.MatchString(folder) {
		return fmt.Errorf("group folder %q must be a label-safe name: letters, digits, '.', '_' or '-', starting and ending with a letter or digit", folder)
	}

	return nil
}

// Validate checks that required Group fields are set and that the folder is
// usable as a label value and path element downstream.
func (g *Group) Validate() error {
	if g.JID == "" {
		return fmt.Errorf("group JID is required")
	}

	if g.Folder == "" {
		return fmt.Errorf("group folder is required")
	}

	if err := validateGroupFolder(g.Folder); err != nil {
		return err
	}

	if g.RequiresTrigger && g.TriggerPattern == "" {
		return fmt.Errorf("trigger pattern required when requires_trigger is true")
	}

	return nil
}

// Message represents a stored chat message.
type Message struct {
	ID           string
	ChatJID      string
	Sender       string
	SenderName   string
	Content      string
	Timestamp    time.Time
	IsFromMe     bool
	IsBotMessage bool
}

// Chat represents chat metadata.
type Chat struct {
	JID             string
	Name            string
	Channel         string
	IsGroup         bool
	LastMessageTime time.Time
}

// ScheduleType for scheduled tasks.
type ScheduleType string

const (
	ScheduleCron     ScheduleType = "cron"
	ScheduleInterval ScheduleType = "interval"
	ScheduleOnce     ScheduleType = "once"
)

// ContextMode for task execution.
type ContextMode string

const (
	ContextGroup    ContextMode = "group"
	ContextIsolated ContextMode = "isolated"
)

// TaskStatus for task lifecycle.
type TaskStatus string

const (
	TaskActive    TaskStatus = "active"
	TaskPaused    TaskStatus = "paused"
	TaskCompleted TaskStatus = "completed"
)

// ScheduledTask represents a scheduled task.
type ScheduledTask struct {
	ID            string
	GroupFolder   string
	ChatJID       string
	Prompt        string
	ScheduleType  ScheduleType
	ScheduleValue string
	ContextMode   ContextMode
	NextRun       *time.Time
	LastRun       *time.Time
	LastResult    *string
	Status        TaskStatus
	CreatedAt     time.Time
}

// Validate checks that the ScheduledTask has valid fields.
func (t *ScheduledTask) Validate() error {
	if t.ID == "" {
		return fmt.Errorf("task ID is required")
	}

	switch t.ScheduleType {
	case ScheduleCron:
		if _, err := CronParser.Parse(t.ScheduleValue); err != nil {
			return fmt.Errorf("invalid cron expression %q: %w", t.ScheduleValue, err)
		}
	case ScheduleInterval:
		if d, err := time.ParseDuration(t.ScheduleValue); err != nil || d <= 0 {
			return fmt.Errorf("invalid interval %q", t.ScheduleValue)
		}
	case ScheduleOnce:
		if _, err := time.Parse(time.RFC3339, t.ScheduleValue); err != nil {
			return fmt.Errorf("invalid once schedule %q: %w", t.ScheduleValue, err)
		}
	default:
		return fmt.Errorf("unknown schedule type %q", t.ScheduleType)
	}

	return nil
}

// InitialNextRun computes the first time this task should run, given the moment
// it was created. It is the creation-time counterpart of the scheduler's
// per-run advance: without it a task is persisted with a NULL next_run, and
// GetDueTasks only selects rows whose next_run is set and in the past.
func (t *ScheduledTask) InitialNextRun(now time.Time) (*time.Time, error) {
	switch t.ScheduleType {
	case ScheduleCron:
		sched, err := CronParser.Parse(t.ScheduleValue)
		if err != nil {
			return nil, fmt.Errorf("parse cron expression: %w", err)
		}

		next := sched.Next(now)

		return &next, nil

	case ScheduleInterval:
		d, err := time.ParseDuration(t.ScheduleValue)
		if err != nil {
			return nil, fmt.Errorf("parse interval: %w", err)
		}

		if d <= 0 {
			return nil, fmt.Errorf("interval %q must be positive", t.ScheduleValue)
		}

		// First run is one interval after creation, so a task created now does
		// not fire immediately on the next poll.
		next := now.Add(d)

		return &next, nil

	case ScheduleOnce:
		at, err := time.Parse(time.RFC3339, t.ScheduleValue)
		if err != nil {
			return nil, fmt.Errorf("parse once schedule: %w", err)
		}

		return &at, nil

	default:
		return nil, fmt.Errorf("unknown schedule type %q", t.ScheduleType)
	}
}

// EnsureNextRun fills in NextRun when it is unset, leaving an explicit value
// untouched. Creation paths call it so every persisted task is schedulable.
func (t *ScheduledTask) EnsureNextRun(now time.Time) error {
	if t.NextRun != nil {
		return nil
	}

	next, err := t.InitialNextRun(now)
	if err != nil {
		return fmt.Errorf("initial next run: %w", err)
	}

	t.NextRun = next

	return nil
}

// TaskRunStatus represents the outcome of a task run.
type TaskRunStatus string

const (
	RunSuccess TaskRunStatus = "success"
	RunError   TaskRunStatus = "error"
)

// TaskRunLog records a single task execution.
type TaskRunLog struct {
	ID          int64
	TaskID      string
	GroupFolder string
	RunAt       time.Time
	DurationMs  int
	Status      TaskRunStatus
	Result      *string
	Error       *string
}

// Session stores agent session continuity per group.
type Session struct {
	GroupFolder string
	SessionID   string
}

// AllowlistMode represents the action for an allowlist entry.
type AllowlistMode string

const (
	ModeTrigger AllowlistMode = "trigger"
	ModeDrop    AllowlistMode = "drop"
)

// SenderAllowlistEntry represents a sender allowlist rule.
type SenderAllowlistEntry struct {
	ID           int64
	ChatJID      string
	AllowPattern string
	Mode         AllowlistMode
}

// GroupStore handles group CRUD operations.
type GroupStore interface {
	GetGroup(ctx context.Context, jid string) (*Group, error)
	GetGroupByFolder(ctx context.Context, folder string) (*Group, error)
	ListGroups(ctx context.Context) ([]Group, error)
	UpsertGroup(ctx context.Context, g *Group) error
	DeleteGroup(ctx context.Context, jid string) error
}

// MessageStore handles message CRUD operations.
type MessageStore interface {
	StoreMessage(ctx context.Context, msg *Message) error
	StoreBatch(ctx context.Context, msgs []Message) error
	GetNewMessages(ctx context.Context, jids []string, since time.Time, limit int) ([]Message, error)
	GetMessagesSince(ctx context.Context, chatJID string, since time.Time, limit int) ([]Message, error)
	// DeleteMessage removes a single message row identified by (id, chatJID).
	// Returns nil if no row matched (idempotent).
	DeleteMessage(ctx context.Context, id, chatJID string) error
}

// ChatStore handles chat metadata operations.
type ChatStore interface {
	UpsertChat(ctx context.Context, c *Chat) error
	GetChat(ctx context.Context, jid string) (*Chat, error)
	ListChats(ctx context.Context) ([]Chat, error)
}

// TaskStore handles group-scoped scheduled task operations.
type TaskStore interface {
	// CreateTask persists a task and assigns NextRun when the caller left it
	// unset, so a newly created task becomes due without further setup.
	CreateTask(ctx context.Context, task *ScheduledTask) error
	GetTask(ctx context.Context, id, groupFolder string) (*ScheduledTask, error)
	ListTasksByGroup(ctx context.Context, groupFolder string) ([]ScheduledTask, error)
	UpdateTask(ctx context.Context, task *ScheduledTask) error
	DeleteTask(ctx context.Context, id, groupFolder string) error
	GetDueTasks(ctx context.Context) ([]ScheduledTask, error)
	LogTaskRun(ctx context.Context, log *TaskRunLog) error
	GetTaskRunLogs(ctx context.Context, taskID, groupFolder string, limit int) ([]TaskRunLog, error)
}

// AdminTaskStore provides unscoped task access for platform operations such as dashboards.
// Only admin APIs and monitoring should receive this interface.
type AdminTaskStore interface {
	ListTasks(ctx context.Context) ([]ScheduledTask, error)
}

// SessionStore handles session persistence.
type SessionStore interface {
	GetSession(ctx context.Context, groupFolder string) (*Session, error)
	UpsertSession(ctx context.Context, s *Session) error
	DeleteSession(ctx context.Context, groupFolder string) error
}

// RouterStateStore handles key-value router state.
type RouterStateStore interface {
	GetState(ctx context.Context, key string) (string, error)
	SetState(ctx context.Context, key, value string) error
}

// AllowlistStore handles sender allowlist operations.
type AllowlistStore interface {
	GetAllowlist(ctx context.Context, chatJID string) ([]SenderAllowlistEntry, error)
	UpsertAllowlistEntry(ctx context.Context, entry *SenderAllowlistEntry) error
	DeleteAllowlistEntry(ctx context.Context, id int64) error
}

// GroupActiveStore tracks which groups currently have a running agent Job.
type GroupActiveStore interface {
	MarkGroupActive(ctx context.Context, jid string) error
	MarkGroupInactive(ctx context.Context, jid string) error
	IsGroupActive(ctx context.Context, jid string) (bool, error)
	ActiveGroupCount(ctx context.Context) (int64, error)
	ActiveGroupJIDs(ctx context.Context) ([]string, error)
}

// Store combines all store interfaces.
type Store interface {
	GroupStore
	MessageStore
	ChatStore
	TaskStore
	AdminTaskStore
	SessionStore
	RouterStateStore
	AllowlistStore
	GroupActiveStore
	Close() error
}

// ContainerConfigJSON is a helper for JSON serialization in MySQL.
func ContainerConfigJSON(cc *ContainerConfig) ([]byte, error) {
	if cc == nil {
		return nil, nil
	}

	return json.Marshal(cc)
}

// ParseContainerConfig parses JSON into ContainerConfig and validates it.
func ParseContainerConfig(data []byte) (*ContainerConfig, error) {
	if len(data) == 0 {
		return nil, nil
	}

	var cc ContainerConfig
	if err := json.Unmarshal(data, &cc); err != nil {
		return nil, err
	}

	if err := cc.Validate(); err != nil {
		return nil, err
	}

	return &cc, nil
}
