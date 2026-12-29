//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The folders agents' workspaces stand in (DESIGN-COMPUTE 7.5, 24.7; owner decisions 1168 and 1169): each has its lock
// file beside it for as long as it stands, and a device that keeps its state on the disk has them there, whatever
// directory its app names.
package sidecare2e

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// What a workspace's folder is called, and what the name of its lock file adds.
var userWorkspaceName = regexp.MustCompile(`^ur-harness-[0-9a-f]{16}$`)

const userWorkspaceLock = ".lock"

// Where core's agents have their workspaces from now on.
func userWorkspaceParent(t testing.TB, core *sidecar.Sidecar) string {
	t.Helper()
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	return harness.WorkspaceParentForTest()
}

// The workspaces in parent, by their whole paths, none where nothing made parent yet. Anything else that stands there is
// an error, and so is a workspace without its lock file.
func userWorkspacesIn(parent string) ([]string, error) {
	entries, err := os.ReadDir(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	workspaces := []string{}
	for _, entry := range entries {
		name, locks := strings.CutSuffix(entry.Name(), userWorkspaceLock)
		if !userWorkspaceName.MatchString(name) || locks == entry.IsDir() {
			return nil, fmt.Errorf("%s stands among the workspaces", entry.Name())
		}
		if locks {
			continue
		}
		// the lock file is made before its folder and goes after it, so a folder without one has just gone itself
		workspace := filepath.Join(parent, name)
		if _, err := os.Lstat(workspace + userWorkspaceLock); err != nil {
			if _, gone := os.Lstat(workspace); errors.Is(gone, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("the workspace %s has no lock file: %w", name, err)
		}
		workspaces = append(workspaces, workspace)
	}
	return workspaces, nil
}

// The same for a test that can't go on without them.
func userWorkspaces(t testing.TB, parent string) []string {
	t.Helper()
	workspaces, err := userWorkspacesIn(parent)
	if err != nil {
		t.Fatal(err)
	}
	return workspaces
}

// The one workspace in parent that known doesn't hold.
func userOneWorkspace(parent string, known ...string) (string, error) {
	workspaces, err := userWorkspacesIn(parent)
	if err != nil {
		return "", err
	}
	workspaces = slices.DeleteFunc(workspaces, func(workspace string) bool { return slices.Contains(known, workspace) })
	if len(workspaces) != 1 {
		return "", fmt.Errorf("%d new workspaces, not one", len(workspaces))
	}
	return workspaces[0], nil
}

// The workspace of core's open agent, which stands with its lock file where the device keeps them.
func userAgentWorkspace(t testing.TB, core *sidecar.Sidecar, agentId sidecar.Id) string {
	t.Helper()
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	workspace := harness.AgentWorkspaceForTest(agentId)
	if workspace == "" || !slices.Contains(userWorkspaces(t, harness.WorkspaceParentForTest()), workspace) {
		t.Fatalf("the agent's workspace %q isn't among its device's", workspace)
	}
	return workspace
}

// Whether name is a workspace's lock file's, which holds nothing an agent or a person wrote.
func userWorkspaceLocks(name string) bool {
	workspace, locks := strings.CutSuffix(name, userWorkspaceLock)
	return locks && userWorkspaceName.MatchString(workspace)
}

// Holds a closed agent's workspace to having gone, its lock file with it.
func userWorkspaceGone(t testing.TB, workspace string) {
	t.Helper()
	for _, path := range []string{workspace, workspace + userWorkspaceLock} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s stands after its agent closed: %v", filepath.Base(path), err)
		}
	}
}
