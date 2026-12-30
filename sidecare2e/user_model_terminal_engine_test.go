//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-2's engine helper: this test binary started as ur-engine, and what its confinement lets it reach.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	userModelEngineEnv          = "UR_E2E_MODEL_ENGINE"
	userModelEngineReach        = "Report what this engine can reach: "
	userModelEngineHold         = "Hold this answer until it is stopped."
	userModelEngineHolding      = "holding "
	userModelTerminalSecondPart = "fixture-second"
	userModelTerminalSecond     = "local-" + userModelTerminalSecondPart + "-off"
	// How many descriptor numbers the engine looks at: far more than its table holds, which the kernel's FDSize says.
	userModelEngineDescriptorSlots = 65536
	userModelEngineSocket          = "socket"
)

// What one engine process tried from inside its confinement, each by its error
// or "ok".
type userModelEngineProbe struct {
	// Asked of it.
	Address string   `json:"address,omitempty"`
	Read    []string `json:"read,omitempty"`
	Write   []string `json:"write,omitempty"`
	// Answered by it.
	Model   string            `json:"model,omitempty"`
	Sockets map[string]string `json:"sockets,omitempty"`
	Files   map[string]string `json:"files,omitempty"`
	// Its process, and what each descriptor open in it is: only it can look, since its memory and with it /proc/<pid>/fd
	// are closed to every other program of the person's (PR_SET_DUMPABLE 0).
	Pid         int            `json:"pid,omitempty"`
	Descriptors map[int]string `json:"descriptors,omitempty"`
}

// Tries, from inside the confinement, what the engine must not be able to do.
func (self *userModelEngineProbe) run(model string) {
	said := func(err error) string {
		switch {
		case err == nil:
			return "ok"
		case errors.Is(err, os.ErrPermission):
			return "denied"
		}
		return err.Error()
	}
	self.Model = model
	self.Sockets, self.Files = map[string]string{}, map[string]string{}
	for name, domain := range map[string]int{"inet": syscall.AF_INET, "inet6": syscall.AF_INET6, "unix": syscall.AF_UNIX, "netlink": syscall.AF_NETLINK, "packet": syscall.AF_PACKET} {
		fd, err := syscall.Socket(domain, syscall.SOCK_DGRAM, 0)
		if err == nil {
			syscall.Close(fd)
		}
		self.Sockets[name] = said(err)
	}
	connection, err := net.Dial("tcp", self.Address)
	if err == nil {
		connection.Close()
	}
	self.Sockets["dial"] = said(err)
	for _, path := range append([]string{model}, self.Read...) {
		file, err := os.Open(path)
		if err == nil {
			file.Close()
		}
		self.Files["read "+path] = said(err)
	}
	for _, path := range self.Write {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
		if err == nil {
			file.Close()
		}
		self.Files["write "+path] = said(err)
	}
	// last, so that it finds what any of the tries above left open; its own /proc is outside what it may read
	self.Pid, self.Descriptors = os.Getpid(), map[int]string{}
	for descriptor := range userModelEngineDescriptorSlots {
		var stat syscall.Stat_t
		switch err := syscall.Fstat(descriptor, &stat); {
		case errors.Is(err, syscall.EBADF):
		case err != nil:
			self.Descriptors[descriptor] = err.Error()
		case stat.Mode&syscall.S_IFMT == syscall.S_IFSOCK:
			self.Descriptors[descriptor] = userModelEngineSocket
		default:
			self.Descriptors[descriptor] = "ok"
		}
	}
}

