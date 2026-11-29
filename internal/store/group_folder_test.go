package store

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/validate/content"
)

// TestGroupValidate_FolderIsLabelAndPathSafe is the regression guard for group
// folders that register fine and then never produce a running sandbox.
//
// Group.Folder is used verbatim in three places, none of which tolerate
// arbitrary text:
//   - it is the value of the labelGroup label on every Sandbox resource, so it
//     must be a valid Kubernetes label value (<=63 chars, [A-Za-z0-9_.-], and
//     alphanumeric at both ends);
//   - it is a single element of a shared PVC path via the agent container's
//     SubPathExpr, so a separator or ".." would point at another group's
//     directory;
//   - it is interpolated unquoted into the init container's `mkdir -p` shell
//     command, so spaces, globs and metacharacters are word-split.
//
// A folder such as "Team Alpha" was therefore accepted by RegisterGroup and
// then failed every sandbox creation with an opaque 422 from the API server,
// leaving the group registered, listed and permanently un-runnable.
func TestGroupValidate_FolderIsLabelAndPathSafe(t *testing.T) {
	cases := []struct {
		name   string
		folder string
		want   bool // true = accepted
	}{
		{name: "plain", folder: "team", want: true},
		{name: "mixed case", folder: "Team_Alpha", want: true},
		{name: "dotted and dashed", folder: "team.alpha-1", want: true},
		{name: "single char", folder: "a", want: true},
		{name: "max length", folder: strings.Repeat("a", 63), want: true},

		{name: "empty", folder: "", want: false},
		{name: "space", folder: "Team Alpha", want: false},
		{name: "slash", folder: "team/alpha", want: false},
		{name: "parent traversal", folder: "../../etc", want: false},
		{name: "dot", folder: ".", want: false},
		{name: "dotdot", folder: "..", want: false},
		{name: "leading hyphen", folder: "-team", want: false},
		{name: "trailing underscore", folder: "team_", want: false},
		{name: "glob", folder: "*", want: false},
		{name: "shell substitution", folder: "a$(id)", want: false},
		{name: "too long", folder: strings.Repeat("a", 64), want: false},
		{name: "unicode", folder: "tým", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := &Group{
				JID:    "tui:test",
				Folder: tc.folder,
			}

			err := g.Validate()

			if tc.want && err != nil {
				t.Fatalf("Validate() = %v, want folder %q accepted", err, tc.folder)
			}

			if !tc.want && err == nil {
				t.Fatalf("Validate() = nil, want folder %q rejected", tc.folder)
			}
		})
	}
}

// TestGroupValidate_FolderMatchesKubernetesLabelValue pins the accepted set to
// the exact constraint the Sandbox resources impose, so the validator cannot
// drift away from what the API server accepts (a folder accepted here but
// rejected there is the failure this change exists to prevent).
func TestGroupValidate_FolderMatchesKubernetesLabelValue(t *testing.T) {
	corpus := []string{
		"team", "Team_Alpha", "team.alpha-1", "a", "0", "a.b", "A_B-C",
		"Team Alpha", "team/alpha", "../x", ".", "..", "-team", "team_", "_team",
		"*", "a$(id)", "tým", strings.Repeat("a", 62), strings.Repeat("a", 63),
		strings.Repeat("a", 64),
	}

	for _, folder := range corpus {
		if folder == "" {
			continue
		}

		k8sValid := len(content.IsLabelValue(folder)) == 0
		ours := (&Group{JID: "j", Folder: folder}).Validate() == nil

		if ours != k8sValid {
			t.Errorf("folder %q: Validate() accepted=%v, Kubernetes label value valid=%v",
				folder, ours, k8sValid)
		}
	}
}
