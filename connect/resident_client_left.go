// A device that closes its connection gives its place back among the devices
// that its network's plan connects at once (DESIGN.md 20.8).
//
// A client's registration is its place. It goes with the client's resident,
// which stays for ExchangeResidentTtl (five minutes) after the client's last
// connection, so that a client whose network was away for a while finds
// everything as it was. A device that was turned off stayed as long, and kept
// the next one out: "Disconnect URnetwork on another device, then try again"
// helped only five minutes later.
//
// So a resident ends ClientLeftTimeout after its client's side closed the last
// connection, unless the client opened another meanwhile. Its teardown gives
// the place back, and the client's next connection asks the gate again, like
// any other. A connection that ended in another way says nothing of the client:
// one that fell silent, or that this side closed. Its client's place stays as
// before. So does a client's whose resident is another host's, which hears only
// that the exchange connection ended.
package connect

import (
	"errors"
	"io"
	"math"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	quic "github.com/urnetwork/quic-go"

	"github.com/urnetwork/server/model"
)

// Whether err, which ended a client's connection, says that the client's side
// closed it: its program, or its system as the program ended.
func clientClosedConnection(err error) bool {
	var closeError *websocket.CloseError
	var applicationError *quic.ApplicationError
	if errors.As(err, &closeError) {
		return true
	}
	if errors.As(err, &applicationError) {
		return applicationError.Remote
	}
	return errors.Is(err, errConnectRequestCanceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

// Records what ended the transport's connection, nil for nothing. Safe for
// concurrent use by the connection's workers.
func (self *ResidentTransport) noteConnectionError(err error) {
	if clientClosedConnection(err) {
		self.clientClosed.Store(true)
	}
}

// Tells the client's resident, if it is this process's, that the transport's
// connection ended and whether the client's side closed it. The caller has
// joined the connection's workers, Run among them.
func (self *ResidentTransport) reportConnectionEnd() {
	if resident := self.exchange.localResident(self.clientId); resident != nil && resident.instanceId == self.instanceId {
		resident.clientConnectionEnded(self.clientClosed.Load())
	}
}

// Whether the client's registration takes one of the places that its network's
// plan has. Hosted proxies and provider installs stay out: their own rules say
// how long they count.
func (self *Resident) holdsDevicePlace() bool {
	if self.peerNetworkId == nil || !self.exchange.settings.EnableNetworkPeers {
		return false
	}
	switch self.peerCategory {
	case model.NetworkPeerCategoryClient,
		model.NetworkPeerCategoryIsolated,
		model.NetworkPeerCategorySidecar,
		model.NetworkPeerCategoryUnlisted:
		return model.ConcurrentClientsEnforced()
	default:
		return false
	}
}

// One of the client's connections ended. The newest end says whether the client
// left; a connection that is still attached, or comes, says that it did not.
func (self *Resident) clientConnectionEnded(clientClosed bool) {
	left := clientClosed && 0 < self.exchange.settings.ClientLeftTimeout && self.holdsDevicePlace()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if left {
			self.clientLeftTime = time.Now()
		} else {
			self.clientLeftTime = time.Time{}
		}
	}()
	if left {
		select {
		case self.clientLeftWake <- struct{}{}:
		default:
		}
	}
}

// How long the resident still waits for a client that left, not positive once
// it retires, and the longest duration for a client that did not leave.
func (self *Resident) clientLeftRemaining() time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.clientLeftTime.IsZero() {
		return math.MaxInt64
	}
	remaining := self.exchange.settings.ClientLeftTimeout - time.Since(self.clientLeftTime)
	if remaining <= 0 && 0 < len(self.transports) {
		// it closed one connection and kept another
		self.clientLeftTime = time.Time{}
		return math.MaxInt64
	}
	return remaining
}
