package connect

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// Carries frames from one route to another. way says how long the frame of an
// index takes and whether it is lost.
func carryResidentClientFrames(ctx context.Context, from clientconnect.Route, to clientconnect.Route, way func(index int) (delay time.Duration, lost bool)) {
	for index := 0; ; index++ {
		select {
		case <-ctx.Done():
			return
		case frame := <-from:
			delay, lost := way(index)
			if lost {
				clientconnect.MessagePoolReturn(frame)
				continue
			}
			time.AfterFunc(delay, func() {
				select {
				case to <- frame:
				case <-ctx.Done():
					clientconnect.MessagePoolReturn(frame)
				}
			})
		}
	}
}

// What a client sends to the platform arrives once and in order over a
// connection that delivers it out of order and loses some of it. The platform's
// end is a client with a resident's settings, which keep one receipt history.
func TestResidentClientReceivesInOrder(t *testing.T) {
	warmLocalTransportPool()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := (&Exchange{settings: DefaultExchangeSettings()}).residentClientSettings()
		if count := settings.ReceiveBufferSettings.ImmediateHistoryMaxCount; count != 1 {
			t.Errorf("a resident's client keeps up to %d receipt histories, want 1", count)
		}
		clientId := clientconnect.NewId()
		platform := clientconnect.NewClient(ctx, clientconnect.ControlId, clientconnect.NewNoContractClientOob(), settings)
		client := clientconnect.NewClient(ctx, clientId, clientconnect.NewNoContractClientOob(), clientconnect.DefaultClientSettings())
		platform.ContractManager().AddNoContractPeer(clientId)
		client.ContractManager().AddNoContractPeer(clientconnect.ControlId)

		sent, received := make(clientconnect.Route), make(clientconnect.Route)
		answered, heard := make(clientconnect.Route), make(clientconnect.Route)
		client.RouteManager().UpdateTransport(clientconnect.NewSendGatewayTransport(), []clientconnect.Route{sent})
		client.RouteManager().UpdateTransport(clientconnect.NewReceiveGatewayTransport(), []clientconnect.Route{heard})
		platform.RouteManager().UpdateTransport(clientconnect.NewSendGatewayTransport(), []clientconnect.Route{answered})
		platform.RouteManager().UpdateTransport(clientconnect.NewReceiveGatewayTransport(), []clientconnect.Route{received})

		// every third frame arrives after the two behind it, every tenth is lost
		go carryResidentClientFrames(ctx, sent, received, func(index int) (time.Duration, bool) {
			delay := 10 * time.Millisecond
			if index%3 == 0 {
				delay = 30 * time.Millisecond
			}
			return delay, index%10 == 9
		})
		go carryResidentClientFrames(ctx, answered, heard, func(int) (time.Duration, bool) {
			return 10 * time.Millisecond, false
		})

		const messageCount = 200
		arrived := make(chan int, 2*messageCount)
		platform.AddReceiveCallback(func(_ clientconnect.TransferPath, frames []*protocol.Frame, _ clientconnect.Peer) {
			for _, frame := range frames {
				if frame.MessageType != protocol.MessageType_TestSimpleMessage {
					// the client also announces itself to the platform
					continue
				}
				message, err := clientconnect.FromFrame(frame)
				if err != nil {
					t.Errorf("decode a message: %v", err)
					continue
				}
				index, err := strconv.Atoi(message.(*protocol.SimpleMessage).Content)
				if err != nil {
					t.Errorf("read a message: %v", err)
				}
				arrived <- index
			}
		})
		want := []int{}
		for index := range messageCount {
			frame := clientconnect.RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: strconv.Itoa(index)})
			if !client.SendWithTimeout(frame, clientconnect.ControlId, nil, time.Minute) {
				t.Fatalf("message %d was not sent", index)
			}
			want = append(want, index)
			time.Sleep(2 * time.Millisecond)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		got := []int{}
		for 0 < len(arrived) {
			got = append(got, <-arrived)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%d messages arrived for %d sent, or in another order: %v", len(got), len(want), got)
		}

		for _, end := range []*clientconnect.Client{client, platform} {
			if err := end.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close: %v", err)
			}
		}
		cancel()
		synctest.Wait()
	})
}
