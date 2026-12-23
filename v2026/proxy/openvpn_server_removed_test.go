package proxy

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
)

// A holder of clients' sessions, as the OpenVPN bridge is, that records what
// it was asked to end.
type testClientRemovedHolder struct {
	lock  sync.Mutex
	held  []server.Id
	ended []server.Id
}

func (self *testClientRemovedHolder) endRemovedClient(clientId server.Id) int {
	self.lock.Lock()
	defer self.lock.Unlock()
	if !slices.Contains(self.held, clientId) {
		return 0
	}
	self.held = slices.DeleteFunc(self.held, func(heldClientId server.Id) bool {
		return heldClientId == clientId
	})
	self.ended = append(self.ended, clientId)
	return 1
}

func (self *testClientRemovedHolder) removedHeldClientIds() []server.Id {
	self.lock.Lock()
	defer self.lock.Unlock()
	return slices.Clone(self.held)
}

func (self *testClientRemovedHolder) endedClient(clientId server.Id) bool {
	self.lock.Lock()
	defer self.lock.Unlock()
	return slices.Contains(self.ended, clientId)
}

// The removal notices that close a client's devices also end what the OpenVPN
// bridge holds of the client, which may have no device here (a session whose
// device closed idle): at the notice, and, for a removal while unsubscribed,
// at the check of the next subscription, which reads the flags of the
// clients the bridge holds too. A holder taken off the manager is asked
// nothing.
func TestClientRemovedNoticeEndsOpenVpnSessions(t *testing.T) {
	broker := redisshardtest.NewBroker()
	flags := newClientRemovedTestFlags()
	settings := clientRemovedTestSettings(broker, flags)
	settings.Notices.Subscription.MinReconnectTimeout = 10 * time.Millisecond
	settings.Notices.Subscription.MaxReconnectTimeout = 10 * time.Millisecond
	fixture := newClientRemovedTestFixture(t, t.Context(), settings)
	defer fixture.close()
	clientA, clientB, clientC, clientD := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	holder := &testClientRemovedHolder{held: []server.Id{clientA, clientB, clientC}}
	removeHolder := fixture.manager.addClientRemovedHolder(holder)
	waitClientRemovedTestSubscribed(t, broker)

	broker.Publish(clientRemovedTestChannels(broker)[0], clientA.String())
	waitFor(t, 10*time.Second, "the notice to end the held client", func() bool {
		return holder.endedClient(clientA)
	})

	// removed while the cluster refuses every subscription
	broker.SetFailOpen(true)
	broker.Migrate(clientRemovedTestChannels(broker)...)
	waitFor(t, 10*time.Second, "the subscriptions to end", func() bool {
		return broker.SubscriptionCount() == 0
	})
	flags.setRemoved(clientB)
	broker.SetFailOpen(false)
	waitFor(t, 10*time.Second, "the check to end the held client", func() bool {
		return holder.endedClient(clientB)
	})
	if holder.endedClient(clientC) {
		t.Fatalf("a client that was not removed was ended")
	}

	// once taken off, the holder is not asked; a device's close after the
	// notice in the same channel shows the notice was handled
	removeHolder()
	waitClientRemovedTestSubscribed(t, broker)
	d := fixture.open(server.NewId(), clientD)
	channel := clientRemovedTestChannels(broker)[0]
	broker.Publish(channel, clientC.String())
	broker.Publish(channel, clientD.String())
	fixture.waitClosed(d)
	if holder.endedClient(clientC) {
		t.Fatalf("a holder taken off the manager was asked to end a client")
	}
}
