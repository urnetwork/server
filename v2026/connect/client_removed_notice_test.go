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
	"maps"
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

// Main 12-14 (CPUOPT20 connect 6): every connect process read every client's
// removal notice on the bucket channels, about 400 a second each, and about 3
// of them closed anything. An exchange process now reads its own channel
// (model.ClientRemovedProcessChannel of its host, service and block) alone, on
// which every sender publishes the removals of the clients connected to it. A
// removal of a client connected elsewhere, on its bucket channel and its own
// process's channel as an api removal goes, does not reach it at all; one of a
// client connected here closes its transports once.
func TestExchangeHearsOnlyTheRemovalsOfItsClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exchange := newClientRemovedTestExchange(t)
		broker := redisshardtest.NewBroker()
		defaults := model.DefaultClientRemovedNoticeSettings()
		processChannel := model.ClientRemovedProcessChannel("synthetic-host", "connect", "g1")
		otherChannel := model.ClientRemovedProcessChannel("synthetic-host", "connect", "g2")
		settings := exchangeClientRemovedNoticeSettings(defaults, processChannel)
		if defaults.ProcessChannel != "" || !defaults.ReadBucketChannels {
			t.Fatal("the exchange's settings changed the settings they came from")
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
		var reportLock sync.Mutex
		reports := map[server.Id]int{}
		handler := exchange.clientRemovedNoticeHandler()
		removed := handler.Removed
		handler.Removed = func(clientId server.Id, trigger model.ClientRemovedTrigger) model.ClientRemovedOutcome {
			reportLock.Lock()
			reports[clientId] += 1
			reportLock.Unlock()
			return removed(clientId, trigger)
		}
		noticesCtx, noticesCancel := context.WithCancel(t.Context())
		notices := model.NewClientRemovedNotices(noticesCtx, settings, handler)
		defer func() {
			noticesCancel()
			<-notices.Done()
		}()
		synctest.Wait()
		if count := broker.SubscriptionCount(); count != 1 || broker.Subscribers(processChannel) != 1 {
			t.Fatalf("the exchange holds %d subscriptions, want its process channel's alone", count)
		}

		held, elsewhere := server.NewId(), server.NewId()
		transport := registerClientRemovedTestTransport(exchange, held, true)
		// an api removal of a client connected to another process
		broker.Publish(model.ClientRemovedNoticeChannel(elsewhere), elsewhere.String())
		broker.Publish(otherChannel, elsewhere.String())
		// an api removal of the client connected here
		broker.Publish(model.ClientRemovedNoticeChannel(held), held.String())
		broker.Publish(processChannel, held.String())
		synctest.Wait()
		reportLock.Lock()
		defer reportLock.Unlock()
		if !maps.Equal(reports, map[server.Id]int{held: 1}) {
			t.Fatalf("the exchange heard of removals %v, want its client's once", reports)
		}
		requireClientRemovedTestClose(t, transport, true)
	})
}

// One exchange process on the in-memory broker, with the notice settings of an
// exchange at its host, service and block, and what reached its handler.
type clientRemovedTestExchangeProcess struct {
	exchange *Exchange
	notices  *model.ClientRemovedNotices
	stop     context.CancelFunc

	reportLock sync.Mutex
	reports    map[server.Id][]model.ClientRemovedTrigger
}

