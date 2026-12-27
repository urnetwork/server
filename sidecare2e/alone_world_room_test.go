//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_room_test.go -- the machine behind a computer that a journey rents and works on. The seller is ours
// (alone_world_computers_test.go); what runs inside is no stand-in, or a journey would show nothing: the release's own room, `ur
// enclave boot --launch=env --evidence=none --scratch=none` of a ur with the tag ur_enclave, in the image that build/enclave makes.
//
// This server can't be that machine. The room is root, brings up its own tunnel and packet filter, and starts its agents in a
// container of its own, and this server is an ordinary user's process in a container without /dev/net/tun. So whoever runs the
// journeys brings a program that starts one room and ends with it. It is given what the seller is given, in its environment: the
// room's token, its id and the broker's address, and the seller's name for it. The room has to reach this server at the address of
// the names in the run's /etc/hosts, and to trust its authorities.
//
// Without that program no computer runs, and a journey that asks for one is told so at once.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/urnetwork/sidecar"
)

const (
	// the program, absolute
	aloneRoomEnv = "URNETWORK_ALONE_ROOM"
	// how it is told the seller's name for the computer
	aloneRoomNameVariable = "URNETWORK_ALONE_ROOM_NAME"
	// how long it has to take its machine down
	aloneRoomStopTimeout = time.Minute
)

func aloneRoomProgram() (string, error) {
	path := os.Getenv(aloneRoomEnv)
	if path == "" {
		return "", errors.New("no computer can run here: the run brings no machine for a room, set " + aloneRoomEnv)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s names no absolute path: %q", aloneRoomEnv, path)
	}
	return path, nil
}

// Runs the room of the computer name until ctx ends, or until it ends by itself.
func runAloneRoom(ctx context.Context, name string, given map[string]string) error {
	program, err := aloneRoomProgram()
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, program)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), aloneRoomNameVariable + "=" + name}
	for variable, value := range given {
		if !strings.HasPrefix(variable, sidecar.EnclaveLaunchVariablePrefix) {
			return fmt.Errorf("the seller is given %s, which is no variable of a room's", variable)
		}
		command.Env = append(command.Env, variable+"="+value)
	}
	// the end of the server's output has what a failed one said
	command.Stdout, command.Stderr = os.Stderr, os.Stderr
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = aloneRoomStopTimeout
	return command.Run()
}
