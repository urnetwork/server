//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// A computer that sleeps and wakes (INTEGRATION.md 10.8 item 2): the kernel stops its daemon's process and lets it run
// on, as a suspended laptop's does. Its connections stay open and unserved, its timers and its clock come back late.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"
)

// How a device's process is put to sleep and woken.
type caseComputerSettings struct {
	// How long the kernel may take to stop or resume the process, and how often its state, which has no event, is
	// read.
	StateTimeout  time.Duration
	StateInterval time.Duration
}

func defaultCaseComputerSettings() *caseComputerSettings {
	return &caseComputerSettings{StateTimeout: 10 * time.Second, StateInterval: 2 * time.Millisecond}
}

// One computer, by the process its case started for it.
type caseComputer struct {
	name     string
	process  *os.Process
	settings *caseComputerSettings
	log      *sidecartest.CaseLog
	asleep   bool
}

// command must have started. One still asleep when the case ends is resumed, so it can be stopped.
func newCaseComputer(t testing.TB, closing *caseClose, name string, command *exec.Cmd, settings *caseComputerSettings) *caseComputer {
	t.Helper()
	if settings == nil {
		settings = defaultCaseComputerSettings()
	}
	if command.Process == nil {
		t.Fatal(&sidecartest.CaseUnscriptedError{Piece: name, Call: "new", Why: "its process has not started"})
	}
	log := sidecartest.NewCaseLog()
	if closing != nil {
		log = closing.Log()
	}
	self := &caseComputer{name: name, process: command.Process, settings: settings, log: log}
	t.Cleanup(func() {
		if self.asleep {
			self.process.Signal(syscall.SIGCONT)
		}
	})
	return self
}

// The state letter of the kernel's own record: T for stopped, Z for one that has ended.
func (self *caseComputer) state() (byte, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", self.process.Pid))
	if err != nil {
		return 0, err
	}
	// the program's name is in parentheses, and may hold any byte
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 || len(stat) < end+3 {
		return 0, fmt.Errorf("the kernel's record of %s does not parse", self.name)
	}
	return stat[end+2], nil
}

// Sends the process signal and waits until the kernel shows it asleep or awake. A process that already is, or that has
// ended, fails the step.
func (self *caseComputer) signal(ctx context.Context, call string, signal syscall.Signal, asleep bool) error {
	err := func() error {
		if self.asleep == asleep {
			return &sidecartest.CaseUnscriptedError{Piece: self.name, Call: call, Why: "it already is"}
		}
		if state, err := self.state(); err != nil || state == 'Z' || state == 'X' {
			return &sidecartest.CaseUnscriptedError{Piece: self.name, Call: call, Why: "its process has ended"}
		}
		if err := self.process.Signal(signal); err != nil {
			return err
		}
		self.asleep = asleep
		wait, cancel := context.WithTimeout(ctx, self.settings.StateTimeout)
		defer cancel()
		for {
			state, err := self.state()
			if err != nil {
				return err
			}
			if (state == 'T') == asleep {
				return nil
			}
			select {
			case <-time.After(self.settings.StateInterval):
			case <-wait.Done():
				return fmt.Errorf("%s is in state %c after %s: %w", self.name, state, call, wait.Err())
			}
		}
	}()
	self.log.Add(self.name, call, "", err)
	return err
}

func (self *caseComputer) sleep(ctx context.Context) error {
	return self.signal(ctx, "sleep", syscall.SIGSTOP, true)
}

func (self *caseComputer) wake(ctx context.Context) error {
	return self.signal(ctx, "wake", syscall.SIGCONT, false)
}

// A stopped process answers nothing until it wakes, and then answers what was asked meanwhile.
func TestE2eCaseComputerSleepsAndWakes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "cat")
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	computer := newCaseComputer(t, nil, "laptop", command, nil)
	answers := bufio.NewReader(output)
	ask := func(text string) {
		t.Helper()
		if _, err := io.WriteString(input, text+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	requireAnswer := func(want string) {
		t.Helper()
		if line, err := answers.ReadString('\n'); err != nil || line != want+"\n" {
			t.Fatalf("the laptop answered %q, %v, want %q", line, err, want)
		}
	}
	ask("awake")
	requireAnswer("awake")
	if err := computer.wake(ctx); err == nil {
		t.Fatal("a computer that is awake was woken")
	}
	if err := computer.sleep(ctx); err != nil {
		t.Fatal(err)
	}
	ask("asked while asleep")
	if err := output.(*os.File).SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if line, err := answers.ReadString('\n'); !os.IsTimeout(err) {
		t.Fatalf("a sleeping computer answered %q, %v", line, err)
	}
	if state, err := computer.state(); err != nil || state != 'T' {
		t.Fatalf("the sleeping computer's process is in state %c, %v", state, err)
	}
	if err := output.(*os.File).SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := computer.wake(ctx); err != nil {
		t.Fatal(err)
	}
	requireAnswer("asked while asleep")
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := computer.sleep(ctx); err == nil {
		t.Fatal("a computer whose process has ended was put to sleep")
	}
	if calls := computer.log.Calls(); len(calls) != 4 || calls[1].Err != "" || calls[3].Err == "" {
		t.Errorf("the log keeps %v", calls)
	}
}
