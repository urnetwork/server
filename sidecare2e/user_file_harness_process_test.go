//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The recorded harness's own Edit, beside its Read and Write (user_open_attached_test.go), which ur hears of only from the
// hooks it installed: FILE-3's attached session.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The call has the model edit the file at the path in Text: old_string of Args becomes new_string.
const userFile3EditOp = "edit-file"

// Edits the file, keeps the call and its result in the transcript, and tells the hooks before and after.
func (self *userFlHarness) editFile(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	self.calls++
	callId, path := fmt.Sprintf("call_%s_%d", self.sessionId, self.calls), filepath.Join(self.project, filepath.FromSlash(call.Text))
	before, _ := call.Args["old_string"].(string)
	after, _ := call.Args["new_string"].(string)
	input := map[string]any{"file_path": path, "old_string": before, "new_string": after}
	if err := self.keep(userFlHarnessBlock{role: "assistant", kind: "call", callId: callId, tool: "Edit", args: input}); err != nil {
		return err
	}
	fields := map[string]any{"tool_name": "Edit", "tool_use_id": callId, "tool_input": input}
	if printed, err := self.hook(ctx, "PreToolUse", fields); err != nil || printed != "" {
		return errors.Join(err, fmt.Errorf("the PreToolUse hook held the edit of %s: %s", call.Text, printed))
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.Count(string(content), before) != 1 {
		return fmt.Errorf("%s does not hold %q once", path, before)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(content), before, after, 1)), 0o600); err != nil {
		return err
	}
	result := "The file " + path + " has been updated."
	fields["tool_response"] = map[string]any{"filePath": path, "oldString": before, "newString": after, "originalFile": string(content), "replaceAll": false}
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "result", callId: callId, text: result}); err != nil {
		return err
	}
	if _, err := self.hook(ctx, "PostToolUse", fields); err != nil {
		return err
	}
	return self.ask(ctx, reply)
}
