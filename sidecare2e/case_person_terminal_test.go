//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// The person runs command at a terminal, reads text above its prompt and types answer: how `ur approve <id>` takes a
// decision, since it reads /dev/tty and never its input. It returns what the command wrote to its output, and a refusal's
// exit. The prompt before its text, or a command that asks nothing, fails the test.
func (self *casePerson) says(t testing.TB, device string, command *exec.Cmd, text string, prompt string, answer string) (string, error) {
	t.Helper()
	call := "says " + answer + " to " + prompt
	if strings.TrimSpace(text) == "" || prompt == "" {
		err := &sidecartest.CaseUnscriptedError{Piece: self.name, Call: call, Why: "the case does not say what the person reads first"}
		self.log.Add(self.name, call, device, err)
		t.Fatal(err)
	}
	output, err := answerUserCliPrompt(t, command, text, prompt, answer, func() {
		if self.screens != nil {
			self.screens.Showed(device, "prompt", text+"\n"+prompt)
		}
	})
	if self.screens != nil {
		self.screens.Showed(device, "terminal", string(output))
	}
	self.log.Add(self.name, call, device, err)
	return string(output), err
}
