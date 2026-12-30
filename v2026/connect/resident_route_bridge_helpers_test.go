package connect

import (
	"sync"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// The far end of a resident transport in a test, a peer client, reads the
// resident's send queue through the queue's head, as the exchange socket
// writer does: publish the returned route with the returned route queue.
func (self *messageQueue) peerReceiveRouteForTest() (clientconnect.Route, clientconnect.RouteQueue) {
	return self.headMessages, self.routeQueue()
}

// The far end of a resident transport in a test, a peer client, writes the
// resident's receive queue on the returned route: a channel of one slot that a
// pump moves into the queue, as the exchange socket reader does. stop ends and
// joins the pump and returns what the route still held; call it once the
// peer's writers have stopped.
func (self *messageQueue) peerSendRouteForTest() (route clientconnect.Route, stop func()) {
	route = make(chan []byte, 1)
	done := make(chan struct{})
	var pump sync.WaitGroup
	pump.Add(1)
	go func() {
		defer pump.Done()
		for {
			select {
			case <-done:
				return
			case message := <-route:
				result := sendPooledReceive(done, nil, self, message, clientconnect.CarrierReliabilityReliable)
				if result != pooledMessageSendDelivered {
					return
				}
			}
		}
	}()
	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			close(done)
			pump.Wait()
			returnReadyPooledMessages(route)
		})
	}
	return
}
