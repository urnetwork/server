// Added to ur in the desktop a case steers (build.sh). A release's ur runs models its manifest names, and this tree's
// names none, so the desktop's local model is the case's script, as every other device of a world has it: each call goes
// to the socket UR_E2E_MODEL_SOCKET names, which answers with the script's events. The daemon, its bridge, Harness,
// router, tools and record are the release's own.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"

	"github.com/urnetwork/sidecar"
)

// The script behind the daemon's router, where the case gave one; else what the daemon built.
func urTestLocalEngine(built sidecar.InferLocalEngine) sidecar.InferLocalEngine {
	socket := os.Getenv("UR_E2E_MODEL_SOCKET")
	if socket == "" {
		return built
	}
	return &urTestModel{socket: socket}
}

type urTestModel struct {
	socket string
}

func (self *urTestModel) Capabilities(ctx context.Context) (*sidecar.InferDeviceCapabilities, error) {
	device := &sidecar.InferDeviceCapabilities{}
	return device, json.Unmarshal([]byte(os.Getenv("UR_E2E_MODEL_DEVICE")), device)
}

// One line of the script's answer.
type urTestModelLine struct {
	Event *sidecar.InferEvent `json:"event"`
	Error *sidecar.InferError `json:"error"`
	End   bool                `json:"end"`
}

func (self *urTestModel) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", self.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := json.NewEncoder(conn).Encode(map[string]any{"name": call.Name, "effort": call.Effort, "request": call.Request}); err != nil {
		return errors.Join(ctx.Err(), err)
	}
	lines := json.NewDecoder(bufio.NewReader(conn))
	for {
		line := &urTestModelLine{}
		if err := lines.Decode(line); err != nil {
			return errors.Join(ctx.Err(), err)
		}
		switch {
		case line.Error != nil:
			return line.Error
		case line.End:
			return nil
		case line.Event == nil:
			return errors.New("the script answered nothing")
		}
		emit(line.Event)
	}
}
