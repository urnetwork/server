package connect

// A client's removal at a connect process, heard of by its notice and by a check
// of its removed flag: each transport closes once whatever comes and in whatever
// order, as it did when the flag's key event was the report, and no other
// client's transport closes. Without Redis and PostgreSQL: the notices are an
// in-memory shard broker's (internal/redisshardtest), and the tests run in a
// testing/synctest bubble, where synctest.Wait is the barrier.
// client_close_test.go has the removal of a full connect process's client.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/redisshardtest"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// One transport registered on a hand-built exchange, and the closes it got.
type clientRemovedTestTransport struct {
	clientId     server.Id
	connectionId server.Id

	stateLock sync.Mutex
	// the authorization close codes, and how often it was canceled instead
	closeCodes  []int
	cancelCount int
}

func (self *clientRemovedTestTransport) closeAuthorization(code int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closeCodes = append(self.closeCodes, code)
}

func (self *clientRemovedTestTransport) cancel() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cancelCount += 1
}

func (self *clientRemovedTestTransport) closes() (closeCodes []int, cancelCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.closeCodes), self.cancelCount
}

func (self *clientRemovedTestTransport) closeCount() int {
	closeCodes, cancelCount := self.closes()
	return len(closeCodes) + cancelCount
}

// Registers a transport as a handler does: with its authorization close, or
// before it has registered it.
func registerClientRemovedTestTransport(exchange *Exchange, clientId server.Id, authorized bool) *clientRemovedTestTransport {
	transport := &clientRemovedTestTransport{clientId: clientId, connectionId: server.NewId()}
	exchange.registerConnection(clientId, transport.connectionId, transport.cancel)
	if authorized {
		exchange.registerConnectionAuthorizationClose(transport.connectionId, transport.closeAuthorization)
	}
	return transport
}

// An exchange built by hand with what a removal reads: its client maps.
func newClientRemovedTestExchange(t *testing.T) *Exchange {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &Exchange{
		ctx:         ctx,
		cancel:      cancel,
		connections: map[server.Id]map[server.Id]context.CancelFunc{},
	}
}

// The transport closed by a removal exactly once, as its lease recheck would
// have closed it.
func requireClientRemovedTestClose(t *testing.T, transport *clientRemovedTestTransport, authorized bool) {
	t.Helper()
	closeCodes, cancelCount := transport.closes()
	if authorized {
		if !slices.Equal(closeCodes, []int{session.AuthorizationRejectedCloseCode}) || cancelCount != 0 {
			t.Fatalf("an authorized transport closed with %v and %d cancels, want one close with %d", closeCodes, cancelCount, session.AuthorizationRejectedCloseCode)
		}
	} else if len(closeCodes) != 0 || cancelCount != 1 {
		t.Fatalf("a transport before its authorization close closed with %v and %d cancels, want one cancel", closeCodes, cancelCount)
	}
}

