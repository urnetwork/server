//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What the person of a case types at a terminal, for the case's public example (sidecar/caseexample). Every fixture
// that builds a person's command passes it through caseTyped, and one that reads what the command left on the terminal
// passes that through casePrinted. The case's close hears both beside what the devices show, and writes them as it ends
// where the run asks for records. Neither changes the command, and neither fails.

package sidecare2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/caseexample"
)

// One command of the person, by its number in the case's record.
type caseTypedCommand struct {
	number int
	home   string
}

// Says to the running case that the person types command. Answers command.
func caseTyped(command *exec.Cmd) *exec.Cmd {
	closing := caseCloseRunning.Load()
	if closing == nil || len(command.Args) == 0 {
		return command
	}
	home := command.Dir
	for _, variable := range command.Env {
		if value, found := strings.CutPrefix(variable, "HOME="); found {
			home = value
		}
	}
	args := append([]string{filepath.Base(command.Args[0])}, command.Args[1:]...)
	if command.Args[0] == os.Getenv("UR_S5_NATIVE_BINARY") {
		// the build under test may have its version or platform in its name
		args[0] = "ur"
	}
	typed := &caseTypedCommand{number: closing.Steps().Typed(home, args), home: home}
	closing.stateLock.Lock()
	defer closing.stateLock.Unlock()
	if closing.typedCommands == nil {
		closing.typedCommands = map[*exec.Cmd]*caseTypedCommand{}
	}
	closing.typedCommands[command] = typed
	return command
}

// Says to the running case what command left on its terminal. A command that the person didn't type in this case is
// passed over.
func casePrinted(command *exec.Cmd, text string) {
	closing := caseCloseRunning.Load()
	if closing == nil || text == "" {
		return
	}
	typed := func() *caseTypedCommand {
		closing.stateLock.Lock()
		defer closing.stateLock.Unlock()
		return closing.typedCommands[command]
	}()
	if typed != nil {
		closing.Steps().Printed(typed.home, typed.number, text)
	}
}

// What the person of a case sees that has no world, and so no close: an installer's case. The case says it by Shown, and
// this leaves the record as the test ends, where the run asks for records. It changes nothing in the case and fails nothing.
func newCaseSeen(t *testing.T, caseId string) *caseexample.Recorder {
	seen := caseexample.NewRecorder()
	if records := os.Getenv(caseexample.RecordsEnv); records != "" {
		t.Cleanup(func() {
			record := seen.Record()
			record.Case, record.Test, record.Passed = caseId, t.Name(), !t.Failed() && !t.Skipped()
			if err := record.Write(records); err != nil {
				t.Logf("%s: the case's record: %v", caseId, err)
			}
		})
	}
	return seen
}
