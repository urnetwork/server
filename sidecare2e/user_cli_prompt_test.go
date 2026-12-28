//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/creack/pty"
)

// Answers a local CLI prompt only after its full text appears on the controlling terminal.
// Stdout is collected separately, and a normal nonzero CLI exit is returned to the caller.
func answerUserCliPrompt(t testing.TB, cmd *exec.Cmd, text, prompt, answer string, beforeAnswer func()) ([]byte, error) {
	t.Helper()
	_, output, err := answerUserCliTerminal(t, cmd, text, prompt, answer, beforeAnswer)
	return output, err
}

// As answerUserCliPrompt, with what the terminal showed before the prompt, which is what the person read.
func answerUserCliTerminal(t testing.TB, cmd *exec.Cmd, text, prompt, answer string, beforeAnswer func()) (string, []byte, error) {
	t.Helper()
	var output bytes.Buffer
	cmd.Stdout = &output
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("open the CLI terminal: %v", err)
	}
	defer terminal.Close()
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	var transcript bytes.Buffer
	var shown string
	var replied bool
	var buffer [4096]byte
	for {
		n, readErr := terminal.Read(buffer[:])
		transcript.Write(buffer[:n])
		if !replied {
			printed := strings.ReplaceAll(transcript.String(), "\r\n", "\n")
			if before, _, found := strings.Cut(printed, prompt); found {
				if !strings.Contains(before, text) {
					t.Fatal("the CLI prompted before displaying the expected text")
				}
				if beforeAnswer != nil {
					beforeAnswer()
				}
				if _, err := io.WriteString(terminal, answer+"\n"); err != nil {
					t.Fatalf("answer the CLI terminal prompt: %v", err)
				}
				shown, replied = before, true
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				t.Fatalf("read the CLI terminal: %v", readErr)
			}
			break
		}
	}

	err = cmd.Wait()
	casePrinted(cmd, transcript.String()+output.String())
	if !replied {
		t.Fatalf("the CLI exited before displaying the expected prompt: %v\n%s%s", err, transcript.String(), output.String())
	}
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || !exit.Exited()) {
		t.Fatalf("wait for the CLI after answering the prompt: %v", err)
	}
	if err != nil {
		// what it said on the terminal after the answer, where a command says why it failed
		_, said, _ := strings.Cut(strings.ReplaceAll(transcript.String(), "\r\n", "\n"), prompt)
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(said))
	}
	return shown, output.Bytes(), err
}

// Runs a local fixture CLI with piped output and without an inherited controlling terminal.
func runUserCliWithoutTty(cmd *exec.Cmd) ([]byte, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	output, err := cmd.CombinedOutput()
	casePrinted(cmd, string(output))
	return output, err
}
