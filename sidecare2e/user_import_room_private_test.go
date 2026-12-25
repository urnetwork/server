//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A command with a person's private values, as the container stand-in of user_import_room_container_test.go runs it
// (DESIGN-COMPUTE §37.16). It gets what the product hands a real system and nothing else: its argument list, exactly its
// environment, and each value on a pipe from descriptor 3. A test's own user can make no user or PID namespace, so this
// proves nothing of the command being out of the agents' reach. The guest's own runner does that, in
// sidecar/enclave_container_private_linux_test.go, as root alone.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/urnetwork/sidecar"
)

var _ sidecar.EnclaveContainerPrivateSystem = (*userImportRoomSystem)(nil)

// One private command as the room was told to run it.
type userImportRoomPrivate struct {
	*userParRun
	argv []string
	env  []string
	uid  uint32
}

// The private commands the room ran, the first first.
func (self *userImportRoomSystem) privates() []*userImportRoomPrivate {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.private)
}

// What ran privately in the room.
func (self *userImportRoomSystem) privateRuns() []*userParRun {
	runs := []*userParRun{}
	for _, private := range self.privates() {
		runs = append(runs, private.userParRun)
	}
	return runs
}

// See sidecar.EnclaveContainerPrivateSystem. A value anywhere but on its descriptor is refused, so no case passes on one.
func (self *userImportRoomSystem) RunPrivate(_ context.Context, _ *sidecar.EnclaveContainerPlan, command *sidecar.EnclaveContainerPrivateCommand) (sidecar.EnclaveContainerProcess, error) {
	for _, value := range command.Values {
		if slices.ContainsFunc(slices.Concat(command.Argv, command.Env), func(text string) bool { return strings.Contains(text, string(value)) }) {
			return nil, errors.New("a private value stands in the command's arguments or environment")
		}
	}
	cmd := exec.Command(command.Argv[0], command.Argv[1:]...)
	cmd.Dir, cmd.Env = self.root, slices.Clone(command.Env)
	cmd.Stdout, cmd.Stderr = command.Stdout, command.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process := &userImportRoomPrivateProcess{}
	started := false
	defer func() {
		for _, reader := range cmd.ExtraFiles {
			reader.Close()
		}
		if !started {
			process.closeWriters()
		}
	}()
	for range command.Values {
		reader, writer, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("a private value's pipe: %w", err)
		}
		cmd.ExtraFiles, process.writers = append(cmd.ExtraFiles, reader), append(process.writers, writer)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	started = true
	run := &userParRun{command: strings.Join(command.Argv, " "), process: cmd.Process.Pid, done: make(chan struct{})}
	self.private = append(self.private, &userImportRoomPrivate{userParRun: run, argv: slices.Clone(command.Argv), env: slices.Clone(command.Env), uid: command.Uid})
	process.userParProcess = &userParProcess{cmd: cmd, run: run}
	for index, value := range command.Values {
		process.writing.Add(1)
		go func() {
			defer process.writing.Done()
			defer process.writers[index].Close()
			// a command may end with a value unread
			process.writers[index].Write(value)
		}()
	}
	return process, nil
}

// A private command and the writers of its values.
type userImportRoomPrivateProcess struct {
	*userParProcess
	writers []*os.File
	writing sync.WaitGroup
}

// Closes the writers the process was given.
func (self *userImportRoomPrivateProcess) closeWriters() {
	for _, writer := range self.writers {
		writer.Close()
	}
}

// Ends with no value still held for the command.
func (self *userImportRoomPrivateProcess) Wait() (int, error) {
	code, err := self.userParProcess.Wait()
	self.closeWriters()
	self.writing.Wait()
	return code, err
}