// Starts the process with the transports of the held clients registered first,
// with the exchange's settings (exchangeClientRemovedNoticeSettings), or, with
// asBefore, reading the bucket channels too, as an exchange did before this
// build.
func startClientRemovedTestExchangeProcess(
	t *testing.T,
	broker *redisshardtest.Broker,
	readFlags func(context.Context, []server.Id) ([]server.Id, int),
	block string,
	asBefore bool,
	held ...server.Id,
) (*clientRemovedTestExchangeProcess, map[server.Id]*clientRemovedTestTransport) {
	process := &clientRemovedTestExchangeProcess{
		exchange: newClientRemovedTestExchange(t),
		reports:  map[server.Id][]model.ClientRemovedTrigger{},
	}
	transports := map[server.Id]*clientRemovedTestTransport{}
	for _, clientId := range held {
		transports[clientId] = registerClientRemovedTestTransport(process.exchange, clientId, true)
	}
	settings := exchangeClientRemovedNoticeSettings(model.DefaultClientRemovedNoticeSettings(), model.ClientRemovedProcessChannel("synthetic-host", "connect", block))
	if asBefore {
		settings.ReadBucketChannels = true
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
	settings.ReadRemovedClientIds = readFlags
	handler := process.exchange.clientRemovedNoticeHandler()
	removed := handler.Removed
	handler.Removed = func(clientId server.Id, trigger model.ClientRemovedTrigger) model.ClientRemovedOutcome {
		process.reportLock.Lock()
		process.reports[clientId] = append(process.reports[clientId], trigger)
		process.reportLock.Unlock()
		return removed(clientId, trigger)
	}
	noticesCtx, stop := context.WithCancel(t.Context())
	process.notices = model.NewClientRemovedNotices(noticesCtx, settings, handler)
	process.stop = stop
	t.Cleanup(func() {
		stop()
		<-process.notices.Done()
	})
	synctest.Wait()
	return process, transports
}

func (self *clientRemovedTestExchangeProcess) exit() {
	self.stop()
	<-self.notices.Done()
	synctest.Wait()
}

func (self *clientRemovedTestExchangeProcess) reported(clientId server.Id) []model.ClientRemovedTrigger {
	self.reportLock.Lock()
	defer self.reportLock.Unlock()
	return slices.Clone(self.reports[clientId])
}

func (self *clientRemovedTestExchangeProcess) reportCount() int {
	self.reportLock.Lock()
	defer self.reportLock.Unlock()
	count := 0
	for _, reports := range self.reports {
		count += len(reports)
	}
	return count
}

// Publishes an api removal as build B's senders do: on the client's bucket
// channel, and on the channel of each connect process it is connected to.
func publishClientRemovedTestApiRemoval(broker *redisshardtest.Broker, clientId server.Id, blocks ...string) {
	broker.Publish(model.ClientRemovedNoticeChannel(clientId), clientId.String())
	for _, block := range blocks {
		broker.Publish(model.ClientRemovedProcessChannel("synthetic-host", "connect", block), clientId.String())
	}
}

// Main 12-17 (CPUOPT20 item 5, n2): each connect process read 393 removal
// notices a second and used about 2. Over one workload of 200 api removals of
// clients connected to other processes and 3 of clients connected here, this
// counts what an exchange process reads when it also reads the bucket channels,
// as before this build, and with this build's settings: 206 reports and 17
// subscriptions before, 3 reports and 1 subscription after, and each of its
// clients' transports closes once either way.
func TestExchangeRemovalNoticesCountedBeforeAndAfter(t *testing.T) {
	noFlags := func(context.Context, []server.Id) ([]server.Id, int) { return nil, 0 }
	run := func(asBefore bool) (reportCount int, subscriptionCount int) {
		synctest.Test(t, func(t *testing.T) {
			broker := redisshardtest.NewBroker()
			held := []server.Id{server.NewId(), server.NewId(), server.NewId()}
			process, transports := startClientRemovedTestExchangeProcess(t, broker, noFlags, "g1", asBefore, held...)
			subscriptionCount = broker.SubscriptionCount()
			for range 200 {
				publishClientRemovedTestApiRemoval(broker, server.NewId(), "g2")
			}
			for _, clientId := range held {
				publishClientRemovedTestApiRemoval(broker, clientId, "g1")
			}
			synctest.Wait()
			for _, clientId := range held {
				requireClientRemovedTestClose(t, transports[clientId], true)
			}
			reportCount = process.reportCount()
		})
		return
	}
	beforeReports, beforeSubscriptions := run(true)
	afterReports, afterSubscriptions := run(false)
	t.Logf("an exchange process read %d reports on %d subscriptions before, %d on %d after", beforeReports, beforeSubscriptions, afterReports, afterSubscriptions)
	if beforeReports != 200+2*3 || beforeSubscriptions != 1+16 {
		t.Fatalf("before: %d reports on %d subscriptions, want 206 on 17", beforeReports, beforeSubscriptions)
	}
	if afterReports != 3 || afterSubscriptions != 1 {
		t.Fatalf("after: %d reports on %d subscriptions, want its 3 clients' on its own channel", afterReports, afterSubscriptions)
	}
}

// With its own channel alone, an exchange process still closes every client
// it holds through the churn of processes: a client that moved here from
// another process is closed here and not there; a client that moved away is
// not closed here; and a process that restarted under its host, service and
// block, after a removal was sent to its channel while no process read it,
// closes that client by the check its first subscription makes of every client
// it holds.
func TestExchangeRemovalNoticesThroughProcessChurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := redisshardtest.NewBroker()
		var flagLock sync.Mutex
		flags := map[server.Id]bool{}
		readFlags := func(_ context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int) {
			flagLock.Lock()
			defer flagLock.Unlock()
			for _, clientId := range clientIds {
				if flags[clientId] {
					removedClientIds = append(removedClientIds, clientId)
				}
			}
			return
		}
		remove := func(clientId server.Id, blocks ...string) {
			flagLock.Lock()
			flags[clientId] = true
			flagLock.Unlock()
			publishClientRemovedTestApiRemoval(broker, clientId, blocks...)
			synctest.Wait()
		}
		movedHere, movedAway, missed := server.NewId(), server.NewId(), server.NewId()
		first, firstTransports := startClientRemovedTestExchangeProcess(t, broker, readFlags, "g1", false, movedHere)
		second, secondTransports := startClientRemovedTestExchangeProcess(t, broker, readFlags, "g2", false, movedAway)

		// movedHere moves from the first process to the second, movedAway from
		// the second to the first
		first.exchange.unregisterConnection(movedHere, firstTransports[movedHere].connectionId)
		secondTransports[movedHere] = registerClientRemovedTestTransport(second.exchange, movedHere, true)
		second.exchange.unregisterConnection(movedAway, secondTransports[movedAway].connectionId)
		firstTransports[movedAway] = registerClientRemovedTestTransport(first.exchange, movedAway, true)
		remove(movedHere, "g2")
		remove(movedAway, "g1")
		requireClientRemovedTestClose(t, secondTransports[movedHere], true)
		requireClientRemovedTestClose(t, firstTransports[movedAway], true)
		if len(first.reported(movedHere)) != 0 || len(second.reported(movedAway)) != 0 {
			t.Fatalf("a process a client left heard of its removal: %v, %v", first.reported(movedHere), second.reported(movedAway))
		}
		if count := firstTransports[movedHere].closeCount() + secondTransports[movedAway].closeCount(); count != 0 {
			t.Fatalf("the transports a client left closed %d times", count)
		}

		// the first process restarts; a removal is sent before its successor reads
		first.exit()
		remove(missed, "g1")
		firstAgain, firstAgainTransports := startClientRemovedTestExchangeProcess(t, broker, readFlags, "g1", false, missed)
		if reports := firstAgain.reported(missed); !slices.Equal(reports, []model.ClientRemovedTrigger{model.ClientRemovedTriggerCheck}) {
			t.Fatalf("a removal sent while no process read the channel was heard of by %v, want the first check", reports)
		}
		requireClientRemovedTestClose(t, firstAgainTransports[missed], true)
		if count := broker.SubscriptionCount(); count != 2 {
			t.Fatalf("%d subscriptions for two exchange processes, want one each", count)
		}
	})
}