// The reports of one removal come together, from the notice and from checks,
// over many rounds: one of them closes the client's transports, each once, and
// the others find them closed. No other client's transport closes, and an ended
// transport leaves nothing behind.
func TestExchangeClosesATransportOncePerRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := newClientRemovedTestExchange(t)
		closesBefore := testutil.ToFloat64(clientRemovedCloses.WithLabelValues("transport"))
		transportCount := 0
		for round := range 200 {
			removedClientId, otherClientId := server.NewId(), server.NewId()
			transports := []*clientRemovedTestTransport{}
			for i := range 1 + round%4 {
				transports = append(transports, registerClientRemovedTestTransport(exchange, removedClientId, i%3 != 2))
			}
			transportCount += len(transports)
			otherTransport := registerClientRemovedTestTransport(exchange, otherClientId, true)

			const reportCount = 4
			outcomes := make(chan model.ClientRemovedOutcome, reportCount)
			for range reportCount {
				go func() {
					outcomes <- exchange.handleClientRemoved(removedClientId)
				}()
			}
			synctest.Wait()
			outcomeCounts := map[model.ClientRemovedOutcome]int{}
			for range reportCount {
				outcomeCounts[<-outcomes] += 1
			}
			if outcomeCounts[model.ClientRemovedClosed] != 1 || outcomeCounts[model.ClientRemovedAlreadyClosed] != reportCount-1 {
				t.Fatalf("round %d: the reports of one removal found %v, want one close and %d repeats", round, outcomeCounts, reportCount-1)
			}
			for i, transport := range transports {
				requireClientRemovedTestClose(t, transport, i%3 != 2)
			}
			if count := otherTransport.closeCount(); count != 0 {
				t.Fatalf("round %d: another client's transport closed %d times", round, count)
			}
			if outcome := exchange.handleClientRemoved(server.NewId()); outcome != model.ClientRemovedNotHeld {
				t.Fatalf("round %d: a client with no transport here found %v", round, outcome)
			}

			for _, transport := range append(transports, otherTransport) {
				exchange.unregisterConnection(transport.clientId, transport.connectionId)
			}
			if outcome := exchange.handleClientRemoved(removedClientId); outcome != model.ClientRemovedNotHeld {
				t.Fatalf("round %d: the ended transports found %v", round, outcome)
			}
		}
		if len(exchange.connections) != 0 || len(exchange.removedConnections) != 0 || len(exchange.connectionAuthorizationCloses) != 0 {
			t.Fatalf("ended transports left %d clients, %d removed connections and %d closes", len(exchange.connections), len(exchange.removedConnections), len(exchange.connectionAuthorizationCloses))
		}
		if closes := testutil.ToFloat64(clientRemovedCloses.WithLabelValues("transport")) - closesBefore; closes != float64(transportCount) {
			t.Fatalf("counted %v transport closes, want one for each of the %d", closes, transportCount)
		}
	})
}

// A transport that registers between the reports of one removal is one its
// lease's admission refuses. A later report may close it too, once, and leaves
// alone the ones the first report closed.
func TestExchangeLaterRemovalReportLeavesClosedTransportsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := newClientRemovedTestExchange(t)
		clientId := server.NewId()
		first := registerClientRemovedTestTransport(exchange, clientId, true)
		if outcome := exchange.handleClientRemoved(clientId); outcome != model.ClientRemovedClosed {
			t.Fatalf("the first report found %v", outcome)
		}
		synctest.Wait()
		second := registerClientRemovedTestTransport(exchange, clientId, true)
		if outcome := exchange.handleClientRemoved(clientId); outcome != model.ClientRemovedClosed {
			t.Fatalf("a report after another transport registered found %v", outcome)
		}
		synctest.Wait()
		if outcome := exchange.handleClientRemoved(clientId); outcome != model.ClientRemovedAlreadyClosed {
			t.Fatalf("a third report found %v", outcome)
		}
		synctest.Wait()
		requireClientRemovedTestClose(t, first, true)
		requireClientRemovedTestClose(t, second, true)
	})
}

// The close of one transport that raises closes the client's others.
func TestExchangeRemovalClosesPastARaise(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := newClientRemovedTestExchange(t)
		clientId := server.NewId()
		raising := server.NewId()
		exchange.registerConnection(clientId, raising, func() {})
		exchange.registerConnectionAuthorizationClose(raising, func(int) {
			panic(errors.New("synthetic close failure"))
		})
		transports := []*clientRemovedTestTransport{}
		for range 8 {
			transports = append(transports, registerClientRemovedTestTransport(exchange, clientId, true))
		}
		exchange.handleClientRemoved(clientId)
		synctest.Wait()
		for _, transport := range transports {
			requireClientRemovedTestClose(t, transport, true)
		}
	})
}

