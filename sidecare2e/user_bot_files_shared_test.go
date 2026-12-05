//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"encoding/json"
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

// Looks up the run opened through the phone SDK.

// Supplies the terminal's temporary desktop workspace parent.
type userBotFileWorkspace string

// The test owns this directory and only the Harness creates workspaces in it.
func (self userBotFileWorkspace) WorkspaceDirectory() string { return string(self) }

// The terminal uses the desktop workspace cap.
func (self userBotFileWorkspace) Mobile() bool { return false }

// The user's terminal stays in the foreground for this run.
func (self userBotFileWorkspace) Foreground() bool { return true }

// Checks the run-owned directory exists while open and is removed on close.
