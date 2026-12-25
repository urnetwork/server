//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A person at a terminal: what a command prompts for there and what they type, both heard for the shared close. `ur
// approve` reads /dev/tty and never its input, so a case can't answer it any other way.

package sidecare2e

import (
	"errors"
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

// A person at a terminal reads what a command is about to do and answers it there: yes lets it act, no stops it, and
// the close hears both prompts and both outputs.
func TestE2eCasePersonAnswersAtATerminal(t *testing.T) {
	closing := newCaseClose(t, "HARNESS-5", nil)
	dana := newCasePerson(closing, "dana", nil)
	const about = "this removes the phone lost-phone"
	const script = `printf '%s\nRemove it? ' "$1" >/dev/tty
read -r answer </dev/tty
if [ "$answer" = y ]; then echo "removed lost-phone"; else echo "nothing changed"; exit 3; fi`
	ask := func() *exec.Cmd { return exec.Command("/bin/sh", "-c", script, "remove", about) }

	output, err := dana.says(t, "laptop", ask(), about, "Remove it?", "y")
	if err != nil || output != "removed lost-phone\n" {
		t.Fatalf("the command she approved said %q: %v", output, err)
	}
	closing.Screens().Says("laptop", "prompt", about)
	closing.Screens().Says("laptop", "terminal", "removed lost-phone")
	var exit *exec.ExitError
	output, err = dana.says(t, "laptop", ask(), about, "Remove it?", "n")
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || output != "nothing changed\n" {
		t.Fatalf("the command she declined said %q: %v", output, err)
	}
	closing.Screens().Says("laptop", "terminal", "nothing changed")
	closing.leaveOut("the piece's own test runs no world", sidecartest.CaseCheckPrivacy, sidecartest.CaseCheckMetadata,
		sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord, sidecartest.CaseCheckSurprises)
	closing.TurnOn(sidecartest.CaseCheckScreen, sidecartest.CaseCheckLeftovers, sidecartest.CaseCheckBounds,
		sidecartest.CaseCheckReplay)
	closing.CheckWorld(t.Context())
}
