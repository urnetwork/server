package connect

// The wakes of clients' close requests (model/client_close_wake.go) across
// several exchange processes, with senders and listeners of this build and of
// the one before it in every mix. The sender is the real one
// (model.ClientCloseSender) and each process has the real dispatch of key
// events, the real wakes and the real listeners. Redis is in memory: the
// clients' sets and resident records are maps, a set's keyspace event goes to
// every process, and the wakes go over a shard broker
// (internal/redisshardtest). The tests run in a testing/synctest bubble, where
// synctest.Wait is the barrier. client_close_test.go has the wake of a full
// connect process.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	connectlib "github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/internal/redisshardtest"
	"github.com/urnetwork/server/model"
)

const clientCloseWakeTestResyncSpreadTimeout = 10 * time.Second

// Which build a sender or an exchange process runs.
type clientCloseTestBuild int

const (
	// before the wakes: the keyspace event alone
	clientCloseTestBefore clientCloseTestBuild = iota
	// this build: the event and the wake
	clientCloseTestFirst
	// the next one, for what it will rely on: the wake alone
	clientCloseTestSecond
)

// The in-memory Redis that the processes share.
type clientCloseTestRedis struct {
	broker *redisshardtest.Broker

	stateLock sync.Mutex
	pending   map[server.Id]*model.ClientCloseRequests
	residents map[server.Id]*model.NetworkClientResident
	processes []*clientCloseTestProcess
	// how many non-empty takes gave each contract
	takenCounts map[server.Id]int
	// runs once after the next add, before the sender reads the record
	afterAdd func()
}

func newClientCloseTestRedis() *clientCloseTestRedis {
	return &clientCloseTestRedis{
		broker:      redisshardtest.NewBroker(),
		pending:     map[server.Id]*model.ClientCloseRequests{},
		residents:   map[server.Id]*model.NetworkClientResident{},
		takenCounts: map[server.Id]int{},
	}
}

// Adds to the client's set, and gives its event to every process that
// subscribes the sets' pattern, as Redis does.
func (self *clientCloseTestRedis) add(_ context.Context, clientId server.Id, contractIds []server.Id, peerIds []server.Id) {
	var processes []*clientCloseTestProcess
	var afterAdd func()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		requests, ok := self.pending[clientId]
		if !ok {
			requests = &model.ClientCloseRequests{}
			self.pending[clientId] = requests
		}
		requests.ContractIds = append(requests.ContractIds, contractIds...)
		requests.PeerIds = append(requests.PeerIds, peerIds...)
		processes = slices.Clone(self.processes)
		afterAdd, self.afterAdd = self.afterAdd, nil
	}()
	channel := strings.Replace(model.ClientCloseKeyEventPattern(0), "*", clientId.String(), 1)
	for _, process := range processes {
		if process.subscriber != nil {
			process.addKeyEvent()
			process.subscriber.dispatch(channel, "sadd")
		}
	}
	if afterAdd != nil {
		afterAdd()
	}
}

func (self *clientCloseTestRedis) take(_ context.Context, clientId server.Id, limit int) *model.ClientCloseRequests {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pending, ok := self.pending[clientId]
	if !ok {
		return &model.ClientCloseRequests{}
	}
	taken := &model.ClientCloseRequests{}
	contractCount := min(limit, len(pending.ContractIds))
	taken.ContractIds, pending.ContractIds = pending.ContractIds[:contractCount], pending.ContractIds[contractCount:]
	peerCount := min(limit-contractCount, len(pending.PeerIds))
	taken.PeerIds, pending.PeerIds = pending.PeerIds[:peerCount], pending.PeerIds[peerCount:]
	if pending.Empty() {
		delete(self.pending, clientId)
	}
	for _, contractId := range taken.ContractIds {
		self.takenCounts[contractId] += 1
	}
	return taken
}

func (self *clientCloseTestRedis) resident(_ context.Context, clientId server.Id) *model.NetworkClientResident {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.residents[clientId]
}

func (self *clientCloseTestRedis) pendingClientCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.pending)
}

