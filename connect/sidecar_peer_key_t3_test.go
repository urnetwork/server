package connect

// A sidecar's first message to a peer that is only coming online, through server's in-process exchange: the platform
// grants the contract before it has the key the peer publishes, so the contract carries none, and the session reads the
// key from the platform (readTestT3PeerKeys). connect's TestSessionEstablishesOnceThePeerKeyIsPublished has the same on
// in-memory routes, with a key that comes later still.

import (
	"context"
	"testing"
	"time"

	connectlib "github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The controller's out-of-band control of a client. granted takes the first contract the platform grants it.
type testT3GrantControl struct {
	connectlib.OutOfBandControl
	granted chan<- *protocol.Contract
}

func (self *testT3GrantControl) SendControl(frames []*protocol.Frame, callback connectlib.OobResultFunction) {
	self.OutOfBandControl.SendControl(frames, func(resultFrames []*protocol.Frame, err error) {
		for _, frame := range resultFrames {
			message, frameErr := connectlib.FromFrame(frame)
			if result, ok := message.(*protocol.CreateContractResult); frameErr == nil && ok && result.Contract != nil {
				select {
				case self.granted <- result.Contract:
				default:
				}
			}
		}
		if callback != nil {
			callback(resultFrames, err)
		}
	})
}

func TestSidecarT3FirstMessageToAPeerWhoseKeyComesAfterTheContract(t *testing.T) {
	if testing.Short() {
		return
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		env := newTestT3StreamEnv(ctx, t)
		defer env.Close()

		granted := make(chan *protocol.Contract, 1)
		newClient := func(name string, wrap func(control connectlib.OutOfBandControl) connectlib.OutOfBandControl) (*connectlib.Client, string) {
			clientId, clientJwt := env.authClient(&model.AuthNetworkClientArgs{Description: name, DeviceSpec: "test"})
			clientSettings := newPeerDiscoveryClientSettings()
			sidecar.ApplySidecarClientSettings(clientSettings)
			readTestT3PeerKeys(clientSettings)
			control := wrap(Testing_NewControllerOutOfBandControl(ctx, clientId, clientSettings.ContractManagerSettings))
			client := connectlib.NewClient(ctx, connectlib.Id(clientId), control, clientSettings)
			// out of band, so the platform has it with no transport
			env.setProvideModes(client, map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
			return client, clientJwt
		}
		laptop, laptopJwt := newClient("laptop", func(control connectlib.OutOfBandControl) connectlib.OutOfBandControl {
			return &testT3GrantControl{OutOfBandControl: control, granted: granted}
		})
		defer laptop.Cancel()
		laptopTransport := env.newTransport(laptopJwt, server.NewId(), laptop.RouteManager())
		defer laptopTransport.Close()
		desktop, desktopJwt := newClient("desktop", func(control connectlib.OutOfBandControl) connectlib.OutOfBandControl {
			return control
		})
		defer desktop.Cancel()

		sent := make(chan error, 1)
		acked := make(chan error, 1)
		go server.HandleError(func() {
			frame, err := connectlib.ToFrame(&protocol.SimpleMessage{Content: "first"}, connectlib.DefaultProtocolVersion)
			if err != nil {
				sent <- err
				return
			}
			// as long as a Hello waits for its session
			timeout := sidecar.DefaultSidecarProtocolSettings().DefaultCallTimeout
			ok, err := laptop.SendWithTimeoutDetailed(frame, desktop.ClientId(), func(err error) { acked <- err }, timeout)
			if !ok {
				connectlib.MessagePoolReturn(frame.MessageBytes)
				if err == nil {
					err = context.DeadlineExceeded
				}
			}
			sent <- err
		})

		select {
		case contract := <-granted:
			if keyByteCount := len(contract.DestinationClientPublicKey); keyByteCount != 0 {
				t.Fatalf("the contract carries a key of %d bytes before the desktop published one", keyByteCount)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("no contract")
		}
		// the one way the desktop's key reaches the platform
		desktopTransport := env.newTransport(desktopJwt, server.NewId(), desktop.RouteManager())
		defer desktopTransport.Close()

		if err := <-sent; err != nil {
			t.Fatalf("the first message was refused: %v", err)
		}
		select {
		case err := <-acked:
			if err != nil {
				t.Fatalf("the first message's ack: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("no ack")
		}
	})
}
