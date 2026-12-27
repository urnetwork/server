package sidecart3

// The T3 exchange's out-of-band control (exchange.go) on the private test stores: a control the controller raises on,
// as it does once a canceled platform's context reaches the db layer at teardown, still answers its callback, with the
// raise as its error. A client counts a control in flight until its callback runs and its close waits for every one, so
// a raise that skipped the callback left a client whose close never returned (TEST-M2-15's resident rows found it). And a
// platform ends with the controls its clients left it, which connect's close does not wait for (REC-4).

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
)

func TestT3OutOfBandControlAnswersAControllerRaise(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: true}).Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(t.Context())
		// a platform at teardown: the controller's first db call raises the cancellation
		cancel()
		control := &controllerOutOfBandControl{
			ctx:                     ctx,
			clientId:                server.NewId(),
			contractManagerSettings: connect.DefaultContractManagerSettings(),
			calls:                   &t3Calls{},
		}
		contractId := make([]byte, 16)
		if _, err := rand.Read(contractId); err != nil {
			t.Fatal(err)
		}
		frame := connect.RequireToFrameWithDefaultProtocolVersion(&protocol.CloseContract{ContractId: contractId})
		answered := make(chan error, 1)
		control.SendControl([]*protocol.Frame{frame}, func(resultFrames []*protocol.Frame, err error) {
			answered <- err
		})
		select {
		case err := <-answered:
			if err == nil {
				t.Error("a control the controller raised on answered no error")
			}
		case <-time.After(30 * time.Second):
			// only a failure's bound: the callback runs as soon as the raise is taken
			t.Fatal("a control the controller raised on never answered its callback")
		}
	})
}

// A control goes on in server's stores after the client that sent it has closed, so its platform names it, waits until its
// callback has run, and refuses the next: one that nobody waited for opened the stores again once its test had let them
// go (REC-4).
func TestT3OutOfBandControlEndsWithItsPlatform(t *testing.T) {
	ctx, cancel := serviceOriginsTestContext(t)
	defer cancel()
	calls := &t3Calls{}
	control := &controllerOutOfBandControl{
		ctx:                     ctx,
		clientId:                server.NewId(),
		contractManagerSettings: connect.DefaultContractManagerSettings(),
		calls:                   calls,
	}
	answering, release := make(chan struct{}), make(chan struct{})
	// no frame, so the controller has nothing to ask the stores
	control.SendControl(nil, func(resultFrames []*protocol.Frame, err error) {
		if err != nil {
			t.Errorf("the control was answered %v", err)
		}
		close(answering)
		<-release
	})
	select {
	case <-answering:
	case <-ctx.Done():
		t.Fatal("the control was never answered")
	}
	late, lateCancel := context.WithCancel(ctx)
	lateCancel()
	if err := calls.close(late); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), control.clientId.String()) {
		t.Errorf("the platform's close with a control left says %v", err)
	}

	refused := make(chan error, 1)
	control.SendControl(nil, func(resultFrames []*protocol.Frame, err error) {
		refused <- err
	})
	select {
	case err := <-refused:
		if err == nil || !strings.Contains(err.Error(), "closed with its world") {
			t.Errorf("a control after its platform's close is answered %v", err)
		}
	case <-ctx.Done():
		t.Fatal("a control after its platform's close was never answered")
	}

	close(release)
	if err := calls.close(ctx); err != nil {
		t.Errorf("the platform's close with no control left says %v", err)
	}
}