// Sends one request as a sender of the build does.
func (self *clientCloseTestRedis) send(ctx context.Context, build clientCloseTestBuild, clientId server.Id, contractId server.Id) {
	if build == clientCloseTestBefore {
		self.add(ctx, clientId, []server.Id{contractId}, nil)
		return
	}
	sender := &model.ClientCloseSender{
		Add:      self.add,
		Resident: self.resident,
		Publish: func(_ context.Context, channel string, clientId server.Id) error {
			self.broker.Publish(channel, clientId.String())
			return nil
		},
	}
	sender.Send(ctx, &model.ClientCloseRequest{ClientId: clientId, ContractIds: []server.Id{contractId}})
}

// One exchange process: what of it hears of close requests.
type clientCloseTestProcess struct {
	redis *clientCloseTestRedis
	block string
	ctx   context.Context
	// nil in a process of the second build
	subscriber *keyEventSubscriber
	// nil in a process from before the wakes
	wakes *clientWakes

	stateLock     sync.Mutex
	keyEventCount int
	// the contracts each client here was asked to close
	delivered map[server.Id][]server.Id
}

func (self *clientCloseTestRedis) startProcess(t *testing.T, build clientCloseTestBuild, block string) *clientCloseTestProcess {
	ctx := t.Context()
	process := &clientCloseTestProcess{
		redis:     self,
		block:     block,
		ctx:       ctx,
		delivered: map[server.Id][]server.Id{},
	}
	if build != clientCloseTestSecond {
		process.subscriber = &keyEventSubscriber{
			ctx:            ctx,
			settings:       &KeyEventDeliverySettings{ResyncSpreadTimeout: clientCloseWakeTestResyncSpreadTimeout},
			closeListeners: map[server.Id]map[int64]*clientCloseListener{},
		}
	}
	if build != clientCloseTestBefore {
		process.wakes = newClientCloseWakes(
			ctx,
			model.ClientCloseWakeChannel("synthetic-host", "connect", block),
			server.DefaultRedisShardSubscriptionSettings(),
			&server.RedisShardSubscriptionSource{
				Open: func(ctx context.Context, channel string) (server.RedisShardSubscription, error) {
					socket, err := self.broker.Open(ctx, channel)
					if err != nil {
						return nil, err
					}
					return socket, nil
				},
			},
			clientCloseWakeTestResyncSpreadTimeout,
		)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.processes = append(self.processes, process)
	return process
}

func (self *clientCloseTestProcess) addKeyEvent() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keyEventCount += 1
}

// Runs a resident of the client here: its record first, then its listener as
// Resident.Run registers it.
func (self *clientCloseTestProcess) addResident(t *testing.T, clientId server.Id) (remove func()) {
	func() {
		self.redis.stateLock.Lock()
		defer self.redis.stateLock.Unlock()
		self.redis.residents[clientId] = &model.NetworkClientResident{
			ClientId:        clientId,
			ResidentHost:    "synthetic-host",
			ResidentService: "connect",
			ResidentBlock:   self.block,
		}
	}()
	send := func(frame *protocol.Frame) {
		defer connectlib.MessagePoolReturn(frame.MessageBytes)
		message, err := connectlib.FromFrame(frame)
		if err != nil {
			t.Errorf("a close frame did not decode: %v", err)
			return
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, contractIdBytes := range message.(*protocol.CloseSequences).ContractIds {
			self.delivered[clientId] = append(self.delivered[clientId], server.RequireIdFromBytes(contractIdBytes))
		}
	}
	listener := newClientCloseListenerWithTake(self.ctx, clientId, self.redis.take, send, DefaultExchangeSettings())
	removes := []func(){}
	if self.subscriber != nil {
		removes = append(removes, self.subscriber.AddCloseListener(clientId, listener))
	}
	if self.wakes != nil {
		removes = append(removes, self.wakes.AddListener(clientId, listener))
	}
	listener.Kick()
	return func() {
		for _, remove := range removes {
			remove()
		}
		listener.CloseAndWait()
	}
}

func (self *clientCloseTestProcess) deliveredTo(clientId server.Id) []server.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.delivered[clientId])
}

func (self *clientCloseTestProcess) keyEvents() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.keyEventCount
}