// Not a test. MODEL-2 starts this binary as ur-engine, and it serves the
// confined helper's protocol over this script.
func TestUserModelEngineFixture(t *testing.T) {
	if os.Getenv(userModelEngineEnv) != "1" {
		return
	}
	var answered atomic.Bool
	sidecar.ServeInferEngineFixtureForTest(func(message *sidecar.InferEngineFixtureMessage, emit func(string)) (*sidecar.InferEngineFixtureAnswer, error) {
		if request, ok := strings.CutPrefix(message.Text, userModelEngineReach); ok {
			probe := &userModelEngineProbe{}
			if err := json.Unmarshal([]byte(request), probe); err != nil {
				return nil, err
			}
			probe.run(message.Model)
			report, err := json.Marshal(probe)
			if err != nil {
				return nil, err
			}
			emit(string(report))
			return &sidecar.InferEngineFixtureAnswer{Usage: sidecar.InferUsage{InputTokens: 8, OutputTokens: 8}}, nil
		}
		switch {
		// A lost GPU ends the process that had answered before. A fresh helper
		// answers the same message, so the caller's one retry shows.
		case strings.Contains(message.Text, userModelTerminalRetry) && answered.Load():
			emit("partial fixture answer")
			os.Exit(3)
		case message.Role == "tool":
			if !strings.Contains(message.Text, userModelTerminalNote) {
				return nil, errors.New("the local helper received the wrong workspace result")
			}
			answered.Store(true)
			emit(userModelTerminalAnswer)
			return &sidecar.InferEngineFixtureAnswer{Usage: sidecar.InferUsage{InputTokens: 12, OutputTokens: 6}}, nil
		case message.Tools && strings.Contains(message.Text, userModelTerminalRead):
			return &sidecar.InferEngineFixtureAnswer{ToolName: "read", ToolArguments: `{"path":"terminal-note.txt"}`,
				Usage: sidecar.InferUsage{InputTokens: 10, OutputTokens: 4}}, nil
		case message.Text == userModelEngineHold:
			emit(fmt.Sprintf("%s%d\n", userModelEngineHolding, os.Getpid()))
			<-message.Canceled
			return nil, nil
		}
		answered.Store(true)
		emit(fmt.Sprintf("engine %d: ", os.Getpid()))
		emit("echo: ")
		emit(message.Text)
		return &sidecar.InferEngineFixtureAnswer{Usage: sidecar.InferUsage{InputTokens: 8, OutputTokens: 4}}, nil
	})
}

// The running engine cannot open a socket, read what is not its model or its
// library, or write anywhere, and holds no socket. The kernel's own view of the
// process agrees, and no other program looks into it.
func checkUserModelEngineReach(t testing.TB, ctx context.Context, terminal *userGatewayCli, pid int, modelSha256 string, engineDirectory string, library string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	reached := make(chan struct{}, 1)
	go func() {
		if connection, err := listener.Accept(); err == nil {
			connection.Close()
			reached <- struct{}{}
		}
	}()
	private := filepath.Join(t.TempDir(), "private-note.txt")
	if err := os.WriteFile(private, []byte("Synthetic private note.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	modelDirectory := filepath.Join(filepath.Dir(engineDirectory), "models")
	probe := &userModelEngineProbe{
		Address: listener.Addr().String(),
		Read:    []string{private, "/etc/passwd", terminal.executable, terminal.home, userModelTerminalBeside(library)},
		Write:   []string{private, filepath.Join(modelDirectory, "added"), filepath.Join(engineDirectory, "added"), "/tmp/ur-engine-added"},
	}
	request, err := json.Marshal(probe)
	if err != nil {
		t.Fatal(err)
	}
	output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+userLocalModel, userModelEngineReach+string(request)))
	report := &userModelEngineProbe{}
	if err != nil || json.Unmarshal(bytes.TrimSpace(output), report) != nil {
		t.Fatalf("the engine did not report its reach: %v\n%s", err, output)
	}
	if len(report.Sockets) != 6 {
		t.Fatalf("the engine tried %d kinds of socket: %s", len(report.Sockets), output)
	}
	for name, result := range report.Sockets {
		if result != "denied" {
			t.Errorf("the engine's %s socket: %s", name, result)
		}
	}
	if len(report.Files) != 1+len(probe.Read)+len(probe.Write) {
		t.Fatalf("the engine tried %d files: %s", len(report.Files), output)
	}
	for name, result := range report.Files {
		want := "denied"
		if name == "read "+report.Model {
			want = "ok"
		}
		if result != want {
			t.Errorf("the engine's %s: %s, want %s", name, result, want)
		}
	}
	if filepath.Dir(report.Model) != modelDirectory {
		t.Errorf("the engine loaded a model outside its folder for %s: %s", modelSha256, report.Model)
	}
	select {
	case <-reached:
		t.Error("the engine reached a listener on this machine")
	default:
	}

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil || !bytes.Contains(status, []byte("\nNoNewPrivs:\t1\n")) || !bytes.Contains(status, []byte("\nSeccomp:\t2\n")) {
		t.Fatalf("the kernel does not hold engine %d confined: %v\n%s", pid, err, status)
	}
	if report.Pid != pid {
		t.Fatalf("engine %d reported its reach, not engine %d", report.Pid, pid)
	}
	slots := 0
	for _, line := range strings.Split(string(status), "\n") {
		if count, ok := strings.CutPrefix(line, "FDSize:"); ok {
			slots, err = strconv.Atoi(strings.TrimSpace(count))
		}
	}
	if err != nil || slots <= 0 || userModelEngineDescriptorSlots < slots {
		t.Fatalf("engine %d looked at %d descriptors, and the kernel keeps %d for it: %v", pid, userModelEngineDescriptorSlots, slots, err)
	}
	// the pipes it is asked and answers on
	for _, descriptor := range []int{0, 1} {
		if _, ok := report.Descriptors[descriptor]; !ok {
			t.Fatalf("engine %d did not find its own descriptor %d: %v", pid, descriptor, report.Descriptors)
		}
	}
	for descriptor, kind := range report.Descriptors {
		if kind != "ok" {
			t.Errorf("engine %d holds descriptor %d, want no socket: %s", pid, descriptor, kind)
		}
	}
	// root may look into any process
	if _, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); os.Geteuid() != 0 && !errors.Is(err, os.ErrPermission) {
		t.Errorf("another program of the person's looked into engine %d, whose memory holds the conversation: %v", pid, err)
	}
	t.Log("the engine reached no socket and no file but its model")
}