// The removal events of the fleet before the notices, kept to compare: the key
// event is the only report of a removal, and it closes every transport the
// process holds of the client (connect/client_close.go, until 2026-12-04).
type clientRemovedOldExchange struct {
	connections map[server.Id]map[server.Id]bool
	closeCounts map[server.Id]int
}

func (self *clientRemovedOldExchange) handleClientRemoved(clientId server.Id) {
	for connectionId := range self.connections[clientId] {
		self.closeCounts[connectionId] += 1
	}
}

// Histories of connects, disconnects and removals over a few clients. Each
// removal is reported once or several times (its notice and checks of its flag,
// in any order and with other work between them). Whatever the history, the
// exchange closes exactly the transports the old code did, each once. Reports a
// removed client gets after its transports ended close nothing.
func TestExchangeClosesWhatTheKeyEventAloneDid(t *testing.T) {
	for seed := range uint64(60) {
		synctest.Test(t, func(t *testing.T) {
			// seeded, so that a failing history repeats
			random := rand.New(rand.NewPCG(seed, 1204))
			exchange := newClientRemovedTestExchange(t)
			old := &clientRemovedOldExchange{
				connections: map[server.Id]map[server.Id]bool{},
				closeCounts: map[server.Id]int{},
			}
			clientIds := []server.Id{}
			for range 6 {
				clientIds = append(clientIds, server.NewId())
			}
			transports := []*clientRemovedTestTransport{}
			live := map[server.Id]*clientRemovedTestTransport{}
			removed := map[server.Id]bool{}
			// reports of removals still to come
			pending := []server.Id{}

			connect := func() {
				clientId := clientIds[random.IntN(len(clientIds))]
				if removed[clientId] {
					// its lease's admission refuses it
					return
				}
				transport := registerClientRemovedTestTransport(exchange, clientId, random.IntN(4) != 0)
				transports = append(transports, transport)
				live[transport.connectionId] = transport
				if old.connections[clientId] == nil {
					old.connections[clientId] = map[server.Id]bool{}
				}
				old.connections[clientId][transport.connectionId] = true
			}
			disconnect := func() {
				connectionIds := []server.Id{}
				for connectionId := range live {
					connectionIds = append(connectionIds, connectionId)
				}
				if len(connectionIds) == 0 {
					return
				}
				slices.SortFunc(connectionIds, server.Id.Cmp)
				transport := live[connectionIds[random.IntN(len(connectionIds))]]
				delete(live, transport.connectionId)
				delete(old.connections[transport.clientId], transport.connectionId)
				exchange.unregisterConnection(transport.clientId, transport.connectionId)
			}
			remove := func() {
				clientId := clientIds[random.IntN(len(clientIds))]
				if removed[clientId] {
					return
				}
				removed[clientId] = true
				old.handleClientRemoved(clientId)
				// the first report comes now, and the others at any time after it
				exchange.handleClientRemoved(clientId)
				if random.IntN(3) != 0 {
					for range 1 + random.IntN(3) {
						pending = append(pending, clientId)
					}
				}
			}
			report := func() {
				if len(pending) == 0 {
					return
				}
				i := random.IntN(len(pending))
				exchange.handleClientRemoved(pending[i])
				pending = slices.Delete(pending, i, i+1)
			}
			for range 160 {
				switch n := random.IntN(20); {
				case n < 9:
					connect()
				case n < 13:
					disconnect()
				case n < 14:
					remove()
				default:
					report()
				}
				synctest.Wait()
			}
			for 0 < len(pending) {
				report()
			}
			synctest.Wait()

			for i, transport := range transports {
				if got, want := transport.closeCount(), old.closeCounts[transport.connectionId]; got != want || 1 < got {
					t.Fatalf("seed %d: transport %d of a client removed=%t closed %d times, and the key event alone closed it %d times", seed, i, removed[transport.clientId], got, want)
				}
			}
		})
	}
}