// The wakes that reached the process.
func (self *clientCloseTestProcess) wakeCount() int {
	count := 0
	for _, socket := range self.redis.broker.Sockets() {
		if socket.AnchorChannel() == model.ClientCloseWakeChannel("synthetic-host", "connect", self.block) {
			count += socket.DeliveryCount()
		}
	}
	return count
}

// Runs the test in a bubble. The shared message pool starts before it, so that
// what it starts belongs to no bubble.
func runClientCloseWakeTest(t *testing.T, run func(t *testing.T, redis *clientCloseTestRedis)) {
	connectlib.MessagePoolReturn(connectlib.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		run(t, newClientCloseTestRedis())
	})
}

// Root cause: every connect process was sent the keyspace event of every
// client's close requests, and all but the client's own dropped it. Observable:
// of six processes, a request's wake reaches the client's own alone. The
// request is delivered once. This build still reads the events too, so all six
// also get that one; without the subscription to them, as the second build will
// be, the wake is the only message and still delivers.
func TestClientCloseRequestWakesTheClientsProcessAlone(t *testing.T) {
	for _, build := range []clientCloseTestBuild{clientCloseTestFirst, clientCloseTestSecond} {
		runClientCloseWakeTest(t, func(t *testing.T, redis *clientCloseTestRedis) {
			const processCount = 6
			processes := []*clientCloseTestProcess{}
			clientIds := []server.Id{}
			for i := range processCount {
				process := redis.startProcess(t, build, fmt.Sprintf("g%d", i+1))
				clientId := server.NewId()
				defer process.addResident(t, clientId)()
				processes = append(processes, process)
				clientIds = append(clientIds, clientId)
			}
			// past the takes that the start of each subscription makes
			time.Sleep(2 * clientCloseWakeTestResyncSpreadTimeout)
			synctest.Wait()

			const held = 3
			contractId := server.NewId()
			redis.send(t.Context(), clientCloseTestFirst, clientIds[held], contractId)
			synctest.Wait()

			for i, process := range processes {
				wantWakes := 0
				wantDelivered := []server.Id{}
				if i == held {
					wantWakes = 1
					wantDelivered = append(wantDelivered, contractId)
				}
				if count := process.wakeCount(); count != wantWakes {
					t.Errorf("process %d got %d wakes of one request, want %d", i, count, wantWakes)
				}
				if delivered := process.deliveredTo(clientIds[i]); !slices.Equal(delivered, wantDelivered) {
					t.Errorf("process %d delivered %d contracts to its client, want %d", i, len(delivered), len(wantDelivered))
				}
				wantKeyEvents := 1
				if build == clientCloseTestSecond {
					wantKeyEvents = 0
				}
				if count := process.keyEvents(); count != wantKeyEvents {
					t.Errorf("process %d got %d key events of one request, want %d", i, count, wantKeyEvents)
				}
			}
		})
	}
}

// A request in one mix of builds: each case is a sender's build and the build
// of the process that holds the client. It is delivered once, and at once.
func testClientCloseRequestMix(t *testing.T, sender clientCloseTestBuild, receiver clientCloseTestBuild, wantWakes int) {
	runClientCloseWakeTest(t, func(t *testing.T, redis *clientCloseTestRedis) {
		process := redis.startProcess(t, receiver, "g1")
		// a process of the other build beside it, whose client is not asked
		otherBuild := clientCloseTestFirst
		if receiver == clientCloseTestFirst {
			otherBuild = clientCloseTestBefore
		}
		other := redis.startProcess(t, otherBuild, "g2")
		// what a process of any build reads on the removals' and the offers'
		// channels: a wake must not reach it there
		otherChannels := []string{
			model.ClientRemovedProcessChannel("synthetic-host", "connect", "g1"),
			model.ExtenderWebRtcOfferChannel("synthetic-host", "connect", "g1"),
		}
		for _, channel := range otherChannels {
			if _, err := redis.broker.Open(t.Context(), channel); err != nil {
				t.Fatal(err)
			}
		}
		clientId, otherClientId := server.NewId(), server.NewId()
		defer process.addResident(t, clientId)()
		defer other.addResident(t, otherClientId)()
		time.Sleep(2 * clientCloseWakeTestResyncSpreadTimeout)
		synctest.Wait()

		contractId := server.NewId()
		redis.send(t.Context(), sender, clientId, contractId)
		synctest.Wait()

		if delivered := process.deliveredTo(clientId); !slices.Equal(delivered, []server.Id{contractId}) {
			t.Fatalf("the client was asked to close %d contracts, want the one once", len(delivered))
		}
		if redis.takenCounts[contractId] != 1 || redis.pendingClientCount() != 0 {
			t.Fatalf("the request was taken %d times with %d clients' left, want once and none", redis.takenCounts[contractId], redis.pendingClientCount())
		}
		if count := process.wakeCount(); count != wantWakes {
			t.Fatalf("the process got %d wakes, want %d", count, wantWakes)
		}
		if count := other.wakeCount(); count != 0 || len(other.deliveredTo(otherClientId)) != 0 {
			t.Fatalf("a process without the client got %d wakes and delivered %d contracts", count, len(other.deliveredTo(otherClientId)))
		}
		for _, socket := range redis.broker.Sockets() {
			if slices.Contains(otherChannels, socket.AnchorChannel()) && socket.DeliveryCount() != 0 {
				t.Fatalf("a wake reached the channel %s", socket.AnchorChannel())
			}
		}
	})
}