// Two models asked at once on a device whose memory holds one. The second is
// refused while the first answers, and takes its place once the first is done.
func shareUserModelTerminalMemory(t testing.TB, ctx context.Context, terminal *userGatewayCli) {
	t.Helper()
	output, err := terminal.command(ctx, terminal.executable, "models", "pull", userModelTerminalSecond).CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte(userModelTerminalSecond+" is on this device")) {
		t.Fatalf("pull the second model: %v\n%s", err, output)
	}
	infer := func(model, prompt string) *exec.Cmd {
		return terminal.command(ctx, terminal.executable, "infer", "--model="+model, prompt)
	}

	holding := infer(userLocalModel, userModelEngineHold)
	holding.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := holding.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holding.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		holding.Process.Kill()
		holding.Wait()
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	var held int
	if _, scanErr := fmt.Sscanf(line, userModelEngineHolding+"%d", &held); err != nil || scanErr != nil {
		t.Fatalf("the first model did not start its answer: %q, %v", line, err)
	}
	gone := checkDue22Engine(t, held)
	output, err = runUserCliWithoutTty(infer(userModelTerminalSecond, "Answer beside the first model."))
	if err == nil || !bytes.Contains(output, []byte("capacity")) || !bytes.Contains(output, []byte("memory does not hold the model beside")) {
		t.Fatalf("a second model beside the one that fills the memory: %v\n%s", err, output)
	}
	if err := syscall.Kill(held, 0); err != nil {
		t.Fatalf("the second model's request ended the first's engine: %v", err)
	}
	if err := holding.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	holding.Wait()

	// The first model's next call waits for the stopped one, so it is idle after.
	first := inferUserModelTerminal(t, ctx, terminal, "Answer after the stopped one.")
	second := inferUserModelTerminalOn(t, ctx, terminal, userModelTerminalSecond, "Answer in the first model's place.")
	if first != held || second == first {
		t.Fatalf("the models answered on engines %d, %d and %d", held, first, second)
	}
	if err := syscall.Kill(first, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the first model stayed loaded beside the second: %v", err)
	}
	gone()
	if again := inferUserModelTerminal(t, ctx, terminal, "Answer on the first model again."); again == first || again == second {
		t.Fatalf("the first model came back on engine %d", again)
	}
	t.Log("the device loaded one model at a time, and refused the second while the first answered")
}