// The key-event subscriber reads no removed flag. Each removal's flag makes
// three events for every process that does, which is what the notices replaced:
// a pattern that matched them again would undo the saving. The close requests'
// pattern shows that the match is tried right.
func TestKeyEventSubscriberReadsNoRemovedFlags(t *testing.T) {
	clientId := server.NewId()
	removedChannel := fmt.Sprintf("__keyspace@0__:{%s}c_removed", clientId)
	closeChannel := fmt.Sprintf("__keyspace@0__:{%s}c_close", clientId)
	for _, recycle := range []bool{false, true} {
		closeMatched := false
		for _, pattern := range (&keyEventSubscriber{clientRecyclePattern: recycle}).patterns(0) {
			if matched, err := path.Match(pattern, removedChannel); err != nil || matched {
				t.Errorf("the pattern %s reads the removed flags (%v)", pattern, err)
			}
			if matched, _ := path.Match(pattern, closeChannel); matched {
				closeMatched = true
			}
		}
		if !closeMatched {
			t.Error("no pattern reads the close requests")
		}
	}

	// and an event of one that came anyway closes nothing
	exchange := newClientRemovedTestExchange(t)
	transport := registerClientRemovedTestTransport(exchange, clientId, true)
	(&keyEventSubscriber{ctx: exchange.ctx}).dispatch(removedChannel, "set")
	if transport.closeCount() != 0 || len(exchange.removedConnections) != 0 {
		t.Fatal("a removed flag's key event closed a transport")
	}
}

// The exchange's own handler on the notices: a removal's notice closes the
// client's transports, one that comes while its channel has no subscription is
// found by the check that follows, and no other client's transport closes.
// Client ids whose channel is the one the test loses come from trying them.
func TestExchangeClosesOnNoticesAndChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := newClientRemovedTestExchange(t)
		broker := redisshardtest.NewBroker()
		var flagLock sync.Mutex
		flags := map[server.Id]bool{}
		settings := model.DefaultClientRemovedNoticeSettings()
		settings.SubscriptionSource = &server.RedisShardSubscriptionSource{
			Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
				socket, err := broker.Open(ctx, channel)
				if err != nil {
					return nil, err
				}
				return socket, nil
			},
		}
		settings.ReadRemovedClientIds = func(_ context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int) {
			flagLock.Lock()
			defer flagLock.Unlock()
			for _, clientId := range clientIds {
				if flags[clientId] {
					removedClientIds = append(removedClientIds, clientId)
				}
			}
			return
		}
		noticesCtx, noticesCancel := context.WithCancel(t.Context())
		notices := model.NewClientRemovedNotices(noticesCtx, settings, exchange.clientRemovedNoticeHandler())
		defer func() {
			noticesCancel()
			<-notices.Done()
		}()
		synctest.Wait()

		// the sender's channels, from what the process subscribed
		channels := []string{}
		for _, socket := range broker.Sockets() {
			channels = append(channels, socket.AnchorChannel())
		}
		clientIds := []server.Id{}
		transports := map[server.Id]*clientRemovedTestTransport{}
		for range 400 {
			clientId := server.NewId()
			clientIds = append(clientIds, clientId)
			transports[clientId] = registerClientRemovedTestTransport(exchange, clientId, true)
		}
		noticed, live := clientIds[0], clientIds[1]
		// a listener takes a client id from any channel it subscribes
		broker.Publish(channels[3], noticed.String())
		synctest.Wait()
		requireClientRemovedTestClose(t, transports[noticed], true)
		if count := transports[live].closeCount(); count != 0 {
			t.Fatalf("another client's transport closed %d times", count)
		}

		// every client removed in the gap of one channel: the check that follows
		// closes the ones it reads, which are that channel's
		lostSocket := broker.LiveSockets(channels[3])[0]
		broker.Inject(lostSocket, errors.New("synthetic connection lost"))
		synctest.Wait()
		func() {
			flagLock.Lock()
			defer flagLock.Unlock()
			for _, clientId := range clientIds[2:] {
				flags[clientId] = true
			}
		}()
		time.Sleep(settings.Subscription.MinReconnectTimeout)
		synctest.Wait()
		closedCount := 0
		for _, clientId := range clientIds[2:] {
			if count := transports[clientId].closeCount(); count == 1 {
				closedCount += 1
			} else if count != 0 {
				t.Fatalf("a missed removal closed its transport %d times", count)
			}
		}
		// about a sixteenth of them
		if closedCount < 5 || 60 < closedCount {
			t.Fatalf("the check of one channel closed %d of %d removed clients", closedCount, len(clientIds)-2)
		}
		if count := transports[live].closeCount(); count != 0 {
			t.Fatalf("the check closed a client that was not removed %d times", count)
		}

		// every other channel lost in turn: the checks find the rest
		for _, channel := range channels {
			if channel != channels[3] {
				broker.Migrate(channel)
			}
		}
		time.Sleep(settings.Subscription.MinReconnectTimeout)
		synctest.Wait()
		for _, clientId := range clientIds[2:] {
			requireClientRemovedTestClose(t, transports[clientId], true)
		}
		if count := transports[live].closeCount(); count != 0 {
			t.Fatalf("the checks closed a client that was not removed %d times", count)
		}
	})
}

