package sandbox

import (
	"sort"
	"strings"
	"testing"

	"github.com/johanssonvincent/kraclaw/internal/store"
)

// The guard in store.ContainerConfig.Validate has to mirror the sandbox's own
// mount set exactly. If they drift, a group can either mount over a path that
// is not guarded (and fail every sandbox creation) or be blocked from a path
// that is actually free.
func TestBuildSandbox_ReservedPathsMatchItsOwnMounts(t *testing.T) {
	ctrl := newTestController()

	sb, err := ctrl.buildSandbox("test-group-sandbox", SandboxConfig{
		GroupFolder: "test-group",
		GroupJID:    "123@g.us",
	})
	if err != nil {
		t.Fatalf("buildSandbox: %v", err)
	}

	var mounted []string

	for _, mnt := range sb.Spec.PodTemplate.Spec.Containers[0].VolumeMounts {
		mounted = append(mounted, mnt.MountPath)
	}

	sort.Strings(mounted)

	reserved := append([]string(nil), store.SandboxReservedMountPaths...)
	sort.Strings(reserved)

	if strings.Join(mounted, ",") != strings.Join(reserved, ",") {
		t.Fatalf("sandbox mounts %v but the reserved list is %v: a group could mount over a path that is not guarded, or be blocked from one that is free",
			mounted, reserved)
	}
}

// A group's additional mount may not reuse a path the sandbox already mounts:
// the pod template would carry two VolumeMounts with the same mountPath, which
// the API server rejects with a Duplicate-value error, so the sandbox never
// becomes ready and the group silently stops running.
func TestSandboxConfig_ValidateRejectsReservedContainerPath(t *testing.T) {
	for _, reserved := range store.SandboxReservedMountPaths {
		t.Run(reserved, func(t *testing.T) {
			cfg := SandboxConfig{
				GroupFolder: "test-group",
				GroupJID:    "123@g.us",
				ContainerConfig: &store.ContainerConfig{
					AdditionalMounts: []store.AdditionalMount{
						{HostPath: "/data/assets", ContainerPath: reserved},
					},
				},
				AllowedMountRoots: []string{"/data/assets"},
			}

			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected a validation error for containerPath %q, got nil", reserved)
			}

			if !strings.Contains(err.Error(), "already mounted by the sandbox") {
				t.Fatalf("error does not explain the collision: %v", err)
			}
		})
	}
}

// A path nested inside a mounted volume is a legitimate extra mount: only an
// exact duplicate makes the pod invalid.
func TestSandboxConfig_ValidateAcceptsNestedContainerPath(t *testing.T) {
	cfg := SandboxConfig{
		GroupFolder: "test-group",
		GroupJID:    "123@g.us",
		ContainerConfig: &store.ContainerConfig{
			AdditionalMounts: []store.AdditionalMount{
				{HostPath: "/data/assets", ContainerPath: store.SandboxWorkspaceMountPath + "/assets"},
			},
		},
		AllowedMountRoots: []string{"/data/assets"},
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error for a nested mount path: %v", err)
	}
}