// A sender from before the wakes sends none, and the process of this build
// hears of the request by its key event.
func TestClientCloseRequestFromAnOldSenderToANewReceiver(t *testing.T) {
	testClientCloseRequestMix(t, clientCloseTestBefore, clientCloseTestFirst, 0)
}

// A sender of this build wakes a channel that no process from before the wakes
// reads, and the process hears of the request by its key event.
func TestClientCloseRequestFromANewSenderToAnOldReceiver(t *testing.T) {
	testClientCloseRequestMix(t, clientCloseTestFirst, clientCloseTestBefore, 0)
}

// With both of this build the listener is kicked twice, and the request is
// delivered once.
func TestClientCloseRequestFromANewSenderToANewReceiver(t *testing.T) {
	testClientCloseRequestMix(t, clientCloseTestFirst, clientCloseTestFirst, 1)
}

// A request whose wake is lost with the process's subscription is delivered
// once the subscription starts again, within the resync spread. The key events
// are out of the test, so nothing else can deliver it.
func TestClientCloseRequestDuringALostSubscriptionIsDelivered(t *testing.T) {
	runClientCloseWakeTest(t, func(t *testing.T, redis *clientCloseTestRedis) {
		process := redis.startProcess(t, clientCloseTestSecond, "g1")
		clientIds := []server.Id{}
		for range 8 {
			clientId := server.NewId()
			clientIds = append(clientIds, clientId)
			defer process.addResident(t, clientId)()
		}
		time.Sleep(2 * clientCloseWakeTestResyncSpreadTimeout)
		synctest.Wait()

		redis.broker.SetFailOpen(true)
		for _, socket := range redis.broker.LiveSockets(process.wakes.channel) {
			redis.broker.Inject(socket, errors.New("synthetic socket reset"))
		}
		synctest.Wait()
		if count := redis.broker.Subscribers(process.wakes.channel); count != 0 {
			t.Fatalf("%d subscriptions are left, want the process without one", count)
		}
		contractIds := map[server.Id]server.Id{}
		for _, clientId := range clientIds {
			contractIds[clientId] = server.NewId()
			redis.send(t.Context(), clientCloseTestFirst, clientId, contractIds[clientId])
		}
		synctest.Wait()
		if count := redis.pendingClientCount(); count != len(clientIds) {
			t.Fatalf("%d clients' requests wait while the subscription is down, want all %d", count, len(clientIds))
		}

		redis.broker.SetFailOpen(false)
		for redis.broker.Subscribers(process.wakes.channel) == 0 {
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(clientCloseWakeTestResyncSpreadTimeout)
		synctest.Wait()
		for _, clientId := range clientIds {
			if delivered := process.deliveredTo(clientId); !slices.Equal(delivered, []server.Id{contractIds[clientId]}) {
				t.Fatalf("a client was asked to close %d contracts after the subscription started again, want its one", len(delivered))
			}
		}
	})
}

// The client moves, or first connects, at each step of a request's send. With
// the wakes alone its new resident still takes the request, by the wake or by
// its own first take.
func TestClientCloseRequestFollowsAClientThatMoves(t *testing.T) {
	for _, connectedBefore := range []bool{false, true} {
		for _, step := range []string{"before the add", "between the add and the record's read", "after the wake"} {
			runClientCloseWakeTest(t, func(t *testing.T, redis *clientCloseTestRedis) {
				from := redis.startProcess(t, clientCloseTestSecond, "g1")
				to := redis.startProcess(t, clientCloseTestSecond, "g2")
				clientId, contractId := server.NewId(), server.NewId()
				remove := func() {}
				if connectedBefore {
					remove = from.addResident(t, clientId)
				}
				removeMoved := func() {}
				move := func() {
					remove()
					removeMoved = to.addResident(t, clientId)
				}
				defer func() { removeMoved() }()
				time.Sleep(2 * clientCloseWakeTestResyncSpreadTimeout)
				synctest.Wait()

				switch step {
				case "before the add":
					move()
				case "between the add and the record's read":
					redis.afterAdd = move
				}
				redis.send(t.Context(), clientCloseTestFirst, clientId, contractId)
				if step == "after the wake" {
					move()
				}
				synctest.Wait()

				delivered := append(from.deliveredTo(clientId), to.deliveredTo(clientId)...)
				if !slices.Equal(delivered, []server.Id{contractId}) {
					t.Fatalf("a client that connected before %t and moved %s was asked to close %d contracts, want the one once", connectedBefore, step, len(delivered))
				}
			})
		}
	}
}

// A roll and a rollback over many random orders: processes of both builds side
// by side, senders of both, and clients that move between the processes while
// requests come. No request is lost, none is delivered twice, and none has more
// than one wake.
func TestClientCloseRequestsThroughARoll(t *testing.T) {
	builds := []clientCloseTestBuild{clientCloseTestBefore, clientCloseTestFirst}
	for seed := range uint64(40) {
		runClientCloseWakeTest(t, func(t *testing.T, redis *clientCloseTestRedis) {
			r := rand.New(rand.NewPCG(seed, 1))
			processes := []*clientCloseTestProcess{}
			for i := range 4 {
				processes = append(processes, redis.startProcess(t, builds[r.IntN(len(builds))], fmt.Sprintf("g%d", i+1)))
			}
			removes := map[server.Id]func(){}
			clientIds := []server.Id{}
			for range 8 {
				clientId := server.NewId()
				clientIds = append(clientIds, clientId)
				removes[clientId] = processes[r.IntN(len(processes))].addResident(t, clientId)
			}
			contractIds := []server.Id{}
			newSenderCount := 0
			for range 100 {
				clientId := clientIds[r.IntN(len(clientIds))]
				if r.IntN(5) == 0 {
					removes[clientId]()
					removes[clientId] = processes[r.IntN(len(processes))].addResident(t, clientId)
				}
				contractId := server.NewId()
				contractIds = append(contractIds, contractId)
				build := builds[r.IntN(len(builds))]
				if build == clientCloseTestFirst {
					newSenderCount += 1
				}
				redis.send(t.Context(), build, clientId, contractId)
				if r.IntN(3) == 0 {
					synctest.Wait()
				}
			}
			synctest.Wait()

			deliveredCounts := map[server.Id]int{}
			wakeCount := 0
			for _, process := range processes {
				wakeCount += process.wakeCount()
				for _, clientId := range clientIds {
					for _, contractId := range process.deliveredTo(clientId) {
						deliveredCounts[contractId] += 1
					}
				}
			}
			for _, contractId := range contractIds {
				if deliveredCounts[contractId] != 1 {
					t.Fatalf("seed %d: a request was delivered %d times, want once", seed, deliveredCounts[contractId])
				}
			}
			if newSenderCount < wakeCount {
				t.Fatalf("seed %d: %d wakes of %d requests, want at most one each", seed, wakeCount, newSenderCount)
			}
			for _, remove := range removes {
				remove()
			}
		})
	}
}
