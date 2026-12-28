//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One tool and the result it must return to the scripted model and client.
type userBotFileStep struct {
	id, name, result string
	args             map[string]any
	failed           bool
}

// Each next model call depends on the previous tool's actual result.
func userBotFileTurns(t testing.TB, prompt, answer string, steps []userBotFileStep) []*computetest.ScriptedTurn {
	t.Helper()
	usage := &sidecar.InferUsage{InputTokens: 13, OutputTokens: 5}
	match := &computetest.ScriptedMatch{UserText: prompt}
	turns := make([]*computetest.ScriptedTurn, 0, len(steps)+1)
	for _, step := range steps {
		args, err := json.Marshal(step.args)
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, &computetest.ScriptedTurn{Match: match, Usage: usage,
			ToolCalls: []*computetest.ScriptedToolCall{{Id: step.id, Name: step.name, Arguments: string(args)}}})
		match = &computetest.ScriptedMatch{ToolCallId: step.id, ToolResultText: step.result}
	}
	return append(turns, &computetest.ScriptedTurn{Match: match, Text: []string{answer}, Usage: usage})
}

// Installs only an in-process synthetic model behind the normal inference router.
func newUserBotFileModel(t testing.TB, turns []*computetest.ScriptedTurn) *computetest.ScriptedModel {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// Where core's Harness makes its agents' folders: in the device's own state where its store is on the disk, as every app's
// is, and else in the directory that the case's host names (DESIGN-COMPUTE.md §7.5, owner decision 1169).
func agentFoldersParent(t testing.TB, core *sidecar.Sidecar) string {
	t.Helper()
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	return harness.WorkspaceParentForTest()
}

// What stands in parent, the folder that a Harness makes its agents' folders in. An agent's folder has its lock file
// beside it for as long as it stands (DESIGN-COMPUTE.md §7.5), and the two are one entry here, the folder's. A lock file
// that is left without its folder is an entry of its own.
//
// The directory in a device's own state is made with its first agent's folder, so before that there is none.
func agentFolders(parent string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(entries), func(entry os.DirEntry) bool {
		name, locks := strings.CutSuffix(entry.Name(), ".lock")
		return locks && entry.Type().IsRegular() && strings.HasPrefix(name, "ur-harness-") &&
			slices.ContainsFunc(entries, func(folder os.DirEntry) bool { return folder.IsDir() && folder.Name() == name })
	}), nil
}

// Supplies the terminal's temporary desktop workspace parent.
type userBotFileWorkspace string

// The test owns this directory and only the Harness creates workspaces in it.
func (self userBotFileWorkspace) WorkspaceDirectory() string { return string(self) }

// The terminal uses the desktop workspace cap.
func (self userBotFileWorkspace) Mobile() bool { return false }

// The user's terminal stays in the foreground for this run.
func (self userBotFileWorkspace) Foreground() bool { return true }