// An exchange process reads the removals sent to it on its own channel
// (model.ClientRemovedProcessChannel of its host, service and block) beside the
// bucket channels, before any sender relies on that channel (CPUOPT20 connect
// 6). A notice there closes the client's transports once; another process's
// channel reaches it not at all.
func TestExchangeReadsTheRemovalsSentToItsProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := newClientRemovedTestExchange(t)
		broker := redisshardtest.NewBroker()
		defaults := model.DefaultClientRemovedNoticeSettings()
		processChannel := model.ClientRemovedProcessChannel("synthetic-host", "connect", "g1")
		settings := exchangeClientRemovedNoticeSettings(defaults, processChannel)
		if defaults.ProcessChannel != "" {
			t.Fatal("the exchange's settings changed the settings they came from")
		}
		if settings.ProcessChannel != processChannel || !settings.ReadBucketChannels {
			t.Fatalf("the exchange reads the process channel %q and the bucket channels %t, want %q and true", settings.ProcessChannel, settings.ReadBucketChannels, processChannel)
		}
		settings.SubscriptionSource = &server.RedisShardSubscriptionSource{
			Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
				socket, err := broker.Open(ctx, channel)
				if err != nil {
					return nil, err
				}
				return socket, nil
			},
		}
		settings.ReadRemovedClientIds = func(context.Context, []server.Id) ([]server.Id, int) { return nil, 0 }
		noticesCtx, noticesCancel := context.WithCancel(t.Context())
		notices := model.NewClientRemovedNotices(noticesCtx, settings, exchange.clientRemovedNoticeHandler())
		defer func() {
			noticesCancel()
			<-notices.Done()
		}()
		synctest.Wait()
		if count := broker.Subscribers(processChannel); count != 1 {
			t.Fatalf("the process channel has %d subscribers, want 1", count)
		}

		removed, live := server.NewId(), server.NewId()
		transports := map[server.Id]*clientRemovedTestTransport{
			removed: registerClientRemovedTestTransport(exchange, removed, true),
			live:    registerClientRemovedTestTransport(exchange, live, true),
		}
		if count := broker.Publish(model.ClientRemovedProcessChannel("synthetic-host", "connect", "g2"), live.String()); count != 0 {
			t.Fatalf("another process's notice reached %d sockets", count)
		}
		if count := broker.Publish(processChannel, removed.String()); count != 1 {
			t.Fatalf("the process's notice reached %d sockets, want 1", count)
		}
		synctest.Wait()
		requireClientRemovedTestClose(t, transports[removed], true)
		if count := transports[live].closeCount(); count != 0 {
			t.Fatalf("another client's transport closed %d times", count)
		}
	})
}
