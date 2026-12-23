//go:build js && wasm && sidecar_page

// Added to sidecarwasm in the page a case opens (build.sh). The browser's own engine is not built (SITE-2), so the page's
// local model is the case's script, as every other device of a world has it: each call goes to the test, which answers
// with the script's events. The Harness, its router, tools, record and approvals are the page's own.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"syscall/js"
	"time"

	"github.com/urnetwork/sidecar"
)

func init() {
	// A case of the names a browser keeps gives it less room than §39.18's 32 MiB, which 600,000 paths would fill.
	registerPageComponent(&pageComponentRegistration{name: "test names", configure: func(settings *sidecar.SidecarSettings) error {
		if settings.Evs.NamesCacheByteCount != 32*1024*1024 || settings.Evs.NamesCacheWhere != "in this browser" {
			return fmt.Errorf("the page keeps %d bytes of names %q", settings.Evs.NamesCacheByteCount, settings.Evs.NamesCacheWhere)
		}
		if names := js.Global().Get("sidecarPageTest").Get("names"); names.Type() == js.TypeNumber && 0 < names.Int() {
			settings.Evs.NamesCacheByteCount = int64(names.Int())
		}
		return nil
	}})
	// A device asks for its copy of a connection's token at one sync, and another answers at one of its own: five minutes
	// apart by default, seconds on every device of these cases.
	registerPageComponent(&pageComponentRegistration{name: "test seals", configure: func(settings *sidecar.SidecarSettings) error {
		if settings.Oauth.Seal.SyncInterval != 5*time.Minute {
			return fmt.Errorf("the page syncs what the person seals every %s", settings.Oauth.Seal.SyncInterval)
		}
		settings.Oauth.Seal.SyncInterval = 2 * time.Second
		return nil
	}})
	registerPageComponent(&pageComponentRegistration{name: "test model", start: func(network *pageNetwork) (pageComponent, error) {
		if err := network.local.SetInferLocalEngine(&testPageModel{host: js.Global().Get("sidecarPageTest")}); err != nil {
			return nil, err
		}
		return &testPageModel{}, nil
	}})
}

// The script behind the page's router.
type testPageModel struct {
	host js.Value
}

func (self *testPageModel) Close() {}

func (self *testPageModel) Capabilities(ctx context.Context) (*sidecar.InferDeviceCapabilities, error) {
	device := &sidecar.InferDeviceCapabilities{}
	return device, json.Unmarshal([]byte(self.host.Get("device").String()), device)
}

// One line of the script's answer.
type testPageModelLine struct {
	Event *sidecar.InferEvent `json:"event"`
	Error *sidecar.InferError `json:"error"`
	End   bool                `json:"end"`
}

func (self *testPageModel) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	asked, err := json.Marshal(map[string]any{"name": call.Name, "effort": call.Effort, "request": call.Request})
	if err != nil {
		return err
	}
	lines := make(chan string, 1024)
	listener := js.FuncOf(func(this js.Value, args []js.Value) any {
		lines <- args[0].String()
		return nil
	})
	defer listener.Release()
	id := self.host.Call("ask", string(asked), listener)
	defer self.host.Call("leave", id)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case text := <-lines:
			line := &testPageModelLine{}
			if err := json.Unmarshal([]byte(text), line); err != nil {
				return err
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
}
